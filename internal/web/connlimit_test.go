package web

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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

// TestConnectionHoldsLittleOfARequest: headers past maxHeaderBytes are
// refused, over plain HTTP and HTTPS alike, and those a browser with many
// cookies sends are not. An HTTP/2 connection is told the same limit, and
// takes no frame and no unread body as large as Go's defaults allow, 1 MB:
// what a client leaves unfinished stays in memory until a timeout. It is told
// how few requests it may have in progress, too.
func TestConnectionHoldsLittleOfARequest(t *testing.T) {
	plain, https := startPlainServer(t, func(*config.WebConfig) {}), startTLSServer(t, nil).addr
	// The certificate is not what is tested here.
	overTLS := func(proto string) net.Conn {
		conn := tls.Client(openFrom(t, "127.0.0.1", https), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{proto}})
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		return conn
	}
	for name, open := range map[string]func() net.Conn{
		"plain HTTP": func() net.Conn { return openFrom(t, "127.0.0.1", plain) },
		"HTTPS":      func() net.Conn { return overTLS("http/1.1") },
	} {
		for size, want := range map[int]int{
			maxHeaderBytes - 1<<10: http.StatusOK,
			maxHeaderBytes + 8<<10: http.StatusRequestHeaderFieldsTooLarge, // net/http reads 4 KB more
		} {
			conn := open()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			_, _ = fmt.Fprintf(conn, "GET /health HTTP/1.1\r\nHost: 127.0.0.1\r\nCookie: %s\r\n\r\n", strings.Repeat("a", size))
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("%s, %d bytes of headers: %v", name, size, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("%s: %d bytes of headers were answered %d, want %d", name, size, resp.StatusCode, want)
			}
		}
	}

	// An empty SETTINGS frame and a PING: the answer to the PING comes after
	// the server's SETTINGS and WINDOW_UPDATE.
	conn := overTLS("h2")
	_, _ = io.WriteString(conn, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00"+
		"\x00\x00\x08\x06\x00\x00\x00\x00\x00pingpong")
	settings, window := map[uint16]uint32{}, uint32(65535)
	for answered := false; !answered; {
		kind, _, payload := readH2Frame(t, conn)
		switch kind {
		case 4: // SETTINGS
			for ; len(payload) >= 6; payload = payload[6:] {
				settings[binary.BigEndian.Uint16(payload)] = binary.BigEndian.Uint32(payload[2:])
			}
		case 8: // WINDOW_UPDATE
			window += binary.BigEndian.Uint32(payload)
		case 6: // PING
			answered = true
		}
	}
	for _, s := range []struct {
		what      string
		got, most uint32
	}{
		{"SETTINGS_MAX_CONCURRENT_STREAMS", settings[3], http2MaxStreams},
		{"SETTINGS_MAX_FRAME_SIZE", settings[5], http2MaxFrame},
		{"SETTINGS_MAX_HEADER_LIST_SIZE", settings[6], maxHeaderBytes + 1<<10},
		{"SETTINGS_INITIAL_WINDOW_SIZE", settings[4], http2MaxBody},
		{"the connection's window", window, http2MaxBody},
	} {
		if s.got == 0 || s.got > s.most {
			t.Errorf("over HTTP/2, %s is %d, want at most %d", s.what, s.got, s.most)
		}
	}
}

// readH2Frame reads an HTTP/2 frame from conn.
func readH2Frame(t *testing.T, conn net.Conn) (kind, flags byte, payload []byte) {
	t.Helper()
	var head [9]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		t.Fatal(err)
	}
	payload = make([]byte, int(head[0])<<16|int(head[1])<<8|int(head[2]))
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatal(err)
	}
	return head[3], head[4], payload
}

// askAndTakeNothing opens an HTTP/2 connection to the HTTPS listener at addr
// from the local address src and makes requests on it, for the page and for
// /health in turn: an answer that waits in its handler, and one so short that
// its handler is done with it. Its streams have a window of 0, so the server
// can send no byte of a body. It returns how many requests are held, answered
// with headers and a body to come, and how many were refused, reset at once.
func askAndTakeNothing(t *testing.T, src, addr string, requests int) (conn net.Conn, held, refused int) {
	t.Helper()
	// The certificate is not what is tested here.
	conn = tls.Client(openFrom(t, src, addr), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	// SETTINGS_INITIAL_WINDOW_SIZE of 0, then the requests on the odd streams:
	// all but the address and /health are entries of the HPACK static table.
	ask := []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x06\x04\x00\x00\x00\x00\x00\x00\x04\x00\x00\x00\x00")
	gets := [2]string{"\x82\x87\x84\x41\x09127.0.0.1", "\x82\x87\x04\x07/health\x41\x09127.0.0.1"}
	for i := range requests {
		get := gets[i%2]
		ask = append(ask, 0, 0, byte(len(get)), 1, 0x05) // HEADERS, END_STREAM|END_HEADERS
		ask = binary.BigEndian.AppendUint32(ask, uint32(2*i+1))
		ask = append(ask, get...)
	}
	if _, err := conn.Write(ask); err != nil {
		t.Fatal(err)
	}
	for held+refused < requests {
		switch kind, flags, payload := readH2Frame(t, conn); {
		case kind == 3: // RST_STREAM
			refused++
		case kind == 1 && flags&1 != 0: // HEADERS with END_STREAM
			t.Fatalf("a request was answered without a body: %q", payload)
		case kind == 1:
			held++
		}
	}
	return conn, held, refused
}

// TestAnswersNobodyTakesAreLimited: a client may ask over HTTP/2 for more
// than it has connections, and take no byte of the answers, each of which
// then waits with what was made for it, or, once its handler is done, with
// the request. One address has as many of those as it may have connections.
// Past that its requests are reset, while another address is served, and a
// request that ends gives its place back.
func TestAnswersNobodyTakesAreLimited(t *testing.T) {
	const wsPerIP = 2
	const limit = maxConnsPerClient + wsPerIP
	logs := captureLog(t)
	addr := startTLSServer(t, func(cfg *config.WebConfig) { cfg.MaxWebsocketConnsPerIP = wsPerIP }).addr

	var first net.Conn
	held := 0
	for conns := 0; held < limit; conns++ {
		if conns > limit/http2MaxStreams {
			t.Fatalf("%d connections have %d requests held, want %d", conns, held, limit)
		}
		conn, h, refused := askAndTakeNothing(t, "127.0.0.1", addr, http2MaxStreams)
		if held += h; h+refused != http2MaxStreams || (refused > 0 && held != limit) {
			t.Fatalf("of %d requests %d are held and %d refused, with %d held in all and %d allowed", http2MaxStreams, h, refused, held, limit)
		}
		if first == nil {
			first = conn
		}
	}
	if _, h, refused := askAndTakeNothing(t, "127.0.0.1", addr, 3); h != 0 || refused != 3 {
		t.Errorf("past the limit, %d of 3 requests are held and %d refused", h, refused)
	}
	if want := fmt.Sprintf("requests from 127.0.0.1 are refused: it has %d in progress", limit); strings.Count(logs.String(), "are refused") != 1 || !strings.Contains(logs.String(), want) {
		t.Errorf("want %q logged once:\n%s", want, logs.String())
	}
	if _, h, _ := askAndTakeNothing(t, "127.0.0.2", addr, 1); h != 1 {
		t.Error("another address was refused too")
	}
	_ = first.Close()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, h, _ := askAndTakeNothing(t, "127.0.0.1", addr, 1); h == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("requests that ended did not give their places back")
		}
	}
}

// pipeListener accepts the one connection it holds, then none until Close.
type pipeListener struct {
	conns chan net.Conn
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	if conn, ok := <-l.conns; ok {
		return conn, nil
	}
	return nil, net.ErrClosed
}
func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.conns) }); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// TestStalledHTTP2ConnectionIsClosed: a client that stops reading its socket
// loses the connection after http2WriteStall, and its request ends with it.
// WriteTimeout does not do that over HTTP/2: the reset of the stream waits
// behind the write that is stuck.
func TestStalledHTTP2ConnectionIsClosed(t *testing.T) {
	certPEM, keyPEM := newTestCA(t).valid(t, "kula.test")
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(config.WebConfig{}, config.GlobalConfig{}, nil, nil, t.TempDir(), config.OllamaConfig{}).httpSrv
		waited := make(chan time.Duration, 1)
		srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			start := time.Now()
			_, _ = w.Write(make([]byte, 64<<10))
			waited <- time.Since(start)
		})
		// A pipe holds no byte that is not read, session tickets included.
		client, server := net.Pipe()
		ln := &pipeListener{conns: make(chan net.Conn, 1)}
		ln.conns <- server
		go func() {
			_ = srv.Serve(tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}, SessionTicketsDisabled: true}))
		}()
		defer func() { _ = srv.Close() }()
		defer func() { _ = client.Close() }()

		conn := tls.Client(client, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
		_, _ = io.WriteString(conn, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00")
		for acked := false; !acked; { // the server's SETTINGS, WINDOW_UPDATE and acknowledgement
			kind, flags, _ := readH2Frame(t, conn)
			acked = kind == 4 && flags == 1
		}
		_, _ = io.WriteString(conn, "\x00\x00\x0e\x01\x05\x00\x00\x00\x01\x82\x87\x84\x41\x09127.0.0.1")
		// crypto/tls tries for 5 s to tell the client that it closes.
		if got := <-waited; got < http2WriteStall || got > http2WriteStall+5*time.Second {
			t.Errorf("the request of a client that stopped reading ended after %v, want about %v", got, http2WriteStall)
		}
	})
}
