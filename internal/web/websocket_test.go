package web

import (
	"bytes"
	"errors"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"kula/internal/collector"
	"kula/internal/config"
)

func TestUnexpectedWebSocketClose(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		unexpected bool
	}{
		{name: "normal closure", err: &websocket.CloseError{Code: websocket.CloseNormalClosure}},
		{name: "going away", err: &websocket.CloseError{Code: websocket.CloseGoingAway}},
		{name: "no status", err: &websocket.CloseError{Code: websocket.CloseNoStatusReceived}},
		{name: "abnormal closure", err: &websocket.CloseError{Code: websocket.CloseAbnormalClosure}},
		{name: "policy violation", err: &websocket.CloseError{Code: websocket.ClosePolicyViolation}},
		{name: "protocol error", err: &websocket.CloseError{Code: websocket.CloseProtocolError}, unexpected: true},
		{name: "non-close error", err: errors.New("read failed")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isUnexpectedWebSocketClose(tt.err); got != tt.unexpected {
				t.Fatalf("isUnexpectedWebSocketClose() = %v, want %v", got, tt.unexpected)
			}
		})
	}
}

func TestWebSocketConnectionLimits(t *testing.T) {
	cfg := config.WebConfig{
		MaxWebsocketConns:      3,
		MaxWebsocketConnsPerIP: 2,
	}
	c := collector.New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	s := NewServer(cfg, config.GlobalConfig{}, c, nil, t.TempDir(), config.OllamaConfig{})

	// Start hub to process registration/unregistration
	go s.hub.run()
	server := httptest.NewServer(http.HandlerFunc(s.handleWebSocket))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")

	dialer := websocket.Dialer{}

	// Helper to open a connection
	openConn := func() (*websocket.Conn, *http.Response, error) {
		return dialer.Dial(wsURL, nil)
	}

	// 1. Open 2 connections from same IP (should succeed)
	c1, _, err := openConn()
	if err != nil {
		t.Fatalf("Failed to open first connection: %v", err)
	}
	defer func() { _ = c1.Close() }()

	c2, _, err := openConn()
	if err != nil {
		t.Fatalf("Failed to open second connection: %v", err)
	}
	defer func() { _ = c2.Close() }()

	// 2. Open 3rd connection from same IP (should fail due to per-IP limit)
	_, resp, err := openConn()
	if err == nil {
		t.Fatal("Expected third connection to fail due to per-IP limit, but it succeeded")
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("Expected status 429, got %d", resp.StatusCode)
	}

	// 3. Close one connection and try again (should succeed)
	_ = c1.Close()
	// Wait a bit for the unregister logic to run (hub is async but counts are sync in unregister func)
	// Actually unregister is called in defer in handleWebSocket which runs when the pumps exit.
	// Since we closed c1, the pumps should exit soon.
	// Let's force a bit of delay or check in a loop.

	retryCount := 0
	var c3 *websocket.Conn
	for retryCount < 10 {
		c3, _, err = openConn()
		if err == nil {
			break
		}
		retryCount++
		// Wait for goroutines to clean up
		// Small sleep is usually enough for local tests
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("Failed to open connection after closing one: %v", err)
	}
	defer func() { _ = c3.Close() }()

	// 4. Test global limit
	// Current connections: c2, c3 (Total: 2, Limit: 3)
	// We need another IP to bypass per-IP limit or just increase IP limit for this test.
	s.wsMu.Lock()
	s.cfg.MaxWebsocketConnsPerIP = 10
	s.wsMu.Unlock()

	c4, _, err := openConn()
	if err != nil {
		t.Fatalf("Failed to open fourth connection: %v", err)
	}
	defer func() { _ = c4.Close() }()

	// 5. Next one should fail global limit (Total: 3, Limit: 3)
	_, resp, err = openConn()
	if err == nil {
		t.Fatal("Expected fifth connection to fail due to global limit, but it succeeded")
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("Expected status 429, got %d", resp.StatusCode)
	}
}

// TestHubHasClientsAndBroadcast covers the zero-client broadcast skip used by
// BroadcastSample: a fresh hub reports no clients (so the per-tick JSON marshal
// is skipped), and once a client is registered hasClients() flips to true and
// broadcast still delivers the payload — connected clients are unaffected.
func TestHubHasClientsAndBroadcast(t *testing.T) {
	h := newWSHub()
	if h.hasClients() {
		t.Fatal("fresh hub should report no clients")
	}

	c := &wsClient{sendCh: make(chan []byte, 1)}
	h.mu.Lock()
	h.clients[c] = true
	h.mu.Unlock()

	if !h.hasClients() {
		t.Fatal("hub should report a client after registration")
	}

	h.broadcast([]byte("payload"))
	select {
	case got := <-c.sendCh:
		if string(got) != "payload" {
			t.Fatalf("delivered %q, want %q", got, "payload")
		}
	default:
		t.Fatal("broadcast did not deliver to the registered client")
	}

	// A paused client must not receive broadcasts (unchanged behaviour).
	c.paused = true
	h.broadcast([]byte("second"))
	select {
	case got := <-c.sendCh:
		t.Fatalf("paused client unexpectedly received %q", got)
	default:
	}
}

// TestBroadcastSampleLogsUnencodableSamples verifies that a sample which
// cannot be encoded is not dropped in silence: the live views of every client
// stop, so it is logged, but once when it starts and once when it ends rather
// than on every collection tick.
func TestBroadcastSampleLogsUnencodableSamples(t *testing.T) {
	s := &Server{hub: newWSHub()}
	c := &wsClient{sendCh: make(chan []byte, 4)}
	s.hub.mu.Lock()
	s.hub.clients[c] = true
	s.hub.mu.Unlock()

	var logs bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(orig)

	bad := &collector.Sample{}
	bad.CPU.Total.Usage = math.NaN()
	for range 3 {
		s.BroadcastSample(bad)
	}
	if n := strings.Count(logs.String(), "cannot be encoded"); n != 1 {
		t.Errorf("three unencodable samples logged %d times, want once:\n%s", n, logs.String())
	}
	if len(c.sendCh) != 0 {
		t.Errorf("an unencodable sample reached the client")
	}

	for range 2 {
		s.BroadcastSample(&collector.Sample{})
	}
	if n := strings.Count(logs.String(), "sent again"); n != 1 {
		t.Errorf("recovery logged %d times, want once:\n%s", n, logs.String())
	}
	if len(c.sendCh) != 2 {
		t.Errorf("%d samples delivered after recovery, want 2", len(c.sendCh))
	}
}

// waitForHub blocks until cond (evaluated under the hub read lock) holds, or
// fails the test. Hub state transitions are driven by run()'s goroutine, so
// tests observe them by polling rather than by direct handoff.
func waitForHub(t *testing.T, h *wsHub, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.RLock()
		ok := cond()
		h.mu.RUnlock()
		if ok {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestWebSocketSendsTheLatestSampleAndObeysPause drives the live stream as the
// dashboard does, through the whole handler chain with the access log on, whose
// response writer must let the upgrade through. The newest sample comes at once,
// not with the next collection, then every broadcast but those of a paused
// stream.
func TestWebSocketSendsTheLatestSampleAndObeysPause(t *testing.T) {
	c := collector.New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	latest := c.Collect()
	s := NewServer(config.WebConfig{
		UI:                     true,
		EnableCompression:      true,
		MaxWebsocketConns:      1,
		MaxWebsocketConnsPerIP: 1,
		Logging:                config.LogConfig{Enabled: true, Level: "access"},
	}, config.GlobalConfig{}, c, nil, t.TempDir(), config.OllamaConfig{})
	go s.hub.run()
	ts := httptest.NewServer(s.buildHandler())
	defer ts.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatalf("connecting to the live stream: %v", err)
	}
	defer func() { _ = conn.Close() }()

	receive := func(what string, want time.Time) {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var got collector.Sample
		if err := conn.ReadJSON(&got); err != nil {
			t.Fatalf("waiting for %s: %v", what, err)
		}
		if !got.Timestamp.Equal(want) {
			t.Fatalf("received the sample of %s, want %s (%s)", got.Timestamp, what, want)
		}
	}
	command := func(action string, paused bool) {
		t.Helper()
		if err := conn.WriteJSON(map[string]string{"action": action}); err != nil {
			t.Fatalf("sending %q: %v", action, err)
		}
		waitForHub(t, s.hub, "the client to "+action, func() bool {
			for client := range s.hub.clients {
				client.mu.Lock()
				defer client.mu.Unlock()
				return client.paused == paused
			}
			return false
		})
	}
	at := func(tick int) time.Time { return time.Unix(int64(1_800_000_000+tick), 0) }

	receive("the latest sample", latest.Timestamp)
	waitForHub(t, s.hub, "the client's registration", func() bool { return len(s.hub.clients) == 1 })
	s.BroadcastSample(&collector.Sample{Timestamp: at(1)})
	receive("the first broadcast", at(1))
	command("pause", true)
	s.BroadcastSample(&collector.Sample{Timestamp: at(2)})
	command("resume", false)
	s.BroadcastSample(&collector.Sample{Timestamp: at(3)})
	receive("the first broadcast after resuming", at(3))
}

// TestHubUnregisterDoesNotRaceBroadcast is a regression test for a panic where
// a disconnecting client closed its own sendCh while a broadcast was still
// iterating the clients map. unregCh is buffered and drained asynchronously, so
// the client was still in the map when the channel closed, and broadcast's
// `client.sendCh <- data` panicked with "send on closed channel" — a send on a
// closed channel panics rather than taking the select's default branch. Because
// BroadcastSample runs on the collection goroutine with no recover, that killed
// the whole daemon on any WebSocket disconnect that landed in the window.
//
// The hub now owns sendCh's lifetime and closes it under the same lock that
// removes the client, so the two can no longer overlap.
//
// It drives real connections through handleWebSocket rather than simulating the
// unregister inline, so it still fails if the close is moved back onto the
// connection goroutine. Connection limits are set well above the concurrency
// used here so the upgrade gate never trips: a run in which dials are being
// rejected is not exercising the disconnect path, so the dial count is asserted
// rather than ignored.
//
// The disconnects are ordinary ones, so at the default log level they must stay
// out of the log, however many of the server's writes they make fail.
func TestHubUnregisterDoesNotRaceBroadcast(t *testing.T) {
	const (
		dialers      = 16
		perDialer    = 10
		totalDials   = dialers * perDialer
		connLimit    = 64 // >> dialers, so no dial is ever rejected
		minSuccesses = totalDials / 2
	)

	cfg := config.WebConfig{
		MaxWebsocketConns:      connLimit,
		MaxWebsocketConnsPerIP: connLimit,
	}
	c := collector.New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	s := NewServer(cfg, config.GlobalConfig{}, c, nil, t.TempDir(), config.OllamaConfig{})

	go s.hub.run()
	server := httptest.NewServer(http.HandlerFunc(s.handleWebSocket))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")

	var logs bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(orig)

	// Broadcast continuously so a disconnect is likely to land while broadcast
	// holds the read lock and is iterating the clients map — the window the
	// panic lived in.
	stop := make(chan struct{})
	var pump sync.WaitGroup
	pump.Add(1)
	go func() {
		defer pump.Done()
		for {
			select {
			case <-stop:
				return
			default:
				s.hub.broadcast([]byte(`{"ts":0}`))
			}
		}
	}()

	var succeeded atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < dialers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perDialer; j++ {
				conn, _, err := (&websocket.Dialer{}).Dial(wsURL, nil)
				if err != nil {
					continue
				}
				succeeded.Add(1)
				_ = conn.Close()
			}
		}()
	}
	wg.Wait()

	close(stop)
	pump.Wait()
	log.SetOutput(orig) // handlers still exiting can no longer write to logs

	if n := succeeded.Load(); n < minSuccesses {
		t.Fatalf("only %d of %d dials connected; the disconnect path was not exercised", n, totalDials)
	}
	if got := logs.String(); strings.Contains(got, "WebSocket write error") ||
		strings.Contains(got, "WebSocket read unexpected error") {
		t.Fatalf("ordinary disconnects were logged at the default level:\n%s", got)
	}
}

// TestHubUnregisterClosesSendCh pins the ownership contract directly: handing a
// client to the hub on unregCh must close its sendCh, since the write pump in
// handleWebSocket relies on that `!ok` receive to exit.
func TestHubUnregisterClosesSendCh(t *testing.T) {
	h := newWSHub()
	go h.run()

	c := &wsClient{sendCh: make(chan []byte, 1)}
	h.regCh <- c
	waitForHub(t, h, "client registration", func() bool {
		_, ok := h.clients[c]
		return ok
	})

	h.unregCh <- c
	select {
	case _, ok := <-c.sendCh:
		if ok {
			t.Fatal("expected sendCh to be closed, got a value")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub did not close sendCh on unregister; the write pump would block forever")
	}
}

// TestHubUnregisterBeforeRegister covers the ordering the hub cannot control:
// regCh and unregCh are distinct buffered channels and select picks at random
// among ready cases, so an unregister may be handled before its register. The
// client must stay out of the map — re-adding one whose sendCh is already
// closed would hand the next broadcast a closed channel to send on.
func TestHubUnregisterBeforeRegister(t *testing.T) {
	h := newWSHub()
	c := &wsClient{sendCh: make(chan []byte, 1)}

	// Step 1: queue the unregister with nothing else pending, then start the
	// hub. unregCh is the only ready case, so the tombstone is set before any
	// register is seen — the inverted order is forced, not hoped for.
	h.unregCh <- c
	go h.run()
	waitForHub(t, h, "unregister to close sendCh", func() bool { return c.closed })

	// Step 2: the late register, followed by a barrier client on the same
	// channel. Channels are FIFO, so once the barrier is in the map the hub has
	// necessarily already processed c's registration — and must have ignored it.
	barrier := &wsClient{sendCh: make(chan []byte, 1)}
	h.regCh <- c
	h.regCh <- barrier
	waitForHub(t, h, "barrier registration", func() bool {
		_, ok := h.clients[barrier]
		return ok
	})

	h.mu.RLock()
	_, resurrected := h.clients[c]
	h.mu.RUnlock()
	if resurrected {
		t.Fatal("hub re-added a client that was already unregistered; a broadcast would send on its closed channel")
	}

	// And the broadcast that would have panicked is a no-op for c.
	h.broadcast([]byte("sample"))
	select {
	case _, ok := <-c.sendCh:
		if ok {
			t.Fatal("unregistered client received a broadcast")
		}
	default:
		t.Fatal("sendCh should be closed")
	}
}
