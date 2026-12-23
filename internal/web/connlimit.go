package web

import (
	"log"
	"math"
	"net"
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

// connRefusalLogEvery is the least time between two log lines about refused
// connections: a client alone decides how many there are.
const connRefusalLogEvery = time.Minute

// connLimiter counts the open connections of all listeners of a Server, in
// all and by client, as loginClientKey tells clients apart.
type connLimiter struct {
	total     int
	perClient int // 0: clients are not told apart

	mu       sync.Mutex
	open     int
	byClient map[string]int
	logged   time.Time
}

func newConnLimiter(cfg config.WebConfig) *connLimiter {
	// Bounded, so that a huge setting does not overflow into no connections.
	l := &connLimiter{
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
			log.Printf("Warning: connections from %s are refused: it has %d open, the most one address may. web.max_websocket_conns_per_ip raises the limit.", client, l.perClient)
		}
		return false
	case l.open >= l.total:
		if l.logRefusal() {
			log.Printf("Warning: connections are refused: %d are open, the most Kula holds. web.max_websocket_conns raises the limit.", l.total)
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
	if !l.logged.IsZero() && now.Sub(l.logged) < connRefusalLogEvery {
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
		client := ""
		if addr, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
			client = loginClientKey(addr.AddrPort().Addr().String())
		}
		if l.limits.admit(client) {
			return &limitedConn{Conn: conn, release: func() { l.limits.release(client) }}, nil
		}
		_ = conn.Close()
	}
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
