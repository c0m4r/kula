package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests cover TLS-007, plain HTTP sent to the TLS port, against
// servers that answer TLS and plain HTTP on one port, each its own way.

// dualTarget serves a plain page over TLS, with httptest's certificate, and
// hands every connection whose first byte does not begin a TLS handshake
// (0x16) to plain instead, on the same port, as Kula's listener does with
// web.tls.redirect_http.
func dualTarget(t *testing.T, plain http.Handler) *httptest.Server {
	t.Helper()
	return dualTargetWith(t, dualPort{plain: &http.Server{Handler: plain, ReadHeaderTimeout: 5 * time.Second}})
}

// dualPort is how a dualTargetWith port sorts and serves its connections.
type dualPort struct {
	plain *http.Server // the plain side's server
	// firstByteWait is how long a connection may take to send its first
	// byte (0: 5s); serial reads it in the accept loop, one connection at a
	// time, where Kula reads it on a goroutine of the connection's own.
	firstByteWait time.Duration
	serial        bool
	// tlsReadTimeout is the TLS side's ReadTimeout, which bounds a
	// handshake too (0: none).
	tlsReadTimeout time.Duration
}

// dualTargetWith is dualTarget, its port sorted and served as port says.
func dualTargetWith(t *testing.T, port dualPort) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wait := port.firstByteWait
	if wait == 0 {
		wait = 5 * time.Second
	}
	tlsSide := newSideListener(listener.Addr())
	plainSide := newSideListener(listener.Addr())
	sort := func(conn net.Conn) {
		reader := bufio.NewReader(conn)
		_ = conn.SetReadDeadline(time.Now().Add(wait))
		first, err := reader.Peek(1)
		_ = conn.SetReadDeadline(time.Time{})
		if err != nil {
			_ = conn.Close()
			return
		}
		side := plainSide
		if first[0] == 0x16 {
			side = tlsSide
		}
		go side.hand(&peekedConn{Conn: conn, reader: reader})
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				_ = tlsSide.Close()
				_ = plainSide.Close()
				return
			}
			if port.serial {
				sort(conn)
			} else {
				go sort(conn)
			}
		}
	}()

	plainServer := port.plain
	plainServer.ErrorLog = discardLog()
	go func() { _ = plainServer.Serve(plainSide) }()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("kula is healthy"))
	}))
	ts.Listener = tlsSide
	ts.Config.ErrorLog = discardLog()
	ts.Config.ReadTimeout = port.tlsReadTimeout
	ts.StartTLS()
	// Cleanups run last first: the server, then the port.
	t.Cleanup(func() { _ = listener.Close() })
	t.Cleanup(func() { _ = plainServer.Close() })
	t.Cleanup(ts.Close)
	return ts
}

// sideListener hands out the connections dualTarget sorts to one side.
type sideListener struct {
	addr   net.Addr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newSideListener(addr net.Addr) *sideListener {
	return &sideListener{addr: addr, conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *sideListener) hand(conn net.Conn) {
	select {
	case l.conns <- conn:
	case <-l.closed:
		_ = conn.Close()
	}
}

func (l *sideListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *sideListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *sideListener) Addr() net.Addr { return l.addr }

// peekedConn reads a connection through the reader its first byte was
// peeked with.
type peekedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// redirectLikeKula answers plain HTTP as Kula's listener does: a GET without
// credentials is redirected to the same URL over https, anything else is a
// 400.
var redirectLikeKula = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
		http.Error(w, "Client sent an HTTP request to an HTTPS server.", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusTemporaryRedirect)
})

// redirectTo answers every plain request with a 307 to location, to which
// the request's path and query are added when it ends in a slash.
func redirectTo(location string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := location
		if strings.HasSuffix(target, "/") {
			target = strings.TrimSuffix(target, "/") + r.URL.RequestURI()
		}
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
}

// hijacked answers a plain request by handing its connection to do.
func hijacked(do func(net.Conn)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		do(conn)
	})
}

// plainFinding runs TLS-007 against ts, as -insecure with a short timeout.
func plainFinding(t *testing.T, ts *httptest.Server) Finding {
	t.Helper()
	return plainHTTPFinding(tlsScanner(t, ts.URL, Options{Insecure: true, Timeout: 2 * time.Second}))
}

// TestPlainHTTPOnTheTLSPortIsJudged: a TLS port that redirects plain HTTP to
// itself over https, or refuses it, passes; one that serves it, or sends it
// to plain HTTP or another host, fails; one that redirects a request that
// carries credentials, or a POST, warns.
func TestPlainHTTPOnTheTLSPortIsJudged(t *testing.T) {
	tlsAlert := "\x15\x03\x03\x00\x02\x02\x46" // a fatal protocol_version alert
	cases := []struct {
		name     string
		ts       *httptest.Server
		status   Status
		severity Severity
		says     string // in the detail
		shows    string // in the evidence
	}{
		{"redirected to itself over https", dualTarget(t, redirectLikeKula), StatusPass, SevMedium,
			"it redirects plain HTTP to https:// on the same host, and refuses a request that carries credentials",
			`GET /health: HTTP/1.1 307 Temporary Redirect, Location: "https://127.0.0.1:`},
		// net/http's own answer on a TLS listener: Kula's with
		// web.tls.redirect_http off, and Caddy's.
		{"refused by net/http", tlsTarget(t, nil), StatusPass, SevMedium,
			"it refuses plain HTTP", "GET /: HTTP/1.0 400 Bad Request"},
		{"refused with a 404", dualTarget(t, http.NotFoundHandler()), StatusPass, SevMedium,
			"it refuses plain HTTP", "GET /health: HTTP/1.1 404 Not Found"},
		{"closed", dualTarget(t, hijacked(func(c net.Conn) { _ = c.Close() })), StatusPass, SevMedium,
			"it refuses plain HTTP", "GET /: the connection ended without an HTTP answer"},
		{"answered with a TLS alert", dualTarget(t, hijacked(func(c net.Conn) {
			_, _ = c.Write([]byte(tlsAlert))
			_ = c.Close()
		})), StatusPass, SevMedium, "it refuses plain HTTP", "malformed HTTP"},
		{"content in the clear", dualTarget(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("kula is healthy"))
		})), StatusFail, SevHigh,
			"the TLS port serves plain HTTP: GET /health was answered HTTP/1.1 200 OK; GET / was answered",
			`GET /health: HTTP/1.1 200 OK, body "kula is healthy"`},
		{"redirected to another host", dualTarget(t, redirectTo("https://evil.example/")), StatusFail, SevHigh,
			`GET /health was redirected to another host, evil.example: "https://evil.example/health"`,
			`Location: "https://evil.example/health"`},
		{"redirected to plain http", dualTarget(t, redirectTo("http://127.0.0.1/")), StatusFail, SevHigh,
			`GET / was redirected to plain HTTP: "http://127.0.0.1/"`, `Location: "http://127.0.0.1/"`},
		{"redirected to a relative location", dualTarget(t, redirectTo("/login")), StatusFail, SevHigh,
			`redirected to plain HTTP on the same port: "/login" is relative to the plain request`, `Location: "/login"`},
		{"redirected to a host-relative location", dualTarget(t, redirectTo(`/\evil.example/`)), StatusFail, SevHigh,
			"plain HTTP on another host, evil.example", ``},
		{"redirected to another scheme", dualTarget(t, redirectTo("javascript:alert(1)")), StatusFail, SevHigh,
			"a javascript: URL", ``},
		{"a credentialed request redirected", dualTarget(t, redirectTo("https://127.0.0.1/")), StatusWarn, SevLow,
			"a plain HTTP request that carries credentials or a body is redirected to HTTPS, not refused (GET /health with a made-up Authorization header; POST /health with a body)",
			`GET /health with a made-up Authorization header: HTTP/1.1 307 Temporary Redirect, Location: "https://127.0.0.1/health"`},
		{"a POST redirected", dualTarget(t, refuseCredentials(redirectTo("https://127.0.0.1/"))), StatusWarn, SevLow,
			"is redirected to HTTPS, not refused (POST /health with a body)",
			`POST /health with a body: HTTP/1.1 307 Temporary Redirect, Location: "https://127.0.0.1/health"`},
		// Status lines net/http parses as a status of 0 are no HTTP answer.
		{"a status of 000", dualTarget(t, rawAnswer("HTTP/1.1 000 Zero\r\n\r\n")), StatusPass, SevMedium,
			"it refuses plain HTTP", `malformed HTTP status line "HTTP/1.1 000 Zero": a status code under 100`},
		{"a status of +00", dualTarget(t, rawAnswer("HTTP/1.1 +00 Plus\r\n\r\n")), StatusPass, SevMedium,
			"it refuses plain HTTP", "a status code under 100"},
		{"a status of -00", dualTarget(t, rawAnswer("HTTP/1.1 -00 Minus\r\n\r\n")), StatusPass, SevMedium,
			"it refuses plain HTTP", "a status code under 100"},
		// An informational answer is read past, to the final one.
		{"100 Continue, then served", dualTarget(t, rawAnswer("HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 15\r\n\r\nkula is healthy")),
			StatusFail, SevHigh, "the TLS port serves plain HTTP: GET /health was answered HTTP/1.1 200 OK",
			`GET /health: HTTP/1.1 200 OK, body "kula is healthy"`},
		{"100 Continue, then refused", dualTarget(t, rawAnswer("HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")),
			StatusPass, SevMedium, "it refuses plain HTTP", "GET /health: HTTP/1.1 400 Bad Request"},
		// Informational answers alone, or a switch of protocols, answer
		// nothing.
		{"100 Continue only", dualTarget(t, rawAnswer(strings.Repeat("HTTP/1.1 100 Continue\r\n\r\n", maxInformational+1))),
			StatusError, SevInfo, "4 of the 4 plain HTTP requests to the TLS port went unanswered",
			"6 informational (1xx) responses and no final one"},
		{"101 Switching Protocols", dualTarget(t, rawAnswer("HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: Upgrade\r\n\r\n")),
			StatusError, SevInfo, "4 of the 4 plain HTTP requests to the TLS port went unanswered",
			"a switch to a protocol the request did not ask for"},
	}
	for _, c := range cases {
		f := plainFinding(t, c.ts)
		if f.Status != c.status || f.Severity != c.severity || !strings.Contains(f.Detail, c.says) || !strings.Contains(f.Evidence, c.shows) {
			t.Errorf("%s: TLS-007 = %s %s %q | %q; want %s %s saying %q and showing %q",
				c.name, f.Status, f.Severity, f.Detail, f.Evidence, c.status, c.severity, c.says, c.shows)
		}
		if f.Expectation != "" {
			t.Errorf("%s: TLS-007 is tagged with -expect %s, which it has no key for", c.name, f.Expectation)
		}
		switch f.Status {
		case StatusFail:
			if !strings.Contains(f.Remediation, "web.tls") {
				t.Errorf("%s: the remediation does not name web.tls: %q", c.name, f.Remediation)
			}
		case StatusWarn:
			if !strings.Contains(f.Remediation, "web.tls.redirect_http redirects only a GET or HEAD without an Authorization header") {
				t.Errorf("%s: the remediation does not name Kula's own behaviour: %q", c.name, f.Remediation)
			}
		}
	}

	// An answer that is not HTTP refuses too, and the evidence quotes no
	// more of it than a line's worth.
	noise := dualTarget(t, hijacked(func(c net.Conn) {
		_, _ = c.Write([]byte(strings.Repeat("x", 64<<10) + "\r\n"))
		_ = c.Close()
	}))
	if f := plainFinding(t, noise); f.Status != StatusPass || len(f.Evidence) > 1000 {
		t.Errorf("TLS-007 against 64 KiB of noise = %s, %d bytes of evidence; want a PASS quoting a little of it", f.Status, len(f.Evidence))
	}

	// It is a check of its own, which the modern handshake does not gate.
	if findings := tlsFindings(t, dualTarget(t, redirectLikeKula)); slices.ContainsFunc(findings, func(f Finding) bool { return f.ID == "TLS-007" }) {
		t.Errorf("runTLSChecks reports TLS-007: %v", findings)
	}
	wantStatus(t, runPlainHTTPCheck(tlsScanner(t, dualTarget(t, redirectLikeKula).URL, Options{Insecure: true})), "TLS-007", StatusPass)
}

// rawAnswer answers a plain request with answer, written as it is, and
// closes the connection.
func rawAnswer(answer string) http.Handler {
	return hijacked(func(c net.Conn) {
		_, _ = c.Write([]byte(answer))
		_ = c.Close()
	})
}

// plainRecorder notes the plain requests a dualTarget's plain side gets,
// and their bodies.
type plainRecorder struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
}

func (rec *plainRecorder) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<10))
		rec.mu.Lock()
		rec.requests = append(rec.requests, r.Clone(r.Context()))
		rec.bodies = append(rec.bodies, string(body))
		rec.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

func (rec *plainRecorder) seen() ([]*http.Request, []string) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]*http.Request(nil), rec.requests...), append([]string(nil), rec.bodies...)
}

// TestPlainHTTPProbesFollowTheTarget: the plain requests go where -connect
// sends every connection, under the URL's Host name and base path, carry a
// made-up Authorization header only on the third and a body only on the
// fourth, a POST, and never a -H header. A redirect to that name passes with
// or without a port, whatever its case or trailing dot.
func TestPlainHTTPProbesFollowTheTarget(t *testing.T) {
	rec := &plainRecorder{}
	ts := dualTarget(t, rec.wrap(redirectLikeKula))
	_, port, _ := net.SplitHostPort(ts.Listener.Addr().String())
	host := "kula.example.com:" + port
	s := tlsScanner(t, "https://"+host+"/kula", Options{
		Insecure: true,
		Connect:  ts.Listener.Addr().String(),
		Headers:  []string{"X-Gateway-Token: s3cret", "Authorization: Basic Z2F0ZXdheQ=="},
	})
	f := plainHTTPFinding(s)
	if f.Status != StatusPass || !strings.Contains(f.Evidence, `GET /kula/health: HTTP/1.1 307 Temporary Redirect, Location: "https://`+host+`/kula/health"`) {
		t.Errorf("TLS-007 under -connect with a base path = %s %q | %q; want a PASS", f.Status, f.Detail, f.Evidence)
	}
	requests, bodies := rec.seen()
	if len(requests) != 4 {
		t.Fatalf("the plain side got %d requests, want 4", len(requests))
	}
	for i, r := range requests {
		want := []string{"/kula/health", "/kula/", "/kula/health", "/kula/health"}[i]
		method := []string{http.MethodGet, http.MethodGet, http.MethodGet, http.MethodPost}[i]
		if r.Method != method || r.URL.RequestURI() != want || r.Host != host {
			t.Errorf("request %d: %s %s, Host %q; want %s %s, Host %q", i, r.Method, r.URL.RequestURI(), r.Host, method, want, host)
		}
		if i == 3 && (bodies[i] != "{}" || r.Header.Get("Content-Type") != "application/json") || i < 3 && bodies[i] != "" {
			t.Errorf("request %d: body %q, Content-Type %q; want a JSON body {} on the POST alone", i, bodies[i], r.Header.Get("Content-Type"))
		}
		if got := r.Header.Get("X-Gateway-Token"); got != "" {
			t.Errorf("request %d carries the -H header X-Gateway-Token in the clear", i)
		}
		auth := r.Header.Get("Authorization")
		switch {
		case strings.Contains(auth, "Z2F0ZXdheQ=="):
			t.Errorf("request %d carries the -H Authorization in the clear", i)
		case i != 2 && auth != "":
			t.Errorf("request %d carries an Authorization header", i)
		case i == 2 && (!strings.HasPrefix(auth, "Bearer ") || len(auth) < len("Bearer ")+16):
			t.Errorf("the third request's Authorization is %q, want a made-up bearer token", auth)
		}
	}

	for _, location := range []string{"https://kula.example.com/", "https://KULA.Example.com.:" + port + "/"} {
		s := tlsScanner(t, "https://"+host+"/kula", Options{Insecure: true, Connect: dualTarget(t, redirectLikeKulaTo(location)).Listener.Addr().String()})
		if f := plainHTTPFinding(s); f.Status != StatusPass {
			t.Errorf("TLS-007 redirected to %s = %s %q | %q; want a PASS", location, f.Status, f.Detail, f.Evidence)
		}
	}
}

// redirectLikeKulaTo refuses what Kula refuses and redirects the rest to
// location, the request's path and query added.
func redirectLikeKulaTo(location string) http.Handler {
	redirect := refuseCredentials(redirectTo(location))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Client sent an HTTP request to an HTTPS server.", http.StatusBadRequest)
			return
		}
		redirect.ServeHTTP(w, r)
	})
}

// refuseCredentials refuses a request with an Authorization header with a
// 400, and hands the rest to next.
func refuseCredentials(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "Client sent an HTTP request to an HTTPS server.", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// TestPlainHTTPProbesThatGetNoAnswerAreErrors: a plain request the target
// neither answers nor ends within -timeout, or that could not be sent,
// proves nothing: with no failing answer among the others, TLS-007 is an
// ERROR that names it; a failing answer stands and names it too.
func TestPlainHTTPProbesThatGetNoAnswerAreErrors(t *testing.T) {
	t.Parallel()
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	hold := func(c net.Conn) {
		<-held
		_ = c.Close()
	}
	silent := dualTarget(t, hijacked(hold))
	// Every request is left unanswered, so a short -timeout cuts no answer
	// short.
	s := tlsScanner(t, silent.URL, Options{Insecure: true, Timeout: 300 * time.Millisecond})
	if f := plainHTTPFinding(s); f.Status != StatusError ||
		!strings.Contains(f.Detail, "4 of the 4 plain HTTP requests to the TLS port went unanswered: GET /health, GET /, GET /health with a made-up Authorization header, POST /health with a body") ||
		!strings.Contains(f.Detail, "whether the port serves anything in the clear is not known") ||
		!strings.Contains(f.Evidence, "GET /: no answer (no answer within -timeout") {
		t.Errorf("TLS-007 against a port that answers no plain request = %s %q | %q; want an ERROR naming them", f.Status, f.Detail, f.Evidence)
	}

	// The page is left unanswered; the rest are answered as Kula answers.
	partly := dualTarget(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			hijacked(hold).ServeHTTP(w, r)
			return
		}
		redirectLikeKula.ServeHTTP(w, r)
	}))
	// The other answers must come within -timeout, which a loaded machine
	// slows: a second, which the unanswered request then waits out.
	s = tlsScanner(t, partly.URL, Options{Insecure: true, Timeout: time.Second})
	if f := plainHTTPFinding(s); f.Status != StatusError ||
		!strings.Contains(f.Detail, "1 of the 4 plain HTTP requests to the TLS port went unanswered: GET /;") {
		t.Errorf("TLS-007 with the page unanswered = %s %q | %q; want an ERROR naming GET /", f.Status, f.Detail, f.Evidence)
	}

	// Content in the clear fails, whatever else went unanswered.
	serving := dualTarget(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			hijacked(hold).ServeHTTP(w, r)
			return
		}
		_, _ = w.Write([]byte("kula is healthy"))
	}))
	s = tlsScanner(t, serving.URL, Options{Insecure: true, Timeout: time.Second})
	if f := plainHTTPFinding(s); f.Status != StatusFail || !strings.Contains(f.Detail, "; no answer to GET /.") {
		t.Errorf("TLS-007 serving /health with the page unanswered = %s %q; want a FAIL naming GET /", f.Status, f.Detail)
	}

	s = tlsScanner(t, "https://"+closedAddress(t), Options{Insecure: true, Timeout: time.Second})
	if f := plainHTTPFinding(s); f.Status != StatusError || !strings.Contains(f.Detail, "4 of the 4") {
		t.Errorf("TLS-007 against a closed port = %s %q; want an ERROR", f.Status, f.Detail)
	}
}
