package main

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// These tests cover answers a hostile or odd target gives that are not the
// plain answer to a request: status codes under 100, informational answers,
// a switch of protocols, and the redirect of a port that speaks HTTPS.

// TestStatusCodesUnder100AreNoAnswer: net/http's parser reads "000", "+00"
// and "-00" as a status of 0 without an error. The scanner's own reader
// refuses them as a status line that does not parse: a refusal at the
// protocol layer, never a status a check judges.
func TestStatusCodesUnder100AreNoAnswer(t *testing.T) {
	for _, line := range []string{"HTTP/1.1 000 Zero", "HTTP/1.1 +00 Plus", "HTTP/1.1 -00 Minus"} {
		s := dosScanner(t, silentFor(t, map[string]string{"/": line + "\r\nContent-Length: 0\r\n\r\n"}), time.Second, time.Second)
		status, _, err := s.rawExchange("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		if status != 0 || err != nil {
			t.Errorf("%s: rawExchange = %d, %v; want a refusal at the protocol layer (0, nil)", line, status, err)
		}
		conn, err := net.Dial(s.network, s.address)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
		if resp, err := readResponse(conn); !errors.Is(err, errStatusUnder100) || !strings.Contains(err.Error(), "a status code under 100") {
			t.Errorf("%s: readResponse = %v, %v; want an error naming the code", line, resp, err)
		}
		_ = conn.Close()

		// The HTTP client's answer is an error too, never status 0, and the
		// fuzz oracle counts it as failed, whatever words the line carries.
		r := s.do(http.MethodGet, "/", nil, "")
		if r.status != 0 || !errors.Is(r.err, errStatusUnder100) {
			t.Errorf("%s: s.do = %d, %v; want an error", line, r.status, r.err)
		}
		if j := classify(r); j.outcome != outFailed {
			t.Errorf("%s: the fuzz oracle judges it %+v, want failed", line, j)
		}
	}
	s := dosScanner(t, silentFor(t, map[string]string{"/": "HTTP/1.1 000 connection reset timeout eof\r\nContent-Length: 0\r\n\r\n"}), time.Second, time.Second)
	if j := classify(s.do(http.MethodGet, "/", nil, "")); j.outcome != outFailed {
		t.Errorf("status 000 whose reason reads as a hang: the fuzz oracle judges it %+v, want failed", j)
	}
}

// TestInformationalAnswersAreReadPast: a request answered "100 Continue" and
// then a final answer gets that answer; one answered with informational
// answers alone got no answer (errNoAnswer), which the probes report as
// silence, not a refusal.
func TestInformationalAnswersAreReadPast(t *testing.T) {
	const ok = "HTTP/1.1 200 OK\r\nContent-Length: 15\r\n\r\nkula is healthy"
	s := dosScanner(t, silentFor(t, map[string]string{
		"/final":   "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 102 Processing\r\n\r\n" + ok,
		"/endless": strings.Repeat("HTTP/1.1 100 Continue\r\n\r\n", maxInformational+1) + ok,
	}), time.Second, time.Second)
	if status, body, err := s.rawExchange("GET /final HTTP/1.1\r\nHost: x\r\n\r\n"); status != 200 || body != "kula is healthy" || err != nil {
		t.Errorf("100 and 102, then 200: rawExchange = %d %q, %v; want the 200", status, body, err)
	}
	status, _, err := s.rawExchange("GET /endless HTTP/1.1\r\nHost: x\r\n\r\n")
	if status != 0 || !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "informational") {
		t.Errorf("six 100s: rawExchange = %d, %v; want errNoAnswer", status, err)
	}

	// HOST-001's requests read silence the same way.
	r, silent, err := s.hostRequest("/endless", "x")
	if !silent || err != nil {
		t.Errorf("hostRequest answered with six 100s = %+v, silent %v, %v; want silent", r, silent, err)
	}
}

// TestASwitchOfProtocolsDoesNotHoldTheScanner: a target that answers an
// ordinary request with 101 Switching Protocols hands the connection to the
// client, beyond the reach of its timeout; the scanner reads nothing of it.
func TestASwitchOfProtocolsDoesNotHoldTheScanner(t *testing.T) {
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	ts := httptest.NewServer(hijacked(func(c net.Conn) {
		_, _ = c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n"))
		<-held
		_ = c.Close()
	}))
	t.Cleanup(ts.Close)
	s := dosScanner(t, ts.URL, time.Second, time.Second)
	done := make(chan httpResult, 1)
	go func() { done <- s.do(http.MethodGet, "/health", nil, "") }()
	select {
	case r := <-done:
		if r.status != http.StatusSwitchingProtocols {
			t.Errorf("s.do = %+v; want the 101", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("s.do still reads a connection the target switched to another protocol")
	}
}

// TestAnHTTPURLOfAnHTTPSPortSaysSo: scanned by an http:// URL, a port that
// speaks HTTPS answers with a redirect to https://, as Kula's own listener
// does, or refuses plain HTTP: DISC-001 says to scan the https:// URL, not
// that the target is not Kula.
func TestAnHTTPURLOfAnHTTPSPortSaysSo(t *testing.T) {
	kula := dualTarget(t, redirectLikeKula)
	refusing := tlsTarget(t, nil) // net/http's own 400, as with web.tls.redirect_http off
	elsewhere := httptest.NewServer(redirectTo("https://127.0.0.1:8443/"))
	t.Cleanup(elsewhere.Close)
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)

	plainURL := func(ts *httptest.Server) string { return "http://" + ts.Listener.Addr().String() }
	for _, c := range []struct {
		name, target, says, fix, shows string
	}{
		{"Kula's redirect", plainURL(kula) + "/kula", "speaks HTTPS: it answers plain HTTP with a redirect or a refusal, as Kula's own listener (web.tls) does, so the scan would judge that answer, not Kula. Scan https://" + kula.Listener.Addr().String() + "/kula/ instead.",
			"Scan the https:// URL: https://" + kula.Listener.Addr().String() + "/kula/",
			`/health: HTTP 307, Location: "https://` + kula.Listener.Addr().String() + `/kula/health"`},
		{"net/http's refusal", plainURL(refusing), "Scan https://" + refusing.Listener.Addr().String() + "/ instead.",
			"Scan the https:// URL: https://" + refusing.Listener.Addr().String() + "/", "/health: HTTP 400"},
		{"a redirect to another port", plainURL(elsewhere), "it redirects plain HTTP to https://127.0.0.1:8443/, so the scan would judge the redirect, not Kula. Scan that URL instead.",
			"Scan the https:// URL: https://127.0.0.1:8443/", `Location: "https://127.0.0.1:8443/health"`},
		{"not HTTPS", plainURL(other), "/health does not say", "base path", "/health: HTTP 404"},
	} {
		s := tlsScanner(t, c.target, Options{Timeout: 2 * time.Second})
		f, _ := byID(s.discover(), "DISC-001")
		if f.Status != StatusError || !strings.Contains(f.Detail, c.says) || !strings.Contains(f.Remediation, c.fix) || !strings.Contains(f.Evidence, c.shows) {
			t.Errorf("%s: DISC-001 = %s %q | %q | fix %q; want an ERROR saying %q, showing %q, fixed by %q",
				c.name, f.Status, f.Detail, f.Evidence, f.Remediation, c.says, c.shows, c.fix)
		}
		if s.kula {
			t.Errorf("%s: the scanner took the answer for Kula", c.name)
		}
	}
}

// originMock answers /health, a logout and the WebSocket as Kula does with
// auth off: a state change, or an upgrade, whose Origin (else Referer) is
// another origin is refused with 403. comparesScheme compares the scheme
// over HTTPS, as Kula's sameOrigin does; without it, only the host, as Kula
// did before web.tls, and as it still does behind a proxy it does not trust.
func originMock(comparesScheme bool) http.Handler {
	same := func(r *http.Request, origin string) bool {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
		return !comparesScheme || r.TLS == nil || u.Scheme == "https"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("kula is healthy"))
	})
	mux.HandleFunc("/api/logout", func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" {
			origin = r.Header.Get("Referer")
		}
		if r.Method != http.MethodPost || !same(r, origin) {
			http.Error(w, `{"error":"invalid origin"}`, http.StatusForbidden)
			return
		}
		writeJSONResp(w, map[string]any{"status": "logged out"})
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
			o := r.Header.Get("Origin")
			return o == "" || same(r, o)
		}}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = c.Close() }()
			for {
				if _, _, err := c.ReadMessage(); err != nil {
					return
				}
			}
		}()
	})
	return mux
}

// originTarget serves h over TLS, with httptest's certificate.
func originTarget(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(h)
	ts.TLS = &tls.Config{}
	ts.Config.ErrorLog = discardLog()
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts
}

// TestPlainHTTPOriginsAreRefusedOverHTTPS: over HTTPS, the target's own host
// over http:// is another origin. A target that refuses a state change and
// an upgrade from it passes CSRF-005 and WS-003; one that compares only the
// host warns, which -expect origin-validation turns into a FAIL.
func TestPlainHTTPOriginsAreRefusedOverHTTPS(t *testing.T) {
	kula := originTarget(t, originMock(true))
	s := tlsScanner(t, kula.URL, Options{Insecure: true})
	f, _ := byID(runPlainOriginCheck(s), "CSRF-005")
	if f.Status != StatusPass || !strings.Contains(f.Evidence, "Origin: http://"+kula.Listener.Addr().String()+": HTTP 403") ||
		!strings.Contains(f.Evidence, "control, Origin: https://"+kula.Listener.Addr().String()+": HTTP 200") {
		t.Errorf("CSRF-005 against a target that compares the scheme = %s %q | %q; want a PASS", f.Status, f.Detail, f.Evidence)
	}
	wantStatus(t, runWSChecks(s), "WS-003", StatusPass)
	wantStatus(t, runWSChecks(s), "WS-000", StatusPass)

	older := originTarget(t, originMock(false))
	s = tlsScanner(t, older.URL, Options{Insecure: true, Expect: []string{"origin-validation"}})
	csrf := runPlainOriginCheck(s)
	ws := runWSChecks(s)
	for _, c := range []struct {
		id       string
		findings []Finding
		says     string
	}{
		{"CSRF-005", csrf, "a POST from the target's own host over plain HTTP was not rejected with 403: Origin: http://"},
		{"WS-003", ws, "a WebSocket upgrade from http://" + older.Listener.Addr().String() + ", the target's own host over plain HTTP, succeeded"},
	} {
		f, _ := byID(c.findings, c.id)
		if f.Status != StatusWarn || f.Severity != SevMedium || f.Expectation != "origin-validation" || !strings.Contains(f.Detail, c.says) ||
			!strings.Contains(f.Remediation, "web.trust_proxy") || !strings.Contains(f.Remediation, "X-Forwarded-Proto: https") {
			t.Errorf("%s against a target that compares the host alone = %s %s, expectation %q, %q | fix %q; want a MEDIUM WARN tagged origin-validation",
				c.id, f.Status, f.Severity, f.Expectation, f.Detail, f.Remediation)
		}
		s.applyExpectations(c.findings)
		if f, _ := byID(c.findings, c.id); f.Status != StatusFail {
			t.Errorf("%s under -expect origin-validation = %s, want a FAIL", c.id, f.Status)
		}
	}

	// A target that refuses the control too says nothing of the scheme.
	refusing := originTarget(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"invalid origin"}`, http.StatusForbidden)
	}))
	f, _ = byID(runPlainOriginCheck(tlsScanner(t, refusing.URL, Options{Insecure: true})), "CSRF-005")
	if f.Status != StatusError || !strings.Contains(f.Detail, "but so was the control") {
		t.Errorf("CSRF-005 against a target that refuses every origin = %s %q; want an ERROR", f.Status, f.Detail)
	}

	// Over plain HTTP the scheme is no other origin: both skip, and ask
	// nothing.
	address, dialed := unacceptedListener(t)
	s = tlsScanner(t, "http://"+address, Options{Timeout: time.Second})
	wantStatus(t, runPlainOriginCheck(s), "CSRF-005", StatusSkip)
	if dialed() {
		t.Errorf("CSRF-005 sent a request over plain HTTP")
	}
	plain := httptest.NewServer(originMock(true))
	t.Cleanup(plain.Close)
	wantStatus(t, runWSChecks(tlsScanner(t, plain.URL, Options{})), "WS-003", StatusSkip)
}

// TestMissingHSTSNamesTheSetting: Kula's own listener sends HSTS only with
// web.tls.hsts, off by default, so HDR-008's WARN says how to turn it on and
// what it binds, and -expect hsts turns it into a FAIL.
func TestMissingHSTSNamesTheSetting(t *testing.T) {
	s := tlsScanner(t, "https://127.0.0.1:1", Options{Expect: []string{"hsts"}})
	f := hstsFinding(s, http.Header{})
	if f.Status != StatusWarn || f.Expectation != "hsts" || !strings.Contains(f.Detail, "unless web.tls.hsts is on") ||
		!strings.Contains(f.Remediation, "web.tls.hsts: true") || !strings.Contains(f.Remediation, "every port and its subdomains, for a year") {
		t.Errorf("HDR-008 without the header = %s, expectation %q, %q | fix %q; want a WARN tagged hsts that names web.tls.hsts",
			f.Status, f.Expectation, f.Detail, f.Remediation)
	}
	findings := []Finding{f}
	s.applyExpectations(findings)
	if findings[0].Status != StatusFail {
		t.Errorf("HDR-008 without the header under -expect hsts = %s, want a FAIL", findings[0].Status)
	}
	if f := hstsFinding(s, http.Header{"Strict-Transport-Security": {"max-age=31536000; includeSubDomains"}}); f.Status != StatusPass {
		t.Errorf("HDR-008 with Kula's header = %s %q, want a PASS", f.Status, f.Detail)
	}
}
