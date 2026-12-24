package web

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"os"
	"strings"

	"kula/internal/config"
	"kula/internal/i18n"
)

// Site is what a Server serves in place of Kula's dashboard and API: kula-hub
// is one. The server around it is that of `kula serve`, with its listeners,
// TLS, limits, sessions, security headers, Host check and access log, and it
// answers the login, session and translation routes itself. The dashboard's
// own files are served too: the hub shows an instance with them, so that no
// script an instance sends ever runs under the hub's origin.
type Site struct {
	// Name is the program's, as the health answer gives it.
	Name string
	// Cookie is the session cookie's name, without a prefix. It differs from
	// Kula's: see plainCookieName.
	Cookie string
	// Files holds the site's pages and the files under hub/ they load, laid
	// out as Kula's own: static/*.html are templates, static/hub/* is served.
	Files fs.FS
	// Index names the template of the page at the root.
	Index string
	// Locale returns the strings the site adds to Kula's in lang, as JSON.
	Locale func(lang string) ([]byte, error)
	// Routes registers the site's own routes.
	Routes func(*SiteRoutes)
}

// NewSite returns a Server that serves site. storageDir keeps its sessions and
// self-signed certificate.
func NewSite(cfg config.WebConfig, global config.GlobalConfig, storageDir string, site Site) (*Server, error) {
	cfg.Enabled, cfg.UI = true, true
	global.EasterEgg = false
	s := NewServer(cfg, global, nil, nil, storageDir, config.OllamaConfig{})
	s.site = &site
	if err := s.mergeLocales(site.Locale); err != nil {
		return nil, fmt.Errorf("the site's translations: %w", err)
	}
	s.auth.cookie = site.Cookie
	if err := s.addSiteFiles(site.Files); err != nil {
		return nil, fmt.Errorf("the site's files: %w", err)
	}
	return s, nil
}

// addSiteFiles serves files beside Kula's own: minified, compressed, tagged
// and hashed as those are at the start.
func (s *Server) addSiteFiles(files fs.FS) error {
	// Kula's are shared by every Server of the process (servedStatic).
	s.assets, s.gzipped = maps.Clone(s.assets), maps.Clone(s.gzipped)
	added := make(map[string][]byte)
	err := fs.WalkDir(files, "static/hub", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(files, path)
		if err != nil {
			return err
		}
		if minify := staticMinifier(path); minify != nil && s.cfg.MinifyAssets {
			if small, err := minify(data); err != nil {
				log.Printf("Warning: serving %s unminified: %v", strings.TrimPrefix(path, "static/"), err)
			} else {
				data = small
			}
		}
		added[path] = data
		sum := sha256.Sum256(data)
		s.etags[path] = `W/"` + hex.EncodeToString(sum[:16]) + `"`
		if strings.HasSuffix(path, ".js") {
			sri := sha512.Sum384(data)
			s.sriHashes[strings.TrimPrefix(path, "static/")] = "sha384-" + base64.StdEncoding.EncodeToString(sri[:])
		}
		return nil
	})
	if err != nil {
		return err
	}
	maps.Copy(s.assets, added)
	if s.cfg.EnableCompression {
		maps.Copy(s.gzipped, gzipEach(added))
	}
	_, err = s.templates.ParseFS(files, "static/*.html")
	return err
}

// SiteRoutes registers a site's routes behind the layers Kula's own have.
type SiteRoutes struct {
	mux    *http.ServeMux
	server *Server
	logged func(http.Handler) http.Handler
}

// API mounts h at pattern as Kula mounts its API: logged, for a signed-in
// session while auth is on, and with the origin and CSRF checks for every
// method that changes something.
func (r *SiteRoutes) API(pattern string, h http.HandlerFunc) {
	r.mux.Handle(pattern, r.logged(r.server.auth.AuthMiddleware(r.server.auth.CSRFMiddleware(noStore(h)))))
}

// PublicAPI is API without the session, for what a signed-out page asks.
func (r *SiteRoutes) PublicAPI(pattern string, h http.HandlerFunc) {
	r.mux.Handle(pattern, r.logged(r.server.auth.CSRFMiddleware(noStore(h))))
}

// Web mounts a page or a file, which carry nothing a visitor may not see.
func (r *SiteRoutes) Web(pattern string, h http.HandlerFunc) {
	r.mux.Handle(pattern, loggingMiddleware(r.server.cfg, "WEB", h))
}

// staticRoutes are the dashboard's files, relative to the page that loads them.
var staticRoutes = []string{"/js/", "/fonts/", "/style.css", "/kula.svg", "/favicon.ico"}

// siteRoutes registers what every site has, then the site's own routes.
func (s *Server) siteRoutes(mux *http.ServeMux, logged func(http.Handler) http.Handler) {
	r := &SiteRoutes{mux: mux, server: s, logged: logged}
	r.PublicAPI("/api/login", s.handleLogin)
	r.PublicAPI("/api/logout", s.handleLogout)
	r.PublicAPI("/api/auth/status", readOnly(s.handleAuthStatus))
	r.PublicAPI("/api/i18n", readOnly(s.handleI18n)) // the login form's too
	r.API("/api/", func(w http.ResponseWriter, _ *http.Request) {
		JSONError(w, "not found", http.StatusNotFound)
	})
	r.Web("/{$}", func(w http.ResponseWriter, req *http.Request) {
		s.renderTemplate(w, req, s.site.Index)
	})
	for _, route := range staticRoutes {
		r.Web(route, s.handleStatic)
	}
	r.Web("/hub/", s.handleStatic)
	s.site.Routes(r)
}

// Dashboard mounts Kula's dashboard under prefix, which ends in a {id}
// segment: its files, the session and translation routes its scripts ask for,
// and the page itself, as page describes it for a request. The routes the page
// reads its data from are the site's to register below the same prefix.
func (r *SiteRoutes) Dashboard(prefix string, page func(*http.Request) Dashboard) {
	s := r.server
	r.PublicAPI(prefix+"/api/auth/status", readOnly(s.handleEmbeddedAuthStatus))
	r.PublicAPI(prefix+"/api/i18n", readOnly(s.handleI18n))
	r.API(prefix+"/api/", func(w http.ResponseWriter, _ *http.Request) {
		JSONError(w, "not found", http.StatusNotFound)
	})
	r.Web(prefix+"/{$}", func(w http.ResponseWriter, req *http.Request) {
		// The dashboard has no login form here: the site's page has it.
		d := page(req)
		if !d.Ready || !s.SignedIn(req) {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, req, s.cfg.BasePath+d.Home, http.StatusSeeOther)
			return
		}
		s.renderDashboard(w, req, d)
	})
	for _, route := range staticRoutes {
		r.Web(prefix+route, func(w http.ResponseWriter, req *http.Request) {
			// The path without the prefix, whose last segment varies.
			depth := strings.Count(prefix, "/")
			parts := strings.SplitN(req.URL.Path, "/", depth+2)
			inner := req.Clone(req.Context())
			inner.URL.Path, inner.URL.RawPath = "/"+parts[len(parts)-1], ""
			s.handleStatic(w, inner)
		})
	}
}

// Dashboard describes the page of one dashboard a site shows.
type Dashboard struct {
	Path      string // where it is mounted, relative to the base path: "/i/<id>"
	PrefScope string // whose the per-host preferences are: see prefs.js
	AIPanel   bool
	// Ready says that the dashboard has data to show. Until then, and while
	// signed out, a visitor goes to Home, a page of the site.
	Ready bool
	Home  string
}

func (s *Server) renderDashboard(w http.ResponseWriter, r *http.Request, d Dashboard) {
	nonce, ok := r.Context().Value(nonceKey).(string)
	if !ok {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	// The site's own page shows this one in a frame. Nobody else may.
	if s.cfg.Security.Headers && s.cfg.Security.FrameProtection {
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Content-Security-Policy", strings.Replace(
			s.contentSecurityPolicy(nonce, ""), "frame-ancestors 'none'", "frame-ancestors 'self'", 1))
	}
	s.render(w, "index.html", pageData{
		Nonce:        nonce,
		SRI:          s.sriHashes,
		AIPanel:      d.AIPanel,
		LangForce:    s.cfg.Lang.Force,
		BasePath:     s.cfg.BasePath + d.Path,
		PrefScope:    d.PrefScope,
		DefaultTheme: s.global.DefaultTheme,
	})
}

// handleEmbeddedAuthStatus is handleAuthStatus for a dashboard inside a site.
// A signed-in page is told that no login is needed, so that it offers none and
// no logout either, with the site's CSRF token to send; a signed-out one that
// it is, which stops it.
func (s *Server) handleEmbeddedAuthStatus(w http.ResponseWriter, r *http.Request) {
	token := s.auth.authenticatedSessionToken(r)
	signedOut := s.cfg.Auth.Enabled && token == ""
	status := map[string]any{"auth_required": signedOut, "authenticated": !signedOut}
	if token != "" {
		status["csrf_token"] = s.auth.GetCSRFToken(token)
	}
	writeJSON(w, status)
}

// mergeLocales keeps Kula's translations with the site's over them.
func (s *Server) mergeLocales(added func(lang string) ([]byte, error)) error {
	s.locales = make(map[string][]byte, len(i18n.SupportedLangs))
	for _, lang := range i18n.SupportedLangs {
		merged := make(map[string]string)
		for _, load := range []func(string) ([]byte, error){i18n.GetRawLocale, added} {
			data, err := load(lang)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(data, &merged); err != nil {
				return fmt.Errorf("%s: %w", lang, err)
			}
		}
		data, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		s.locales[lang] = data
	}
	return nil
}

// locale returns the translations for lang.
func (s *Server) locale(lang string) ([]byte, error) {
	if s.site == nil {
		return i18n.GetRawLocale(lang)
	}
	data, ok := s.locales[lang]
	if !ok {
		return nil, fmt.Errorf("unsupported language: %s", lang)
	}
	return data, nil
}

// Stream sends messages to the WebSocket clients ServeStream connects to it.
type Stream struct {
	hub    *wsHub
	latest func() []byte
}

// NewStream returns a stream whose clients get what latest returns when they
// connect (nothing for nil), and each message sent after. Close ends it.
func NewStream(latest func() []byte) *Stream {
	st := &Stream{hub: newWSHub(), latest: latest}
	go st.hub.run()
	return st
}

// Send sends data to every client that has not paused the stream. A client
// that does not keep up misses messages.
func (st *Stream) Send(data []byte) { st.hub.broadcast(data) }

// Watched reports whether any client is connected.
func (st *Stream) Watched() bool { return st.hub.hasClients() }

// Close ends the connection of every client. It is called once.
func (st *Stream) Close() { close(st.hub.done) }

// ServeStream upgrades r to a WebSocket on st, within the limits and under
// the origin and session checks of Kula's own.
func (s *Server) ServeStream(w http.ResponseWriter, r *http.Request, st *Stream) {
	s.serveWebSocket(w, r, st.hub, st.latest)
}

// SignedIn reports whether r may see what is behind the login, if there is one.
func (s *Server) SignedIn(r *http.Request) bool {
	return !s.cfg.Auth.Enabled || s.auth.authenticatedSessionToken(r) != ""
}

// JSONError answers with {"error": msg}, as every error of the API does.
func JSONError(w http.ResponseWriter, msg string, code int) { jsonError(w, msg, code) }

// WriteJSON answers with v as JSON.
func WriteJSON(w http.ResponseWriter, v any) { writeJSON(w, v) }

// MethodNotAllowed answers a JSON 405 naming the methods the route serves.
func MethodNotAllowed(w http.ResponseWriter, allow string) { methodNotAllowed(w, allow) }

// ReadOnly answers any method but GET and HEAD with a JSON 405.
func ReadOnly(h http.HandlerFunc) http.HandlerFunc { return readOnly(h) }

// WriteFileAtomic replaces the file at path with data, whole or not at all.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	return writeFileAtomic(path, data, mode)
}

// streamsChat reports whether path, relative to the base path, is one of the
// AI assistant's, in Kula or below a dashboard of a site: its answers stream,
// which the gzip middleware would hold back.
func streamsChat(path string) bool {
	return strings.HasPrefix(path, "/api/ollama/") ||
		(strings.HasPrefix(path, "/i/") && strings.Contains(path, "/api/ollama/"))
}
