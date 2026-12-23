package web

import (
	"fmt"
	"io"
	"math"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kula/internal/config"
)

// startPlainServer starts a Server without web.tls, on 127.0.0.1 unless edit
// has it listen elsewhere, stops it when the test ends, and returns the
// address or socket path it listens on.
func startPlainServer(t *testing.T, edit func(*config.WebConfig)) string {
	t.Helper()
	srv := hostTestServer(t, func(cfg *config.WebConfig) {
		cfg.Listen, cfg.Port = "127.0.0.1", 0
		edit(cfg)
	})
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()
	t.Cleanup(func() { stopServer(t, srv, done) })
	return srv.listeners[0].Addr().String()
}

// openFrom opens a connection to addr from the local address src, or to the
// Unix socket at addr when src is "".
func openFrom(t *testing.T, src, addr string) net.Conn {
	t.Helper()
	dialer, network := net.Dialer{Timeout: 5 * time.Second}, "unix"
	if src != "" {
		network, dialer.LocalAddr = "tcp", &net.TCPAddr{IP: net.ParseIP(src)}
	}
	conn, err := dialer.Dial(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// answered reports whether the server at the other end of conn answers a
// request rather than closing the connection.
func answered(t *testing.T, conn net.Conn) bool {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "GET /health HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n")
	n, err := conn.Read(make([]byte, 1))
	if isTimeout(err) {
		t.Fatal("a connection was neither answered nor closed")
	}
	return n > 0
}

// TestIdleConnectionsAreLimited: connections that send nothing count against
// the limit of the address they come from, on the plain listener and before
// the TLS handshake alike. Past it that address is refused and another is
// served, and a connection that ends gives its place back. Behind
// trust_proxy and on a Unix socket clients have no address to tell them apart
// by, so only the limit in all applies.
func TestIdleConnectionsAreLimited(t *testing.T) {
	const wsPerIP = 2
	const limit = maxConnsPerClient + wsPerIP
	cases := []struct {
		name    string
		start   func(t *testing.T, edit func(*config.WebConfig)) (addr string)
		edit    func(*config.WebConfig)
		src     string
		limited bool
	}{
		{"plain HTTP", startPlainServer, nil, "127.0.0.1", true},
		{"web.tls", func(t *testing.T, edit func(*config.WebConfig)) string { return startTLSServer(t, edit).addr }, nil, "127.0.0.1", true},
		{"trust_proxy", startPlainServer, func(cfg *config.WebConfig) { cfg.TrustProxy = true }, "127.0.0.1", false},
		{"unix_socket", startPlainServer, func(cfg *config.WebConfig) { cfg.UnixSocket = filepath.Join(t.TempDir(), "kula.sock") }, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logs := captureLog(t)
			addr := c.start(t, func(cfg *config.WebConfig) {
				cfg.MaxWebsocketConnsPerIP = wsPerIP
				if c.edit != nil {
					c.edit(cfg)
				}
			})
			idle := make([]net.Conn, limit)
			for i := range idle {
				idle[i] = openFrom(t, c.src, addr)
			}
			// Accepted in the order they were opened: these come after.
			for range 3 {
				if got := answered(t, openFrom(t, c.src, addr)); got == c.limited {
					t.Fatalf("beside %d idle connections, one more was answered: %v", limit, got)
				}
			}
			refusals := strings.Count(logs.String(), "are refused")
			if !c.limited {
				if refusals != 0 {
					t.Errorf("a refusal was logged:\n%s", logs.String())
				}
				return
			}
			if want := fmt.Sprintf("connections from 127.0.0.1 are refused: it has %d open", limit); refusals != 1 || !strings.Contains(logs.String(), want) {
				t.Errorf("want %q logged once for 3 refusals:\n%s", want, logs.String())
			}
			if !answered(t, openFrom(t, "127.0.0.2", addr)) {
				t.Error("another address was refused too")
			}
			_ = idle[0].Close()
			for deadline := time.Now().Add(5 * time.Second); !answered(t, openFrom(t, c.src, addr)); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("a connection that ended did not give its place back")
				}
			}
		})
	}
}

// TestConnLimiterCountsAllClients: the limit in all holds whoever the
// connections are from, an IPv6 network counts as one client, and what is
// released leaves nothing behind. A huge WebSocket limit is no limit of zero.
func TestConnLimiterCountsAllClients(t *testing.T) {
	l := newConnLimiter(config.WebConfig{MaxWebsocketConns: 1, MaxWebsocketConnsPerIP: 1})
	var admitted []string
	for i := range 2 * maxConns { // 200 from each /64
		client := loginClientKey(fmt.Sprintf("2001:db8:0:%x::%x", i/200, i%200+1))
		if l.admit(client) {
			admitted = append(admitted, client)
		}
	}
	if len(admitted) != maxConns+1 {
		t.Errorf("%d connections admitted in all, want %d", len(admitted), maxConns+1)
	}
	if got := l.byClient["2001:db8::/64"]; got != maxConnsPerClient+1 {
		t.Errorf("one /64 has %d connections of 200 it opened, want %d", got, maxConnsPerClient+1)
	}
	for _, client := range admitted {
		l.release(client)
	}
	if l.open != 0 || len(l.byClient) != 0 {
		t.Errorf("with every connection released, %d are counted, from %d clients", l.open, len(l.byClient))
	}

	if l := newConnLimiter(config.WebConfig{MaxWebsocketConns: math.MaxInt, MaxWebsocketConnsPerIP: math.MaxInt}); !l.admit("192.0.2.1") {
		t.Error("with the largest WebSocket limits, no connection is admitted")
	}
}
