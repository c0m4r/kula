package web

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kula/internal/collector"
	"kula/internal/config"
	"kula/internal/i18n"
	"kula/internal/storage"
	"kula/internal/sysinfo"
)

//go:embed static
var staticFS embed.FS

type Server struct {
	cfg             config.WebConfig
	global          config.GlobalConfig
	gameScoreURL    string
	gameScoreOrigin string
	collector       *collector.Collector
	systemInfo      *sysinfo.Provider
	store           *storage.Store
	auth            *AuthManager
	hub             *wsHub
	httpSrv         *http.Server
	redirectSrv     *http.Server // answers plain HTTP on the HTTPS port; nil without web.tls.redirect_http
	storageDir      string
	templates       *template.Template
	sriHashes       map[string]string
	etags           map[string]string // validator of each served static file by embedded path
	assets          map[string][]byte // the static files as they are served, by embedded path; see readStatic
	gzipped         map[string][]byte // their gzip, with web.enable_compression; see gzippedStatic
	ollama          *ollamaClient
	ollamaLimiter   *chatRateLimiter
	ollamaMetaLim   *chatRateLimiter
	hosts           *hostPolicy       // nil: every Host is answered (see host_check.go)
	site            *Site             // what is served in place of Kula's dashboard and API; nil in Kula (see site.go)
	locales         map[string][]byte // a site's translations by language, Kula's among them

	// What Listen opened for Serve: the listeners, with web.tls each wrapped
	// to speak TLS only, the plain side of each for the redirect server, and
	// the scheme the log names them by.
	listeners, plain []net.Listener
	scheme           string
	certs            *certStore // the certificate web.tls presents; nil without it

	wsMu       sync.Mutex
	wsCount    int
	wsIPCounts map[string]int

	// broadcastFailing is set while samples cannot be encoded for the
	// WebSocket clients, so BroadcastSample logs the change, not every tick.
	broadcastFailing atomic.Bool

	// historySlots limits the history queries in progress; see
	// maxConcurrentHistory.
	historySlots *historyLimiter
}

func NewServer(cfg config.WebConfig, global config.GlobalConfig, c *collector.Collector, s *storage.Store, storageDir string, ollamaCfg config.OllamaConfig) *Server {
	gameScoreURL := global.GameScoreURL
	gameScoreOrigin, err := config.GameScoreURLOrigin(gameScoreURL)
	if err != nil {
		// Config loading rejects invalid values. Keep direct Server construction
		// from turning an invalid value into a CSP or browser fetch target.
		gameScoreURL = ""
		gameScoreOrigin = ""
	}
	// System Info reads sensors and batteries no more often than the
	// collector does (zero: the default reading interval).
	var sensorEvery, powerEvery time.Duration
	if c != nil {
		sensorEvery, powerEvery = c.ReadingIntervals()
	}

	srv := &Server{
		cfg:             cfg,
		global:          global,
		gameScoreURL:    gameScoreURL,
		gameScoreOrigin: gameScoreOrigin,
		collector:       c,
		systemInfo:      sysinfo.New(sensorEvery, powerEvery),
		store:           s,
		storageDir:      storageDir,
		auth:            NewAuthManager(cfg.Auth, storageDir, cfg.TrustProxy, cfg.Security),
		hub:             newWSHub(),
		sriHashes:       make(map[string]string),
		wsIPCounts:      make(map[string]int),
		ollama:          newOllamaClient(ollamaCfg),
		ollamaLimiter:   newChatRateLimiter(),
		ollamaMetaLim:   newMetaRateLimiter(),
		hosts:           newHostPolicy(cfg, machineHostname(), global.Hostname),
		historySlots:    newHistoryLimiter(),
		// Created here, not in Start: Shutdown runs on another goroutine and
		// may come first, and must then stop the server Start goes on to run.
		httpSrv: &http.Server{
			ReadTimeout:  30 * time.Second, // also the most a TLS handshake may take
			WriteTimeout: 60 * time.Second, // allow longer for /api/history large payloads
			IdleTimeout:  120 * time.Second,
			// What a request may take while it is read: connlimit.go.
			MaxHeaderBytes: maxHeaderBytes,
			// HTTP/2 is spoken behind web.tls only.
			HTTP2: &http.HTTP2Config{
				MaxConcurrentStreams:          http2MaxStreams,
				MaxReadFrameSize:              http2MaxFrame,
				MaxReceiveBufferPerConnection: http2MaxBody,
				MaxReceiveBufferPerStream:     http2MaxBody,
				WriteByteTimeout:              http2WriteStall,
			},
		},
	}
	srv.auth.basePath = cfg.BasePath
	if cfg.TLS.Enabled {
		// Every session is issued over HTTPS from here on: one restored from
		// before, whose cookie lacks Secure, is not kept.
		srv.auth.secureOnly = true
		debug := cfg.Logging.Enabled && cfg.Logging.Level == "debug"
		srv.httpSrv.ErrorLog = log.New(serverErrorLog{clients: debug}, "", 0)
		if cfg.TLS.RedirectHTTP {
			srv.redirectSrv = newRedirectServer(cfg)
		}
	}
	if cfg.UI {
		srv.assets = servedStatic(cfg.MinifyAssets)
		if cfg.EnableCompression {
			srv.gzipped = gzippedStatic(cfg.MinifyAssets)
		}
	}
	srv.initializeTemplates()
	srv.calculateSRIs()
	srv.etags = srv.staticETags()
	return srv
}

// BroadcastSample sends a new sample to all WebSocket clients.
//
// When no clients are connected — the common case for a server whose
// dashboard is closed — the per-tick JSON marshal is skipped entirely, so an
// unwatched instance does zero serialization work each second. A client that
// connects later receives the current sample from collector.Latest() during
// the WebSocket upgrade, so nothing is lost.
//
// A sample encoding/json refuses (a NaN or infinity in it) reaches no client,
// and their live views stop while history keeps filling. That is logged when
// it starts and when it ends, as it tends to last for many ticks.
func (s *Server) BroadcastSample(sample *collector.Sample) {
	if !s.hub.hasClients() {
		return
	}
	data, err := json.Marshal(sample)
	if err != nil {
		if !s.broadcastFailing.Swap(true) {
			log.Printf("WebSocket broadcast: samples are not sent, they cannot be encoded: %v", err)
		}
		return
	}
	if s.broadcastFailing.Swap(false) {
		log.Printf("WebSocket broadcast: samples are sent again")
	}
	s.hub.broadcast(data)
}

// statusResponseWriter captures the HTTP status code for logging.
type statusResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusResponseWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// Flush implements the http.Flusher interface for SSE support.
func (w *statusResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.NewResponseController traverse the middleware chain (e.g. to set write deadlines).
func (w *statusResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack exposes the underlying http.Hijacker to allow WebSockets to upgrade the connection.
func (w *statusResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("underlying response writer does not support hijacking")
	}
	return h.Hijack()
}

// loggingMiddleware emits one access-log line per request when logging is
// enabled. tag groups requests by source ("API" for the JSON/WebSocket
// endpoints, "WEB" for served UI content) so the two streams stay
// distinguishable in the logs.
func loggingMiddleware(cfg config.WebConfig, tag string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !cfg.Logging.Enabled {
			next.ServeHTTP(w, r)
			return
		}

		start := time.Now()
		sw := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(sw, r)

		duration := time.Since(start)
		clientIP := getClientIP(r, cfg.TrustProxy)

		// The escaped path, not r.URL.Path: decoding turns %0a into a newline,
		// which would let a request forge log lines. Header values (and so
		// X-Forwarded-For) cannot carry control characters past net/http.
		log.Printf("[%s] %s %s %s %d %v", tag, clientIP, r.Method, r.URL.EscapedPath(), sw.status, duration)
	})
}

// gzipWriters recycles compressors: each holds close to 1 MB of deflate
// state, too much to allocate per request.
var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

// maxCompressing is how many answers are compressed at once, and
// maxCompressingPerClient how many of them are one client's. An answer keeps
// its compressor until it is sent, which a client that takes no byte of it
// has last until WriteTimeout: without a share of its own, one client could
// have everybody's answers go out uncompressed. One answer more goes out as it
// is, which every client reads too. The dashboard's files need no compressor
// (gzippedStatic), only its page and what the API answers.
const (
	maxCompressing          = 16
	maxCompressingPerClient = 4
)

// newCompressorLimiter returns the limiter of the answers compressed at once.
func newCompressorLimiter(cfg config.WebConfig) *connLimiter {
	l := &connLimiter{total: maxCompressing, perClient: maxCompressingPerClient, byClient: make(map[string]int)}
	if cfg.TrustProxy {
		l.perClient = 0 // every request is the proxy's: see newConnLimiter
	}
	return l
}

// compressedFormat reports whether the file at path is of a format that is
// compressed already. WOFF2 is Brotli inside; gzip would save next to nothing.
func compressedFormat(path string) bool {
	return strings.HasSuffix(path, ".woff2")
}

// acceptsGzip reports whether the client of r reads a gzip body.
func acceptsGzip(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

// gzipResponseWriter compresses the body, when its first header is written
// and limits has a place free for client. The compressor itself is taken from
// the pool on the first body byte (or flush).
type gzipResponseWriter struct {
	http.ResponseWriter
	limits      *connLimiter
	client      string
	gz          *gzip.Writer
	wroteHeader bool
	encoding    bool // the body is compressed, and a place in limits is held
}

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	header := w.Header()
	// A 304 or 204 carries no body, so there is nothing to encode and no
	// gzip framing may follow it. A handler that named an encoding sends a
	// body it encoded itself, as handleStatic does.
	if status != http.StatusNotModified && status != http.StatusNoContent && header.Get("Content-Encoding") == "" && w.limits.admit(w.client) {
		w.encoding = true
		header.Set("Content-Encoding", "gzip")
		header.Del("Content-Length")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *gzipResponseWriter) compressor() *gzip.Writer {
	if w.gz == nil {
		w.gz = gzipWriters.Get().(*gzip.Writer)
		w.gz.Reset(w.ResponseWriter)
	}
	return w.gz
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !w.encoding {
		return w.ResponseWriter.Write(b) // after a 304 or 204 net/http refuses it: ErrBodyNotAllowed
	}
	return w.compressor().Write(b)
}

// Unwrap lets http.NewResponseController traverse the middleware chain (e.g. to set write deadlines).
func (w *gzipResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush implements the http.Flusher interface to support streaming inside compressed responses.
func (w *gzipResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.encoding {
		_ = w.compressor().Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// finish ends the gzip stream once the handler returns. A response whose
// header promised gzip but that wrote nothing still needs a valid (empty)
// stream; one that sent no header at all simply goes out unencoded.
func (w *gzipResponseWriter) finish() {
	if !w.encoding {
		return
	}
	gz := w.compressor()
	_ = gz.Close()
	gz.Reset(io.Discard) // drop the reference to this response
	gzipWriters.Put(gz)
	w.gz = nil
	w.limits.release(w.client)
}

// gzipMiddleware wraps the whole chain, outside the base-path mount, so it
// matches routes on the path below basePath.
func gzipMiddleware(next http.Handler, basePath string, limits *connLimiter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if streamsChat(strings.TrimPrefix(r.URL.Path, basePath)) ||
			compressedFormat(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// The encoding depends on Accept-Encoding, so caches must key on it. A
		// static file's does whatever the request asks for: see handleStatic.
		w.Header().Add("Vary", "Accept-Encoding")
		if !acceptsGzip(r) ||
			strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") ||
			r.Header.Get("Accept") == "text/event-stream" {
			next.ServeHTTP(w, r)
			return
		}

		gzw := &gzipResponseWriter{ResponseWriter: w, limits: limits, client: connClient(r.RemoteAddr)}
		defer gzw.finish()
		next.ServeHTTP(gzw, r)
	})
}

// jsonError writes a properly marshalled JSON error response, preventing injection
// from special characters (quotes, backslashes, newlines) in error strings.
func jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	b, _ := json.Marshal(map[string]string{"error": msg})
	// Writes JSON (not text/html); the XSS rule doesn't apply.
	// nosemgrep: no-direct-write-to-responsewriter
	_, _ = w.Write(b)
}

// methodNotAllowed answers a JSON 405 naming the methods the route serves.
func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
}

// readOnly serves h for GET and HEAD (net/http sends no body for HEAD) and
// answers any other method with a JSON 405. It sits behind CORS, auth and CSRF:
// a CORS preflight from an allowed origin is answered before it gets here, and
// a request those layers refuse keeps their answer.
func readOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			methodNotAllowed(w, "GET, HEAD")
			return
		}
		h(w, r)
	}
}

// writeJSON answers with v encoded as JSON. encoding/json refuses some values
// (a NaN or infinity in a sample) and then writes nothing, which used to go out
// as an empty 200 the dashboard could not parse; such a failure is logged and
// answered with a JSON 500 instead.
//
// A write that fails is the client's doing, and is not logged: it went away,
// or it sent a HEAD over HTTP/2, whose response ends at its headers, so that
// a body past net/http's 4 KiB buffer fails there every time. Logged, either
// was a line anyone who reaches the port could add with each request.
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	body := &startedWriter{Writer: w}
	if err := json.NewEncoder(body).Encode(v); err != nil && !body.started {
		log.Printf("JSON encode error: %v", err)
		jsonError(w, "internal server error", http.StatusInternalServerError)
	}
}

// startedWriter notes whether anything was written through it.
type startedWriter struct {
	io.Writer
	started bool
}

func (w *startedWriter) Write(b []byte) (int, error) {
	w.started = true
	return w.Writer.Write(b)
}

type contextKey string

const nonceKey contextKey = "csp_nonce"

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		// Nonce for CloudFlare's JS challenge. Generated unconditionally
		// because templates read it from the context even when security
		// response headers are disabled.
		nonce := base64.StdEncoding.EncodeToString(b)
		ctx := context.WithValue(r.Context(), nonceKey, nonce)

		if s.cfg.Security.Headers {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if s.cfg.Security.FrameProtection {
				w.Header().Set("X-Frame-Options", "DENY")
			}
			w.Header().Set("Content-Security-Policy", s.contentSecurityPolicy(nonce, ""))
			w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
			w.Header().Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")
			if s.sendsHSTS(r) {
				w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			}
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// sendsHSTS reports whether the response to r carries
// Strict-Transport-Security. On Kula's own HTTPS listener that is
// web.tls.hsts, off unless asked for: a browser that trusts the certificate
// then refuses plain HTTP for the host name, on every port and for its
// subdomains, for a year, which Kula must not decide for a host that may
// serve other things. Without web.tls, behind a proxy it is told to trust,
// the header follows X-Forwarded-Proto as it always did.
func (s *Server) sendsHSTS(r *http.Request) bool {
	if s.cfg.TLS.Enabled {
		return s.cfg.TLS.HSTS && r.TLS != nil
	}
	return requestIsHTTPS(r, s.cfg.TrustProxy)
}

// contentSecurityPolicy returns the policy for a response whose inline
// scripts carry nonce. connect, when set, is one more origin the page may
// connect to; only the game page, which posts its score, passes one.
func (s *Server) contentSecurityPolicy(nonce, connect string) string {
	// No 'unsafe-inline' for styles: the pages carry no style attributes or
	// <style> elements, and scripts style elements through the CSSOM
	// (element.style), which the policy allows. The Chromium fixtures fail on
	// any violation. base-uri and form-action do not fall back to
	// default-src: without them an injected <base> could move the nonce'd
	// scripts' relative URLs to another origin (a nonce admits a script from
	// any URL), and an injected form could submit off-site. The base_path
	// <base> is same-origin.
	csp := fmt.Sprintf("default-src 'self'; script-src 'self' 'nonce-%s'; style-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self';", nonce)
	if s.cfg.Security.FrameProtection {
		csp += " frame-ancestors 'none';"
	}
	if connect != "" {
		csp += fmt.Sprintf(" connect-src 'self' %s;", connect)
	}
	return csp
}

// isAllowedOrigin reports whether origin (an exact "scheme://host[:port]"
// string from the Origin header) is listed in Security.AllowedOrigins.
func (s *Server) isAllowedOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	for _, allowed := range s.cfg.Security.AllowedOrigins {
		if strings.EqualFold(origin, allowed) {
			return true
		}
	}
	return false
}

// corsMiddleware emits CORS response headers when the request Origin
// matches one of Security.AllowedOrigins, and short-circuits OPTIONS
// preflight requests with 204. When AllowedOrigins is empty it is a
// passthrough.
func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.cfg.Security.AllowedOrigins) > 0 {
			// Always emit Vary: Origin so shared caches do not serve a
			// response with CORS headers (cached for an allowed origin) to
			// a request from a different origin.
			w.Header().Add("Vary", "Origin")
			origin := r.Header.Get("Origin")
			if s.isAllowedOrigin(origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-CSRF-Token, Authorization")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			}
			if r.Method == http.MethodOptions && origin != "" {
				if s.isAllowedOrigin(origin) {
					w.WriteHeader(http.StatusNoContent)
				} else {
					w.WriteHeader(http.StatusForbidden)
				}
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// cookiePath returns the Path attribute for session cookies. When a base
// path is configured the cookie is scoped to it; otherwise it falls back to
// "/" so behavior is identical to pre-base-path versions.
func cookiePath(basePath string) string {
	if basePath == "" {
		return "/"
	}
	return basePath + "/"
}

// mountWithBasePath wraps inner so that all requests must arrive under the
// given basePath. The prefix is stripped before inner sees the request, so
// the inner handlers keep seeing root-relative paths. A bare prefix (no
// trailing slash) is redirected to basePath+"/". When basePath is empty,
// inner is returned unchanged.
func mountWithBasePath(inner http.Handler, basePath string) http.Handler {
	if basePath == "" {
		return inner
	}
	outer := http.NewServeMux()
	outer.HandleFunc(basePath, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, basePath+"/", http.StatusMovedPermanently)
	})
	outer.Handle(basePath+"/", http.StripPrefix(basePath, inner))
	return outer
}

// sessionCookieSameSite returns the SameSite mode and Secure flag to use
// for session-related cookies. When AllowedOrigins is non-empty, browsers
// will only attach cookies on cross-origin requests if SameSite=None and
// Secure are both set, so we force them. Otherwise we use the default
// SameSite=Strict and derive Secure from the TLS/proxy state of the request.
func (s *Server) sessionCookieSameSite(r *http.Request) (http.SameSite, bool) {
	if len(s.cfg.Security.AllowedOrigins) > 0 {
		return http.SameSiteNoneMode, true
	}
	return http.SameSiteStrictMode, requestIsHTTPS(r, s.cfg.TrustProxy)
}

// noStore marks a response as not to be kept by a browser or proxy cache: API
// responses are live and session-bound. A handler may still set its own policy.
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// buildHandler assembles the complete HTTP handler chain: the route mux, the
// optional base-path mount, the security-header middleware, and optional gzip.
// It performs no I/O and starts no goroutines, so tests can drive the exact
// production middleware stack (logging → CORS → auth → CSRF → handlers, wrapped
// by security headers and gzip) through httptest without binding a socket.
// Listen composes the same chain by calling this after wiring up its goroutines.
func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()

	// API routes
	apiMux := http.NewServeMux()
	// Read-only routes answer other methods with a JSON 405; system-info
	// checks the method itself, after its own 404, and login, logout and the
	// chat accept only POST.
	apiMux.HandleFunc("/api/current", readOnly(s.handleCurrent))
	apiMux.HandleFunc("/api/system-info", s.handleSystemInfo)
	apiMux.HandleFunc("/api/history", readOnly(s.handleHistory))
	apiMux.HandleFunc("/api/config", readOnly(s.handleConfig))
	apiMux.HandleFunc("/api/login", s.handleLogin)
	apiMux.HandleFunc("/api/logout", s.handleLogout)
	apiMux.HandleFunc("/api/auth/status", readOnly(s.handleAuthStatus))
	apiMux.HandleFunc("/api/i18n", readOnly(s.handleI18n))
	apiMux.HandleFunc("/api/ollama/chat", s.handleOllamaChat)
	apiMux.HandleFunc("/api/ollama/models", readOnly(s.handleOllamaModels))
	apiMux.HandleFunc("/api/ollama/context", readOnly(s.handleOllamaContext))
	apiMux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		jsonError(w, "not found", http.StatusNotFound)
	})

	// apiMux behind CSRF protection.
	csrfAPI := s.auth.CSRFMiddleware(noStore(apiMux))

	// logged is the outside of every API route. The access log comes first:
	// a request that CORS, auth or CSRF refuses is logged with its status,
	// like one a handler answers. Inside them, as it was, a sign-in refused
	// for its Origin left no line. CORS comes next, so that an OPTIONS
	// preflight is answered before auth and CSRF refuse it.
	logged := func(h http.Handler) http.Handler {
		return loggingMiddleware(s.cfg, "API", s.corsMiddleware(h))
	}

	if s.site != nil {
		s.siteRoutes(mux, logged)
	} else if s.cfg.UI {
		mux.Handle("/api/login", logged(csrfAPI))
		mux.Handle("/api/logout", logged(csrfAPI))
		mux.Handle("/api/auth/status", logged(csrfAPI))
		mux.Handle("/api/", logged(s.auth.AuthMiddleware(csrfAPI)))
		// /ws has its own handler behind the same layers.
		mux.Handle("/ws", logged(s.auth.AuthMiddleware(s.auth.CSRFMiddleware(http.HandlerFunc(s.handleWebSocket)))))

		// Served UI content (templated HTML and static assets) is logged
		// under the "WEB" tag so access logs cover the browser-facing
		// surface, not just the API.
		logWeb := func(h http.HandlerFunc) http.Handler {
			return loggingMiddleware(s.cfg, "WEB", h)
		}

		// Templated HTML files
		mux.Handle("/", logWeb(s.handleIndex))
		mux.Handle("/index.html", logWeb(s.handleIndex))
		if s.global.EasterEgg {
			mux.Handle("/game.html", logWeb(s.handleGame))
			mux.Handle("/game.css", logWeb(s.handleStatic))
			mux.Handle("/game.js", logWeb(s.handleStatic))
		}

		// Static assets handler
		mux.Handle("/js/", logWeb(s.handleStatic))
		mux.Handle("/fonts/", logWeb(s.handleStatic))
		mux.Handle("/style.css", logWeb(s.handleStatic))
		mux.Handle("/kula.svg", logWeb(s.handleStatic))
		mux.Handle("/favicon.ico", logWeb(s.handleStatic))

		log.Printf("Web UI and API enabled")
	} else {
		log.Printf("Web UI and API disabled")
	}

	if s.cfg.PrometheusMetrics.Enabled {
		mux.Handle("/metrics", loggingMiddleware(s.cfg, "API", http.HandlerFunc(s.handleMetrics)))
		metricsPath := s.cfg.BasePath + "/metrics"
		if s.cfg.PrometheusMetrics.Token != "" {
			log.Printf("Prometheus metrics enabled at %s with bearer token authentication", metricsPath)
		} else {
			log.Printf("Prometheus metrics enabled at %s without authentication", metricsPath)
		}
	}

	// Apply request logging to liveness endpoints when enabled
	if s.cfg.Logging.Enabled {
		mux.Handle("/health", loggingMiddleware(s.cfg, "API", http.HandlerFunc(s.handleHealth)))
		mux.Handle("/status", loggingMiddleware(s.cfg, "API", http.HandlerFunc(s.handleHealth)))
	} else {
		// Fallback registrations when logging is disabled
		mux.HandleFunc("/health", s.handleHealth)
		mux.HandleFunc("/status", s.handleHealth)
	}

	routed := mountWithBasePath(hostCheckMiddleware(s.hosts, mux), s.cfg.BasePath)
	if s.cfg.BasePath != "" {
		log.Printf("Web routes mounted under base path %q", s.cfg.BasePath)
	}

	var handler = s.securityMiddleware(routed)
	if s.cfg.EnableCompression {
		handler = gzipMiddleware(handler, s.cfg.BasePath, newCompressorLimiter(s.cfg))
	}
	return limitRequests(newRequestLimiter(s.cfg), handler)
}

// Start opens the listeners and serves on them until Shutdown: Listen, then
// Serve.
func (s *Server) Start() error {
	if err := s.Listen(); err != nil {
		return err
	}
	return s.Serve()
}

// Listen does all of Start that can keep the web server from starting: it
// loads the sessions and the certificate of web.tls and opens the listeners,
// which Serve then serves. `kula serve` calls it before it collects or
// announces anything, so that an address in use or a certificate that cannot
// be presented ends the start there, with the store closed.
func (s *Server) Listen() error {
	if !s.cfg.Enabled {
		return nil
	}
	if err := s.auth.LoadSessions(); err != nil {
		log.Printf("Warning: failed to load sessions: %v", err)
	}
	if s.cfg.TrustProxy {
		log.Printf("Security Note: TrustProxy is enabled. Ensure Kula is behind a trusted reverse proxy that handles X-Forwarded-For.")
	} else if s.cfg.UnixSocket != "" && s.cfg.Auth.Enabled {
		// A Unix socket peer has no address: every client counts as one.
		log.Printf("Security Warning: unix_socket without trust_proxy: every client shares one login rate limit, so a few wrong passwords from anyone lock everyone out. Set web.trust_proxy and have the proxy set X-Forwarded-For.")
	}

	if len(s.cfg.Security.AllowedOrigins) > 0 {
		log.Printf("Security Note: web.security.allowed_origins is set (%d origin(s)); session cookies will be issued with SameSite=None; Secure.", len(s.cfg.Security.AllowedOrigins))
		if !s.cfg.TrustProxy && !s.cfg.TLS.Enabled {
			log.Printf("Security Warning: allowed_origins requires HTTPS for cross-origin auth. Without web.tls or trust_proxy, browsers will reject SameSite=None;Secure cookies and cross-origin login will silently fail.")
		}
		if !s.cfg.Security.OriginValidation && !s.cfg.Auth.Enabled {
			log.Printf("Security Warning: allowed_origins is set, origin_validation is disabled, and auth is disabled. The API has no CSRF protection and will accept state-changing requests from any cross-origin page the browser loads.")
		}
		if !s.cfg.Security.OriginValidation && s.cfg.Auth.Enabled {
			log.Printf("Security Warning: allowed_origins is set and origin_validation is disabled. Session cookies are SameSite=None and the WebSocket accepts any Origin, so any site a signed-in user visits can open /ws with their session and read live metrics.")
		}
	}

	if s.hosts != nil && s.hosts.allRoutes {
		log.Printf("Host check: auth is disabled, so only IP addresses, local names and web.security.allowed_hosts are answered (DNS rebinding protection)")
	} else if s.hosts != nil {
		log.Printf("Host check: /metrics has no bearer token, so it answers only IP addresses, local names and web.security.allowed_hosts (DNS rebinding protection)")
	} else if !s.cfg.Auth.Enabled && s.cfg.UnixSocket == "" {
		log.Printf("Security Warning: web.security.allowed_hosts is \"*\" and auth is disabled. Any website a visitor opens can rebind its name to this server and read the dashboard and API.")
	}

	go s.hub.run()

	s.httpSrv.Handler = s.buildHandler()

	// With web.tls on, Kula serves HTTPS or does not start: a certificate
	// that cannot be loaded never leaves the port answering in the clear.
	var certs *certStore
	if s.cfg.TLS.Enabled {
		if s.cfg.UnixSocket != "" {
			return errors.New("web.tls applies to the TCP listener, not to web.unix_socket")
		}
		var err error
		if certs, err = s.openCertStore(); err != nil {
			return err
		}
	}

	listeners, err := s.createListeners()
	if err != nil {
		return err
	}
	// With trust_proxy, HTTPS is the proxy's part.
	if s.cfg.Auth.Enabled && certs == nil && !s.cfg.TrustProxy && slices.ContainsFunc(listeners, reachableFromOtherHosts) {
		log.Printf("Security Warning: auth is enabled without HTTPS, so passwords and session cookies cross the network readable. Turn on web.tls, or set web.listen to 127.0.0.1 and web.trust_proxy behind a proxy that serves HTTPS.")
	}
	// Below TLS and the split of the plain side: a connection counts from the
	// moment it is accepted, whatever it sends, or nothing.
	limits := newConnLimiter(s.cfg)
	for i, ln := range listeners {
		listeners[i] = limitedListener{Listener: ln, limits: limits}
	}
	s.scheme = "http"
	if certs != nil {
		s.scheme = "https"
		listeners, s.plain = tlsListeners(listeners, newTLSConfig(certs), s.redirectSrv != nil)
		leaf := certs.leaf()
		log.Printf("TLS 1.3 only, with the certificate %s", describeCertificate(leaf))
		if warning := certs.newDateWarning(time.Now()); warning != "" {
			advice := ""
			if certs.own != nil {
				// Not yet valid, that is: openCertStore has replaced one
				// that ends.
				advice = fmt.Sprintf(" Kula made it when this host's clock was ahead, or the clock is behind now. If the clock is right, delete %s and restart Kula, which makes a new one.", filepath.Dir(certs.certPath))
			}
			log.Printf("Security Warning: the TLS certificate %s%s", warning, advice)
		}
		for _, line := range certs.warnings("the TLS certificate") {
			log.Print(line)
		}
		if certs.own != nil {
			log.Printf("Security Note: web.tls names no certificate, so Kula presents one it made itself (%s), which names %s and not this host. Browsers warn about it: accept it only when they show the SHA-256 fingerprint %s. Set web.tls.cert and web.tls.key to present a certificate they trust.", certs.certPath, strings.Join(selfSignedNames, " and "), fingerprint(leaf))
		}
		if s.cfg.TLS.HSTS && s.cfg.Security.Headers {
			log.Printf("Security Note: web.tls.hsts is on: a browser that trusts the certificate uses HTTPS only for this host name, on every port, and for its subdomains, for a year.")
		} else if s.cfg.TLS.HSTS {
			log.Printf("Warning: web.tls.hsts is on, but Strict-Transport-Security is not sent: web.security.headers is off, which turns off every security header.")
		}
	}
	s.listeners, s.certs = listeners, certs

	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for now := range ticker.C {
			s.housekeep(now)
		}
	}()
	return nil
}

// housekeep drops what expired and looks at the certificate of web.tls. Listen
// has it done every five minutes, whether or not anyone connects.
func (s *Server) housekeep(now time.Time) {
	s.auth.CleanupSessions()
	if s.ollamaLimiter != nil {
		s.ollamaLimiter.purgeStale()
	}
	if s.ollamaMetaLim != nil {
		s.ollamaMetaLim.purgeStale()
	}
	if s.certs != nil {
		s.certs.check(now)
	}
}

// Serve serves on the listeners Listen opened, until Shutdown, and returns
// nil then. A server that Shutdown stopped first closes them and returns at
// once.
func (s *Server) Serve() error {
	if len(s.listeners) == 0 {
		return nil // the web server is disabled
	}
	for _, ln := range s.plain {
		go func(ln net.Listener) { _ = s.redirectSrv.Serve(ln) }(ln)
	}

	errCh := make(chan error, len(s.listeners))
	for _, ln := range s.listeners {
		if ln.Addr().Network() == "unix" {
			log.Printf("Web UI listening on unix:%s%s", ln.Addr(), s.cfg.BasePath)
		} else {
			log.Printf("Web UI listening on %s://%s%s", s.scheme, ln.Addr(), s.cfg.BasePath)
		}
		go func(ln net.Listener) {
			errCh <- s.httpSrv.Serve(ln)
		}(ln)
	}

	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// openCertStore returns the store of the certificate web.tls presents: the
// configured chain and key, or with neither, a self-signed certificate Kula
// makes and keeps in its storage directory.
func (s *Server) openCertStore() (*certStore, error) {
	t := s.cfg.TLS
	if t.Cert != "" || t.Key != "" {
		if t.Cert == "" || t.Key == "" {
			return nil, errors.New("web.tls needs web.tls.cert and web.tls.key, or neither")
		}
		return newCertStore(t.Cert, t.Key)
	}
	own := newSelfSigned(s.storageDir)
	made, err := own.ensure(time.Now())
	if err != nil {
		return nil, fmt.Errorf("web.tls: making a self-signed certificate in %s: %w", filepath.Dir(own.certPath), err)
	}
	if made != "" {
		log.Printf("Made a self-signed TLS certificate: %s", made)
	}
	certs, err := newCertStore(own.certPath, own.keyPath)
	if err != nil {
		return nil, err
	}
	certs.own = own
	return certs, nil
}

// reachableFromOtherHosts reports whether ln takes connections from other
// machines: it is neither a Unix socket nor bound to a loopback address.
func reachableFromOtherHosts(ln net.Listener) bool {
	addr, ok := ln.Addr().(*net.TCPAddr)
	return ok && !addr.IP.IsLoopback()
}

// createListeners resolves the configured Listen address into one or two
// net.Listeners according to the following rules. With web.tls on, Start
// wraps each of them to speak TLS only.
//
//   - UnixSocket set → single Unix listener at the configured path; no TCP
//   - ""             → dual-stack: one tcp4 on 0.0.0.0 + one tcp6 on [::]
//   - "[::]"         → single tcp6 listener (kernel decides v4/v6 based on net.ipv6.bindv6only)
//   - "0.0.0.0"      → single tcp4 listener (v4 only)
//   - "1.2.3.4"      → single tcp4 listener bound to that address
//   - "[::1]", "::1" → single tcp6 listener bound to that address
func (s *Server) createListeners() ([]net.Listener, error) {
	if s.cfg.UnixSocket != "" {
		ln, err := createUnixListener(s.cfg.UnixSocket, s.cfg.UnixSocketMode)
		if err != nil {
			return nil, err
		}
		return []net.Listener{ln}, nil
	}

	port := s.cfg.Port
	listen := s.cfg.Listen

	// Empty string: explicit dual-stack, one listener per family
	if listen == "" {
		ln4, err := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", port))
		if err != nil {
			return nil, fmt.Errorf("ipv4 listen: %w", err)
		}
		ln6, err := net.Listen("tcp6", fmt.Sprintf("[::]:%d", port))
		if err != nil {
			_ = ln4.Close()
			return nil, fmt.Errorf("ipv6 listen: %w", err)
		}
		return []net.Listener{ln4, ln6}, nil
	}

	// An IPv6 address is taken with its brackets, as "[::1]", or without
	// them: either way net.Listen gets "[::1]:port". Without them it used to
	// get "::1:port", which passed config loading and failed here.
	host := listen
	if len(host) > 1 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	// An IPv6 address listens on "tcp6", anything else on "tcp4".
	network := "tcp4"
	if net.ParseIP(host) != nil && net.ParseIP(host).To4() == nil {
		// Pure IPv6 address (no IPv4 representation)
		network = "tcp6"
	} else if host == "::" {
		network = "tcp6"
	}

	ln, err := net.Listen(network, addr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", addr, err)
	}
	return []net.Listener{ln}, nil
}

// createUnixListener creates a Unix-domain socket listener at the given path,
// removing any stale socket file from a previous run. If another process is
// actively listening at the path, it returns an error rather than overwriting.
// The mode string is parsed as octal (default "0660" when empty).
func createUnixListener(path, mode string) (net.Listener, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("unix_socket must be an absolute path, got %q", path)
	}
	// Past this length bind fails with a bare "invalid argument".
	if len(path) > maxUnixSocketPath {
		return nil, fmt.Errorf("unix_socket %s is %d bytes long, over the %d a Unix socket path can have", path, len(path), maxUnixSocketPath)
	}

	if err := removeStaleUnixSocket(path); err != nil {
		return nil, err
	}

	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("unix listen on %s: %w", path, err)
	}

	if mode == "" {
		mode = "0660"
	}
	m, err := strconv.ParseUint(mode, 8, 32)
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("invalid unix_socket_mode %q (expected octal like \"0660\"): %w", mode, err)
	}
	// Fail closed: a socket left at the mode the umask gave it may admit
	// clients unix_socket_mode was set to keep out. Closing the listener
	// removes the socket file.
	if err := chmodUnixSocket(path, os.FileMode(m)); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("setting unix_socket_mode %#o on %s: %w", m, path, err)
	}

	return ln, nil
}

// maxUnixSocketPath is the longest path a Unix socket can be bound at:
// sun_path holds 108 bytes, the last of them the terminating NUL.
const maxUnixSocketPath = 107

// chmodUnixSocket sets the socket file's mode; tests replace it to fail.
var chmodUnixSocket = os.Chmod

// removeStaleUnixSocket removes a leftover socket file from a previous run.
// It refuses to remove the file if another process is actively listening on
// it, or if the path exists but is not a socket.
func removeStaleUnixSocket(path string) error {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s exists but is not a Unix socket; refusing to overwrite", path)
	}
	// Detect a live listener by attempting to connect.
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = conn.Close()
		return fmt.Errorf("another process is already listening on %s", path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("removing stale socket %s: %w", path, err)
	}
	return nil
}

// Shutdown gracefully stops the web server.
func (s *Server) Shutdown(ctx context.Context) error {
	if err := s.auth.SaveSessions(); err != nil {
		log.Printf("Warning: failed to save sessions: %v", err)
	}

	if s.redirectSrv != nil {
		_ = s.redirectSrv.Close()
	}
	if s.httpSrv != nil {
		return s.httpSrv.Shutdown(ctx)
	}
	return nil
}

func (s *Server) handleCurrent(w http.ResponseWriter, r *http.Request) {
	sample := s.collector.Latest()
	if sample == nil {
		jsonError(w, "no data yet", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, sample)
}

// maxHistoryRange bounds every history query, from the API or the AI tool.
const maxHistoryRange = 31 * 24 * time.Hour

// validateHistoryRange refuses an inverted or over-long history range.
func validateHistoryRange(from, to time.Time) error {
	if to.Before(from) {
		return errors.New("time range inverted")
	}
	if to.Sub(from) > maxHistoryRange {
		return errors.New("time range too large; maximum is 31 days")
	}
	return nil
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	fromStr := r.URL.Query().Get("from")
	toStr := r.URL.Query().Get("to")
	sections, orderedSections, err := parseHistorySections(r.URL.Query().Get("sections"))
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	var from, to time.Time

	if toStr == "" {
		to = time.Now()
	} else {
		to, err = time.Parse(time.RFC3339, toStr)
		if err != nil {
			jsonError(w, "invalid 'to' time", http.StatusBadRequest)
			return
		}
	}

	if fromStr == "" {
		from = to.Add(-5 * time.Minute)
	} else {
		from, err = time.Parse(time.RFC3339, fromStr)
		if err != nil {
			jsonError(w, "invalid 'from' time", http.StatusBadRequest)
			return
		}
	}

	if err := validateHistoryRange(from, to); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	pointsStr := r.URL.Query().Get("points")
	points := 450
	if pointsStr != "" {
		_, _ = fmt.Sscanf(pointsStr, "%d", &points)
	}

	// Cap points to prevent resource exhaustion
	if points > 5000 {
		points = 5000
	}
	if points < 1 {
		points = 1
	}

	// An optional tier hint asks for the window from that tier when it holds
	// any of it (see storage.QueryRangeFromTier); the response names the tier
	// actually used.
	tierHint := -1
	if raw := r.URL.Query().Get("tier"); raw != "" {
		v, convErr := strconv.Atoi(raw)
		if convErr != nil || v < 0 {
			jsonError(w, "invalid 'tier'", http.StatusBadRequest)
			return
		}
		tierHint = v
	}

	// A slot is held until the response is sent: the result stays in memory
	// until then.
	release := s.historySlots.acquire(r.Context(), historyClientOf(r, s.cfg.TrustProxy))
	if release == nil {
		w.Header().Set("Retry-After", "2")
		jsonError(w, "too many history requests in progress", http.StatusServiceUnavailable)
		return
	}
	defer release()

	startLoad := time.Now()
	result, err := s.store.QueryRangeFromTier(from, to, points, tierHint)
	if err != nil {
		log.Printf("[API History] query error: %v", err)
		jsonError(w, "internal storage error", http.StatusInternalServerError)
		return
	}
	loadDuration := time.Since(startLoad)

	// level "perf": log DB fetch performance for /api/history
	// level "debug": also enables collector auto-discovery logging (see collector.debugf)
	if s.cfg.Logging.Enabled && (s.cfg.Logging.Level == "perf" || s.cfg.Logging.Level == "debug") {
		log.Printf("[API History] loaded %d samples from tier %d (resolution: %s) for window %s in %v", len(result.Samples), result.Tier, result.Resolution, to.Sub(from).Round(time.Second), loadDuration)
	}

	payload := any(result)
	if sections != nil {
		payload = selectHistorySections(result, sections, orderedSections)
	}

	writeHistoryJSON(w, payload)
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	hostname := s.global.Hostname
	if hostname == "" {
		hostname, _ = os.Hostname()
	}
	ranges := []storage.RetainedRange{}
	interval := time.Second
	if s.store != nil {
		ranges, interval = s.store.RetainedRanges()
	}
	// Bounds read from a tier file are in local time, but a rollup tier's
	// newest end, written during this run, is a window boundary computed in
	// UTC. All of them carry the local offset, as they did before 0.22.0.
	for i := range ranges {
		ranges[i].From = ranges[i].From.Local()
		ranges[i].To = ranges[i].To.Local()
	}

	info := map[string]interface{}{
		"history": map[string]interface{}{
			"collection_interval_ms": interval.Seconds() * 1000,
			"ranges":                 ranges,
		},
		"auth_enabled":        s.cfg.Auth.Enabled,
		"join_metrics":        s.cfg.JoinMetrics,
		"os":                  s.cfg.OS,
		"kernel":              s.cfg.Kernel,
		"arch":                s.cfg.Arch,
		"hostname":            hostname,
		"show_system_info":    s.global.ShowSystemInfo,
		"show_system_details": s.global.ShowSystemDetails,
		"show_version":        s.global.ShowVersion,
		"theme":               s.global.DefaultTheme,
		"aggregation":         s.cfg.DefaultAggregation,
		"graphs": map[string]interface{}{
			"cpu_temp": map[string]interface{}{
				"mode":  s.cfg.Graphs.CPUTemp.MaxMode,
				"value": s.cfg.Graphs.CPUTemp.MaxValue,
				"auto":  s.collector.DetectTjMax(),
			},
			"disk_temp": map[string]interface{}{
				"mode":  s.cfg.Graphs.DiskTemp.MaxMode,
				"value": s.cfg.Graphs.DiskTemp.MaxValue,
				"auto":  s.collector.DetectDiskTjMax(),
			},
			// GPUs have no detected limit: "auto" uses max_value.
			"gpu_temp": map[string]interface{}{
				"mode":  s.cfg.Graphs.GPUTemp.MaxMode,
				"value": s.cfg.Graphs.GPUTemp.MaxValue,
			},
			"network": map[string]interface{}{
				"mode":  s.cfg.Graphs.Network.MaxMode,
				"value": s.cfg.Graphs.Network.MaxValue,
				"auto":  s.collector.DetectLinkSpeed(),
			},
			"split": map[string]interface{}{
				"network":    s.cfg.Graphs.Split.Network,
				"disk_io":    s.cfg.Graphs.Split.DiskIo,
				"disk_space": s.cfg.Graphs.Split.DiskSpace,
				"disk_temp":  s.cfg.Graphs.Split.DiskTemp,
				"gpu":        s.cfg.Graphs.Split.Gpu,
			},
		},
		// Server-side defaults for the customization menu. The browser layers
		// its own localStorage overrides on top of these, so a visitor who
		// never opened the menu follows whatever the operator configured.
		"appearance": map[string]interface{}{
			"sticky_topbar": s.cfg.Appearance.StickyTopbar,
			"gauges":        s.cfg.Appearance.Gauges,
		},
		"accessibility": map[string]interface{}{
			"high_contrast":   s.cfg.Accessibility.HighContrast,
			"reduce_motion":   s.cfg.Accessibility.ReduceMotion,
			"text_size":       s.cfg.Accessibility.TextSize,
			"underline_links": s.cfg.Accessibility.UnderlineLinks,
			"focus_outline":   s.cfg.Accessibility.FocusOutline,
			"text_size_range": map[string]interface{}{
				"min":  config.MinTextSize,
				"max":  config.MaxTextSize,
				"step": config.TextSizeStep,
			},
		},
		"lang": map[string]interface{}{
			"default": s.cfg.Lang.Default,
			"force":   s.cfg.Lang.Force,
		},
	}

	info["ollama_enabled"] = s.ollama != nil && s.ollama.cfg.Enabled
	if s.ollama != nil && s.ollama.cfg.Enabled {
		info["ollama_model"] = s.ollama.cfg.Model
	}

	// Expose custom metric configs so the frontend knows units and maxima
	if customCfg := s.collector.CustomConfig(); len(customCfg) > 0 {
		cm := make(map[string]interface{}, len(customCfg))
		for group, metrics := range customCfg {
			var mList []map[string]interface{}
			for _, m := range metrics {
				mList = append(mList, map[string]interface{}{
					"name": m.Name,
					"unit": m.Unit,
					"max":  m.Max,
				})
			}
			cm[group] = mList
		}
		info["custom_metrics"] = cm
	}

	if s.global.ShowVersion {
		info["version"] = s.cfg.Version
	}
	writeJSON(w, info)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	// Without auth there is nothing to log in to. Refusing here also keeps the
	// endpoint from minting sessions that would outlive a later switch to auth.
	if !s.cfg.Auth.Enabled {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}

	// Both limiters count the client as loginClientKey does: an IPv6 /64 is one.
	client := loginClientKey(getClientIP(r, s.cfg.TrustProxy))

	if !s.auth.Limiter.Allow(client) {
		jsonError(w, "too many requests", http.StatusTooManyRequests)
		return
	}

	var creds struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := json.NewDecoder(r.Body).Decode(&creds); err != nil {
		jsonError(w, "invalid request", http.StatusBadRequest)
		return
	}

	userKey := userLimiterKey(creds.Username, client)
	if !s.auth.UserLimiter.Allow(userKey) {
		jsonError(w, "too many requests", http.StatusTooManyRequests)
		return
	}

	release, ok := s.auth.acquireHashSlot(r.Context())
	if !ok {
		// No password was checked, so the attempt does not count: an
		// operator retrying through a hashing flood is not locked out.
		s.auth.Limiter.Refund(client)
		s.auth.UserLimiter.Refund(userKey)
		w.Header().Set("Retry-After", "1")
		jsonError(w, "server busy", http.StatusServiceUnavailable)
		return
	}
	// Deferred, so a panic while hashing (recovered by net/http) cannot keep
	// the slot: a few of them would refuse every login as busy until restart.
	valid := func() bool {
		defer release()
		return s.auth.ValidateCredentials(creds.Username, creds.Password)
	}()
	if !valid {
		jsonError(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	sameSite, secure := s.sessionCookieSameSite(r)
	token, err := s.auth.CreateSessionFor(creds.Username, secure)
	if err != nil {
		jsonError(w, "internal server error", http.StatusInternalServerError)
		return
	}

	// Secure is set conditionally (above) so kula also works over plain HTTP on a LAN; not a hardcoded false.
	// nosemgrep: cookie-missing-secure
	http.SetCookie(w, &http.Cookie{
		Name:     s.auth.sessionCookieName(r),
		Value:    token,
		Path:     cookiePath(s.cfg.BasePath),
		HttpOnly: true,
		Secure:   secure,
		MaxAge:   int(s.cfg.Auth.SessionTimeout.Seconds()),
		SameSite: sameSite,
	})

	csrfToken := s.auth.GetCSRFToken(token)

	writeJSON(w, map[string]string{
		"status":     "logged in",
		"csrf_token": csrfToken,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}

	// Revoke every session the request presents: the cookie a browser sends
	// and the bearer token an API client sends.
	for _, token := range s.auth.sessionCookies(r) {
		s.auth.RevokeSession(token)
	}
	if token := bearerToken(r); token != "" {
		s.auth.RevokeSession(token)
	}

	// Delete the cookie on the client side
	sameSite, secure := s.sessionCookieSameSite(r)
	// Secure is set conditionally (above) so kula also works over plain HTTP on a LAN; not a hardcoded false.
	// nosemgrep: cookie-missing-secure
	http.SetCookie(w, &http.Cookie{
		Name:     s.auth.sessionCookieName(r),
		Value:    "",
		Path:     cookiePath(s.cfg.BasePath),
		HttpOnly: true,
		Secure:   secure,
		MaxAge:   -1,
		SameSite: sameSite,
	})

	writeJSON(w, map[string]string{"status": "logged out"})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	status := map[string]interface{}{
		"auth_required": s.cfg.Auth.Enabled,
		"authenticated": false,
	}

	if !s.cfg.Auth.Enabled {
		status["authenticated"] = true
	} else if token := s.auth.authenticatedSessionToken(r); token != "" {
		status["authenticated"] = true
		status["csrf_token"] = s.auth.GetCSRFToken(token)
	}

	writeJSON(w, status)
}

func (s *Server) handleI18n(w http.ResponseWriter, r *http.Request) {
	lang := r.URL.Query().Get("lang")
	if lang == "" {
		lang = "en"
	}

	// Validate against the known set of supported languages.
	valid := false
	for _, l := range i18n.SupportedLangs {
		if lang == l {
			valid = true
			break
		}
	}
	if !valid {
		jsonError(w, "invalid language", http.StatusBadRequest)
		return
	}

	data, err := s.locale(lang)
	if err != nil {
		// Fallback to English if language not found
		if lang != "en" {
			data, err = s.locale("en")
		}
		if err != nil {
			jsonError(w, "translation not found", http.StatusNotFound)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	// Serves a raw i18n locale JSON blob (not text/html); the XSS rule doesn't apply.
	// nosemgrep: no-direct-write-to-responsewriter
	_, _ = w.Write(data)
}

// wsHub manages WebSocket connections
type wsHub struct {
	mu      sync.RWMutex
	clients map[*wsClient]bool
	regCh   chan *wsClient
	unregCh chan *wsClient
	// done, once closed, ends run and the connection of every client. Kula's
	// own stream lasts as long as the process and never closes it.
	done chan struct{}
}

func newWSHub() *wsHub {
	return &wsHub{
		clients: make(map[*wsClient]bool),
		regCh:   make(chan *wsClient, 16),
		unregCh: make(chan *wsClient, 16),
		done:    make(chan struct{}),
	}
}

func (h *wsHub) run() {
	for {
		select {
		case <-h.done:
			return
		case client := <-h.regCh:
			h.mu.Lock()
			// Never resurrect a client that has already been unregistered.
			// regCh and unregCh are distinct buffered channels and select
			// picks at random among ready cases, so an unregister can be
			// processed before the matching register. Re-adding a client whose
			// sendCh is closed would hand broadcast a closed channel to send on.
			if !client.closed {
				h.clients[client] = true
			}
			h.mu.Unlock()
		case client := <-h.unregCh:
			h.mu.Lock()
			// The hub owns sendCh's lifetime. Closing it here, under the same
			// lock that removes the client from the map, guarantees no
			// broadcast can be mid-iteration holding a reference to it.
			// Closing it on the connection goroutine instead raced broadcast's
			// `client.sendCh <- data` and panicked with "send on closed
			// channel" — a send on a closed channel panics, it does not fall
			// through to the select's default branch.
			delete(h.clients, client)
			if !client.closed {
				client.closed = true
				close(client.sendCh)
			}
			h.mu.Unlock()
		}
	}
}

// hasClients reports whether any WebSocket clients are currently connected.
func (h *wsHub) hasClients() bool {
	h.mu.RLock()
	n := len(h.clients)
	h.mu.RUnlock()
	return n > 0
}

func (h *wsHub) broadcast(data []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	for client := range h.clients {
		client.mu.Lock()
		paused := client.paused
		client.mu.Unlock()
		if !paused {
			select {
			case client.sendCh <- data:
			default:
				// Client too slow, skip
			}
		}
	}
}

func (s *Server) initializeTemplates() {
	var err error
	s.templates = template.New("base").Funcs(template.FuncMap{
		"sri": func(path string) string {
			return s.sriHashes[path]
		},
	})
	s.templates, err = s.templates.ParseFS(staticFS, "static/*.html")
	if err != nil {
		log.Fatalf("failed to parse templates: %v", err)
	}
}

func (s *Server) calculateSRIs() {
	_ = fs.WalkDir(staticFS, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			log.Printf("Warning: SRI walk error at %s: %v", path, err)
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(path, ".js") {
			return nil
		}

		// Hash the served bytes: a minified script's integrity differs from its source.
		data, err := s.readStatic(path)
		if err != nil {
			log.Printf("Warning: failed to read %s for SRI: %v", path, err)
			return nil
		}

		sum := sha512.Sum384(data)
		hash := "sha384-" + base64.StdEncoding.EncodeToString(sum[:])

		// Key 1: path relative to static/ (e.g. "js/app/main.js")
		key := strings.TrimPrefix(path, "static/")
		s.sriHashes[key] = hash

		// Key 2: filename only (e.g. "main.js") for backward compatibility
		s.sriHashes[filepath.Base(path)] = hash

		return nil
	})
}

// staticETags hashes the bytes each static file is served as. The embedded
// assets change only with the binary, so a browser can revalidate with
// If-None-Match and get a 304 instead of the file. The tags are weak because
// the body may go out compressed.
func (s *Server) staticETags() map[string]string {
	etags := make(map[string]string)
	_ = fs.WalkDir(staticFS, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			log.Printf("Warning: ETag walk error at %s: %v", path, err)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		// Without a tag the file is still served, only never revalidated.
		data, err := s.readStatic(path)
		if err != nil {
			log.Printf("Warning: failed to read %s for its ETag: %v", path, err)
			return nil
		}
		sum := sha256.Sum256(data)
		etags[path] = `W/"` + hex.EncodeToString(sum[:16]) + `"`
		return nil
	})
	return etags
}

// etagMatches reports whether an If-None-Match header names etag, using the
// weak comparison RFC 9110 prescribes for it.
func etagMatches(ifNoneMatch, etag string) bool {
	opaque := strings.TrimPrefix(etag, "W/")
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == opaque {
			return true
		}
	}
	return false
}

// servedStatic returns every embedded static file as it is served, by
// embedded path: its minified form when minified is set and one was built,
// otherwise the embedded original. They are read once per process, and every
// request for a file is answered from these bytes. Read for each request
// instead, a file was a copy in memory for as long as a client took no byte
// of it, of the 180 KB chart library for one.
func servedStatic(minified bool) map[string][]byte {
	if minified {
		return staticMinified()
	}
	return staticOriginal()
}

var (
	staticOriginal = sync.OnceValue(func() map[string][]byte { return embeddedStatic(nil) })
	staticMinified = sync.OnceValue(func() map[string][]byte { return embeddedStatic(minifiedStatic()) })
)

// embeddedStatic reads every embedded static file, and takes the form of it
// that minified holds instead where there is one.
func embeddedStatic(minified map[string][]byte) map[string][]byte {
	files := make(map[string][]byte)
	_ = fs.WalkDir(staticFS, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			log.Printf("Warning: static file walk error at %s: %v", path, err)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if data, ok := minified[path]; ok {
			files[path] = data
		} else if data, err := staticFS.ReadFile(path); err == nil {
			files[path] = data
		}
		return nil
	})
	return files
}

// gzippedStatic returns the gzip of each file of servedStatic(minified) that
// is smaller for it, compressed once per process as well: a compressor for
// each request is close to 1 MB for as long as a client takes no byte of the
// answer.
func gzippedStatic(minified bool) map[string][]byte {
	if minified {
		return gzippedMinified()
	}
	return gzippedOriginal()
}

var (
	gzippedOriginal = sync.OnceValue(func() map[string][]byte { return gzipEach(staticOriginal()) })
	gzippedMinified = sync.OnceValue(func() map[string][]byte { return gzipEach(staticMinified()) })
)

func gzipEach(files map[string][]byte) map[string][]byte {
	gzipped := make(map[string][]byte)
	for path, data := range files {
		if compressedFormat(path) {
			continue
		}
		var buf bytes.Buffer
		gz, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		_, _ = gz.Write(data)
		_ = gz.Close()
		if buf.Len() < len(data) {
			gzipped[path] = buf.Bytes()
		}
	}
	return gzipped
}

// readStatic returns the bytes served for an embedded static file, which
// requests share: see servedStatic. Without the UI no file is served, and a
// Server that holds none reads the embedded original.
func (s *Server) readStatic(path string) ([]byte, error) {
	if data, ok := s.assets[path]; ok {
		return data, nil
	}
	return staticFS.ReadFile(path)
}

// getClientIP returns the client's address without its port. With trustProxy
// it is the rightmost X-Forwarded-For entry, the one the trusted proxy
// appended, of the header's last line: a proxy that adds a line of its own
// leaves the client's line first. An entry that is not an address would give
// every request a limiter key of its own, so it counts as the connection's
// address, the proxy's.
func getClientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if lines := r.Header.Values("X-Forwarded-For"); len(lines) > 0 {
			last := lines[len(lines)-1]
			if addr, ok := forwardedAddr(strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:])); ok {
				return addr
			}
		}
	}

	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr // fallback if it doesn't have a port for some reason
	}
	return host
}

// forwardedAddr parses an X-Forwarded-For entry: an address, or one with the
// port some proxies append ("192.0.2.1:4711", "[2001:db8::1]:4711").
func forwardedAddr(entry string) (string, bool) {
	if addr, err := netip.ParseAddr(entry); err == nil {
		return addr.String(), true
	}
	if addrPort, err := netip.ParseAddrPort(entry); err == nil {
		return addrPort.Addr().String(), true
	}
	return "", false
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	name := "kula"
	if s.site != nil {
		name = s.site.Name
	}
	// The program's name, as text/plain (not text/html); the XSS rule doesn't apply.
	// nosemgrep: no-direct-write-to-responsewriter
	_, _ = w.Write([]byte(name + " is healthy"))
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		s.handleStatic(w, r)
		return
	}
	s.renderTemplate(w, r, "index.html")
}

func (s *Server) handleGame(w http.ResponseWriter, r *http.Request) {
	// Only the game posts to game_score_url, so only its page may connect there.
	if nonce, ok := r.Context().Value(nonceKey).(string); ok && s.cfg.Security.Headers && s.gameScoreOrigin != "" {
		w.Header().Set("Content-Security-Policy", s.contentSecurityPolicy(nonce, s.gameScoreOrigin))
	}
	s.renderTemplate(w, r, "game.html")
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		s.handleIndex(w, r)
		return
	}
	if !s.global.EasterEgg && (path == "game.html" || path == "game.css" || path == "game.js") {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	fullPath := "static/" + path

	// Security: prevent directory listing
	stat, err := staticFS.Open(fullPath)
	if err == nil {
		info, _ := stat.Stat()
		_ = stat.Close()
		if info.IsDir() {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
	}

	data, err := s.readStatic(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "Not Found", http.StatusNotFound)
		} else {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		}
		return
	}

	// Set content type
	contentType := "application/octet-stream"
	if strings.HasSuffix(path, ".js") {
		contentType = "application/javascript"
	} else if strings.HasSuffix(path, ".css") {
		contentType = "text/css"
	} else if strings.HasSuffix(path, ".svg") {
		contentType = "image/svg+xml"
	} else if strings.HasSuffix(path, ".ico") {
		contentType = "image/x-icon"
	} else if strings.HasSuffix(path, ".html") {
		contentType = "text/html; charset=utf-8"
	} else if strings.HasSuffix(path, ".woff2") {
		contentType = "font/woff2"
	} else if strings.HasSuffix(path, ".woff") {
		contentType = "font/woff"
	} else if strings.HasSuffix(path, ".ttf") {
		contentType = "font/ttf"
	}
	w.Header().Set("Content-Type", contentType)

	// Revalidate on every use (no-cache): the browser keeps its copy and gets a
	// 304 while the binary is unchanged, and never runs a stale asset after an
	// upgrade, since the URLs carry no version.
	if etag := s.etags[fullPath]; etag != "" {
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		if match := r.Header.Get("If-None-Match"); match != "" && etagMatches(match, etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	// Compressed once, at the start: the gzip middleware leaves a body alone
	// whose encoding is named.
	if gzipped, ok := s.gzipped[fullPath]; ok && acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		data = gzipped
	}

	// Serves a static asset with an explicit, non-HTML Content-Type; the XSS rule doesn't apply.
	// nosemgrep: no-direct-write-to-responsewriter
	_, _ = w.Write(data)
}

// pageData is what the page templates are rendered with.
type pageData struct {
	Nonce        string
	SRI          map[string]string
	AuthEnabled  bool // the page carries the login form
	AIPanel      bool
	LangForce    bool
	EasterEgg    bool
	BasePath     string
	PrefScope    string // set by kula-hub: whose dashboard it is, for prefs.js
	GameScoreURL string
	DefaultTheme string
}

func (s *Server) renderTemplate(w http.ResponseWriter, r *http.Request, templateName string) {
	nonce, ok := r.Context().Value(nonceKey).(string)
	if !ok {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	// The AI panel's markup and modules go only on a page that may use them.
	// Behind auth the public page cannot leave them out without telling every
	// visitor whether the assistant is enabled, so it always carries them;
	// without auth /api/config tells anyone anyway.
	aiPanel := s.cfg.Auth.Enabled || (s.ollama != nil && s.ollama.cfg.Enabled)
	s.render(w, templateName, pageData{
		Nonce:        nonce,
		SRI:          s.sriHashes,
		AuthEnabled:  s.cfg.Auth.Enabled,
		AIPanel:      aiPanel,
		LangForce:    s.cfg.Lang.Force,
		EasterEgg:    s.global.EasterEgg,
		BasePath:     s.cfg.BasePath,
		GameScoreURL: s.gameScoreURL,
		DefaultTheme: s.global.DefaultTheme,
	})
}

// render answers with the page templateName makes of data.
func (s *Server) render(w http.ResponseWriter, templateName string, data pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The page carries this response's CSP nonce, which must never be served
	// twice: neither the browser nor a shared cache may keep a copy.
	w.Header().Set("Cache-Control", "no-store")
	// Rendered whole before any of it is sent: a template that fails answers
	// a 500 and nothing else, and a write that fails is not the template's
	// fault. Written piece by piece, a HEAD over HTTP/2, whose response ends
	// at its headers, failed the second write, and was logged as an error and
	// a 500 after its 200 had gone out.
	var page bytes.Buffer
	if err := s.templates.ExecuteTemplate(&page, templateName, data); err != nil {
		log.Printf("Template execution error: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	// html/template escaped the page; a client that has gone is no error.
	_, _ = page.WriteTo(w)
}
