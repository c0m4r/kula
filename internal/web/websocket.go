package web

import (
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// wsSessionRecheckInterval is how often an established WebSocket re-validates
// the session that opened it. Authentication is otherwise checked exactly once,
// at the upgrade, so without this a socket opened moments before a session's
// absolute deadline would keep streaming metrics for as long as it stayed
// connected — the connection would outlive the very ceiling
// session_max_lifetime advertises. It is a var so tests can shorten it.
var wsSessionRecheckInterval = 30 * time.Second

type wsClient struct {
	conn   *websocket.Conn
	sendCh chan []byte
	paused bool
	mu     sync.Mutex

	// closed reports whether sendCh has been closed. It is guarded by the
	// hub's mutex, not by mu: the hub owns sendCh's lifetime so that the close
	// and the removal from the clients map happen under one lock, out of reach
	// of a concurrent broadcast. See wsHub.run.
	closed bool
}

// newUpgrader builds a websocket.Upgrader whose CheckOrigin closure reads
// the server's security configuration. Defaults preserve the original
// strict host-match behavior; OriginValidation=false disables the check
// entirely; AllowedOrigins entries are accepted in addition to same-host.
func (s *Server) newUpgrader() websocket.Upgrader {
	return websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		// Refused handshakes answer in JSON like every other API error, with
		// the version header gorilla's default error path sends.
		Error: func(w http.ResponseWriter, _ *http.Request, status int, _ error) {
			w.Header().Set("Sec-Websocket-Version", "13")
			jsonError(w, http.StatusText(status), status)
		},
		CheckOrigin: func(r *http.Request) bool {
			if !s.cfg.Security.OriginValidation {
				return true
			}

			origin := r.Header.Get("Origin")
			if origin == "" {
				// Explicitly allow non-browser clients (like CLI tools) which omit the Origin
				// header. Browsers always send an Origin header for WebSocket connections.
				return true
			}

			// Parse the Origin header securely using net/url to prevent crafted origin bypasses.
			u, err := url.ParseRequestURI(origin)
			if err != nil {
				log.Printf("WebSocket upgrade blocked: invalid Origin header format (%v)", err)
				return false
			}

			// The request's own origin: prevents Cross-Site WebSocket
			// Hijacking (CSWSH), from an http:// page of the same host too
			// when the stream is asked for over HTTPS.
			if sameOrigin(u, r, s.cfg.TrustProxy) {
				return true
			}

			// Accept origins explicitly allow-listed for cross-origin access.
			originScheme := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
			for _, allowed := range s.cfg.Security.AllowedOrigins {
				if strings.EqualFold(originScheme, allowed) {
					return true
				}
			}

			if strings.EqualFold(u.Host, r.Host) {
				// The host is the request's; only the scheme is not.
				log.Printf("WebSocket upgrade blocked: Origin (%s) is not https, and the request came over HTTPS", origin)
				return false
			}
			log.Printf("WebSocket upgrade blocked: Origin (%s) does not match Host (%s) and is not in allowed_origins", u.Host, r.Host)
			return false
		},
	}
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	s.serveWebSocket(w, r, s.hub, func() []byte {
		sample := s.collector.Latest()
		if sample == nil {
			return nil
		}
		data, err := json.Marshal(sample)
		if err != nil {
			return nil // BroadcastSample logs it
		}
		return data
	})
}

// serveWebSocket upgrades r and sends the client what hub broadcasts, after
// what latest returns then (nothing for nil).
func (s *Server) serveWebSocket(w http.ResponseWriter, r *http.Request, hub *wsHub, latest func() []byte) {
	ip := getClientIP(r, s.cfg.TrustProxy)

	// Remember which session authorized this upgrade. AuthMiddleware has already
	// validated it; we keep the token so the write pump can keep checking it for
	// as long as the socket lives. An empty token when auth is enabled cannot
	// happen through the middleware, and would fail the first re-check anyway.
	var sessionToken string
	if s.cfg.Auth.Enabled {
		sessionToken = s.auth.authenticatedSessionToken(r)
	}

	s.wsMu.Lock()
	if s.wsCount >= s.cfg.MaxWebsocketConns {
		s.wsMu.Unlock()
		log.Printf("WebSocket upgrade rejected: global limit reached (%d)", s.cfg.MaxWebsocketConns)
		jsonError(w, "global connection limit reached", http.StatusTooManyRequests)
		return
	}
	if s.wsIPCounts[ip] >= s.cfg.MaxWebsocketConnsPerIP {
		s.wsMu.Unlock()
		log.Printf("WebSocket upgrade rejected: IP limit reached for %s (%d)", ip, s.cfg.MaxWebsocketConnsPerIP)
		jsonError(w, "per-IP connection limit reached", http.StatusTooManyRequests)
		return
	}
	s.wsCount++
	s.wsIPCounts[ip]++
	s.wsMu.Unlock()

	upg := s.newUpgrader()
	upg.EnableCompression = s.cfg.EnableCompression

	// Origin is validated by newUpgrader()'s CheckOrigin (Host + allowed_origins), which semgrep can't follow from here.
	// nosemgrep: websocket-missing-origin-check
	conn, err := upg.Upgrade(w, r, nil)
	if err != nil {
		s.wsMu.Lock()
		if s.wsCount > 0 {
			s.wsCount--
		}
		if s.wsIPCounts[ip] > 0 {
			s.wsIPCounts[ip]--
		}
		if s.wsIPCounts[ip] == 0 {
			delete(s.wsIPCounts, ip)
		}
		s.wsMu.Unlock()
		log.Printf("WebSocket upgrade error: %v", err)
		return
	}

	conn.SetReadLimit(4096) // Limit incoming JSON commands to prevent memory exhaustion

	client := &wsClient{
		conn:   conn,
		sendCh: make(chan []byte, 64),
	}

	var unregOnce sync.Once
	unregister := func() {
		unregOnce.Do(func() {
			s.wsMu.Lock()
			if s.wsCount > 0 {
				s.wsCount--
			}
			if s.wsIPCounts[ip] > 0 {
				s.wsIPCounts[ip]--
			}
			if s.wsIPCounts[ip] == 0 {
				delete(s.wsIPCounts, ip)
			}
			s.wsMu.Unlock()
			// Hand the client to the hub and let it close sendCh; closing it
			// here would race a broadcast that is still iterating the clients
			// map. The write pump below still learns of the close through the
			// `!ok` receive, just via the hub.
			select {
			case hub.unregCh <- client:
			case <-hub.done:
			}
		})
	}

	select {
	case hub.regCh <- client:
	case <-hub.done: // the write pump below sees it too, and ends the connection
	}
	defer func() {
		unregister()
		_ = conn.Close()
	}()

	// Send initial current data, under the same write deadline as every
	// later write: a client that never reads must not hold the handler.
	if data := latest(); data != nil {
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
			return
		}
	}

	// Read pump (for pause/resume commands)
	go func() {
		// Set an initial read deadline
		_ = conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		conn.SetPongHandler(func(string) error {
			_ = conn.SetReadDeadline(time.Now().Add(60 * time.Second))
			return nil
		})

		for {
			var cmd struct {
				Action string `json:"action"`
			}
			err := conn.ReadJSON(&cmd)
			if err != nil {
				if isUnexpectedWebSocketClose(err) {
					log.Printf("WebSocket read unexpected error: %v", err)
				}
				unregister()
				return
			}

			client.mu.Lock()
			switch cmd.Action {
			case "pause":
				client.paused = true
			case "resume":
				client.paused = false
			}
			client.mu.Unlock()
		}
	}()

	// Write pump
	ticker := time.NewTicker(50 * time.Second) // Must be less than read deadline
	defer ticker.Stop()

	// A nil channel blocks forever, so with auth disabled the session case below
	// simply never fires.
	var sessionCheck <-chan time.Time
	if s.cfg.Auth.Enabled {
		sessionTicker := time.NewTicker(wsSessionRecheckInterval)
		defer sessionTicker.Stop()
		sessionCheck = sessionTicker.C
	}

	for {
		select {
		case <-hub.done:
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			_ = conn.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseGoingAway, "stream ended"))
			return
		case data, ok := <-client.sendCh:
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if !ok {
				// The hub closed the channel
				_ = conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}

			if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
				// A failed write means the client has gone or stopped reading,
				// and the connection ends either way. Like the read failures
				// isUnexpectedWebSocketClose leaves quiet, that is the client's
				// doing, so it is logged only at debug level. (The error does
				// not say which: with compression, gorilla reports both as a
				// flate stream error.)
				if s.cfg.Logging.Enabled && s.cfg.Logging.Level == "debug" {
					log.Printf("WebSocket write error: %v", err)
				}
				return
			}
		case <-ticker.C:
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-sessionCheck:
			// Expired, revoked, or past its absolute lifetime: stop streaming and
			// hang up. Returning runs the deferred unregister and Close.
			if !s.auth.ValidateSession(sessionToken) {
				_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				_ = conn.WriteMessage(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "session expired"))
				return
			}
		}
	}
}

// isUnexpectedWebSocketClose distinguishes application failures from the
// ordinary ways a browser or this server can end a connection. In particular,
// calling WebSocket.close() without a code produces CloseNoStatusReceived
// (1005), while session expiry echoes the server's ClosePolicyViolation (1008).
//
// Non-close read failures intentionally remain quiet: malformed commands,
// transport resets, and read timeouts already disconnect the client and are
// peer-controlled, so logging them would provide a trivial log-flood path.
func isUnexpectedWebSocketClose(err error) bool {
	return websocket.IsUnexpectedCloseError(err,
		websocket.CloseNormalClosure,
		websocket.CloseGoingAway,
		websocket.CloseNoStatusReceived,
		websocket.CloseAbnormalClosure,
		websocket.ClosePolicyViolation,
	)
}
