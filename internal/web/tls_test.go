package web

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"kula/internal/config"
)

// testCA issues the certificates the HTTPS tests serve.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kula test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

// issue returns the PEM chain and key of a certificate for 127.0.0.1, ::1
// and localhost, named cn and valid from notBefore to notAfter. key is the
// server's; nil makes a P-256 one.
func (ca *testCA) issue(t *testing.T, cn string, key crypto.Signer, notBefore, notAfter time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	if key == nil {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key = k
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, key.Public(), ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	certPEM = append(certPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})...)
	return certPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// valid issues a certificate that is valid now.
func (ca *testCA) valid(t *testing.T, cn string) (certPEM, keyPEM []byte) {
	t.Helper()
	return ca.issue(t, cn, nil, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
}

// writePair writes a certificate chain and its key into a directory of their
// own and returns their paths.
func writePair(t *testing.T, certPEM, keyPEM []byte) (certPath, keyPath string) {
	t.Helper()
	dir := t.TempDir()
	certPath, keyPath = filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
	renameInto(t, certPath, certPEM)
	renameInto(t, keyPath, keyPEM)
	return certPath, keyPath
}

// renameInto replaces the file at path the way an ACME client does: a new
// file renamed over it.
func renameInto(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// lockedBuffer collects log output written from several goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog sends the standard logger's output to the returned buffer until
// the test ends.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	logs := &lockedBuffer{}
	orig := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(orig) })
	return logs
}

// freePort returns a local TCP port nothing listens on.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

// tlsServer is a Server started with web.tls on, as `kula serve` starts it.
type tlsServer struct {
	srv      *Server
	ca       *testCA
	addr     string // 127.0.0.1:<port>
	port     int
	certPath string
	keyPath  string
}

// startTLSServer starts a Server on 127.0.0.1 with web.tls on and a
// certificate from a test CA, and stops it when the test ends. edit changes
// the configuration first.
func startTLSServer(t *testing.T, edit func(*config.WebConfig)) *tlsServer {
	t.Helper()
	ca := newTestCA(t)
	certPEM, keyPEM := ca.valid(t, "kula.test")
	ts := &tlsServer{ca: ca, port: freePort(t)}
	ts.certPath, ts.keyPath = writePair(t, certPEM, keyPEM)
	ts.addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(ts.port))
	ts.srv = hostTestServer(t, func(cfg *config.WebConfig) {
		cfg.Listen = "127.0.0.1"
		cfg.Port = ts.port
		// As a loaded config has it: plain HTTP on the port is redirected.
		cfg.TLS = config.TLSConfig{Enabled: true, Cert: ts.certPath, Key: ts.keyPath, RedirectHTTP: true}
		if edit != nil {
			edit(cfg)
		}
	})
	// Start in its two parts, so that a test may use what Listen has set.
	if err := ts.srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- ts.srv.Serve() }()
	t.Cleanup(func() { stopServer(t, ts.srv, done) })
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", ts.addr, time.Second)
		if err == nil {
			_ = conn.Close()
			return ts
		}
		select {
		case err := <-done:
			done <- err
			t.Fatalf("Serve returned before the listener answered: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the listener did not answer: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stopServer shuts srv down and waits for its Start, whose result arrives
// on done, to return. A server that does not stop fails the test.
func stopServer(t *testing.T, srv *Server, done <-chan error) {
	t.Helper()
	stopped := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-done
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(15 * time.Second):
		t.Error("the server did not stop within 15s of Shutdown")
	}
}

// clientConfig returns a TLS client configuration that trusts the test CA.
func (ts *tlsServer) clientConfig() *tls.Config {
	return &tls.Config{RootCAs: ts.ca.pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
}

// handshake completes a TLS handshake with the server under cfg and returns
// its state, or the error that ended it.
func (ts *tlsServer) handshake(cfg *tls.Config) (tls.ConnectionState, error) {
	return handshakeWith(ts.addr, cfg)
}

func handshakeWith(addr string, cfg *tls.Config) (tls.ConnectionState, error) {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, cfg)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer func() { _ = conn.Close() }()
	return conn.ConnectionState(), nil
}

// client returns an HTTP client that trusts the test CA and speaks HTTP/2
// when the server offers it.
func (ts *tlsServer) client() *http.Client {
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: ts.clientConfig(), ForceAttemptHTTP2: true, DisableKeepAlives: true},
	}
}

// refusedByServer reports whether err is a TLS alert the server sent.
func refusedByServer(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "remote error"
}

// TestTLSListenerSpeaksOnlyTLS13: the HTTPS listener completes a handshake at
// TLS 1.3 and at no older version, whatever the client is willing to speak,
// with one of the three AEAD suites TLS 1.3 has.
func TestTLSListenerSpeaksOnlyTLS13(t *testing.T) {
	ts := startTLSServer(t, nil)

	st, err := ts.handshake(ts.clientConfig())
	if err != nil {
		t.Fatalf("a modern client's handshake: %v", err)
	}
	if st.Version != tls.VersionTLS13 {
		t.Errorf("negotiated %s, want TLS 1.3", tls.VersionName(st.Version))
	}
	aead := []uint16{tls.TLS_AES_128_GCM_SHA256, tls.TLS_AES_256_GCM_SHA384, tls.TLS_CHACHA20_POLY1305_SHA256}
	if !slices.Contains(aead, st.CipherSuite) {
		t.Errorf("negotiated %s, want a TLS 1.3 AEAD suite", tls.CipherSuiteName(st.CipherSuite))
	}

	everySuite := func() []uint16 {
		var ids []uint16
		for _, s := range append(tls.CipherSuites(), tls.InsecureCipherSuites()...) {
			ids = append(ids, s.ID)
		}
		return ids
	}()
	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS11, tls.VersionTLS10} {
		cfg := ts.clientConfig()
		cfg.MinVersion, cfg.MaxVersion = version, version
		cfg.CipherSuites = everySuite
		st, err := ts.handshake(cfg)
		switch {
		case err == nil:
			t.Errorf("a handshake capped at %s completed with %s", tls.VersionName(version), tls.CipherSuiteName(st.CipherSuite))
		case !refusedByServer(err):
			t.Errorf("a handshake capped at %s ended with %v, want the server's alert", tls.VersionName(version), err)
		}
	}
}

// TestTLSListenerPrefersPostQuantumKeyExchange: a client that supports a
// hybrid post-quantum key exchange gets it, each hybrid can be agreed, and so
// can ML-KEM-1024 alone, which goes before a curve and after a hybrid. The
// curves alone still serve a client without either, and a key exchange
// outside the set is refused. The set is Kula's own, not Go's default, which
// has no ML-KEM-1024.
func TestTLSListenerPrefersPostQuantumKeyExchange(t *testing.T) {
	ts := startTLSServer(t, nil)
	hybrids := []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}

	st, err := ts.handshake(ts.clientConfig())
	if err != nil {
		t.Fatalf("a modern client's handshake: %v", err)
	}
	if !slices.Contains(hybrids, st.CurveID) {
		t.Errorf("a modern client agreed %s, want a hybrid post-quantum key exchange", st.CurveID)
	}

	// A client that supports a curve alone and something post-quantum agrees
	// the latter, and one that has a hybrid and ML-KEM-1024 alone the hybrid.
	// Go's client sends its key share for that one in each case, so none of
	// these makes the listener ask for another share.
	for _, c := range []struct {
		offer []tls.CurveID
		want  tls.CurveID
	}{
		{[]tls.CurveID{tls.X25519, tls.X25519MLKEM768}, tls.X25519MLKEM768},
		{[]tls.CurveID{tls.CurveP384, tls.MLKEM1024}, tls.MLKEM1024},
		{[]tls.CurveID{tls.MLKEM1024, tls.SecP384r1MLKEM1024}, tls.SecP384r1MLKEM1024},
		{[]tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768, tls.X25519}, tls.X25519MLKEM768},
	} {
		cfg := ts.clientConfig()
		cfg.CurvePreferences = c.offer
		if st, err := ts.handshake(cfg); err != nil || st.CurveID != c.want {
			t.Errorf("a client offering %v agreed %s, %v; want %s", c.offer, st.CurveID, err, c.want)
		}
	}

	for _, group := range slices.Concat(hybrids, []tls.CurveID{tls.MLKEM1024, tls.X25519, tls.CurveP256, tls.CurveP384}) {
		cfg := ts.clientConfig()
		cfg.CurvePreferences = []tls.CurveID{group}
		if st, err := ts.handshake(cfg); err != nil || st.CurveID != group {
			t.Errorf("a client offering only %s agreed %s, %v", group, st.CurveID, err)
		}
	}

	cfg := ts.clientConfig()
	cfg.CurvePreferences = []tls.CurveID{tls.CurveP521}
	if st, err := ts.handshake(cfg); err == nil || !refusedByServer(err) {
		t.Errorf("a client offering only P-521 agreed %s, %v; want the server's alert", st.CurveID, err)
	}
}

// TestTLSKeyExchangesDoNotFollowGODEBUG: GODEBUG=tlsmlkem=0 in the service's
// environment takes the hybrids out of Go's defaults. The listener names its
// key exchanges itself, so it still agrees one.
func TestTLSKeyExchangesDoNotFollowGODEBUG(t *testing.T) {
	t.Setenv("GODEBUG", "tlsmlkem=0")
	ts := startTLSServer(t, nil)
	if st, err := ts.handshake(ts.clientConfig()); err != nil {
		t.Fatalf("handshake: %v", err)
	} else if st.CurveID == tls.X25519MLKEM768 {
		t.Skip("GODEBUG=tlsmlkem=0 does not change this Go's defaults: nothing to tell apart")
	}
	hybrid := ts.clientConfig()
	hybrid.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	if st, err := ts.handshake(hybrid); err != nil || st.CurveID != tls.X25519MLKEM768 {
		t.Errorf("with GODEBUG=tlsmlkem=0, a client offering only X25519MLKEM768 agreed %s, %v", st.CurveID, err)
	}
}

// TestTLSServesHTTP2WithHSTSAndASecureCookie: over the HTTPS listener the
// dashboard is served on HTTP/2, HTTP/1.1 stays for a client that asks for
// it, the session cookie carries Secure, and with web.tls.hsts the responses
// carry Strict-Transport-Security.
func TestTLSServesHTTP2WithHSTSAndASecureCookie(t *testing.T) {
	params := config.Argon2Config{Time: 1, Memory: 8, Threads: 1}
	ts := startTLSServer(t, func(cfg *config.WebConfig) {
		cfg.TLS.HSTS = true
		cfg.Auth = config.AuthConfig{
			Enabled: true, Username: secUser, PasswordHash: HashPassword(secPass, secSalt, params), PasswordSalt: secSalt,
			SessionTimeout: time.Hour, SessionMaxLifetime: time.Hour, Argon2: params,
		}
	})
	base := "https://" + ts.addr

	resp, err := ts.client().Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Errorf("GET / was served over %s, want HTTP/2", resp.Proto)
	}
	if resp.TLS == nil || resp.TLS.Version != tls.VersionTLS13 {
		t.Errorf("GET / was not served over TLS 1.3: %+v", resp.TLS)
	}
	if got := resp.Header.Get("Strict-Transport-Security"); !strings.Contains(got, "max-age=31536000") {
		t.Errorf("Strict-Transport-Security = %q, want a year", got)
	}

	// HTTP/1.1, which a WebSocket upgrade needs, for a client that offers
	// nothing else.
	h1 := ts.clientConfig()
	h1.NextProtos = []string{"http/1.1"}
	if st, err := ts.handshake(h1); err != nil || st.NegotiatedProtocol != "http/1.1" {
		t.Errorf("a client offering http/1.1 agreed %q, %v", st.NegotiatedProtocol, err)
	}
	h2 := ts.clientConfig()
	h2.NextProtos = []string{"h2", "http/1.1"}
	if st, err := ts.handshake(h2); err != nil || st.NegotiatedProtocol != "h2" {
		t.Errorf("a client offering h2 and http/1.1 agreed %q, %v", st.NegotiatedProtocol, err)
	}

	payload, _ := json.Marshal(map[string]string{"username": secUser, "password": secPass})
	req, err := http.NewRequest(http.MethodPost, base+"/api/login", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", base)
	resp, err = ts.client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login over HTTPS answered %d: %s", resp.StatusCode, body)
	}
	var session *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "__Host-kula_session" {
			session = c
		}
	}
	if session == nil || !session.Secure || !session.HttpOnly || session.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie over HTTPS = %+v, want __Host-kula_session, Secure, HttpOnly and SameSite=Strict", session)
	}
	// The session remembers that its cookie is a Secure one: a restart
	// behind TLS keeps it.
	ts.srv.auth.mu.Lock()
	sess := ts.srv.auth.sessions[hashToken(session.Value)]
	recorded := sess != nil && sess.secure
	ts.srv.auth.mu.Unlock()
	if !recorded {
		t.Errorf("the session issued over HTTPS is not recorded as secure")
	}
}

// TestHSTSIsSentOnlyWhenAsked: on Kula's own HTTPS listener
// Strict-Transport-Security is web.tls.hsts, off by default: a browser that
// trusts the certificate would refuse plain HTTP for the whole host name, on
// every port and for its subdomains, for a year. Behind a trusted proxy,
// without web.tls, the header follows X-Forwarded-Proto as it did before.
func TestHSTSIsSentOnlyWhenAsked(t *testing.T) {
	const year = "max-age=31536000; includeSubDomains"
	for _, tc := range []struct {
		name  string
		edit  func(*config.WebConfig)
		tls   bool   // the request arrives on Kula's own TLS listener
		proto string // its X-Forwarded-Proto
		want  string
	}{
		{"web.tls, by default", func(cfg *config.WebConfig) { cfg.TLS.Enabled = true }, true, "", ""},
		{"web.tls with hsts", func(cfg *config.WebConfig) { cfg.TLS.Enabled, cfg.TLS.HSTS = true, true }, true, "", year},
		{"web.tls with hsts, security headers off", func(cfg *config.WebConfig) {
			cfg.TLS.Enabled, cfg.TLS.HSTS, cfg.Security.Headers = true, true, false
		}, true, "", ""},
		{"web.tls without hsts, a proxy in front", func(cfg *config.WebConfig) {
			cfg.TLS.Enabled, cfg.TrustProxy = true, true
		}, true, "https", ""},
		{"hsts without web.tls", func(cfg *config.WebConfig) { cfg.TLS.HSTS = true }, false, "", ""},
		{"a trusted proxy over HTTPS", func(cfg *config.WebConfig) { cfg.TrustProxy = true }, false, "https", year},
		{"a trusted proxy over HTTP", func(cfg *config.WebConfig) { cfg.TrustProxy = true }, false, "http", ""},
		{"a proxy that is not trusted", nil, false, "https", ""},
	} {
		h := hostTestHandler(t, tc.edit)
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Host = "127.0.0.1:27960"
		if tc.tls {
			req.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
		}
		if tc.proto != "" {
			req.Header.Set("X-Forwarded-Proto", tc.proto)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Strict-Transport-Security"); got != tc.want {
			t.Errorf("%s: Strict-Transport-Security = %q, want %q", tc.name, got, tc.want)
		}
	}

	// And over the wire, as a loaded default has it.
	ts := startTLSServer(t, nil)
	resp, err := ts.client().Get("https://" + ts.addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got, present := resp.Header["Strict-Transport-Security"]; present {
		t.Errorf("web.tls by default sent Strict-Transport-Security %q", got)
	}

	// Asked for with every security header turned off, it is not sent, and
	// the log says so: nothing else would.
	logs := captureLog(t)
	ts = startTLSServer(t, func(cfg *config.WebConfig) { cfg.TLS.HSTS, cfg.Security.Headers = true, false })
	if resp, err = ts.client().Get("https://" + ts.addr + "/"); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got, present := resp.Header["Strict-Transport-Security"]; present {
		t.Errorf("with web.security.headers off, web.tls.hsts sent Strict-Transport-Security %q", got)
	}
	if want := "Warning: web.tls.hsts is on, but Strict-Transport-Security is not sent: web.security.headers is off"; !strings.Contains(logs.String(), want) {
		t.Errorf("the log lacks %q:\n%s", want, logs.String())
	}
	if strings.Contains(logs.String(), "Security Note: web.tls.hsts is on") {
		t.Errorf("the log says that the header is sent:\n%s", logs.String())
	}
}

// TestPasswordsOverPlainHTTPAreWarnedOf: with auth on, a start that serves
// other hosts without HTTPS says so in the log, once.
func TestPasswordsOverPlainHTTPAreWarnedOf(t *testing.T) {
	const warning = "Security Warning: auth is enabled without HTTPS"
	certPEM, keyPEM := newTestCA(t).valid(t, "kula.test")
	cert, key := writePair(t, certPEM, keyPEM)
	for _, tc := range []struct {
		name string
		edit func(*config.WebConfig)
		want int
	}{
		{"every address", func(*config.WebConfig) {}, 1},
		{"every IPv4 address", func(cfg *config.WebConfig) { cfg.Listen = "0.0.0.0" }, 1},
		{"loopback only", func(cfg *config.WebConfig) { cfg.Listen = "127.0.0.1" }, 0},
		{"a Unix socket", func(cfg *config.WebConfig) { cfg.UnixSocket = filepath.Join(t.TempDir(), "kula.sock") }, 0},
		{"web.tls", func(cfg *config.WebConfig) { cfg.TLS = config.TLSConfig{Enabled: true, Cert: cert, Key: key} }, 0},
		{"a trusted proxy", func(cfg *config.WebConfig) { cfg.TrustProxy = true }, 0},
		{"without auth", func(cfg *config.WebConfig) { cfg.Auth.Enabled = false }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			srv := hostTestServer(t, func(cfg *config.WebConfig) {
				cfg.Port = freePort(t)
				cfg.Auth.Enabled = true
				tc.edit(cfg)
			})
			if err := srv.Listen(); err != nil {
				t.Fatalf("Listen: %v", err)
			}
			done := make(chan error, 1)
			go func() { done <- srv.Serve() }()
			stopServer(t, srv, done)
			if got := strings.Count(logs.String(), warning); got != tc.want {
				t.Errorf("the log has the warning %d times, want %d:\n%s", got, tc.want, logs.String())
			}
		})
	}
}

// TestOriginOverHTTPSMustBeHTTPS: over HTTPS, the page at http:// on the
// same host and port is another origin, and one that anybody on the network
// path can serve in Kula's place. A state-changing request and a WebSocket
// upgrade that name it are refused; the https origin passes.
func TestOriginOverHTTPSMustBeHTTPS(t *testing.T) {
	ts := startTLSServer(t, nil)
	post := func(origin, referer string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "https://"+ts.addr+"/api/logout", nil)
		if err != nil {
			t.Fatal(err)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		resp, err := ts.client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	upgrade := func(origin string) int {
		t.Helper()
		dialer := websocket.Dialer{TLSClientConfig: ts.clientConfig(), HandshakeTimeout: 5 * time.Second}
		conn, resp, err := dialer.Dial("wss://"+ts.addr+"/ws", http.Header{"Origin": []string{origin}})
		if err == nil {
			_ = conn.Close()
		}
		if resp == nil {
			t.Fatalf("upgrade with Origin %s: %v", origin, err)
		}
		return resp.StatusCode
	}

	for _, tc := range []struct {
		origin string
		want   bool
	}{
		{"https://" + ts.addr, true},
		{"HTTPS://" + ts.addr, true},
		{"http://" + ts.addr, false},
		{"ws://" + ts.addr, false},
		{"//" + ts.addr, false},
		{"https://127.0.0.1:1", false},
		{"https://evil.example", false},
	} {
		wantPost, wantUpgrade := http.StatusForbidden, http.StatusForbidden
		if tc.want {
			wantPost, wantUpgrade = http.StatusOK, http.StatusSwitchingProtocols
		}
		if got := post(tc.origin, ""); got != wantPost {
			t.Errorf("POST with Origin %s answered %d, want %d", tc.origin, got, wantPost)
		}
		if got := upgrade(tc.origin); got != wantUpgrade {
			t.Errorf("WebSocket upgrade with Origin %s answered %d, want %d", tc.origin, got, wantUpgrade)
		}
	}
	// The Referer stands in for a missing Origin, and is held to the same.
	if got := post("", "http://"+ts.addr+"/"); got != http.StatusForbidden {
		t.Errorf("POST with an http:// Referer answered %d, want 403", got)
	}
	if got := post("", "https://"+ts.addr+"/"); got != http.StatusOK {
		t.Errorf("POST with an https:// Referer answered %d, want 200", got)
	}
}

// TestSameOrigin: the scheme of an origin counts only where Kula knows the
// request came over HTTPS. Over plain HTTP it does not: a proxy it was not
// told to trust may speak HTTPS to the browser, whose Origin then says https.
func TestSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		name       string
		origin     string
		tls        bool
		proto      string
		trustProxy bool
		want       bool
	}{
		{"plain, http origin", "http://kula.lan:27960", false, "", false, true},
		{"plain, https origin of a proxy not trusted", "https://kula.lan:27960", false, "https", false, true},
		{"plain, another host", "http://evil.example", false, "", false, false},
		{"plain, another port", "http://kula.lan:8080", false, "", false, false},
		{"plain, the host in another case", "http://KULA.lan:27960", false, "", false, true},
		{"TLS, https origin", "https://kula.lan:27960", true, "", false, true},
		{"TLS, http origin", "http://kula.lan:27960", true, "", false, false},
		{"TLS, no scheme", "//kula.lan:27960", true, "", false, false},
		{"TLS, another host over https", "https://evil.example", true, "", false, false},
		{"trusted proxy over https, https origin", "https://kula.lan:27960", false, "https", true, true},
		{"trusted proxy over https, http origin", "http://kula.lan:27960", false, "https", true, false},
		{"trusted proxy over http, http origin", "http://kula.lan:27960", false, "http", true, true},
	} {
		u, err := url.Parse(tc.origin)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/logout", nil)
		req.Host = "kula.lan:27960"
		if tc.tls {
			req.TLS = &tls.ConnectionState{}
		}
		if tc.proto != "" {
			req.Header.Set("X-Forwarded-Proto", tc.proto)
		}
		if got := sameOrigin(u, req, tc.trustProxy); got != tc.want {
			t.Errorf("%s: sameOrigin(%s) = %v, want %v", tc.name, tc.origin, got, tc.want)
		}
	}
}

// TestTLSHeadOfThePageOverHTTP2: a HEAD of the dashboard page over HTTP/2,
// whose response ends at its headers, is answered 200 and logged as that. The
// page written piece by piece failed its second write there, which was
// logged as a template error and, in the access log, as a 500.
func TestTLSHeadOfThePageOverHTTP2(t *testing.T) {
	logs := captureLog(t)
	ts := startTLSServer(t, func(cfg *config.WebConfig) {
		cfg.Logging = config.LogConfig{Enabled: true, Level: "access"}
	})
	resp, err := ts.client().Head("https://" + ts.addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		t.Errorf("HEAD / answered %d over %s, want 200 over HTTP/2", resp.StatusCode, resp.Proto)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("HEAD /: Content-Type %q", got)
	}
	// The access log line is written once the handler has returned.
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), " HEAD / ") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), " HEAD / 200 ") {
		t.Errorf("the access log does not show the HEAD answered 200:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "Template execution error") {
		t.Errorf("a HEAD was logged as a template error:\n%s", logs.String())
	}
}

// TestTLSListenerServesNothingInTheClear: a request sent in the clear to the
// HTTPS port gets nothing of Kula's, on every address the listener binds: a
// redirect to https with web.tls.redirect_http, a 400 without. An unwrapped
// listener, as one of the two a dual-stack listen opens could be, would serve
// the page. TLS is spoken on each of them either way.
func TestTLSListenerServesNothingInTheClear(t *testing.T) {
	for _, tc := range []struct {
		name     string
		listen   string
		redirect bool
	}{
		{"one address, redirecting", "127.0.0.1", true},
		{"one address, refusing", "127.0.0.1", false},
		{"dual stack, redirecting", "", true},
		{"dual stack, refusing", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.listen == "" {
				ln, err := net.Listen("tcp6", "[::1]:0")
				if err != nil {
					t.Skipf("no IPv6 loopback: %v", err)
				}
				_ = ln.Close()
			}
			ts := startTLSServer(t, func(cfg *config.WebConfig) {
				cfg.Listen = tc.listen
				cfg.TLS.RedirectHTTP = tc.redirect
			})
			addrs := []string{ts.addr}
			if tc.listen == "" {
				addrs = append(addrs, net.JoinHostPort("::1", strconv.Itoa(ts.port)))
			}
			for _, addr := range addrs {
				resp, body := plainRequest(t, addr, "GET /health HTTP/1.1\r\nHost: "+addr+"\r\n\r\n")
				want, location := http.StatusBadRequest, ""
				if tc.redirect {
					want, location = http.StatusTemporaryRedirect, "https://"+addr+"/health"
				}
				if resp.StatusCode != want || resp.Header.Get("Location") != location || strings.Contains(body, "healthy") {
					t.Errorf("%s: a plain HTTP request was answered %d, Location %q, body %q; want %d, Location %q, without the page",
						addr, resp.StatusCode, resp.Header.Get("Location"), body, want, location)
				}

				cfg := ts.clientConfig()
				host, _, _ := net.SplitHostPort(addr)
				cfg.ServerName = host
				if st, err := handshakeWith(addr, cfg); err != nil || st.Version != tls.VersionTLS13 {
					t.Errorf("%s: TLS handshake: %s, %v; want TLS 1.3", addr, tls.VersionName(st.Version), err)
				}
			}
		})
	}
}

// plainRequest sends raw to addr in the clear and returns the answer.
func plainRequest(t *testing.T, addr, raw string) (*http.Response, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("%s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatalf("%s: %v", addr, err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("%s: reading the answer to a plain request: %v", addr, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

// TestTLSWebSocket: the live stream works over wss, which a browser opens on
// an HTTP/1.1 connection of its own.
func TestTLSWebSocket(t *testing.T) {
	ts := startTLSServer(t, nil)
	dialer := websocket.Dialer{TLSClientConfig: ts.clientConfig(), HandshakeTimeout: 5 * time.Second}
	header := http.Header{"Origin": []string{"https://" + ts.addr}}
	conn, resp, err := dialer.Dial("wss://"+ts.addr+"/ws", header)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("WebSocket upgrade over TLS: %v (status %d)", err, status)
	}
	defer func() { _ = conn.Close() }()
	tlsConn, ok := conn.NetConn().(*tls.Conn)
	if !ok {
		t.Fatalf("the WebSocket runs over a %T, want a TLS connection", conn.NetConn())
	}
	if st := tlsConn.ConnectionState(); st.Version != tls.VersionTLS13 || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Errorf("upgrade answered %d over %s, want 101 over TLS 1.3", resp.StatusCode, tls.VersionName(st.Version))
	}
}

// TestTLSStartFailsClosed: with web.tls on, a certificate Kula cannot or must
// not present stops Start with an error naming the setting, and the port is
// not opened: nothing is served in the clear instead.
func TestTLSStartFailsClosed(t *testing.T) {
	ca := newTestCA(t)
	certPEM, keyPEM := ca.valid(t, "kula.test")
	_, otherKey := ca.valid(t, "other.test")
	weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	weakCert, weakKeyPEM := ca.issue(t, "weak.test", weakKey, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))

	for _, tc := range []struct {
		name string
		edit func(t *testing.T, cfg *config.WebConfig)
		want string
	}{
		{"no certificate file", func(t *testing.T, cfg *config.WebConfig) {
			_, cfg.TLS.Key = writePair(t, certPEM, keyPEM)
			cfg.TLS.Cert = filepath.Join(t.TempDir(), "missing.pem")
		}, "web.tls.cert: open "},
		{"no key file", func(t *testing.T, cfg *config.WebConfig) {
			cfg.TLS.Cert, _ = writePair(t, certPEM, keyPEM)
			cfg.TLS.Key = filepath.Join(t.TempDir(), "missing.pem")
		}, "web.tls.key: open "},
		{"a key of another certificate", func(t *testing.T, cfg *config.WebConfig) {
			cfg.TLS.Cert, cfg.TLS.Key = writePair(t, certPEM, otherKey)
		}, "private key does not match"},
		{"not a certificate", func(t *testing.T, cfg *config.WebConfig) {
			cfg.TLS.Cert, cfg.TLS.Key = writePair(t, []byte("not PEM"), keyPEM)
		}, "web.tls.cert "},
		{"a weak key", func(t *testing.T, cfg *config.WebConfig) {
			cfg.TLS.Cert, cfg.TLS.Key = writePair(t, weakCert, weakKeyPEM)
		}, "1024-bit RSA key"},
		{"a file too large to be a certificate", func(t *testing.T, cfg *config.WebConfig) {
			cfg.TLS.Cert, cfg.TLS.Key = writePair(t, bytes.Repeat([]byte("#"), maxPEMFile+1), keyPEM)
		}, "not a certificate file"},
		// Opening a FIFO nobody writes to would never return.
		{"a FIFO for a key", func(t *testing.T, cfg *config.WebConfig) {
			cfg.TLS.Cert, _ = writePair(t, certPEM, keyPEM)
			cfg.TLS.Key = filepath.Join(t.TempDir(), "key.fifo")
			if err := syscall.Mkfifo(cfg.TLS.Key, 0o600); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
		}, "is not a regular file"},
		{"a directory for a certificate", func(t *testing.T, cfg *config.WebConfig) {
			_, cfg.TLS.Key = writePair(t, certPEM, keyPEM)
			cfg.TLS.Cert = t.TempDir()
		}, "is not a regular file"},
		// crypto/tls says of both only that the key does not parse.
		{"a key protected by a passphrase", func(t *testing.T, cfg *config.WebConfig) {
			cfg.TLS.Cert, cfg.TLS.Key = writePair(t, certPEM, pem.EncodeToMemory(&pem.Block{
				Type: "ENCRYPTED PRIVATE KEY", Bytes: []byte("PKCS #8, encrypted"),
			}))
		}, "is protected by a passphrase"},
		{"a key protected by a passphrase, in the older form", func(t *testing.T, cfg *config.WebConfig) {
			cfg.TLS.Cert, cfg.TLS.Key = writePair(t, certPEM, pem.EncodeToMemory(&pem.Block{
				Type:    "EC PRIVATE KEY",
				Headers: map[string]string{"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-256-CBC,87AD197185698239D1D17F5CBE3B3D53"},
				Bytes:   []byte("encrypted"),
			}))
		}, "is protected by a passphrase"},
		{"a Unix socket", func(t *testing.T, cfg *config.WebConfig) {
			cfg.TLS.Cert, cfg.TLS.Key = writePair(t, certPEM, keyPEM)
			cfg.UnixSocket = filepath.Join(t.TempDir(), "kula.sock")
		}, "not to web.unix_socket"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := freePort(t)
			srv := hostTestServer(t, func(cfg *config.WebConfig) {
				cfg.Listen, cfg.Port = "127.0.0.1", port
				cfg.TLS.Enabled = true
				tc.edit(t, cfg)
			})
			done := make(chan error, 1)
			go func() { done <- srv.Start() }()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("Start returned %v, want an error containing %q", err, tc.want)
				}
			case <-time.After(10 * time.Second):
				_ = srv.Shutdown(context.Background())
				t.Fatal("Start kept serving")
			}
			addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
			if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				_ = conn.Close()
				t.Errorf("the port answers after Start failed")
			}
			if srv.cfg.UnixSocket != "" {
				if _, err := os.Stat(srv.cfg.UnixSocket); err == nil {
					t.Errorf("the Unix socket was created")
				}
			}
		})
	}
}

// TestTLSShutdownRacingStart: as TestShutdownRacingStart, with web.tls on.
// Start loads the certificate and wraps its listeners while Shutdown may
// already be running; the server must stop either way, without a data race.
func TestTLSShutdownRacingStart(t *testing.T) {
	certPEM, keyPEM := newTestCA(t).valid(t, "kula.test")
	certPath, keyPath := writePair(t, certPEM, keyPEM)
	srv := hostTestServer(t, func(cfg *config.WebConfig) {
		cfg.Listen = "127.0.0.1"
		cfg.TLS = config.TLSConfig{Enabled: true, Cert: certPath, Key: keyPath, RedirectHTTP: true}
	})
	done := make(chan error, 1)
	go func() { done <- srv.Start() }()
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server kept serving after Shutdown")
	}
}

// TestTLSListenerPresentsARenewedCertificate: a certificate and key renamed
// over the old ones, as an ACME client replaces them, are presented by the
// running listener. Between the two renames the pair does not match: the old
// certificate stays, and nothing is refused.
func TestTLSListenerPresentsARenewedCertificate(t *testing.T) {
	old := certCheckInterval
	certCheckInterval = 0
	t.Cleanup(func() { certCheckInterval = old })
	logs := captureLog(t)
	ts := startTLSServer(t, nil)

	presented := func() string {
		t.Helper()
		st, err := ts.handshake(ts.clientConfig())
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		return st.PeerCertificates[0].Subject.CommonName
	}
	if got := presented(); got != "kula.test" {
		t.Fatalf("presented %q at first, want kula.test", got)
	}

	certPEM, keyPEM := ts.ca.valid(t, "renewed.test")
	renameInto(t, ts.certPath, certPEM)
	if got := presented(); got != "kula.test" {
		t.Errorf("presented %q with the new certificate and the old key, want kula.test still", got)
	}
	if got := presented(); got != "kula.test" {
		t.Errorf("presented %q at the second look, want kula.test still", got)
	}
	if n := strings.Count(logs.String(), "TLS certificate not reloaded"); n != 1 {
		t.Errorf("the pair that does not match was logged %d times, want once:\n%s", n, logs.String())
	}
	renameInto(t, ts.keyPath, keyPEM)
	if got := presented(); got != "renewed.test" {
		t.Errorf("presented %q after the renewal, want renewed.test", got)
	}
	if !strings.Contains(logs.String(), "TLS certificate reloaded: for localhost, 127.0.0.1, ::1, ECDSA P-256 key") {
		t.Errorf("the reload was not logged:\n%s", logs.String())
	}
}

// TestCertificateEndIsLoggedOnce: a certificate that comes to its end while
// Kula runs is logged when a fifth of its lifetime is left (14 days at most)
// and again when it has ended, once each and without anybody connecting. One
// renewed in time, also unseen by any client, is not.
func TestCertificateEndIsLoggedOnce(t *testing.T) {
	const day = 24 * time.Hour
	start := time.Now()
	for _, tc := range []struct {
		name       string
		age, left  time.Duration   // of the certificate at the start
		renewed    time.Duration   // when a new one of 90 days replaces it, 0 for never
		quiet      []time.Duration // after the start, when nothing is to be said
		ends, over time.Duration   // when its end is near, and when it has passed
	}{
		{name: "90 days", age: day, left: 89 * day, quiet: []time.Duration{day, 74 * day}, ends: 76 * day, over: 90 * day},
		{name: "six days", age: time.Hour, left: 6*day - time.Hour, quiet: []time.Duration{day, 4 * day}, ends: 5 * day, over: 6 * day},
		{name: "near its end at the start", age: 80 * day, left: 10 * day, ends: 0, over: 11 * day},
		{name: "renewed in time", age: day, left: 89 * day, renewed: 60 * day, quiet: []time.Duration{61 * day, 100 * day}},
		{name: "renewed late", age: day, left: 89 * day, renewed: 95 * day, ends: 80 * day, over: 91 * day},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			var ca *testCA
			var certPath, keyPath string
			replace := func(age, left time.Duration, from time.Time) {
				t.Helper()
				certPEM, keyPEM := ca.issue(t, "kula.test", nil, from.Add(-age), from.Add(left))
				renameInto(t, certPath, certPEM)
				renameInto(t, keyPath, keyPEM)
			}
			ts := startTLSServer(t, func(cfg *config.WebConfig) {
				ca, certPath, keyPath = newTestCA(t), cfg.TLS.Cert, cfg.TLS.Key
				replace(tc.age, tc.left, start)
			})
			end := start.Add(tc.left).UTC().Format("2006-01-02")
			near := "Security Warning: the TLS certificate ends on " + end + ". Unless it is renewed, clients will refuse it from then on."
			over := "Security Warning: the TLS certificate is not valid now: it expired on " + end + ". Clients will refuse it."
			// expect does the housekeeping twice and compares the warnings so far.
			expect := func(after time.Duration, want ...string) {
				t.Helper()
				for i := range 2 {
					ts.srv.housekeep(start.Add(after + time.Duration(i)*time.Minute))
				}
				var got []string
				for line := range strings.Lines(logs.String()) {
					if _, warning, ok := strings.Cut(strings.TrimSpace(line), "Security Warning: the TLS certificate "); ok {
						got = append(got, "Security Warning: the TLS certificate "+warning)
					}
				}
				if !slices.Equal(got, want) {
					t.Errorf("after %v the log says %q, want %q", after, got, want)
				}
			}
			if tc.renewed != 0 && tc.over == 0 {
				replace(0, 90*day, start.Add(tc.renewed))
			}
			for _, after := range tc.quiet {
				expect(after)
			}
			if tc.over == 0 {
				return
			}
			expect(tc.ends, near)
			expect(tc.over, near, over)
			if tc.renewed != 0 {
				replace(0, 90*day, start.Add(tc.renewed))
				expect(tc.renewed, near, over)
				if got := ts.srv.certs.leaf().NotAfter; !got.After(start.Add(tc.renewed)) {
					t.Errorf("the certificate in use still ends on %s", got)
				}
			}
		})
	}
}

// TestFileStampSeesEveryChange: a certificate or key is read again after any
// change to its file: written in place with its old size and time, replaced by
// another, made readable, gone or back.
func TestFileStampSeesEveryChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cert.pem")
	write := func(file, content string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, time.Unix(1, 0), time.Unix(1, 0)); err != nil {
			t.Fatal(err)
		}
	}
	last := stampOf(path)
	for _, step := range []struct {
		name   string
		change func()
	}{
		{"created", func() { write(path, "one") }},
		{"written in place", func() { write(path, "two") }},
		{"replaced", func() {
			write(path+".new", "two")
			if err := os.Rename(path+".new", path); err != nil {
				t.Fatal(err)
			}
		}},
		{"made readable", func() {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"removed", func() {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		if now := stampOf(path); !now.same(last) || !last.same(now) {
			t.Errorf("a file nobody touched differs before it is %s", step.name)
		}
		time.Sleep(20 * time.Millisecond) // the kernel's clock for ctime may tick only every 10 ms
		step.change()
		now := stampOf(path)
		if now.same(last) || last.same(now) {
			t.Errorf("a file %s is taken for the one before", step.name)
		}
		last = now
	}
}

// TestCertStoreKeepsTheCertificateItCannotReplace pins what a look at the
// files does in each state they can be found in: unchanged, they are not read
// again; unreadable, weak or half replaced, the certificate in use stays and
// the reason is logged once; and a file that turns readable without changing
// is still noticed.
func TestCertStoreKeepsTheCertificateItCannotReplace(t *testing.T) {
	logs := captureLog(t)
	ca := newTestCA(t)
	certPEM, keyPEM := ca.valid(t, "first.test")
	certPath, keyPath := writePair(t, certPEM, keyPEM)
	store, err := newCertStore(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	store.every = 0
	presented := func() string {
		t.Helper()
		cert, err := store.get(nil)
		if err != nil || cert == nil {
			t.Fatalf("get: %v, %v", cert, err)
		}
		return cert.Leaf.Subject.CommonName
	}
	logged := func(what string) int { return strings.Count(logs.String(), what) }

	// Unchanged files are not read again: the certificate in use is the very
	// one loaded at first.
	first, _ := store.get(nil)
	if again, _ := store.get(nil); again != first {
		t.Error("unchanged files were loaded again")
	}

	// Within the interval the files are not looked at.
	store.every = time.Hour
	secondPEM, secondKey := ca.valid(t, "second.test")
	renameInto(t, certPath, secondPEM)
	renameInto(t, keyPath, secondKey)
	if got := presented(); got != "first.test" {
		t.Errorf("presented %q within the interval, want first.test", got)
	}
	store.every = 0
	if got := presented(); got != "second.test" {
		t.Errorf("presented %q after the interval, want second.test", got)
	}

	// A certificate file that is gone, then one that is no certificate.
	if err := os.Remove(certPath); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if got := presented(); got != "second.test" {
			t.Errorf("presented %q while the certificate file is missing, want second.test", got)
		}
	}
	if n := logged("no such file"); n != 1 {
		t.Errorf("the missing file was logged %d times, want once:\n%s", n, logs.String())
	}
	renameInto(t, certPath, []byte("-----BEGIN CERTIFICATE-----\ntorn"))
	if got := presented(); got != "second.test" {
		t.Errorf("presented %q with a torn certificate file, want second.test", got)
	}

	// The same pair back: the failure is over, which is logged, though the
	// certificate is the one already in use.
	reloads := logged("TLS certificate reloaded")
	renameInto(t, certPath, secondPEM)
	if got := presented(); got != "second.test" {
		t.Errorf("presented %q with the files restored, want second.test", got)
	}
	if n := logged("TLS certificate reloaded"); n != reloads+1 {
		t.Errorf("the recovery was logged %d times, want once:\n%s", n-reloads, logs.String())
	}

	// Rewritten in place with the same content, as a deploy hook's copy does:
	// loaded, and nothing to say.
	reloads = logged("TLS certificate reloaded")
	if err := os.WriteFile(certPath, secondPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := presented(); got != "second.test" {
		t.Errorf("presented %q after a rewrite in place, want second.test", got)
	}
	if n := logged("TLS certificate reloaded"); n != reloads {
		t.Errorf("an unchanged certificate was logged as reloaded:\n%s", logs.String())
	}

	// A weak certificate is not taken.
	weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	weakPEM, weakKeyPEM := ca.issue(t, "weak.test", weakKey, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	renameInto(t, certPath, weakPEM)
	renameInto(t, keyPath, weakKeyPEM)
	if got := presented(); got != "second.test" {
		t.Errorf("presented %q, a certificate with a 1024-bit RSA key", got)
	}
	if logged("1024-bit RSA key") != 1 {
		t.Errorf("the weak certificate was not named in the log:\n%s", logs.String())
	}

	// An expired one is, with a warning: Kula does not judge the clock.
	expiredPEM, expiredKey := ca.issue(t, "expired.test", nil, time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour))
	renameInto(t, certPath, expiredPEM)
	renameInto(t, keyPath, expiredKey)
	if got := presented(); got != "expired.test" {
		t.Errorf("presented %q, want expired.test", got)
	}
	if logged("is not valid now: it expired on") != 1 {
		t.Errorf("the expired certificate was not warned about:\n%s", logs.String())
	}

	// A key that cannot be read, then made readable: the file did not change,
	// but the next look loads it.
	if os.Geteuid() == 0 {
		return // root reads it whatever its mode
	}
	thirdPEM, thirdKey := ca.valid(t, "third.test")
	renameInto(t, certPath, thirdPEM)
	renameInto(t, keyPath, thirdKey)
	if err := os.Chmod(keyPath, 0); err != nil {
		t.Fatal(err)
	}
	if got := presented(); got != "expired.test" {
		t.Errorf("presented %q with an unreadable key, want expired.test", got)
	}
	if logged("permission denied") != 1 {
		t.Errorf("the unreadable key was not logged:\n%s", logs.String())
	}
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := presented(); got != "third.test" {
		t.Errorf("presented %q once the key is readable, want third.test", got)
	}
}

// TestWeakChain: the chain Kula presents holds no RSA key under 2048 bits,
// no ECDSA key TLS 1.3 cannot sign with and no SHA-1 or MD5 signature, in the
// server's certificate or an intermediate. kula-scan's TLS-003 fails the same
// chains, so Kula never serves one its own scanner fails as weak.
func TestWeakChain(t *testing.T) {
	rsaKey := func(bits int) *rsa.PublicKey {
		return &rsa.PublicKey{N: new(big.Int).Lsh(big.NewInt(1), uint(bits-1)), E: 65537}
	}
	p256 := &ecdsa.PublicKey{Curve: elliptic.P256()}
	cert := func(cn, issuer string, key any, alg x509.SignatureAlgorithm) *x509.Certificate {
		return &x509.Certificate{
			Subject: pkix.Name{CommonName: cn}, RawSubject: []byte(cn), RawIssuer: []byte(issuer),
			PublicKey: key, SignatureAlgorithm: alg,
		}
	}
	for _, tc := range []struct {
		name  string
		chain []*x509.Certificate
		want  string
	}{
		{"ECDSA P-256", []*x509.Certificate{cert("leaf", "ca", p256, x509.ECDSAWithSHA256)}, ""},
		{"ECDSA P-384", []*x509.Certificate{cert("leaf", "ca", &ecdsa.PublicKey{Curve: elliptic.P384()}, x509.ECDSAWithSHA384)}, ""},
		{"RSA 2048", []*x509.Certificate{cert("leaf", "ca", rsaKey(2048), x509.SHA256WithRSA)}, ""},
		{"self-signed", []*x509.Certificate{cert("leaf", "leaf", p256, x509.ECDSAWithSHA256)}, ""},
		{"RSA 2047", []*x509.Certificate{cert("leaf", "ca", rsaKey(2047), x509.SHA256WithRSA)}, "the certificate has a 2047-bit RSA key"},
		{"ECDSA P-224", []*x509.Certificate{cert("leaf", "ca", &ecdsa.PublicKey{Curve: elliptic.P224()}, x509.ECDSAWithSHA256)}, "ECDSA key on P-224"},
		{"SHA-1", []*x509.Certificate{cert("leaf", "ca", p256, x509.SHA1WithRSA)}, "the certificate is signed with SHA1-RSA"},
		{"MD5", []*x509.Certificate{cert("leaf", "ca", p256, x509.MD5WithRSA)}, "the certificate is signed with MD5-RSA"},
		{"self-signed with SHA-1", []*x509.Certificate{cert("leaf", "leaf", p256, x509.ECDSAWithSHA1)}, "signed with ECDSA-SHA1"},
		{"a weak intermediate", []*x509.Certificate{
			cert("leaf", "mid", p256, x509.ECDSAWithSHA256), cert("mid", "root", rsaKey(1024), x509.SHA256WithRSA),
		}, `the intermediate "mid" has a 1024-bit RSA key`},
		{"an intermediate signed with SHA-1", []*x509.Certificate{
			cert("leaf", "mid", p256, x509.ECDSAWithSHA256), cert("mid", "root", p256, x509.SHA1WithRSA),
		}, `the intermediate "mid" is signed with SHA1-RSA`},
		{"an old root sent along", []*x509.Certificate{
			cert("leaf", "mid", p256, x509.ECDSAWithSHA256), cert("mid", "root", p256, x509.ECDSAWithSHA256),
			cert("root", "root", rsaKey(1024), x509.SHA1WithRSA),
		}, ""},
	} {
		got := weakChain(tc.chain)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: weakChain = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestBrowserRefusal: the chains a browser does not accept, as Chromium 159
// and Firefox 162 were seen to treat them: a P-521 or Ed25519 key on the
// server's certificate, and an Ed25519 signature anywhere below the root. A
// P-521 key further up the chain is accepted by both.
func TestBrowserRefusal(t *testing.T) {
	p256 := &ecdsa.PublicKey{Curve: elliptic.P256()}
	p521 := &ecdsa.PublicKey{Curve: elliptic.P521()}
	edKey := ed25519.PublicKey(make([]byte, ed25519.PublicKeySize))
	cert := func(cn, issuer string, key any, alg x509.SignatureAlgorithm) *x509.Certificate {
		return &x509.Certificate{
			Subject: pkix.Name{CommonName: cn}, RawSubject: []byte(cn), RawIssuer: []byte(issuer),
			PublicKey: key, SignatureAlgorithm: alg,
		}
	}
	for _, tc := range []struct {
		name  string
		chain []*x509.Certificate
		want  string
	}{
		{"ECDSA P-256", []*x509.Certificate{cert("leaf", "ca", p256, x509.ECDSAWithSHA256)}, ""},
		{"ECDSA P-384", []*x509.Certificate{cert("leaf", "ca", &ecdsa.PublicKey{Curve: elliptic.P384()}, x509.ECDSAWithSHA384)}, ""},
		{"RSA", []*x509.Certificate{cert("leaf", "ca", &rsa.PublicKey{N: new(big.Int).Lsh(big.NewInt(1), 2047), E: 65537}, x509.SHA256WithRSA)}, ""},
		{"ECDSA P-521", []*x509.Certificate{cert("leaf", "ca", p521, x509.ECDSAWithSHA256)}, "the certificate has an ECDSA P-521 key, which Chrome"},
		{"Ed25519, self-signed", []*x509.Certificate{cert("leaf", "leaf", edKey, x509.PureEd25519)}, "the certificate has an Ed25519 key, which Chrome"},
		{"signed with Ed25519", []*x509.Certificate{cert("leaf", "ca", p256, x509.PureEd25519)}, "the certificate is signed with Ed25519"},
		{"signed by a P-521 key", []*x509.Certificate{
			cert("leaf", "mid", p256, x509.ECDSAWithSHA512), cert("mid", "root", p521, x509.ECDSAWithSHA512),
		}, ""},
		{"an intermediate signed with Ed25519", []*x509.Certificate{
			cert("leaf", "mid", p256, x509.ECDSAWithSHA256), cert("mid", "root", p256, x509.PureEd25519),
		}, `the intermediate "mid" is signed with Ed25519`},
		{"a root sent along", []*x509.Certificate{
			cert("leaf", "root", p256, x509.ECDSAWithSHA256), cert("root", "root", edKey, x509.PureEd25519),
		}, ""},
	} {
		got := browserRefusal(tc.chain)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: browserRefusal = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestBrowserRefusalOfMLDSA: an ML-DSA key on the server's certificate, and
// an ML-DSA signature below the root, are what Firefox 162 was seen to refuse
// and Chromium 159 to accept.
func TestBrowserRefusalOfMLDSA(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	p256 := &ecdsa.PublicKey{Curve: elliptic.P256()}
	cert := func(cn, issuer string, key any, alg x509.SignatureAlgorithm) *x509.Certificate {
		return &x509.Certificate{
			Subject: pkix.Name{CommonName: cn}, RawSubject: []byte(cn), RawIssuer: []byte(issuer),
			PublicKey: key, SignatureAlgorithm: alg,
		}
	}
	for _, tc := range []struct {
		name  string
		chain []*x509.Certificate
		want  string
	}{
		{"an ML-DSA key", []*x509.Certificate{cert("leaf", "ca", key.PublicKey(), x509.ECDSAWithSHA256)},
			"the certificate has an ML-DSA-44 key, a post-quantum one, which Firefox does not accept yet"},
		{"signed with ML-DSA", []*x509.Certificate{cert("leaf", "ca", p256, x509.MLDSA65)},
			"the certificate is signed with ML-DSA-65, a post-quantum signature, which Firefox does not verify yet"},
		{"an intermediate signed with ML-DSA", []*x509.Certificate{
			cert("leaf", "mid", p256, x509.ECDSAWithSHA256), cert("mid", "root", p256, x509.MLDSA87),
		}, `the intermediate "mid" is signed with ML-DSA-87`},
		{"an ML-DSA key further up", []*x509.Certificate{
			cert("leaf", "mid", p256, x509.ECDSAWithSHA256), cert("mid", "root", key.PublicKey(), x509.ECDSAWithSHA256),
		}, ""},
		{"an ML-DSA root sent along", []*x509.Certificate{
			cert("leaf", "root", p256, x509.ECDSAWithSHA256), cert("root", "root", key.PublicKey(), x509.MLDSA44),
		}, ""},
	} {
		got := browserRefusal(tc.chain)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: browserRefusal = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestCertificateBrowsersRefuseIsServedWithAWarning: a P-521 or Ed25519 key
// is not weak and tools connect to it, so Kula serves it, and the log says
// which browsers do not: at startup, and when such a certificate is loaded
// while Kula runs.
func TestCertificateBrowsersRefuseIsServedWithAWarning(t *testing.T) {
	old := certCheckInterval
	certCheckInterval = 0
	t.Cleanup(func() { certCheckInterval = old })
	logs := captureLog(t)

	ca := newTestCA(t)
	p521, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM := ca.issue(t, "p521.test", p521, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	certPath, keyPath := writePair(t, certPEM, keyPEM)
	ts := startTLSServer(t, func(cfg *config.WebConfig) { cfg.TLS.Cert, cfg.TLS.Key = certPath, keyPath })

	presented := func() string {
		t.Helper()
		st, err := ts.handshake(&tls.Config{RootCAs: ca.pool, ServerName: "localhost"})
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		return st.PeerCertificates[0].Subject.CommonName
	}
	if got := presented(); got != "p521.test" {
		t.Fatalf("presented %q, want p521.test", got)
	}
	const atStart = "Warning: not every browser opens the dashboard with the TLS certificate: the certificate has an ECDSA P-521 key"
	if !strings.Contains(logs.String(), atStart) {
		t.Errorf("a P-521 key was served without the warning:\n%s", logs.String())
	}

	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM = ca.issue(t, "ed25519.test", edKey, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	renameInto(t, certPath, certPEM)
	renameInto(t, keyPath, keyPEM)
	if got := presented(); got != "ed25519.test" {
		t.Fatalf("presented %q after the files were replaced, want ed25519.test", got)
	}
	const atReload = "Warning: not every browser opens the dashboard with the reloaded TLS certificate: the certificate has an Ed25519 key"
	if !strings.Contains(logs.String(), atReload) {
		t.Errorf("an Ed25519 key was loaded without the warning:\n%s", logs.String())
	}

	// A key every browser accepts is loaded without one.
	before := strings.Count(logs.String(), "not every browser")
	certPEM, keyPEM = ca.valid(t, "p256.test")
	renameInto(t, certPath, certPEM)
	renameInto(t, keyPath, keyPEM)
	if got := presented(); got != "p256.test" {
		t.Fatalf("presented %q after the files were replaced, want p256.test", got)
	}
	if n := strings.Count(logs.String(), "not every browser"); n != before {
		t.Errorf("a P-256 key was loaded with the warning:\n%s", logs.String())
	}
}

// TestMLDSACertificateIsServedWithAWarning: Kula loads a certificate with a
// post-quantum ML-DSA key and signs the handshake with it, which Go's own
// client completes. The log names the parameter set and says which browser
// does not accept it.
func TestMLDSACertificateIsServedWithAWarning(t *testing.T) {
	logs := captureLog(t)
	ca := newTestCA(t)
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM := ca.issue(t, "mldsa.test", key, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	certPath, keyPath := writePair(t, certPEM, keyPEM)
	ts := startTLSServer(t, func(cfg *config.WebConfig) { cfg.TLS.Cert, cfg.TLS.Key = certPath, keyPath })

	st, err := ts.handshake(&tls.Config{RootCAs: ca.pool, ServerName: "localhost"})
	if err != nil {
		t.Fatalf("handshake with an ML-DSA certificate: %v", err)
	}
	if got := st.PeerCertificates[0].Subject.CommonName; got != "mldsa.test" {
		t.Errorf("presented %q, want mldsa.test", got)
	}
	if st.Version != tls.VersionTLS13 || st.CurveID != tls.X25519MLKEM768 {
		t.Errorf("agreed %s with %s, want TLS 1.3 with X25519MLKEM768", tls.VersionName(st.Version), st.CurveID)
	}
	for _, want := range []string{
		"with the certificate for localhost, 127.0.0.1, ::1, ML-DSA-65 key, issued by",
		"Warning: not every browser opens the dashboard with the TLS certificate: the certificate has an ML-DSA-65 key, a post-quantum one, which Firefox does not accept yet; Chrome does",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log does not say %q:\n%s", want, logs.String())
		}
	}
}

// TestDescribeCertificate: the startup line names what the certificate is
// for, and a certificate outside its dates is warned about.
func TestDescribeCertificate(t *testing.T) {
	ca := newTestCA(t)
	notAfter := time.Date(2031, 2, 3, 12, 0, 0, 0, time.UTC)
	certPEM, keyPEM := ca.issue(t, "kula.test", nil, notAfter.Add(-24*time.Hour), notAfter)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	want := `for localhost, 127.0.0.1, ::1, ECDSA P-256 key, issued by "kula test CA", valid until 2031-02-03`
	if got := describeCertificate(pair.Leaf); got != want {
		t.Errorf("describeCertificate = %q, want %q", got, want)
	}
	if got := describeCertificate(ca.cert); got != `for "kula test CA", ECDSA P-256 key, self-signed, valid until `+ca.cert.NotAfter.Format("2006-01-02") {
		t.Errorf("describeCertificate of a self-signed certificate without names = %q", got)
	}
	for at, want := range map[time.Time]string{
		notAfter.Add(-time.Hour):      "",
		notAfter.Add(time.Hour):       "it expired on 2031-02-03",
		notAfter.Add(-48 * time.Hour): "it is not valid until 2031-02-02",
	} {
		if got := validityWarning(pair.Leaf, at); got != want {
			t.Errorf("validityWarning at %s = %q, want %q", at.Format(time.RFC3339), got, want)
		}
	}
}

// TestTLSHandshakeErrorsAreLoggedAtDebugLevelOnly: anyone who reaches the
// port can fail a handshake, or complete one for HTTP/2 and then not speak
// it, so those lines stay out of the log unless web.logging is at the debug
// level; the server's other errors are logged.
func TestTLSHandshakeErrorsAreLoggedAtDebugLevelOnly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		logging config.LogConfig
		want    bool
	}{
		{"default level", config.LogConfig{Enabled: true, Level: "perf"}, false},
		{"logging off", config.LogConfig{}, false},
		{"debug level", config.LogConfig{Enabled: true, Level: "debug"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			ts := startTLSServer(t, func(cfg *config.WebConfig) { cfg.Logging = tc.logging })
			cfg := ts.clientConfig()
			cfg.MaxVersion = tls.VersionTLS12
			if _, err := ts.handshake(cfg); err == nil {
				t.Fatal("a TLS 1.2 handshake completed")
			}
			// HTTP/2 agreed on, and an HTTP/1.1 request sent: the server
			// closes the connection, having logged what it read.
			cfg = ts.clientConfig()
			cfg.NextProtos = []string{"h2"}
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", ts.addr, cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: "+ts.addr+"\r\n\r\n")
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()

			ts.srv.httpSrv.ErrorLog.Print("http: Accept error: for the test")
			deadline := time.Now().Add(5 * time.Second)
			for _, prefix := range []string{handshakeErrorPrefix, prefaceErrorPrefix} {
				for tc.want && !strings.Contains(logs.String(), prefix) && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if got := strings.Contains(logs.String(), prefix); got != tc.want {
					t.Errorf("%q logged: %v, want %v:\n%s", prefix, got, tc.want, logs.String())
				}
			}
			if !strings.Contains(logs.String(), "http: Accept error: for the test\n") {
				t.Errorf("another server error was not logged:\n%s", logs.String())
			}
		})
	}
}

// TestPlainListenerStaysPlain: without web.tls the listener answers plain
// HTTP as before, and says so in the log.
func TestPlainListenerStaysPlain(t *testing.T) {
	logs := captureLog(t)
	port := freePort(t)
	srv := hostTestServer(t, func(cfg *config.WebConfig) { cfg.Listen, cfg.Port = "127.0.0.1", port })
	done := make(chan error, 1)
	go func() { done <- srv.Start() }()
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		<-done
	})
	url := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	var resp *http.Response
	var err error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if resp, err = http.Get(url); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.TLS != nil {
		t.Errorf("GET /health over plain HTTP answered %d, TLS %v", resp.StatusCode, resp.TLS != nil)
	}
	if got := resp.Header.Get("Strict-Transport-Security"); got != "" {
		t.Errorf("Strict-Transport-Security over plain HTTP: %q", got)
	}
	if want := fmt.Sprintf("Web UI listening on http://127.0.0.1:%d", port); !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs.String())
	}
}
