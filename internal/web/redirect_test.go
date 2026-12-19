package web

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"kula/internal/config"
)

// TestPlainHTTPIsRedirectedToHTTPS pins the answer to each kind of plain
// request on the HTTPS port: a browser's GET or HEAD is sent to the same
// host, port, path and query over https, and nothing else is: not a request
// that changes something, not one that carries a credential a program would
// then keep sending in the clear, not one that names another server.
func TestPlainHTTPIsRedirectedToHTTPS(t *testing.T) {
	ts := startTLSServer(t, nil)
	for _, tc := range []struct {
		name     string
		request  string
		location string // "" for a 400
	}{
		{"a page", "GET /?range=300&agg=max HTTP/1.1\r\nHost: " + ts.addr + "\r\n\r\n", "https://" + ts.addr + "/?range=300&agg=max"},
		{"a HEAD", "HEAD /api/config HTTP/1.1\r\nHost: " + ts.addr + "\r\n\r\n", "https://" + ts.addr + "/api/config"},
		{"by name", "GET /kula/ HTTP/1.1\r\nHost: Kula.Example.com:27960\r\n\r\n", "https://Kula.Example.com:27960/kula/"},
		{"by name, without a port", "GET / HTTP/1.1\r\nHost: kula.lan\r\n\r\n", "https://kula.lan/"},
		{"by IPv6 address", "GET / HTTP/1.1\r\nHost: [2001:db8::1]:27960\r\n\r\n", "https://[2001:db8::1]:27960/"},
		{"HTTP/1.0 with a Host", "GET /health HTTP/1.0\r\nHost: " + ts.addr + "\r\n\r\n", "https://" + ts.addr + "/health"},
		// A browser sends the cookie it kept from before web.tls was on.
		{"with a cookie", "GET / HTTP/1.1\r\nHost: " + ts.addr + "\r\nCookie: kula_session=old\r\n\r\n", "https://" + ts.addr + "/"},
		// The path stays a path of this host.
		{"a path like a host", "GET //evil.example/x HTTP/1.1\r\nHost: " + ts.addr + "\r\n\r\n", "https://" + ts.addr + "//evil.example/x"},

		{"a POST", "POST /api/login HTTP/1.1\r\nHost: " + ts.addr + "\r\nContent-Length: 2\r\n\r\n{}", ""},
		{"a DELETE", "DELETE /api/x HTTP/1.1\r\nHost: " + ts.addr + "\r\n\r\n", ""},
		{"a bearer token", "GET /metrics HTTP/1.1\r\nHost: " + ts.addr + "\r\nAuthorization: Bearer secret\r\n\r\n", ""},
		{"a password", "GET / HTTP/1.1\r\nHost: " + ts.addr + "\r\nAuthorization: Basic YTpi\r\n\r\n", ""},
		{"no Host", "GET / HTTP/1.0\r\n\r\n", ""},
		{"another server's URL", "GET http://other.example/ HTTP/1.1\r\nHost: " + ts.addr + "\r\n\r\n", ""},
		{"a Host that is no host", "GET / HTTP/1.1\r\nHost: evil.example/path\r\n\r\n", ""},
		{"a Host with a user", "GET / HTTP/1.1\r\nHost: user@evil.example\r\n\r\n", ""},
		{"OPTIONS *", "OPTIONS * HTTP/1.1\r\nHost: " + ts.addr + "\r\n\r\n", ""},
		{"not HTTP", "\x00\x01\x02 nothing\r\n\r\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := plainRequest(t, ts.addr, tc.request)
			want := http.StatusBadRequest
			if tc.location != "" {
				want = http.StatusTemporaryRedirect
			}
			if resp.StatusCode != want || resp.Header.Get("Location") != tc.location {
				t.Errorf("answered %d, Location %q; want %d, Location %q", resp.StatusCode, resp.Header.Get("Location"), want, tc.location)
			}
			if !resp.Close {
				t.Errorf("the connection is kept open")
			}
			if tc.location != "" && body != "" {
				t.Errorf("the redirect carries a body: %q", body)
			}
			for _, leak := range []string{"kula is healthy", "<html", "auth_enabled", "Strict-Transport-Security"} {
				if strings.Contains(body, leak) || resp.Header.Get(leak) != "" {
					t.Errorf("the answer carries %q:\n%v\n%s", leak, resp.Header, body)
				}
			}
		})
	}
}

// TestPlainHTTPLinkEndsAtTheHTTPSPage: a client that follows an http:// link
// to the HTTPS port arrives at the page over TLS 1.3, and the access log shows
// the plain request apart from the others.
func TestPlainHTTPLinkEndsAtTheHTTPSPage(t *testing.T) {
	logs := captureLog(t)
	ts := startTLSServer(t, func(cfg *config.WebConfig) {
		cfg.Logging = config.LogConfig{Enabled: true, Level: "access"}
	})
	resp, err := ts.client().Get("http://" + ts.addr + "/health")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "kula is healthy" {
		t.Errorf("following http:// ended at %d %q", resp.StatusCode, body)
	}
	if resp.TLS == nil || resp.TLS.Version != tls.VersionTLS13 || resp.Request.URL.Scheme != "https" {
		t.Errorf("following http:// ended at %s, TLS %+v; want https over TLS 1.3", resp.Request.URL, resp.TLS)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "[HTTP] ") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "[HTTP] 127.0.0.1 GET /health 307 ") {
		t.Errorf("the access log does not show the plain request:\n%s", logs.String())
	}
}

// TestPlainRequestsAreLoggedByTheirPeer: with web.trust_proxy the access log
// names a client by X-Forwarded-For. No proxy sends a plain request to the
// HTTPS port, so there the header is anyone's to write, and is not believed.
func TestPlainRequestsAreLoggedByTheirPeer(t *testing.T) {
	logs := captureLog(t)
	ts := startTLSServer(t, func(cfg *config.WebConfig) {
		cfg.TrustProxy = true
		cfg.Logging = config.LogConfig{Enabled: true, Level: "access"}
	})
	plainRequest(t, ts.addr, "GET /x HTTP/1.1\r\nHost: "+ts.addr+"\r\nX-Forwarded-For: 203.0.113.9\r\n\r\n")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "[HTTP] ") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := logs.String(); !strings.Contains(got, "[HTTP] 127.0.0.1 GET /x 307 ") || strings.Contains(got, "203.0.113.9") {
		t.Errorf("the plain request is not logged by its peer address:\n%s", got)
	}
}

// TestSilentConnectionsDoNotHoldUpTheListener: a connection that sends
// nothing is dropped after firstByteTimeout, and while such connections wait
// the listener keeps serving the others: their first byte is not waited for
// in Accept.
func TestSilentConnectionsDoNotHoldUpTheListener(t *testing.T) {
	old := firstByteTimeout
	firstByteTimeout = 300 * time.Millisecond
	t.Cleanup(func() { firstByteTimeout = old })
	ts := startTLSServer(t, nil)

	silent := make([]net.Conn, 20)
	for i := range silent {
		conn, err := net.DialTimeout("tcp", ts.addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		silent[i] = conn
	}
	if st, err := ts.handshake(ts.clientConfig()); err != nil || st.Version != tls.VersionTLS13 {
		t.Fatalf("a TLS handshake beside %d silent connections: %v", len(silent), err)
	}
	if resp, _ := plainRequest(t, ts.addr, "GET / HTTP/1.1\r\nHost: "+ts.addr+"\r\n\r\n"); resp.StatusCode != http.StatusTemporaryRedirect {
		t.Errorf("a plain request beside %d silent connections was answered %d", len(silent), resp.StatusCode)
	}
	for _, conn := range silent {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if n, err := conn.Read(make([]byte, 1)); err == nil || n != 0 || isTimeout(err) {
			t.Fatalf("a silent connection was not closed: read %d bytes, %v", n, err)
		}
	}
}

func isTimeout(err error) bool {
	netErr, ok := err.(net.Error) //nolint:errorlint // a read's own error
	return ok && netErr.Timeout()
}

// TestPlainSideStopsOnItsOwn: the redirect server is closed apart from the
// main one. Closing its side of the listener ends its Accept, which
// http.Server.Close waits for (a Close that waited for the TCP listener
// instead never returned), drops the plain connections that follow, and
// leaves the TLS side accepting.
func TestPlainSideStopsOnItsOwn(t *testing.T) {
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sides := newSplitListener(tcp)
	t.Cleanup(func() { _ = sides.Close() })
	plain := plainListener{sides}

	accepted := make(chan error, 1)
	go func() {
		_, err := plain.Accept()
		accepted <- err
	}()
	if err := plain.Close(); err != nil {
		t.Fatal(err)
	}
	_ = plain.Close() // twice is no harm
	select {
	case err := <-accepted:
		if err == nil {
			t.Error("Accept returned a connection after Close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return after Close")
	}

	// A plain connection is now dropped, and a TLS one still passed on.
	conn, err := net.Dial("tcp", tcp.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\n\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || isTimeout(err) {
		t.Errorf("a plain connection after the plain side closed: %v, want it closed", err)
	}

	tlsConn, err := net.Dial("tcp", tcp.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tlsConn.Close() }()
	_, _ = tlsConn.Write([]byte{tlsHandshakeRecord, 3, 1})
	got := make(chan net.Conn, 1)
	go func() {
		c, _ := sides.Accept()
		got <- c
	}()
	select {
	case c := <-got:
		if c == nil {
			t.Fatal("the TLS side stopped with the plain side")
		}
		// The byte read to sort the connection is read again by its server.
		first := make([]byte, 3)
		if _, err := io.ReadFull(c, first); err != nil || first[0] != tlsHandshakeRecord || first[1] != 3 || first[2] != 1 {
			t.Errorf("the connection's first bytes are % x, %v; want 16 03 01", first, err)
		}
		_ = c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("the TLS side did not accept after the plain side closed")
	}

	// The listener closed, both sides end.
	_ = sides.Close()
	if _, err := sides.Accept(); err == nil {
		t.Error("the TLS side accepts on a closed listener")
	}
	if _, err := plain.Accept(); err == nil {
		t.Error("the plain side accepts on a closed listener")
	}
}

// TestRedirectableHost: only a host name or address, with or without a port,
// goes into a redirect.
func TestRedirectableHost(t *testing.T) {
	for host, want := range map[string]bool{
		"kula.example.com": true, "kula.example.com:27960": true, "127.0.0.1:27960": true,
		"[::1]:27960": true, "my_host": true, "KULA": true,
		"": false, "evil.example/x": false, "user@evil.example": false, "a b": false,
		"evil.example\r\nX: y": false, "evil.example?x": false, "evil.example#x": false,
		"[fe80::1%eth0]": false, strings.Repeat("a", 262): false,
	} {
		if got := redirectableHost(host); got != want {
			t.Errorf("redirectableHost(%q) = %v, want %v", host, got, want)
		}
	}
}

// TestRedirectIsOffWithoutTheSetting: with web.tls.redirect_http off there
// is no redirect server, and a plain request gets net/http's own refusal.
func TestRedirectIsOffWithoutTheSetting(t *testing.T) {
	ts := startTLSServer(t, func(cfg *config.WebConfig) { cfg.TLS.RedirectHTTP = false })
	if ts.srv.redirectSrv != nil {
		t.Error("a redirect server exists without web.tls.redirect_http")
	}
	resp, body := plainRequest(t, ts.addr, "GET / HTTP/1.1\r\nHost: "+net.JoinHostPort("127.0.0.1", strconv.Itoa(ts.port))+"\r\n\r\n")
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" || !strings.Contains(body, plainHTTPRefusal) {
		t.Errorf("a plain request was answered %d, Location %q, %q; want a 400 saying %q",
			resp.StatusCode, resp.Header.Get("Location"), body, plainHTTPRefusal)
	}
}
