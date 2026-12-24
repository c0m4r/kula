package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"kula/internal/config"

	"golang.org/x/crypto/argon2"
)

// AuthManager handles authentication validation and sessions.

type AuthManager struct {
	mu          sync.RWMutex
	cfg         config.AuthConfig
	storageDir  string
	sessions    map[string]*session
	Limiter     *RateLimiter
	UserLimiter *RateLimiter
	trustProxy  bool
	basePath    string // web.base_path, which decides the session cookie's name
	cookie      string // the cookie's name without a prefix; empty: sessionCookie
	security    config.SecurityConfig
	// secureOnly makes LoadSessions drop a session whose cookie was issued
	// without the Secure flag. Set with web.tls on, where every new session
	// is issued over HTTPS.
	secureOnly bool
	// hashSlots is a counting semaphore bounding concurrent Argon2id
	// computations process-wide; see acquireHashSlot.
	hashSlots chan struct{}
}

// Argon2id concurrency bound. Every login attempt costs one hash of
// web.auth.argon2.memory (32 MiB by default) — unknown usernames included, by
// design, so timing does not reveal which accounts exist. The rate limiters are
// per source address only, so without a global bound enough addresses could
// keep hundreds of hashes in flight at once and exhaust memory. Each hash
// already runs on several threads, so a quarter of the usable CPUs is enough
// for legitimate logins; the cap keeps memory bounded on large hosts too.
const (
	maxConcurrentPasswordHashes = 4

	// passwordHashMemoryBudget caps the memory all concurrent hashes may
	// request together: four hashes at the default 32 MiB, fewer when
	// web.auth.argon2.memory is raised, never less than one.
	passwordHashMemoryBudget = 128 << 20

	// passwordHashWait is how long a login waits for a free hashing slot
	// before it is refused as busy. A legitimate login during a flood gets a
	// fair chance; a flood cannot queue unboundedly behind the semaphore.
	passwordHashWait = 2 * time.Second
)

// passwordHashConcurrency returns the number of Argon2id computations allowed
// at once: a quarter of the usable CPUs, between 1 and
// maxConcurrentPasswordHashes, and no more than fit passwordHashMemoryBudget
// at memoryKiB (argon2.memory, in KiB) each.
func passwordHashConcurrency(memoryKiB uint32) int {
	slots := min(max(1, runtime.GOMAXPROCS(0)/4), maxConcurrentPasswordHashes)
	if perHash := int64(memoryKiB) << 10; perHash > 0 {
		slots = min(slots, int(max(1, passwordHashMemoryBudget/perHash)))
	}
	return slots
}

// RateLimiter tracks recent rapid login attempts by IP.
type RateLimiter struct {
	mu       sync.Mutex
	attempts map[string][]time.Time
	// limit is how many attempts one key may make within loginRateWindow.
	limit int
	// failOpen decides what happens when the key map is saturated and a purge
	// frees nothing. A fail-closed limiter (the IP limiter) refuses the untracked
	// key, since the key identifies the caller and refusing only hurts them. A
	// fail-open limiter (the per-user limiter) admits it: its keys are partly
	// attacker-chosen, so failing closed would turn map pressure into a login
	// outage for everyone. The IP limiter still bounds any single caller.
	failOpen bool
}

// maxRateLimiterKeys bounds how many distinct keys (client IPs, or username+IP
// pairs) a rate limiter tracks at once. It sits far above any legitimate concurrent
// client count for a self-hosted monitor but caps memory if an attacker sprays
// requests from many source addresses. On reaching the cap the limiter purges stale
// entries and, if still saturated with fresh ones, either refuses the new key or
// admits it depending on the limiter's failOpen setting.
const maxRateLimiterKeys = 16384

// Login rate limiting runs two counters over the same window, and their relative
// thresholds are what make both of them do work.
const (
	loginRateWindow = 5 * time.Minute

	// loginUserAttemptLimit caps attempts against ONE account from ONE source
	// address. This is the anti-guessing limit: it is the rate an attacker gets
	// against the password they are actually trying to guess, and it is sized for
	// how many times a legitimate operator may fumble their own password.
	loginUserAttemptLimit = 5

	// loginIPAttemptLimit caps ALL attempts from one source address, whatever
	// account names they carry. It MUST stay above loginUserAttemptLimit: the IP
	// counter is a superset of every username+IP counter for that address, so an
	// equal (or lower) threshold trips first on every request and makes the
	// per-account limiter unreachable. The headroom also keeps one shared address
	// — NAT, or a reverse proxy with trust_proxy off, where every user looks like
	// one IP — from locking everybody out over one person's typo.
	loginIPAttemptLimit = 15
)

// reserveRateLimiterKey reports whether key may be tracked in m without growing it
// past maxRateLimiterKeys. Already-tracked keys are always admitted. A new key is
// admitted while there is headroom; once the map is full, purge is run to reclaim
// stale entries and the key is reservable only if that frees space. The caller must
// hold the limiter's lock, and purge must operate under that same held lock. What a
// failed reservation means for the request is the caller's decision — see failOpen.
func reserveRateLimiterKey(m map[string][]time.Time, key string, purge func()) bool {
	if _, tracked := m[key]; tracked {
		return true
	}
	if len(m) >= maxRateLimiterKeys {
		purge()
		if len(m) >= maxRateLimiterKeys {
			return false
		}
	}
	return true
}

type session struct {
	username  string
	csrfToken string
	// credential fingerprints the account credential the session was issued
	// for (credentialFingerprint); a restart drops sessions whose account has
	// since changed its password or salt.
	credential string
	// secure records that the session's cookie was issued with the Secure
	// flag: a browser sends that one over HTTPS only.
	secure    bool
	createdAt time.Time
	expiresAt time.Time
}

// sessionDeadline returns the moment sess stops being valid however recently it
// was used, and whether such a ceiling applies at all.
//
// expiresAt alone only bounds *idle* time: ValidateSession slides it forward by
// the full session_timeout on every successful check, and an open dashboard tab
// performs that check by itself over the WebSocket. Without an absolute ceiling
// a token lifted from a browser profile, a proxy log or a backup of the storage
// directory therefore keeps working indefinitely, and sessions survive restarts
// by design so nothing else resets it. session_max_lifetime, measured from
// createdAt, is that ceiling; zero or negative is the explicit opt-out back into
// indefinitely renewable sessions.
func (a *AuthManager) sessionDeadline(sess *session) (time.Time, bool) {
	if a.cfg.SessionMaxLifetime <= 0 {
		return time.Time{}, false
	}
	return sess.createdAt.Add(a.cfg.SessionMaxLifetime), true
}

// sessionData is used for JSON serialization of sessions.
type sessionData struct {
	Token     string `json:"token"`
	Username  string `json:"username"`
	CSRFToken string `json:"csrf_token,omitempty"`
	// Credential is the session's credentialFingerprint. Sessions saved
	// before it existed lack it and are not restored.
	Credential string `json:"credential,omitempty"`
	// Secure is the session's secure flag. Sessions saved before it existed
	// lack it, and count as issued in the clear.
	Secure    bool      `json:"secure,omitempty"`
	IP        string    `json:"ip,omitempty"`
	UserAgent string    `json:"user_agent,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

func NewAuthManager(cfg config.AuthConfig, storageDir string, trustProxy bool, security config.SecurityConfig) *AuthManager {
	return &AuthManager{
		cfg:        cfg,
		storageDir: storageDir,
		sessions:   make(map[string]*session),
		Limiter: &RateLimiter{
			attempts: make(map[string][]time.Time),
			limit:    loginIPAttemptLimit,
		},
		UserLimiter: &RateLimiter{
			attempts: make(map[string][]time.Time),
			limit:    loginUserAttemptLimit,
			failOpen: true,
		},
		trustProxy: trustProxy,
		security:   security,
		hashSlots:  make(chan struct{}, passwordHashConcurrency(cfg.Argon2.Memory)),
	}
}

// acquireHashSlot reserves one of the process-wide Argon2id slots, waiting up
// to passwordHashWait or until ctx ends. On success the caller must call the
// returned release once its hash is done. ok is false when no slot freed up in
// time; the caller should answer that the server is busy.
func (a *AuthManager) acquireHashSlot(ctx context.Context) (release func(), ok bool) {
	release = func() { <-a.hashSlots }
	select {
	case a.hashSlots <- struct{}{}:
		return release, true
	default:
	}
	timer := time.NewTimer(passwordHashWait)
	defer timer.Stop()
	select {
	case a.hashSlots <- struct{}{}:
		return release, true
	case <-timer.C:
	case <-ctx.Done():
	}
	return nil, false
}

// purge removes entries older than cutoff. Must be called with rl.mu held.
func (rl *RateLimiter) purge(cutoff time.Time) {
	for key, attempts := range rl.attempts {
		var recent []time.Time
		for _, t := range attempts {
			if t.After(cutoff) {
				recent = append(recent, t)
			}
		}
		if len(recent) == 0 {
			delete(rl.attempts, key)
		} else {
			rl.attempts[key] = recent
		}
	}
}

// nat64WellKnownPrefix holds IPv4 addresses translated into IPv6 (RFC 6052).
var nat64WellKnownPrefix = netip.MustParsePrefix("64:ff9b::/96")

// loginClientKey returns what the login limiters count the client at ip as:
// an IPv4 address itself, an IPv6 address by its /64. A single host is
// routinely given a whole /64, so counted per address it had a fresh budget
// from every one of them, past both limiters, and could fill the fail-closed
// IP limiter's key table with requests that cost no hashing, until every new
// address was refused. An IPv4-mapped address, and an address in the NAT64
// well-known prefix (an IPv6-only host behind a translator sees every IPv4
// client there, all in one /64), counts as the IPv4 address it carries.
// Anything that is not an address is kept as it is: with trust_proxy the
// value is what the proxy appended to X-Forwarded-For.
func loginClientKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if nat64WellKnownPrefix.Contains(addr) {
		embedded := addr.As16()
		addr = netip.AddrFrom4([4]byte(embedded[12:]))
	}
	if addr.Is4() {
		return addr.String()
	}
	// Prefix drops the zone: every link-local client shares fe80::/64.
	network, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return network.String()
}

// maxLimiterUsernameLen bounds how much of a submitted username goes into a
// per-user rate limiter key. Usernames are attacker-chosen and bounded only by the
// request body limit, so the key is truncated to keep per-entry memory predictable.
// Longer names that share a prefix collide onto one key, which only means failed
// logins from the same address share a counter.
const maxLimiterUsernameLen = 64

// userLimiterKey builds the per-user login limiter key from the submitted username
// and the client address (as loginClientKey counts it).
//
// The key deliberately includes the IP. A username-only key identifies the *victim*,
// not the caller: anyone who knows an account name could spend five bad passwords
// every five minutes from any address and keep that operator permanently locked out.
// Keying on the pair means an attacker throttles only themselves, while the counter
// still catches password spraying against one account from one source faster than the
// IP limiter alone would. The IP comes first so the attacker-controlled half cannot
// forge another caller's prefix.
func userLimiterKey(username, ip string) string {
	username = strings.ToLower(username)
	if len(username) > maxLimiterUsernameLen {
		username = username[:maxLimiterUsernameLen]
	}
	return ip + "\x00" + username
}

// Allow checks if the given key has exceeded rl.limit login attempts within
// loginRateWindow.
func (rl *RateLimiter) Allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-loginRateWindow)

	if !reserveRateLimiterKey(rl.attempts, ip, func() { rl.purge(cutoff) }) {
		return rl.failOpen
	}

	var recent []time.Time
	for _, t := range rl.attempts[ip] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}

	if len(recent) >= rl.limit {
		return false
	}

	rl.attempts[ip] = append(recent, now)
	return true
}

// Refund takes back the newest attempt Allow counted for key, for a request
// turned away before its password was checked.
func (rl *RateLimiter) Refund(key string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	attempts := rl.attempts[key]
	switch len(attempts) {
	case 0:
	case 1:
		delete(rl.attempts, key)
	default:
		rl.attempts[key] = attempts[:len(attempts)-1]
	}
}

// HashPassword creates an Argon2id hash with the given salt and parameters.
func HashPassword(password, salt string, params config.Argon2Config) string {
	keyLen := uint32(32)

	hash := argon2.IDKey([]byte(password), []byte(salt), params.Time, params.Memory, params.Threads, keyLen)
	return hex.EncodeToString(hash)
}

// hashToken returns a SHA-256 hash of the session token.
func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// GenerateSalt creates a random 32-byte hex salt.
func GenerateSalt() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// dummySalt and dummyHash back the constant-time fallback in
// ValidateCredentials. When the supplied username matches no configured user,
// a throwaway Argon2id hash is still computed and compared against these fixed
// values so that an unknown username costs the same wall-clock time as a known
// one. This closes a user-enumeration timing oracle. The values are arbitrary
// constants; the comparison they feed is always expected to fail. dummyHash is
// 64 hex chars to match the length of a real HashPassword result so the
// constant-time compare runs over equal-length inputs.
const (
	dummySalt = "0000000000000000000000000000000000000000000000000000000000000000"
	dummyHash = "0000000000000000000000000000000000000000000000000000000000000000"
)

// ValidateCredentials checks username and password against config.
//
// Exactly one Argon2id computation is performed on every call regardless of
// whether the username exists: a non-matching username falls through to a
// throwaway hash over dummySalt so the response time does not reveal which
// usernames are valid (enumeration timing side channel).
//
// With auth disabled there are no credentials to check, so nothing validates.
// Answering true would let /api/login mint real sessions for any name, which
// persist in sessions.json and stay valid once auth is turned on.
func (a *AuthManager) ValidateCredentials(username, password string) bool {
	if !a.cfg.Enabled {
		return false
	}

	if subtle.ConstantTimeCompare([]byte(username), []byte(a.cfg.Username)) == 1 {
		hash := HashPassword(password, a.cfg.PasswordSalt, a.cfg.Argon2)
		return subtle.ConstantTimeCompare([]byte(hash), []byte(a.cfg.PasswordHash)) == 1
	}

	for _, u := range a.cfg.Users {
		if subtle.ConstantTimeCompare([]byte(username), []byte(u.Username)) == 1 {
			hash := HashPassword(password, u.PasswordSalt, a.cfg.Argon2)
			return subtle.ConstantTimeCompare([]byte(hash), []byte(u.PasswordHash)) == 1
		}
	}

	// No username matched. Perform a throwaway Argon2id computation with the
	// same parameters (and a constant-time compare) so an unknown username
	// costs the same time as a known one. Without this, the early return here
	// would make unknown usernames resolve ~1000x faster than known ones,
	// leaking which usernames exist.
	dummy := HashPassword(password, dummySalt, a.cfg.Argon2)
	_ = subtle.ConstantTimeCompare([]byte(dummy), []byte(dummyHash))
	return false
}

// CreateSession creates a new authenticated session.
func (a *AuthManager) CreateSession(username string) (string, error) {
	return a.CreateSessionFor(username, false)
}

// CreateSessionFor is CreateSession for a session whose cookie the caller
// issues with (secure) or without the Secure flag.
func (a *AuthManager) CreateSessionFor(username string, secure bool) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	token, err := generateToken()
	if err != nil {
		return "", err
	}
	csrfToken, err := generateToken()
	if err != nil {
		return "", err
	}

	credential, _ := a.credentialFingerprint(username)
	hashedToken := hashToken(token)
	a.sessions[hashedToken] = &session{
		username:   username,
		csrfToken:  csrfToken,
		credential: credential,
		secure:     secure,
		createdAt:  time.Now(),
		expiresAt:  time.Now().Add(a.cfg.SessionTimeout),
	}

	return token, nil
}

// ValidateSession checks if a session token is valid and unexpired.
func (a *AuthManager) ValidateSession(token string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	hashedToken := hashToken(token)
	sess, ok := a.sessions[hashedToken]
	if !ok {
		return false
	}

	now := time.Now()
	if now.After(sess.expiresAt) {
		delete(a.sessions, hashedToken)
		return false
	}

	deadline, capped := a.sessionDeadline(sess)
	if capped && now.After(deadline) {
		delete(a.sessions, hashedToken)
		return false
	}

	// Sliding expiration, clamped to the absolute deadline so the expiresAt we
	// hand to CleanupSessions and persist to sessions.json never promises more
	// life than the session actually has.
	sess.expiresAt = now.Add(a.cfg.SessionTimeout)
	if capped && sess.expiresAt.After(deadline) {
		sess.expiresAt = deadline
	}

	return true
}

// GetCSRFToken retrieves the CSRF token associated with a session token.
func (a *AuthManager) GetCSRFToken(token string) string {
	a.mu.RLock()
	defer a.mu.RUnlock()

	hashedToken := hashToken(token)
	if sess, ok := a.sessions[hashedToken]; ok {
		return sess.csrfToken
	}
	return ""
}

// RevokeSession manually destroys a session by its token.
func (a *AuthManager) RevokeSession(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	hashedToken := hashToken(token)
	delete(a.sessions, hashedToken)
}

// Names of the session cookie. Cookies ignore scheme and port, so a page
// served over http:// under Kula's host name, by another service on it or a
// machine in the middle, can set one of the same name, which the browser may
// send ahead of Kula's own. A browser takes a name with one of the prefixes
// from https:// only, and __Host- also only for the whole host (Path=/),
// which web.base_path is not.
const (
	sessionCookie      = "kula_session" // over plain HTTP
	cookiePrefixHost   = "__Host-"
	cookiePrefixSecure = "__Secure-"
)

// plainCookieName is the session cookie's name over plain HTTP. kula-hub has
// one of its own: cookies ignore the port too, so with one name a Kula and a
// hub on the same host would sign each other's users out.
func (a *AuthManager) plainCookieName() string {
	if a.cookie == "" {
		return sessionCookie
	}
	return a.cookie
}

// sessionCookieName returns the name of the session cookie issued to r.
func (a *AuthManager) sessionCookieName(r *http.Request) string {
	if !requestIsHTTPS(r, a.trustProxy) {
		return a.plainCookieName()
	}
	return a.protectedCookieName()
}

func (a *AuthManager) protectedCookieName() string {
	if a.basePath == "" {
		return cookiePrefixHost + a.plainCookieName()
	}
	return cookiePrefixSecure + a.plainCookieName()
}

// sessionCookies returns the values of the session cookies r carries. Over
// HTTPS only those under the protected name count: one named kula_session may
// be anybody's. A request not known to be over HTTPS may still carry a
// protected one, first here, when a proxy sends X-Forwarded-Proto for some
// paths and not for others. There can be several of one name, each set for
// another path.
func (a *AuthManager) sessionCookies(r *http.Request) []string {
	cookies := r.CookiesNamed(a.protectedCookieName())
	if !requestIsHTTPS(r, a.trustProxy) {
		cookies = append(cookies, r.CookiesNamed(a.plainCookieName())...)
	}
	tokens := make([]string, len(cookies))
	for i, c := range cookies {
		tokens[i] = c.Value
	}
	return tokens
}

// cookieSessionToken returns the token of the session r's cookies
// authenticate, or "" if none does. AuthMiddleware and CSRFMiddleware both go
// by it: were they to look at different cookies, a request could pass as one
// session without that session's CSRF token.
func (a *AuthManager) cookieSessionToken(r *http.Request) string {
	for _, token := range a.sessionCookies(r) {
		if a.ValidateSession(token) {
			return token
		}
	}
	return ""
}

// authenticatedSessionToken returns the session token that authenticates r, or
// "" if none does. The cookie is tried first and the Authorization bearer token
// second, so a stale cookie alongside a valid header still authenticates.
//
// Callers that outlive the request — the WebSocket pump — keep the returned
// token so they can re-check the session later. Validating here has the same
// side effect it has anywhere else: a successful check slides the session's idle
// expiry forward, bounded by session_max_lifetime.
func (a *AuthManager) authenticatedSessionToken(r *http.Request) string {
	if token := a.cookieSessionToken(r); token != "" {
		return token
	}
	if token := bearerToken(r); token != "" && a.ValidateSession(token) {
		return token
	}
	return ""
}

// bearerToken returns the token of an "Authorization: Bearer" header, or "".
// It does not validate the token.
func bearerToken(r *http.Request) string {
	const bearer = "Bearer "
	if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, bearer) {
		return authHeader[len(bearer):]
	}
	return ""
}

// AuthMiddleware protects routes when auth is enabled.
func (a *AuthManager) AuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.cfg.Enabled || a.authenticatedSessionToken(r) != "" {
			next.ServeHTTP(w, r)
			return
		}

		jsonError(w, "unauthorized", http.StatusUnauthorized)
	})
}

// CleanupSessions removes expired sessions and stale rate limiter entries periodically.
func (a *AuthManager) CleanupSessions() {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := time.Now()
	for token, sess := range a.sessions {
		if now.After(sess.expiresAt) {
			delete(a.sessions, token)
			continue
		}
		if deadline, capped := a.sessionDeadline(sess); capped && now.After(deadline) {
			delete(a.sessions, token)
		}
	}

	// Purge stale rate limiter entries
	cutoff := now.Add(-loginRateWindow)
	a.Limiter.mu.Lock()
	a.Limiter.purge(cutoff)
	a.Limiter.mu.Unlock()
	a.UserLimiter.mu.Lock()
	a.UserLimiter.purge(cutoff)
	a.UserLimiter.mu.Unlock()
}

// credentialFingerprint identifies the credential username currently has in
// the config: a SHA-256 over the name and its stored Argon2id hash. The salt
// is left out because the hash is already keyed by it, so a new password or
// salt yields a new hash (and keeping the salt out of SHA-256 spares CodeQL's
// go/weak-sensitive-data-hashing, which treats password_salt as a password).
// It reveals nothing a guess could be checked against more cheaply than the
// hash itself, and ok is false for a name the config does not have.
func (a *AuthManager) credentialFingerprint(username string) (fingerprint string, ok bool) {
	if username == "" {
		return "", false
	}
	hash, found := "", false
	if username == a.cfg.Username {
		hash, found = a.cfg.PasswordHash, true
	} else {
		for _, u := range a.cfg.Users {
			if username == u.Username {
				hash, found = u.PasswordHash, true
				break
			}
		}
	}
	if !found {
		return "", false
	}
	sum := sha256.Sum256([]byte("kula-session-credential-v1\x00" + username + "\x00" + hash))
	return hex.EncodeToString(sum[:]), true
}

// LoadSessions loads sessions from disk.
//
// With auth disabled nothing is loaded: no session can be needed, and the
// empty set SaveSessions writes at shutdown then clears any left behind. A
// session is also dropped unless it was issued for the credential its user
// has now: a removed account, a changed password, or a session saved by an
// older version (which issued sessions even with auth disabled) does not come
// back. The config is fixed for the life of the process and CreateSession runs
// only after ValidateCredentials succeeds, so sessions created in this process
// always match; only those read from disk need the check.
func (a *AuthManager) LoadSessions() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.cfg.Enabled {
		return nil
	}

	data, err := readSessionsFile(a.storageDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // No sessions to load
		}
		return err
	}

	var saved []sessionData
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}

	now := time.Now()
	inTheClear := 0
	defer func() {
		if inTheClear > 0 {
			log.Printf("Dropped %d session(s) issued over plain HTTP, before web.tls was on: their cookies are sent in the clear, so their users sign in again", inTheClear)
		}
	}()
	for _, sd := range saved {
		if !now.Before(sd.ExpiresAt) {
			continue
		}
		credential, ok := a.credentialFingerprint(sd.Username)
		if !ok || sd.Credential == "" || subtle.ConstantTimeCompare([]byte(sd.Credential), []byte(credential)) != 1 {
			continue
		}
		sess := &session{
			username:   sd.Username,
			csrfToken:  sd.CSRFToken,
			credential: credential,
			secure:     sd.Secure,
			createdAt:  sd.CreatedAt,
			expiresAt:  sd.ExpiresAt,
		}
		// A session with no recorded login time has no enforceable absolute
		// lifetime, so it is dropped rather than restored as one that can never
		// age out. The cost is a single re-login for a truncated or hand-edited
		// sessions.json; SaveSessions always writes created_at.
		if a.cfg.SessionMaxLifetime > 0 && sd.CreatedAt.IsZero() {
			continue
		}
		if deadline, capped := a.sessionDeadline(sess); capped {
			if now.After(deadline) {
				continue
			}
			if sess.expiresAt.After(deadline) {
				sess.expiresAt = deadline
			}
		}
		// A cookie issued without Secure is sent to http:// too, where the
		// HTTPS port's redirect answers it: a session that travels in the
		// clear is not one to keep behind TLS. Looked at last, so that the
		// count in the log is of the sessions this alone dropped, and not of
		// those of a removed user or past their lifetime as well.
		if a.secureOnly && !sd.Secure {
			inTheClear++
			continue
		}
		// In hashed version, sd.Token is actually the hash
		a.sessions[sd.Token] = sess
	}

	return nil
}

// SaveSessions writes active sessions to disk.
func (a *AuthManager) SaveSessions() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	toSave := []sessionData{} // no sessions are saved as [], not null
	now := time.Now()
	for hashedToken, sess := range a.sessions {
		if now.Before(sess.expiresAt) {
			toSave = append(toSave, sessionData{
				Token:      hashedToken,
				Username:   sess.username,
				CSRFToken:  sess.csrfToken,
				Credential: sess.credential,
				Secure:     sess.secure,
				CreatedAt:  sess.createdAt,
				ExpiresAt:  sess.expiresAt,
			})
		}
	}

	data, err := json.Marshal(toSave)
	if err != nil {
		return err
	}

	return writeSessionsFile(a.storageDir, data)
}

// maxSessionsFile bounds what LoadSessions reads; a saved session is a few
// hundred bytes.
const maxSessionsFile = 16 << 20

// readSessionsFile reads dir/sessions.json, which Kula only ever writes as a
// regular file of its own: a symbolic link there is not followed, and a FIFO
// does not stop startup waiting for a writer.
func readSessionsFile(dir string) ([]byte, error) {
	path := filepath.Join(dir, "sessions.json")
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return io.ReadAll(io.LimitReader(f, maxSessionsFile))
}

// writeSessionsFile replaces dir/sessions.json with data: written to a new
// 0600 file beside it, then renamed over it. A link planted at sessions.json
// is replaced, never written through, the file never keeps an older, wider
// mode, and a crash mid-write leaves the previous file whole.
func writeSessionsFile(dir string, data []byte) error {
	f, err := os.CreateTemp(dir, ".sessions-*.json")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, "sessions.json"))
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

func generateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand.Read failed: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// ValidateOrigin checks if the request's Origin or Referer header matches the host,
// or appears in the configured Security.AllowedOrigins list.
// This is a defense-in-depth measure against CSRF for state-modifying requests.
func (a *AuthManager) ValidateOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		origin = r.Header.Get("Referer")
	}

	if origin == "" {
		return false
	}

	u, err := url.Parse(origin)
	if err != nil {
		return false
	}

	if sameOrigin(u, r, a.trustProxy) {
		return true
	}

	// Accept origins explicitly allow-listed for cross-origin access.
	originScheme := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	for _, allowed := range a.security.AllowedOrigins {
		if strings.EqualFold(originScheme, allowed) {
			return true
		}
	}
	return false
}

// requestIsHTTPS reports whether r reached Kula over HTTPS: on its own TLS
// listener, or through a proxy it is told to trust that says so.
func requestIsHTTPS(r *http.Request, trustProxy bool) bool {
	return r.TLS != nil || (trustProxy && r.Header.Get("X-Forwarded-Proto") == "https")
}

// sameOrigin reports whether origin, a request's parsed Origin or Referer,
// is the origin the request itself was sent to: its host and port, and over
// HTTPS its scheme too. A page loaded from http:// on the same host and port
// is another origin there, and one that anybody on the network path can
// serve. Over plain HTTP the scheme is not compared: a proxy Kula was not
// told to trust may speak HTTPS to the browser.
func sameOrigin(origin *url.URL, r *http.Request, trustProxy bool) bool {
	if !strings.EqualFold(origin.Host, r.Host) {
		return false
	}
	return !requestIsHTTPS(r, trustProxy) || strings.EqualFold(origin.Scheme, "https")
}

// CSRFMiddleware enforces origin validation and token matching for state-modifying requests.
func (a *AuthManager) CSRFMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			// 1. Origin/Referer Validation (Defense in Depth)
			if a.security.OriginValidation && !a.ValidateOrigin(r) {
				jsonError(w, "invalid origin", http.StatusForbidden)
				return
			}

			// 2. Synchronizer Token Validation (Only if Auth is enabled and request is authenticated)
			if a.cfg.Enabled {
				// Only a valid session of a cookie requires the CSRF token.
				if token := a.cookieSessionToken(r); token != "" {
					expectedToken := a.GetCSRFToken(token)
					providedToken := r.Header.Get("X-CSRF-Token")
					if expectedToken == "" || subtle.ConstantTimeCompare([]byte(expectedToken), []byte(providedToken)) != 1 {
						jsonError(w, "invalid csrf token", http.StatusForbidden)
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// PrintHashedPassword generates and prints a hash for a password using the given Argon2 parameters.
func PrintHashedPassword(password string, params config.Argon2Config) {
	salt, err := GenerateSalt()
	if err != nil {
		fmt.Printf("Error generating salt: %v\n", err)
		return
	}

	hash := HashPassword(password, salt, params)
	fmt.Printf("Password hash algorithm: Argon2id\n")
	fmt.Printf("Time: %d, Memory: %d KB, Threads: %d\n", params.Time, params.Memory, params.Threads)
	fmt.Printf("Password hash: %s\n", hash)
	fmt.Printf("Salt: %s\n", salt)
	fmt.Println("\nAdd these to your config.yaml under web.auth:")
	fmt.Printf("  password_hash: \"%s\"\n", hash)
	fmt.Printf("  password_salt: \"%s\"\n", salt)
	fmt.Printf("  argon2:\n")
	fmt.Printf("    time: %d\n", params.Time)
	fmt.Printf("    memory: %d\n", params.Memory)
	fmt.Printf("    threads: %d\n", params.Threads)
}
