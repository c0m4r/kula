package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// These tests cover the DoS, WebSocket and rate-limit probes against small
// targets of their own, each missing or keeping one safeguard.

// healthTarget answers /health as Kula does, with header added to every
// response, and 404 elsewhere. It sets no server timeouts: it never reaps an
// idle or half-open connection.
func healthTarget(t *testing.T, header http.Header) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, values := range header {
			w.Header()[name] = values
		}
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("kula is healthy"))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// dosScanner returns a scanner for target with the given -timeout and
// -dos-wait.
func dosScanner(t *testing.T, target string, timeout, dosWait time.Duration) *Scanner {
	t.Helper()
	s, err := NewScanner(Options{Target: target, Timeout: timeout, DoSWait: dosWait, Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ---- WS-MSGBOMB ---------------------------------------------------------------

// streamingWSTarget serves /ws, streaming a small frame every 20ms until the
// connection ends. readLimit bounds a client message as Kula's
// SetReadLimit(4096) does; 0 sets no limit.
func streamingWSTarget(t *testing.T, readLimit int64) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		conn.SetReadLimit(readLimit)
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ended:
				return
			case <-ticker.C:
				_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"cpu":1}`)); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

// readPumpWSTarget serves /ws as Kula's read pump reads it: each message is
// decoded as a {"action": ...} command, and any message that does not
// decode ends the connection with a close frame. readLimit bounds a client
// message as Kula's SetReadLimit(4096) does; 0 sets no limit. It streams
// nothing, so only its answers to the scanner show it is alive.
func readPumpWSTarget(t *testing.T, readLimit int64) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		conn.SetReadLimit(readLimit)
		for {
			var cmd struct {
				Action string `json:"action"`
			}
			if err := conn.ReadJSON(&cmd); err != nil {
				_ = conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

// TestWSMessageBombJudgesTheReadLimitAlone: the oversized message is a
// command Kula accepts, so a server that reads commands as Kula does but
// sets no read limit keeps the connection and answers the ping after it,
// which fails; with the limit it closes. A server that neither closes nor
// answers is a WARN.
func TestWSMessageBombJudgesTheReadLimitAlone(t *testing.T) {
	t.Parallel()
	var cmd struct {
		Action string `json:"action"`
	}
	if bomb := wsBomb(); len(bomb) != 64<<10 || json.Unmarshal(bomb, &cmd) != nil || cmd.Action != "resume" {
		t.Fatalf("the oversized message is %d bytes and decodes to %+v; want 64 KiB of a resume command", len(bomb), cmd)
	}

	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		time.Sleep(2 * time.Second) // reads nothing
		_ = conn.Close()
	}))
	t.Cleanup(stalled.Close)

	cases := []struct {
		name   string
		target *httptest.Server
		want   Status
		says   string
	}{
		{"Kula's read pump without a read limit", readPumpWSTarget(t, 0), StatusFail, "answered a ping sent after it"},
		{"Kula's read pump with SetReadLimit(4096)", readPumpWSTarget(t, 4096), StatusPass, "64 KiB JSON command"},
		{"a stream without a read limit", streamingWSTarget(t, 0), StatusFail, "answered a ping sent after it"},
		{"a stream with SetReadLimit(4096)", streamingWSTarget(t, 4096), StatusPass, ""},
		{"a server that stopped reading", stalled, StatusWarn, "went unanswered"},
	}
	for _, c := range cases {
		f, _ := byID(runWSMsgBombCheck(dosScanner(t, c.target.URL, 500*time.Millisecond, time.Second)), "WS-MSGBOMB")
		if f.Status != c.want || !strings.Contains(f.Detail, c.says) {
			t.Errorf("%s: WS-MSGBOMB = %s %q | %q; want %s saying %q", c.name, f.Status, f.Detail, f.Evidence, c.want, c.says)
		}
	}
}

// TestWSMessageBombTellsATimeoutFromAClose: gorilla answers a message past
// the limit with a 1009 close, and the scanner may still be writing it when
// the connection goes; either is a close.
func TestWSMessageBombTellsATimeoutFromAClose(t *testing.T) {
	limited := streamingWSTarget(t, 4096)
	f, _ := byID(runWSMsgBombCheck(dosScanner(t, limited.URL, 5*time.Second, time.Second)), "WS-MSGBOMB")
	if f.Status != StatusPass || !strings.Contains(f.Evidence, "1009") && !strings.Contains(f.Evidence, "write:") {
		t.Errorf("WS-MSGBOMB against SetReadLimit(4096) = %s %q | %q, want PASS on a close", f.Status, f.Detail, f.Evidence)
	}
}

func TestWSMessageBombWithoutAConnectionIsAnError(t *testing.T) {
	wantStatus(t, runWSMsgBombCheck(dosScanner(t, "http://"+closedAddress(t), 5*time.Second, time.Second)), "WS-MSGBOMB", StatusError)

	refused := healthTarget(t, nil) // answers /ws with 404
	f, _ := byID(runWSMsgBombCheck(dosScanner(t, refused.URL, 5*time.Second, time.Second)), "WS-MSGBOMB")
	if f.Status != StatusError || !strings.Contains(f.Evidence, "404") {
		t.Errorf("WS-MSGBOMB with the upgrade refused = %s %q | %q, want ERROR", f.Status, f.Detail, f.Evidence)
	}
}

// ---- DOS-CONNFLOOD / DOS-SLOWLORIS -----------------------------------------------

// TestConnFloodWaitsOnceForAll: a target that never reaps idle connections
// costs one -dos-wait, not one per connection.
func TestConnFloodWaitsOnceForAll(t *testing.T) {
	t.Parallel()
	ts := healthTarget(t, nil)
	start := time.Now()
	f, _ := byID(runConnFloodCheck(dosScanner(t, ts.URL, 5*time.Second, 300*time.Millisecond)), "DOS-CONNFLOOD")
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("DOS-CONNFLOOD took %s at a 300ms -dos-wait", elapsed)
	}
	if f.Status != StatusWarn || !strings.Contains(f.Detail, "64/64 idle connections were still open") {
		t.Errorf("DOS-CONNFLOOD against a server that never reaps = %s %q", f.Status, f.Detail)
	}
	if strings.Contains(f.Detail, "reverse proxy") {
		t.Errorf("DOS-CONNFLOOD suggests a proxy where no response names one: %q", f.Detail)
	}

	reaping := httptest.NewUnstartedServer(ts.Config.Handler)
	reaping.Config.ReadTimeout = 300 * time.Millisecond
	reaping.Start()
	defer reaping.Close()
	wantStatus(t, runConnFloodCheck(dosScanner(t, reaping.URL, 5*time.Second, 3*time.Second)), "DOS-CONNFLOOD", StatusPass)
}

// cappedListener serves the first max connections it accepts and closes
// every later one at once, as a server that can take no new client.
type cappedListener struct {
	net.Listener
	max      int64
	accepted atomic.Int64
}

func (l *cappedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil || l.accepted.Add(1) <= l.max {
			return conn, err
		}
		_ = conn.Close()
	}
}

// TestFloodsProbeHealthOnANewConnection: while the flood is held, /health is
// asked on a connection of its own. A server that keeps serving the
// scanner's pooled connection but takes no new one is starved, however
// promptly it reaps the flood afterwards.
func TestFloodsProbeHealthOnANewConnection(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		id    string
		conns int64 // the connections the probe opens
		run   func(*Scanner) []Finding
	}{
		{"DOS-SLOWLORIS", 12, runSlowlorisCheck},
		{"DOS-CONNFLOOD", 64, runConnFloodCheck},
	} {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("kula is healthy"))
		})
		capped := httptest.NewUnstartedServer(handler)
		// The scanner's pooled connection and the flood, and no more.
		capped.Listener = &cappedListener{Listener: capped.Listener, max: 1 + c.conns}
		capped.Config.ReadTimeout = 500 * time.Millisecond // reaps the flood
		capped.Start()

		s := dosScanner(t, capped.URL, 5*time.Second, 3*time.Second)
		if r := s.do(http.MethodGet, "/health", nil, ""); r.status != http.StatusOK { // as discovery leaves the pool
			t.Fatalf("%s: /health before the flood = %d %v", c.id, r.status, r.err)
		}
		f, _ := byID(c.run(s), c.id)
		if f.Status != StatusFail || !strings.Contains(f.Detail, "on a new connection failed") {
			t.Errorf("%s against a server that takes no new client = %s %q | %q; want FAIL", c.id, f.Status, f.Detail, f.Evidence)
		}
		capped.Close()

		// The same server taking new clients passes.
		open := httptest.NewUnstartedServer(handler)
		open.Config.ReadTimeout = 500 * time.Millisecond
		open.Start()
		wantStatus(t, c.run(dosScanner(t, open.URL, 5*time.Second, 3*time.Second)), c.id, StatusPass)
		open.Close()
	}
}

// limitingListener holds at most max connections at once, closing more as it
// accepts them. With keep, one that ends does not give its place back.
type limitingListener struct {
	net.Listener
	max  int64
	keep bool
	open atomic.Int64
}

type limitingConn struct {
	net.Conn
	once sync.Once
	l    *limitingListener
}

func (c *limitingConn) Close() error {
	c.once.Do(func() {
		if !c.l.keep {
			c.l.open.Add(-1)
		}
	})
	return c.Conn.Close()
}

func (l *limitingListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.open.Add(1) <= l.max {
			return &limitingConn{Conn: conn, l: l}, nil
		}
		l.open.Add(-1)
		_ = conn.Close()
	}
}

// TestConnLimitJudgesTheLimitPerAddress: a server that closes connections
// past a limit and serves the address again once they end passes. One that
// takes them all is a WARN, since a correct Kula behind trust_proxy does;
// one that never gives a place back FAILs; and where every connection is
// closed, no limit was seen.
func TestConnLimitJudgesTheLimitPerAddress(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		max  int64
		keep bool
		want Status
		says string
	}{
		{"a limit", 133, false, StatusPass, "serves it again when they end"},
		{"no limit", 1000, false, StatusWarn, "held all 200 connections"},
		{"a limit that keeps ended connections", 133, true, StatusFail, "does not serve that address again"},
		{"every connection closed", 0, false, StatusError, "no limit could be observed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewUnstartedServer(http.NotFoundHandler())
			ts.Listener = &limitingListener{Listener: ts.Listener, max: c.max, keep: c.keep}
			ts.Start()
			defer ts.Close()
			f, _ := byID(runConnLimitCheck(dosScanner(t, ts.URL, time.Second, time.Second)), "DOS-CONNLIMIT")
			if f.Status != c.want || !strings.Contains(f.Detail, c.says) {
				t.Errorf("DOS-CONNLIMIT = %s %q | %q; want %s saying %q", f.Status, f.Detail, f.Evidence, c.want, c.says)
			}
		})
	}
	wantStatus(t, runConnLimitCheck(dosScanner(t, "http://"+closedAddress(t), time.Second, time.Second)), "DOS-CONNLIMIT", StatusError)

	s, err := NewScanner(Options{Target: "http://localhost/", Unix: "/nonexistent.sock", Timeout: time.Second, DoSWait: time.Second, Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, runConnLimitCheck(s), "DOS-CONNLIMIT", StatusSkip)
}

// unreadTarget serves a page of 64 KB over HTTP/2 to at most max requests at
// once, as Kula does to one address, and answers one more 503 without a body.
// With body false the page has none. after is what becomes of it once it has
// refused a request: with "closed" it accepts no connection any more, and with
// "leaks" it answers every request 503. With "page" its 503 has an error page,
// as a proxy's has. /health is not counted.
func unreadTarget(t *testing.T, max int64, body bool, after string) *httptest.Server {
	t.Helper()
	var ts *httptest.Server
	var inProgress atomic.Int64
	var leaked atomic.Bool
	page := strings.Repeat("kula ", 64<<10/5)
	ts = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case leaked.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/health" || !body:
		case inProgress.Add(1) > max:
			inProgress.Add(-1)
			leaked.Store(after == "leaks")
			if after == "closed" {
				_ = ts.Listener.Close()
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			if after == "page" {
				_, _ = io.WriteString(w, strings.Repeat("<p>503 Service Temporarily Unavailable</p>\n", 20))
			}
		default:
			defer inProgress.Add(-1)
			_, _ = io.WriteString(w, page)
		}
	}))
	ts.EnableHTTP2 = true
	ts.Config.HTTP2 = &http.HTTP2Config{MaxConcurrentStreams: 16}
	ts.Config.ErrorLog = discardLog()
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts
}

// TestUnreadJudgesTheLimitPerAddress: a server that ends the requests past a
// limit whose answers nobody reads, and serves the address again once they
// end, passes. One that has them all wait is a WARN, since a correct Kula
// behind trust_proxy does; one that answers nothing after it, or only that it
// is at its limit, FAILs; and where every answer ends at once, no limit was
// seen. Without HTTP/2 a connection
// carries one request, which DOS-CONNLIMIT judges.
func TestUnreadJudgesTheLimitPerAddress(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		max   int64
		body  bool
		after string
		want  Status
		says  string
	}{
		{"a limit", 133, true, "", StatusPass, "serves it again when they end"},
		{"a proxy's limit, with an error page", 133, true, "page", StatusPass, "serves it again when they end"},
		{"no limit", 1000, true, "", StatusWarn, "had all 200 requests from one address wait"},
		{"a limit after which nothing is served", 133, true, "closed", StatusFail, "does not serve that address again"},
		{"a limit that keeps ended requests", 133, true, "leaks", StatusFail, "does not serve that address again"},
		{"answers without a body", 133, false, "", StatusError, "no limit could be observed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ts := unreadTarget(t, c.max, c.body, c.after)
			f, _ := byID(runUnreadCheck(tlsScanner(t, ts.URL, Options{Insecure: true, Timeout: 2 * time.Second})), "DOS-UNREAD")
			if f.Status != c.want || !strings.Contains(f.Detail, c.says) {
				t.Errorf("DOS-UNREAD = %s %q | %q; want %s saying %q", f.Status, f.Detail, f.Evidence, c.want, c.says)
			}
			if c.want == StatusPass && !strings.Contains(f.Evidence, "133 wait to send the rest, 67 ended at once") {
				t.Errorf("DOS-UNREAD saw another limit than the target's: %q", f.Evidence)
			}
		})
	}
	for name, target := range map[string]string{
		"plain HTTP": healthTarget(t, nil).URL,
		"no HTTP/2":  tlsTarget(t, nil).URL,
	} {
		if f, _ := byID(runUnreadCheck(tlsScanner(t, target, Options{Insecure: true, Timeout: time.Second})), "DOS-UNREAD"); f.Status != StatusSkip || !strings.Contains(f.Detail, "DOS-CONNLIMIT judges the connections") {
			t.Errorf("%s: DOS-UNREAD = %s %q; want a SKIP that names DOS-CONNLIMIT", name, f.Status, f.Detail)
		}
	}
	wantStatus(t, runUnreadCheck(tlsScanner(t, "https://"+closedAddress(t), Options{Insecure: true, Timeout: time.Second})), "DOS-UNREAD", StatusError)

	// The request carries the -H headers and the base path, and a header
	// about the connection is none of HTTP/2's.
	s := tlsScanner(t, "https://kula.example.com/base", Options{Headers: []string{"X-Gateway: " + strings.Repeat("k", 200), "Keep-Alive: timeout=5"}})
	want := "\x82\x87\x04\x06/base/\x01\x10kula.example.com\x00\x09x-gateway\x7f\x49" + strings.Repeat("k", 200)
	if got := string(s.h2Get("/")); got != want {
		t.Errorf("the HTTP/2 request is %q, want %q", got, want)
	}
}

// TestSlowConnectionProbesEndWithTheRun: an interrupt ends the wait for
// reaping at once, whatever -dos-wait is.
func TestSlowConnectionProbesEndWithTheRun(t *testing.T) {
	t.Parallel()
	ts := healthTarget(t, nil)
	for name, run := range map[string]func(*Scanner) []Finding{
		"DOS-CONNFLOOD": runConnFloodCheck,
		"DOS-SLOWLORIS": runSlowlorisCheck,
	} {
		s := dosScanner(t, ts.URL, 5*time.Second, time.Minute)
		ctx, cancel := context.WithCancel(context.Background())
		s.ctx = ctx
		timer := time.AfterFunc(300*time.Millisecond, cancel)
		start := time.Now()
		run(s)
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("%s took %s after the interrupt", name, elapsed)
		}
		timer.Stop()
		cancel()
	}
}

// TestSlowConnectionProbesSuggestAProxy: a response naming a server or a
// proxy explains connections outliving -dos-wait. DOS-CONNFLOOD stays a
// WARN; DOS-SLOWLORIS, a FAIL without the proxy, is a WARN while -dos-wait
// is shorter than the 60s nginx and Caddy hold a half-open request.
func TestSlowConnectionProbesSuggestAProxy(t *testing.T) {
	t.Parallel()
	ts := healthTarget(t, http.Header{"Server": {"nginx/1.27.0"}, "Via": {"1.1 edge"}})
	s := dosScanner(t, ts.URL, 5*time.Second, 300*time.Millisecond)

	flood, _ := byID(runConnFloodCheck(s), "DOS-CONNFLOOD")
	slow, _ := byID(runSlowlorisCheck(s), "DOS-SLOWLORIS")
	if flood.Status != StatusWarn || slow.Status != StatusWarn || slow.Severity != SevMedium {
		t.Errorf("DOS-CONNFLOOD = %s, DOS-SLOWLORIS = %s %s; want WARN and a MEDIUM WARN", flood.Status, slow.Status, slow.Severity)
	}
	if !strings.Contains(slow.Remediation, "-dos-wait 75s or longer") || !strings.Contains(slow.Remediation, "scan Kula directly") {
		t.Errorf("DOS-SLOWLORIS behind a proxy does not say how to judge it: %q", slow.Remediation)
	}
	for _, f := range []Finding{flood, slow} {
		for _, want := range []string{"Server: nginx/1.27.0", "Via: 1.1 edge", "reverse proxy", "-dos-wait 75s"} {
			if !strings.Contains(f.Detail, want) {
				t.Errorf("%s does not say %q: %q", f.ID, want, f.Detail)
			}
		}
	}

	s = dosScanner(t, ts.URL, 5*time.Second, 2*time.Minute)
	if hint := s.proxyHint(http.Header{"Server": {"nginx"}}); !strings.Contains(hint, "longer -dos-wait") || strings.Contains(hint, "e.g.") {
		t.Errorf("with -dos-wait past the suggestion, the hint is %q", hint)
	}

	// Past the proxy's timeout, or with no proxy named, nothing dropped is a
	// FAIL.
	proxied := httpResult{status: http.StatusOK, header: http.Header{"Server": {"nginx"}}}
	for _, c := range []struct {
		name    string
		dosWait time.Duration
		health  httpResult
	}{
		{"behind a proxy, at -dos-wait 75s", 75 * time.Second, proxied},
		{"without a proxy", 300 * time.Millisecond, httpResult{status: http.StatusOK, header: http.Header{}}},
	} {
		s := dosScanner(t, ts.URL, 5*time.Second, c.dosWait)
		if f := slowlorisFinding(s, c.health, 12, 0, c.dosWait); f.Status != StatusFail || f.Severity != SevHigh {
			t.Errorf("%s: DOS-SLOWLORIS with none dropped = %s %s %q; want a HIGH FAIL", c.name, f.Status, f.Severity, f.Detail)
		}
	}
}

// ---- DOS-HEADERBOMB ---------------------------------------------------------------

// drainListener reads everything each connection sends and never answers.
func drainListener(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	return "http://" + listener.Addr().String()
}

func TestHeaderBombTellsATimeoutFromARefusal(t *testing.T) {
	t.Parallel()
	f, _ := byID(runHeaderBombCheck(dosScanner(t, drainListener(t), time.Second, time.Second)), "DOS-HEADERBOMB")
	if f.Status != StatusWarn || !strings.Contains(f.Detail, "took a whole 2 MiB header block") {
		t.Errorf("DOS-HEADERBOMB against a server that reads it all and never answers = %s %q, want WARN", f.Status, f.Detail)
	}

	f, _ = byID(runHeaderBombCheck(dosScanner(t, "http://"+silentListener(t).Addr().String(), time.Second, time.Second)), "DOS-HEADERBOMB")
	if f.Status != StatusWarn {
		t.Errorf("DOS-HEADERBOMB against a server that never reads = %s %q, want WARN", f.Status, f.Detail)
	}

	ts := httptest.NewUnstartedServer(http.NotFoundHandler())
	ts.Config.MaxHeaderBytes = 64 << 10 // Kula's
	ts.Start()
	defer ts.Close()
	wantStatus(t, runHeaderBombCheck(dosScanner(t, ts.URL, 5*time.Second, time.Second)), "DOS-HEADERBOMB", StatusPass)

	endless, _ := endlessHeaderTarget(t)
	wantStatus(t, runHeaderBombCheck(dosScanner(t, endless, 20*time.Second, time.Second)), "DOS-HEADERBOMB", StatusError)
}

// TestHeaderBombIsJudgedByTheStatus: a server that reads the whole 2 MiB
// header block and answers the request, whatever the status, takes oversized
// headers; only the statuses that refuse them pass, and a refusal for
// another reason judges nothing.
func TestHeaderBombIsJudgedByTheStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status int
		want   Status
	}{
		{http.StatusOK, StatusFail},
		{http.StatusNotFound, StatusFail},
		{http.StatusFound, StatusFail},
		{http.StatusUnauthorized, StatusFail},
		{http.StatusBadGateway, StatusFail},
		{http.StatusRequestHeaderFieldsTooLarge, StatusPass},
		{http.StatusBadRequest, StatusPass},
		{http.StatusRequestEntityTooLarge, StatusPass},
		{http.StatusTooManyRequests, StatusError},
		{http.StatusServiceUnavailable, StatusError},
	}
	for _, c := range cases {
		// A server whose header cap is past the bomb answers it after
		// reading all of it.
		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The smaller block follows where the status refuses the first.
			if got := len(r.Header.Get("X-Bomb")); got != 2<<20 && got != 128<<10 {
				t.Errorf("the handler read %d bytes of X-Bomb", got)
			}
			w.WriteHeader(c.status)
		}))
		ts.Config.MaxHeaderBytes = 8 << 20
		ts.Start()
		f, _ := byID(runHeaderBombCheck(dosScanner(t, ts.URL, 5*time.Second, time.Second)), "DOS-HEADERBOMB")
		if f.Status != c.want || !strings.Contains(f.Evidence, strconv.Itoa(c.status)) {
			t.Errorf("DOS-HEADERBOMB answered %d after the whole block = %s %q | %q; want %s", c.status, f.Status, f.Detail, f.Evidence, c.want)
		}
		ts.Close()
	}
}

// TestDoSProbesWithoutAConnectionAreErrors: probes that open no connection
// report an ERROR that says why, never a PASS.
func TestDoSProbesWithoutAConnectionAreErrors(t *testing.T) {
	s := dosScanner(t, "http://"+closedAddress(t), 5*time.Second, time.Second)
	for name, run := range map[string]func(*Scanner) []Finding{
		"DOS-SLOWLORIS":  runSlowlorisCheck,
		"DOS-HEADERBOMB": runHeaderBombCheck,
		"DOS-CONNFLOOD":  runConnFloodCheck,
	} {
		if f, _ := byID(run(s), name); f.Status != StatusError || !strings.Contains(f.Detail, "refused") {
			t.Errorf("%s against a closed port = %s %q, want an ERROR saying why", name, f.Status, f.Detail)
		}
	}
}

// ---- WS-FLOOD -------------------------------------------------------------------------

// wsCapTarget serves /ws, refusing an upgrade with Kula's 429 and message
// while limit connections are open; limit 0 sets no cap.
func wsCapTarget(t *testing.T, limit int64, message string) *httptest.Server {
	t.Helper()
	var open atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if open.Add(1) > limit && limit > 0 {
			open.Add(-1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
			return
		}
		defer open.Add(-1)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestWSFloodNamesTheLimitThatAnswered(t *testing.T) {
	perAddress := wsCapTarget(t, 5, "per-IP connection limit reached")
	f, _ := byID(runWSFloodCheck(dosScanner(t, perAddress.URL, 5*time.Second, time.Second)), "WS-FLOOD")
	if f.Status != StatusPass || !strings.Contains(f.Evidence, "7 by the per-address limit") || !strings.Contains(f.Evidence, "5 held open") {
		t.Errorf("WS-FLOOD against a per-address cap = %s %q | %q", f.Status, f.Detail, f.Evidence)
	}

	global := wsCapTarget(t, 3, "global connection limit reached")
	f, _ = byID(runWSFloodCheck(dosScanner(t, global.URL, 5*time.Second, time.Second)), "WS-FLOOD")
	if f.Status != StatusPass || !strings.Contains(f.Evidence, "9 by the global limit") || !strings.Contains(f.Detail, "global limit") {
		t.Errorf("WS-FLOOD against a global cap = %s %q | %q", f.Status, f.Detail, f.Evidence)
	}

	unnamed := wsCapTarget(t, 5, "slow down")
	f, _ = byID(runWSFloodCheck(dosScanner(t, unnamed.URL, 5*time.Second, time.Second)), "WS-FLOOD")
	if f.Status != StatusPass || !strings.Contains(f.Evidence, "7 naming no limit") {
		t.Errorf("WS-FLOOD against a cap its body does not name = %s %q", f.Status, f.Evidence)
	}

	uncapped := wsCapTarget(t, 0, "")
	f, _ = byID(runWSFloodCheck(dosScanner(t, uncapped.URL, 5*time.Second, time.Second)), "WS-FLOOD")
	if f.Status != StatusWarn {
		t.Errorf("WS-FLOOD against no cap = %s %q", f.Status, f.Detail)
	}
}

func TestWSFloodWithoutAConnectionIsAnError(t *testing.T) {
	wantStatus(t, runWSFloodCheck(dosScanner(t, "http://"+closedAddress(t), 5*time.Second, time.Second)), "WS-FLOOD", StatusError)

	refused := healthTarget(t, nil) // answers /ws with 404
	f, _ := byID(runWSFloodCheck(dosScanner(t, refused.URL, 5*time.Second, time.Second)), "WS-FLOOD")
	if f.Status != StatusError || !strings.Contains(f.Evidence, "404") {
		t.Errorf("WS-FLOOD with every upgrade refused with 404 = %s %q | %q", f.Status, f.Detail, f.Evidence)
	}
}

// ---- RATE-LOGIN / BYPASS-XFF / RATE-OLLAMA ---------------------------------------------

// answerTarget answers the n-th request (from 1) to path with the status
// answer(n), and 404 to anything else.
func answerTarget(t *testing.T, path string, answer func(n int64) int) *httptest.Server {
	t.Helper()
	var n atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(answer(n.Add(1)))
		_, _ = w.Write([]byte(`{"error":"answer"}`))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// throttledAfter answers 401 to the first n attempts and 429 to the rest,
// as Kula's per-account login limiter does for five.
func throttledAfter(n int64) func(int64) int {
	return func(i int64) int {
		if i > n {
			return http.StatusTooManyRequests
		}
		return http.StatusUnauthorized
	}
}

func always(status int) func(int64) int {
	return func(int64) int { return status }
}

// authScanner returns a scanner for target that believes auth is on.
func authScanner(t *testing.T, target string) *Scanner {
	t.Helper()
	s := dosScanner(t, target, 5*time.Second, time.Second)
	s.authEnabled = true
	return s
}

// loginLimits answers failed logins as Kula does with limits of account
// attempts for one name and address attempts in all; 0 is no limit.
func loginLimits(t *testing.T, account, address int) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	all, names := 0, map[string]int{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var creds struct{ Username string }
		_ = json.NewDecoder(r.Body).Decode(&creds)
		mu.Lock()
		defer mu.Unlock()
		if all++; address > 0 && all > address {
			kmJSONError(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		if names[creds.Username]++; account > 0 && names[creds.Username] > account {
			kmJSONError(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		kmJSONError(w, "invalid credentials", http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// TestLoginRateJudgesBothLimiters: RATE-LOGIN fails when either of the login
// limiters is gone, which the other one hid while one account was tried, and
// judges nothing by answers that are no limiter's.
func TestLoginRateJudgesBothLimiters(t *testing.T) {
	cases := []struct {
		name   string
		target string
		want   Status
		detail string
	}{
		{"both limits", loginLimits(t, 5, 15).URL, StatusPass, "for one account and for an address"},
		{"address already spent", loginLimits(t, 5, 5).URL, StatusPass, "before the account's own limit could be told from it"},
		{"no limit per address", loginLimits(t, 5, 0).URL, StatusFail, "16 failed logins from one address"},
		{"no limit per account", loginLimits(t, 0, 15).URL, StatusFail, "6 failed logins for one account"},
		{"no limit", loginLimits(t, 0, 0).URL, StatusFail, "one password can be tried on every account"},
		{"refused by origin", answerTarget(t, "/api/login", always(http.StatusForbidden)).URL, StatusError, "neither rate-limited"},
		{"closed port", "http://" + closedAddress(t), StatusError, "every login attempt failed"},
		{"hang-up", "http://" + hangUpListener(t, 0), StatusError, "every login attempt failed"},
	}
	for _, c := range cases {
		if f, _ := byID(runLoginRateCheck(authScanner(t, c.target)), "RATE-LOGIN"); f.Status != c.want || !strings.Contains(f.Detail, c.detail) {
			t.Errorf("%s: RATE-LOGIN = %s %q | %q, want %s saying %q", c.name, f.Status, f.Detail, f.Evidence, c.want, c.detail)
		}
	}
}

// TestLoginTimingTellsNoUsername: AUTH-006 warns when a wrong password for an
// unknown name is answered without the time a password check takes, and tries
// both names once more before it does.
func TestLoginTimingTellsNoUsername(t *testing.T) {
	const slow = 200 * time.Millisecond
	for name, c := range map[string]struct {
		known    []time.Duration // for each login of the known name in turn
		unknown  []time.Duration // the same of the unknown names
		want     Status
		detail   string
		attempts int64 // 0: a slow moment of the test's machine may add one
	}{
		"both hashed":        {[]time.Duration{slow}, []time.Duration{slow}, StatusPass, "in a similar time", 2},
		"unknown not hashed": {[]time.Duration{slow, slow}, []time.Duration{0}, StatusWarn, "answered much sooner", 4},
		"known late once":    {[]time.Duration{slow, 0}, []time.Duration{0}, StatusPass, "", 4},
		"known late twice":   {[]time.Duration{slow, slow}, []time.Duration{0, slow}, StatusPass, "in a similar time", 4},
		"fast hash":          {[]time.Duration{0}, []time.Duration{0}, StatusPass, "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var logins, known, unknown atomic.Int64
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					kmJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				logins.Add(1)
				var creds struct{ Username string }
				_ = json.NewDecoder(r.Body).Decode(&creds)
				waits, n := c.unknown, &unknown
				if creds.Username == mockUser {
					waits, n = c.known, &known
				}
				wait := waits[min(int(n.Add(1)), len(waits))-1]
				time.Sleep(wait)
				kmJSONError(w, "invalid credentials", http.StatusUnauthorized)
			}))
			defer ts.Close()
			s := authScanner(t, ts.URL)
			s.username = mockUser
			f := enumerationFinding(s)
			if f.Status != c.want || !strings.Contains(f.Detail, c.detail) || c.attempts != 0 && logins.Load() != c.attempts {
				t.Errorf("AUTH-006 = %s %q | %q after %d logins, want %s saying %q after %d",
					f.Status, f.Detail, f.Evidence, logins.Load(), c.want, c.detail, c.attempts)
			}
		})
	}
}

// TestLoginBodyCapIsJudgedByTheStatus: a login body over the cap whose
// credentials were checked was read whole, a FAIL; an answer that may be a
// proxy's or the origin check's is a WARN.
func TestLoginBodyCapIsJudgedByTheStatus(t *testing.T) {
	for status, want := range map[int]Status{
		http.StatusBadRequest:            StatusPass,
		http.StatusRequestEntityTooLarge: StatusPass,
		http.StatusUnauthorized:          StatusFail,
		http.StatusForbidden:             StatusWarn,
		http.StatusTooManyRequests:       StatusSkip,
	} {
		ts := answerTarget(t, "/api/login", always(status))
		wantStatus(t, runOversizedBodyCheck(authScanner(t, ts.URL)), "INPUT-AGG", want)
	}
}

func TestXFFBypassJudgesOnlyAnswers(t *testing.T) {
	cases := []struct {
		name   string
		target string
		want   Status
	}{
		{"throttled", answerTarget(t, "/api/login", throttledAfter(5)).URL, StatusPass},
		{"never throttled", answerTarget(t, "/api/login", always(http.StatusUnauthorized)).URL, StatusWarn},
		{"refused by origin", answerTarget(t, "/api/login", always(http.StatusForbidden)).URL, StatusError},
		{"half throttled, half refused", answerTarget(t, "/api/login", func(n int64) int {
			if n%2 == 0 {
				return http.StatusForbidden
			}
			return http.StatusUnauthorized
		}).URL, StatusError},
		{"closed port", "http://" + closedAddress(t), StatusError},
		{"hang-up", "http://" + hangUpListener(t, 0), StatusError},
	}
	for _, c := range cases {
		if f, _ := byID(runXFFBypassCheck(authScanner(t, c.target)), "BYPASS-XFF"); f.Status != c.want {
			t.Errorf("%s: BYPASS-XFF = %s %q | %q, want %s", c.name, f.Status, f.Detail, f.Evidence, c.want)
		}
	}
}

func TestOllamaRateJudgesOnlyAnswers(t *testing.T) {
	cases := []struct {
		name   string
		target string
		want   Status
	}{
		{"throttled", answerTarget(t, "/api/ollama/models", func(n int64) int {
			if n > 60 {
				return http.StatusTooManyRequests
			}
			return http.StatusOK
		}).URL, StatusPass},
		{"never throttled", answerTarget(t, "/api/ollama/models", always(http.StatusOK)).URL, StatusWarn},
		{"closed port", "http://" + closedAddress(t), StatusError},
	}
	for _, c := range cases {
		s := dosScanner(t, c.target, 5*time.Second, time.Second)
		s.ollama = true
		if f, _ := byID(runOllamaRateCheck(s), "RATE-OLLAMA"); f.Status != c.want {
			t.Errorf("%s: RATE-OLLAMA = %s %q | %q, want %s", c.name, f.Status, f.Detail, f.Evidence, c.want)
		}
	}
}

// ---- WS-000 / WS-001 / WS-002 -----------------------------------------------------------

// shortRetryWait shortens the wait before an upgrade refused with 429 is
// tried again, for the rest of the test.
func shortRetryWait(t *testing.T) {
	t.Helper()
	old := wsRetryWait
	wsRetryWait = 10 * time.Millisecond
	t.Cleanup(func() { wsRetryWait = old })
}

// TestWSUpgradeRefusedWith429IsTriedOnceMore: a 429 may come from a
// connection the target has not let go of yet, so it gets one more try;
// another refusal does not.
func TestWSUpgradeRefusedWith429IsTriedOnceMore(t *testing.T) {
	shortRetryWait(t)
	cases := []struct {
		name     string
		refusals int64
		status   int
		opened   bool
		requests int64
	}{
		{"one 429", 1, http.StatusTooManyRequests, true, 2},
		{"two 429s", 2, http.StatusTooManyRequests, false, 2},
		{"403", 1, http.StatusForbidden, false, 1},
	}
	for _, c := range cases {
		var requests atomic.Int64
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) <= c.refusals {
				http.Error(w, `{"error":"refused"}`, c.status)
				return
			}
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			_ = conn.Close()
		}))
		conn, resp, err := dosScanner(t, ts.URL, 5*time.Second, time.Second).wsDialRetry("/ws", nil)
		if conn != nil {
			_ = conn.Close()
		}
		if (conn != nil) != c.opened || requests.Load() != c.requests {
			t.Errorf("%s: opened %v after %d upgrade requests (%s, %v); want opened %v after %d",
				c.name, conn != nil, requests.Load(), statusOf(resp), err, c.opened, c.requests)
		}
		ts.Close()
	}
}

// TestCloseWSWaitsForTheTargetToEndTheConnection: closeWS sends a close
// frame and returns once the target has ended the connection, which Kula
// does after it frees the connection's place under its limit; a target that
// never answers holds it no longer than -timeout.
func TestCloseWSWaitsForTheTargetToEndTheConnection(t *testing.T) {
	t.Parallel()
	var released atomic.Bool
	closeCode := make(chan int, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_, _, err = conn.ReadMessage() // gorilla answers a close frame with one
		var closeErr *websocket.CloseError
		if errors.As(err, &closeErr) {
			closeCode <- closeErr.Code
		}
		time.Sleep(200 * time.Millisecond) // letting go of the connection takes a while
		released.Store(true)
		_ = conn.Close()
	}))
	defer ts.Close()
	s := dosScanner(t, ts.URL, 5*time.Second, time.Second)
	conn, _, err := s.wsDial("/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.closeWS(conn)
	if !released.Load() {
		t.Errorf("closeWS returned before the target ended the connection")
	}
	select {
	case code := <-closeCode:
		if code != websocket.CloseNormalClosure {
			t.Errorf("closeWS sent close code %d, want %d", code, websocket.CloseNormalClosure)
		}
	default:
		t.Errorf("the target saw no close frame")
	}

	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		time.Sleep(3 * time.Second) // reads nothing, answers nothing
		_ = conn.Close()
	}))
	defer silent.Close()
	s = dosScanner(t, silent.URL, 300*time.Millisecond, time.Second)
	conn, _, err = s.wsDial("/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	s.closeWS(conn)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("closeWS waited %s on a target that never answers, at a 300ms -timeout", elapsed)
	}
}

// TestWSUpgradesWithoutAnAnswerAreErrors: an upgrade the target never
// answered is no rejection.
func TestWSUpgradesWithoutAnAnswerAreErrors(t *testing.T) {
	for name, target := range map[string]string{
		"closed port": "http://" + closedAddress(t),
		"hang-up":     "http://" + hangUpListener(t, 0),
	} {
		s := authScanner(t, target)
		findings := runWSChecks(s)
		wantStatus(t, findings, "WS-001", StatusError)
		wantStatus(t, findings, "WS-002", StatusSkip) // no session to test the origin gate with

		s.authEnabled = false
		findings = runWSChecks(s)
		for _, id := range []string{"WS-000", "WS-002"} {
			if f, _ := byID(findings, id); f.Status != StatusError {
				t.Errorf("%s: %s = %s %q, want ERROR", name, id, f.Status, f.Detail)
			}
		}
	}
}

// TestHolesInTheOriginCheckFail: a Kula that refuses a foreign site, but not
// null, a look-alike of its own name or a chat request, has origin validation
// on and broken.
func TestHolesInTheOriginCheckFail(t *testing.T) {
	admitsNull := func(origin, _ string) bool { return origin == "null" }
	admitsPrefix := func(origin, host string) bool {
		name, _, _ := net.SplitHostPort(host)
		return strings.HasPrefix(origin, "http://"+name+".evil")
	}
	for _, c := range []struct {
		name     string
		mock     func(m *kulaMock)
		csrf, ws Status
		names    string // what a FAIL names
	}{
		{"sound", func(*kulaMock) {}, StatusPass, StatusPass, ""},
		{"null", func(m *kulaMock) { m.admits = admitsNull }, StatusFail, StatusFail, "null"},
		{"look-alike", func(m *kulaMock) { m.admits = admitsPrefix }, StatusFail, StatusFail, ".evil.example"},
		{"chat without the CSRF gate", func(m *kulaMock) { m.openChat = true }, StatusFail, StatusPass, chatPath},
		{"chat not forwarded", func(m *kulaMock) {
			m.openChat = true
			m.override = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == chatPath {
					http.NotFound(w, r)
				}
				return r.URL.Path == chatPath
			}
		}, StatusPass, StatusPass, ""},
	} {
		for _, auth := range []bool{true, false} {
			m := newKulaMock(auth, true)
			c.mock(m)
			s, _ := m.serve(t, Options{Username: kmUser, Password: kmPass})
			findings := append(runCSRFChecks(s), runWSChecks(s)...)
			for id, want := range map[string]Status{"CSRF-002": c.csrf, "WS-002": c.ws} {
				if f, _ := byID(findings, id); f.Status != want || want == StatusFail && !strings.Contains(f.Detail, c.names) {
					t.Errorf("%s, auth %v: %s = %s %q, want %s naming %q", c.name, auth, id, f.Status, f.Detail, want, c.names)
				}
			}
			if len(m.chatDecoded) != 0 {
				t.Errorf("%s, auth %v: a chat request that decodes was sent", c.name, auth)
			}
		}
	}

	// Without a session the chat is behind auth, which CSRF-002 says.
	s, _ := newKulaMock(true, true).serve(t, Options{})
	if f, _ := byID(runCSRFChecks(s), "CSRF-002"); f.Status != StatusPass || !strings.Contains(f.Detail, "The AI chat was not probed") {
		t.Errorf("CSRF-002 without a session = %s %q, want a PASS saying the chat was not probed", f.Status, f.Detail)
	}
}

// sameSiteTarget is Kula with origin validation off: /api/login issues the
// session cookie with sameSite, and /ws upgrades any Origin, with that
// session when auth is on.
func sameSiteTarget(t *testing.T, auth bool, sameSite http.SameSite) *httptest.Server {
	t.Helper()
	const token = "the-session"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/login":
			http.SetCookie(w, &http.Cookie{Name: "kula_session", Value: token, Path: "/", HttpOnly: true, SameSite: sameSite})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"logged in","csrf_token":"csrf"}`))
		case "/ws":
			if cookie, err := r.Cookie("kula_session"); auth && (err != nil || cookie.Value != token) {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			_ = conn.Close()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

// TestCrossOriginUpgradeJudgedByTheSessionCookie: with origin validation off,
// what another site can do with /ws depends on auth and on whether a browser
// sends the session cookie cross-site.
func TestCrossOriginUpgradeJudgedByTheSessionCookie(t *testing.T) {
	cases := []struct {
		name        string
		auth        bool
		sameSite    http.SameSite
		status      Status
		sev         Severity
		expectation string
	}{
		{"auth off", false, http.SameSiteStrictMode, StatusFail, SevHigh, ""},
		{"SameSite=None", true, http.SameSiteNoneMode, StatusFail, SevHigh, ""},
		{"no SameSite", true, http.SameSiteDefaultMode, StatusFail, SevHigh, ""},
		{"SameSite=Strict", true, http.SameSiteStrictMode, StatusWarn, SevMedium, "origin-validation"},
		{"SameSite=Lax", true, http.SameSiteLaxMode, StatusWarn, SevMedium, "origin-validation"},
	}
	for _, c := range cases {
		ts := sameSiteTarget(t, c.auth, c.sameSite)
		s, err := NewScanner(Options{Target: ts.URL, Username: "admin", Password: "secret", Timeout: 5 * time.Second,
			Expect: []string{"origin-validation"}})
		if err != nil {
			t.Fatal(err)
		}
		s.authEnabled = c.auth
		findings := runWSChecks(s)
		f, _ := byID(findings, "WS-002")
		if f.Status != c.status || f.Severity != c.sev || f.Expectation != c.expectation {
			t.Errorf("%s: WS-002 = %s %s, expectation %q (%q); want %s %s, expectation %q",
				c.name, f.Status, f.Severity, f.Expectation, f.Detail, c.status, c.sev, c.expectation)
		}
		wantStatus(t, findings, "WS-000", StatusPass)
		if c.auth {
			wantStatus(t, findings, "WS-001", StatusPass)
		}
		// -expect origin-validation fails the WARN, as it does CSRF-001.
		s.applyExpectations(findings)
		if f, _ := byID(findings, "WS-002"); f.Status != StatusFail {
			t.Errorf("%s: WS-002 under -expect origin-validation = %s, want FAIL", c.name, f.Status)
		}
	}
}
