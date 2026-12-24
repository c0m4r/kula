package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// The state of an instance, as the API names it and the page translates it.
const (
	stateConnecting  = "connecting"
	stateOnline      = "online"
	stateUnreachable = "unreachable" // no connection, or one that broke off
	stateUntrusted   = "untrusted"   // its certificate is not accepted
	stateSignIn      = "signin"      // it asks for a login the hub does not have
	stateLimited     = "limited"     // it refuses for now: a rate or connection limit
	stateRedirected  = "redirected"  // it is at another URL
	stateNotKula     = "not_kula"    // something else answers there
)

// problem is why an instance is not online.
type problem struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"` // for the operator, in English
	// Fingerprint is that of the certificate refused, when State is
	// stateUntrusted, for a user to compare and accept.
	Fingerprint string `json:"presented,omitempty"`
	// Location is where a redirect leads, when State is stateRedirected.
	Location string `json:"location,omitempty"`
}

func (p *problem) Error() string { return p.State + ": " + p.Detail }

// maxDetail bounds the text of a problem, some of which the other side words.
const maxDetail = 300

func newProblem(state, format string, args ...any) *problem {
	detail := strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(fmt.Sprintf(format, args...), "?"))
	if runes := []rune(detail); len(runes) > maxDetail {
		detail = string(runes[:maxDetail]) + "…"
	}
	return &problem{State: state, Detail: detail}
}

// asProblem names the reason a request to an instance failed.
func asProblem(err error) *problem {
	var known *problem
	if errors.As(err, &known) {
		return known
	}
	var refused *tls.CertificateVerificationError
	if errors.As(err, &refused) && len(refused.UnverifiedCertificates) > 0 {
		p := newProblem(stateUntrusted, "%v", refused.Err)
		p.Fingerprint = fingerprint(refused.UnverifiedCertificates[0])
		return p
	}
	// The URL is on the card already, and may hold the query of a request.
	var inURL *url.Error
	if errors.As(err, &inURL) {
		err = inURL.Err
	}
	return newProblem(stateUnreachable, "%v", err)
}

// fingerprint returns a certificate's SHA-256 as Kula logs it at its start.
func fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	pairs := make([]string, len(sum))
	for i, b := range sum {
		pairs[i] = strings.ToUpper(hex.EncodeToString([]byte{b}))
	}
	return strings.Join(pairs, ":")
}

const (
	dialTimeout   = 10 * time.Second
	answerTimeout = 20 * time.Second // of what the hub asks itself
	maxAnswer     = 4 << 20          // of an answer the hub reads itself
	maxSample     = 1 << 20          // of a sample; the dashboard refuses a larger one too
)

// upstream speaks to one Kula over its API, as a dashboard does.
type upstream struct {
	in     Instance
	client *http.Client
	dialer *websocket.Dialer

	mu    sync.Mutex
	token string // of the session at the instance; empty without one
}

// newUpstream returns the client of in. roots are the CAs that may have
// issued its certificate; nil: the system's.
func newUpstream(in Instance, roots *x509.CertPool) *upstream {
	dial := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	return &upstream{
		in: in,
		client: &http.Client{
			// A redirect is reported, not followed: Kula's API answers none, so
			// it leads elsewhere, and the login would go along.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{
				DialContext:         dial.DialContext,
				TLSClientConfig:     tlsConfig(in, roots),
				TLSHandshakeTimeout: dialTimeout,
				ForceAttemptHTTP2:   true,
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     90 * time.Second,
			},
		},
		dialer: &websocket.Dialer{
			NetDialContext:    dial.DialContext,
			TLSClientConfig:   tlsConfig(in, roots),
			HandshakeTimeout:  dialTimeout,
			EnableCompression: true,
		},
	}
}

// tlsConfig returns how an instance's certificate is judged: against roots and
// its host name, or, when a user accepted one, by being that certificate.
func tlsConfig(in Instance, roots *x509.CertPool) *tls.Config {
	// Semgrep reports the check turned off below here, where cfg is made.
	// nosemgrep: bypass-tls-verification
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	if in.Fingerprint != "" {
		trustOnly(cfg, in.Fingerprint)
	}
	return cfg
}

// trustOnly has cfg accept the one certificate with the fingerprint accepted,
// whoever issued it, for whatever name. That is stricter than the check it
// turns off: a CA can issue any number of certificates for a name.
func trustOnly(cfg *tls.Config, accepted string) {
	cfg.InsecureSkipVerify = true //nolint:gosec // the pinned certificate is checked below
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		got := fingerprint(cs.PeerCertificates[0])
		if got == accepted {
			return nil
		}
		p := newProblem(stateUntrusted, "the certificate is not the one that was accepted")
		p.Fingerprint = got
		return p
	}
}

func (u *upstream) session() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.token
}

func (u *upstream) setSession(token string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.token = token
}

// do sends a request to pathAndQuery below the instance's URL, with the
// session. The caller closes the answer's body.
func (u *upstream) do(ctx context.Context, method, pathAndQuery string, body io.Reader, header http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.in.URL+pathAndQuery, body) //nolint:gosec // G704: a signed-in user gives the URL, for the hub to connect to
	if err != nil {
		return nil, err
	}
	for name, values := range header {
		req.Header[name] = values
	}
	req.Header.Set("User-Agent", "kula-hub")
	if method != http.MethodGet && method != http.MethodHead {
		// Kula answers a request that changes something only from its own page.
		req.Header.Set("Origin", origin(u.in.URL))
	}
	if token := u.session(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return u.client.Do(req) //nolint:gosec // G704: as above
}

// call sends a request, reads the JSON answer into out (unless it is nil) and
// returns the cookies it sets. Any answer that is not a 200 is a problem.
func (u *upstream) call(ctx context.Context, method, pathAndQuery string, body []byte, out any) ([]*http.Cookie, error) {
	header := http.Header{}
	if body != nil {
		header.Set("Content-Type", "application/json")
	}
	resp, err := u.do(ctx, method, pathAndQuery, bytes.NewReader(body), header)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := statusProblem(resp); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return nil, err
	}
	if raw, ok := out.(*[]byte); ok {
		*raw = data
		return resp.Cookies(), nil
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return nil, newProblem(stateNotKula, "%s answered something that is not Kula's JSON", pathOnly(pathAndQuery))
		}
	}
	return resp.Cookies(), nil
}

func pathOnly(pathAndQuery string) string {
	p, _, _ := strings.Cut(pathAndQuery, "?")
	return p
}

// statusProblem returns what the status of an answer says is wrong, or nil.
func statusProblem(resp *http.Response) error {
	switch status := resp.StatusCode; {
	case status == http.StatusOK:
		return nil
	case status >= 300 && status < 400:
		p := newProblem(stateRedirected, "it redirects (%d)", status)
		if to, err := resp.Location(); err == nil {
			// The address of the Kula there, as a user would enter it.
			to.Path = strings.TrimSuffix(to.Path, "/api/auth/status")
			to.RawQuery, to.Fragment, to.User = "", "", nil
			if normalized, err := normalizeURL(to.String()); err == nil {
				p.Location = normalized
				p.Detail = "it redirects to " + normalized
			}
		}
		return p
	case status == http.StatusUnauthorized:
		return newProblem(stateSignIn, "the session at the instance has ended")
	case status == http.StatusTooManyRequests:
		return newProblem(stateLimited, "it refuses for now: too many requests or connections (429)")
	case status == http.StatusForbidden:
		// Kula says which check refused, such as the one of the Host name.
		var refusal struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&refusal)
		if refusal.Error == "" {
			return newProblem(stateNotKula, "it answers 403 Forbidden")
		}
		return newProblem(stateUnreachable, "it refuses the hub: %s", refusal.Error)
	case status == http.StatusNotFound:
		return newProblem(stateNotKula, "there is no Kula API at this URL (404); web.ui may be off, or web.base_path missing from the URL")
	default:
		return newProblem(stateUnreachable, "it answers %d %s", status, http.StatusText(status))
	}
}

// signIn makes sure that the hub has a session at the instance if that wants
// one, and that what answers is a Kula.
func (u *upstream) signIn(ctx context.Context) error {
	var status struct {
		Required      *bool `json:"auth_required"`
		Authenticated bool  `json:"authenticated"`
	}
	if _, err := u.call(ctx, http.MethodGet, "/api/auth/status", nil, &status); err != nil {
		return err
	}
	switch {
	case status.Required == nil:
		return newProblem(stateNotKula, "it does not answer as Kula does")
	case !*status.Required || status.Authenticated:
		return nil
	case u.in.Username == "":
		return &problem{State: stateSignIn, Detail: "it asks for a username and password"}
	}
	u.setSession("")
	body, err := json.Marshal(map[string]string{"username": u.in.Username, "password": u.in.Password})
	if err != nil {
		return err
	}
	cookies, err := u.call(ctx, http.MethodPost, "/api/login", body, nil)
	if err != nil {
		if p := asProblem(err); p.State == stateSignIn {
			return &problem{State: stateSignIn, Detail: "it refuses the username or password"}
		}
		return err
	}
	for _, cookie := range cookies {
		// Under one of three names: see sessionCookieName in internal/web.
		if strings.HasSuffix(cookie.Name, "kula_session") && cookie.Value != "" {
			u.setSession(cookie.Value)
			return nil
		}
	}
	return newProblem(stateNotKula, "it signs in without a session")
}

// signOut ends the session at the instance, which would otherwise last for its
// session_timeout.
func (u *upstream) signOut() {
	if u.session() != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = u.call(ctx, http.MethodPost, "/api/logout", nil, nil)
		u.setSession("")
	}
	u.client.CloseIdleConnections()
}

// stream opens the instance's live stream.
func (u *upstream) stream(ctx context.Context) (*websocket.Conn, error) {
	header := http.Header{"User-Agent": {"kula-hub"}}
	if token := u.session(); token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	// http and ws, https and wss: the same schemes otherwise.
	conn, resp, err := u.dialer.DialContext(ctx, "ws"+strings.TrimPrefix(u.in.URL, "http")+"/ws", header)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		if resp != nil && errors.Is(err, websocket.ErrBadHandshake) {
			if refused := statusProblem(resp); refused != nil {
				return nil, refused
			}
			return nil, newProblem(stateUnreachable, "its live stream (/ws) does not open; a proxy in front of it may not pass WebSockets on")
		}
		return nil, err
	}
	conn.SetReadLimit(maxSample)
	return conn, nil
}

// loadRoots returns the CAs that may issue an instance's certificate: the
// system's and those in caFile, or nil for the system's alone.
func loadRoots(caFile string) (*x509.CertPool, error) {
	if caFile == "" {
		return nil, nil
	}
	data, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("instances.ca_file: %w", err)
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("instances.ca_file: %s holds no PEM certificate", caFile)
	}
	return roots, nil
}
