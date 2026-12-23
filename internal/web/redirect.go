package web

import (
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"kula/internal/config"
)

// The HTTPS listener's answer to plain HTTP (web.tls.redirect_http).
//
// A browser that follows an old http:// link to the HTTPS port would get an
// error. Its request is told from a TLS handshake by its first byte, and
// answered with a redirect to the same URL over https, on the same port. The
// request was sent in the clear whatever the answer, and the answer carries
// nothing of Kula's. A program is treated otherwise: one that sends
// credentials, or anything but a GET or HEAD, is refused, so that it fails
// and is fixed instead of sending them in the clear at every request and
// being redirected each time.

// tlsHandshakeRecord is the first byte of every TLS connection: the type of
// the record that carries the ClientHello. No HTTP request starts with it.
const tlsHandshakeRecord = 0x16

// firstByteTimeout is how long a connection may take to send its first byte
// before it is closed. A variable so that tests need not wait for it.
var firstByteTimeout = 10 * time.Second

// splitListener takes the connections of a TCP listener apart by their first
// byte: Accept returns those that begin a TLS handshake, for tls.NewListener
// to wrap, and plain returns the rest, for the redirect server.
//
// The first byte is read on a goroutine of each connection's own, never in
// Accept: one silent client must not hold up the others.
type splitListener struct {
	net.Listener
	tls   chan net.Conn
	plain chan net.Conn
	wait  time.Duration // firstByteTimeout as it was when the listener was made

	done chan struct{} // closed when the listener stops accepting
	err  error         // why it stopped; set before done is closed

	// plainClosed is closed when the plain side is: the redirect server
	// stops on its own, before or after the listener does, and connections
	// that are not TLS are then dropped.
	plainClosed chan struct{}
	closePlain  sync.Once
}

func newSplitListener(ln net.Listener) *splitListener {
	l := &splitListener{
		Listener:    ln,
		tls:         make(chan net.Conn),
		plain:       make(chan net.Conn),
		wait:        firstByteTimeout,
		done:        make(chan struct{}),
		plainClosed: make(chan struct{}),
	}
	go l.accept()
	return l
}

// accept hands each connection to a goroutine that reads its first byte,
// until the listener is closed. Any other error (out of file descriptors, a
// connection reset before it was accepted) passes: it waits and goes on, as
// net/http's own accept loop does.
func (l *splitListener) accept() {
	defer close(l.done)
	var delay time.Duration
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				l.err = err
				return
			}
			if delay == 0 {
				// Once for a run of failures, as net/http logs its own.
				log.Printf("Warning: accepting a connection on %s: %v; retrying", l.Addr(), err)
			}
			if delay *= 2; delay < 5*time.Millisecond {
				delay = 5 * time.Millisecond
			} else if delay > time.Second {
				delay = time.Second
			}
			time.Sleep(delay)
			continue
		}
		delay = 0
		go l.sort(conn)
	}
}

// sort reads a connection's first byte and passes the connection on, with
// that byte put back, to the side it belongs to.
func (l *splitListener) sort(conn net.Conn) {
	c := &firstByteConn{Conn: conn}
	_ = conn.SetReadDeadline(time.Now().Add(l.wait))
	if _, err := io.ReadFull(conn, c.first[:]); err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	if c.first[0] == tlsHandshakeRecord {
		select {
		case l.tls <- c:
		case <-l.done:
			_ = conn.Close()
		}
		return
	}
	select {
	case l.plain <- c:
	case <-l.plainClosed:
		_ = conn.Close()
	case <-l.done:
		_ = conn.Close()
	}
}

// Accept returns the next connection that began a TLS handshake.
func (l *splitListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.tls:
		return conn, nil
	case <-l.done:
		return nil, l.err
	}
}

// plainListener is the other side of a splitListener: the connections that
// did not begin a TLS handshake. Closing it leaves the TCP listener, and its
// TLS side, as they are. It must still end Accept: http.Server.Close waits
// for the loop that calls it.
type plainListener struct{ l *splitListener }

func (p plainListener) Accept() (net.Conn, error) {
	select {
	case conn := <-p.l.plain:
		return conn, nil
	case <-p.l.plainClosed:
		return nil, net.ErrClosed
	case <-p.l.done:
		return nil, p.l.err
	}
}

func (p plainListener) Close() error {
	p.l.closePlain.Do(func() { close(p.l.plainClosed) })
	return nil
}

func (p plainListener) Addr() net.Addr { return p.l.Addr() }

// firstByteConn is a connection whose first byte was read to sort it, and is
// read again by whoever serves it.
type firstByteConn struct {
	net.Conn
	first [1]byte
	once  sync.Once
}

func (c *firstByteConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return c.Conn.Read(p)
	}
	n := 0
	c.once.Do(func() {
		p[0] = c.first[0]
		n = 1
	})
	if n == 1 {
		return 1, nil
	}
	return c.Conn.Read(p)
}

// newRedirectServer returns the server of the plain side: one request to a
// connection, small and quick, logged as [HTTP] in the access log.
func newRedirectServer(cfg config.WebConfig) *http.Server {
	// A proxy in front of web.tls speaks TLS to it: a plain request comes
	// from whoever its address says, whatever X-Forwarded-For it carries.
	cfg.TrustProxy = false
	srv := &http.Server{
		Handler:           loggingMiddleware(cfg, "HTTP", http.HandlerFunc(redirectToHTTPS)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		MaxHeaderBytes:    8 << 10,
		// net/http answers "OPTIONS *" with a 200 of its own otherwise.
		DisableGeneralOptionsHandler: true,
		// What it cannot parse is somebody's noise on the port.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	srv.SetKeepAlivesEnabled(false)
	return srv
}

// plainHTTPRefusal is what a plain request gets that is not redirected: the
// words net/http itself answers one with on a TLS listener.
const plainHTTPRefusal = "Client sent an HTTP request to an HTTPS server."

// redirectToHTTPS answers a plain HTTP request: a redirect to the same host,
// port, path and query over https for a GET or HEAD without credentials, and
// a 400 for anything else. The redirect is temporary, so that a browser asks
// again, and finds plain HTTP back should web.tls be turned off.
func redirectToHTTPS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Connection", "close")
	target := r.URL.RequestURI()
	switch {
	case r.Method != http.MethodGet && r.Method != http.MethodHead,
		// A program that sends a secret in the clear must fail, not be
		// sent on to do so again at its next request.
		r.Header.Get("Authorization") != "",
		// A request to a proxy names another server.
		r.URL.Host != "", len(target) == 0 || target[0] != '/',
		!redirectableHost(r.Host):
		http.Error(w, plainHTTPRefusal, http.StatusBadRequest)
		return
	}
	w.Header().Set("Location", "https://"+r.Host+target)
	w.WriteHeader(http.StatusTemporaryRedirect)
}

// redirectableHost reports whether host, a request's Host header, can be put
// into a redirect: a host name or address, with or without a port, and
// nothing else.
func redirectableHost(host string) bool {
	if host == "" || len(host) > 261 {
		return false
	}
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '-', r == '_', r == ':', r == '[', r == ']':
		default:
			return false
		}
	}
	return true
}
