package web

import (
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"kula/internal/config"
)

// The limit on open connections.
//
// A connection costs Kula memory before it has sent anything, about 20 KB over
// plain HTTP and 40 KB over HTTPS, and is held until a timeout ends it. Without
// a limit one client that only opened connections had Kula killed at the
// MemoryMax of the systemd unit within seconds, without a login.

const (
	// maxConns is how many connections Kula holds open at once, beyond those
	// web.max_websocket_conns allows for WebSockets.
	maxConns = 1024
	// maxConnsPerClient is how many of them one client may have, beyond those
	// web.max_websocket_conns_per_ip allows. A browser opens about six.
	maxConnsPerClient = 128
)

// What one connection can have Kula hold of a request that never ends, or of
// a body no handler reads. Go's defaults are 1 MB for each: a thousand
// connections, which the limits above allow, are then past the MemoryMax of
// the systemd unit.
const (
	// maxHeaderBytes is the most of a request's headers Kula reads. A
	// browser sends about 1 KB, plus every cookie of the host name, whatever
	// service on it set them; nginx takes 32 KB too. In memory, 32 KB of many
	// small headers are up to 440 KB, so that twice as much on each of the
	// connections above would be close to that MemoryMax.
	maxHeaderBytes = 32 << 10
	// http2MaxFrame is the largest HTTP/2 frame Kula takes, the least the
	// protocol allows. The memory for a frame is set aside once its header is
	// read, whatever follows, and maxHeaderBytes does not apply to it.
	http2MaxFrame = 16 << 10
	// http2MaxBody is how much of its request bodies an HTTP/2 connection
	// may send ahead of the handlers. The largest body Kula reads is 32 KB.
	http2MaxBody = 64 << 10
	// http2WriteStall is how long an HTTP/2 connection may take no byte of
	// what Kula writes before it is closed. WriteTimeout does not end its
	// requests then: it resets a stream, and the reset waits behind the write
	// that is stuck.
	http2WriteStall = 30 * time.Second
)

// connRefusalLogEvery is the least time between two log lines about refused
// connections: a client alone decides how many there are.
const connRefusalLogEvery = time.Minute

// connLimiter counts the open connections of all listeners of a Server, in
// all and by client, as loginClientKey tells clients apart. A second one
// counts the requests in progress (limitRequests), and a third the answers
// that are compressed (gzipMiddleware).
type connLimiter struct {
	what, state string // what is counted, for the log: "connections" that are "open"; "" is not logged
	total       int
	perClient   int // 0: clients are not told apart

	mu       sync.Mutex
	open     int
	byClient map[string]int
	logged   time.Time
}

func newConnLimiter(cfg config.WebConfig) *connLimiter {
	// Bounded, so that a huge setting does not overflow into no connections.
	l := &connLimiter{
		what:      "connections",
		state:     "open",
		total:     maxConns + min(cfg.MaxWebsocketConns, math.MaxInt32),
		perClient: maxConnsPerClient + min(cfg.MaxWebsocketConnsPerIP, math.MaxInt32),
		byClient:  make(map[string]int),
	}
	if cfg.TrustProxy {
		// Every connection is the proxy's: whose request it carries is known
		// only once it is read.
		l.perClient = 0
	}
	return l
}

// admit counts a new connection of client, or reports that it is one too
// many. client is "" where a connection has no address, on a Unix socket.
func (l *connLimiter) admit(client string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	perClient := l.perClient > 0 && client != ""
	switch {
	case perClient && l.byClient[client] >= l.perClient:
		if l.logRefusal() {
			log.Printf("Warning: %s from %s are refused: it has %d %s, the most one address may. web.max_websocket_conns_per_ip raises the limit.", l.what, client, l.perClient, l.state)
		}
		return false
	case l.open >= l.total:
		if l.logRefusal() {
			log.Printf("Warning: %s are refused: %d are %s, the most Kula holds. web.max_websocket_conns raises the limit.", l.what, l.total, l.state)
		}
		return false
	}
	l.open++
	if perClient {
		l.byClient[client]++
	}
	return true
}

// logRefusal reports whether a refusal is to be logged now. l.mu is held.
func (l *connLimiter) logRefusal() bool {
	now := time.Now()
	if l.what == "" || !l.logged.IsZero() && now.Sub(l.logged) < connRefusalLogEvery {
		return false
	}
	l.logged = now
	return true
}

// release takes back a connection admit counted.
func (l *connLimiter) release(client string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.open--
	if l.byClient[client]--; l.byClient[client] <= 0 {
		delete(l.byClient, client)
	}
}

// limitedListener is a listener whose connections a connLimiter counts from
// the moment they are accepted. One too many is closed at once. Leaving it in
// the kernel's queue instead would hold up every client behind it.
type limitedListener struct {
	net.Listener
	limits *connLimiter
}

func (l limitedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		client := connClient(conn.RemoteAddr().String())
		if l.limits.admit(client) {
			return &limitedConn{Conn: conn, release: func() { l.limits.release(client) }}, nil
		}
		_ = conn.Close()
	}
}

// connClient returns the client a connection from addr counts for, or ""
// where a connection has no address, on a Unix socket.
func connClient(addr string) string {
	peer, err := netip.ParseAddrPort(addr)
	if err != nil {
		return ""
	}
	return loginClientKey(peer.Addr().String())
}

// limitedConn is a connection that gives its place back when it is closed.
type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// CloseWrite is what net/http ends a connection with when it answers before
// it has read the whole request. Without it, the client could lose the answer
// to a reset.
func (c *limitedConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}

// The limit on requests in progress.
//
// Over HTTP/1.1 a connection carries one request at a time, so the limit on
// connections is one on requests too. An HTTP/2 connection carries
// http2MaxStreams, and a request whose answer the client does not take stays
// in progress until WriteTimeout, with all that its handler holds: the page
// it rendered, the JSON it encoded. One address that took no answers had Kula
// killed at the MemoryMax of the systemd unit from 14 connections, without a
// login.
//
// A request is counted until its answer is with the client's socket, not only
// while its handler runs. net/http sends the end of an answer, up to 4 KB,
// after that, and an answer that short as a whole, and keeps the request
// meanwhile: about 14 KB and its headers, which are up to 75 KB in memory
// where maxHeaderBytes of them, as HTTP/2 counts, are many small ones.

// newRequestLimiter returns the limiter of the requests in progress. They
// are as many as the connections newConnLimiter allows, so a client is
// allowed over HTTP/2 what it is allowed over HTTP/1.1, and the WebSockets of
// web.max_websocket_conns, each a request that lasts, have their places.
func newRequestLimiter(cfg config.WebConfig) *connLimiter {
	l := newConnLimiter(cfg)
	l.what, l.state = "requests", "in progress"
	return l
}

// limitRequests has next answer the requests limits admits. One too many is
// ended at once: over HTTP/1.1 with a 503, over HTTP/2 with a reset of its
// stream, since an answer, even one without a body, would have net/http keep
// the request until the client's socket takes it, and nothing count it. It is
// the outermost handler: a request counts before anything is made for it.
func limitRequests(limits *connLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client := connClient(r.RemoteAddr)
		if !limits.admit(client) {
			if r.ProtoMajor == 2 {
				panic(http.ErrAbortHandler) // resets the stream, and is not logged
			}
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer limits.release(client)
		next.ServeHTTP(w, r)
		if r.ProtoMajor == 2 {
			// Returns once the client has taken the answer, or WriteTimeout or
			// the end of the connection has ended it: all but the empty frame
			// that ends the stream.
			_ = http.NewResponseController(w).Flush()
		}
	})
}
