// Package hub is kula-hub: one page for many Kula instances. It keeps a list
// of them, holds one connection to each, shows an overview of all, and shows
// the dashboard of any.
//
// The hub stores no metrics: an instance keeps its own, and the hub asks it.
// And it trusts an instance with nothing but its own data: the dashboard in
// the hub is the hub's copy of Kula's, and of an instance's answers only JSON
// reaches the browser, on the routes proxy.go names. A page or script an
// instance sends would otherwise run under the hub's origin, and could read
// and manage every other one.
package hub

import (
	"context"
	"crypto/x509"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"kula/internal/config"
	"kula/internal/web"
)

//go:embed static
var files embed.FS

//go:embed locales/*.json
var locales embed.FS

// Hub connects to the instances and serves them.
type Hub struct {
	cfg     *config.HubConfig
	version string
	server  *web.Server
	store   *store
	roots   *x509.CertPool

	// editing serializes the changes to the list, each of which is of the
	// store and of the connections.
	editing sync.Mutex

	mu    sync.RWMutex
	conns map[string]*conn

	overview *web.Stream
	changed  chan struct{} // an instance's state or the list did
	stop     chan struct{}
}

// New returns a hub over the instances kept in the storage directory. It
// connects to none of them before Start.
func New(cfg *config.HubConfig, version string) (*Hub, error) {
	h := &Hub{
		cfg: cfg, version: version,
		conns:   make(map[string]*conn),
		changed: make(chan struct{}, 1),
		stop:    make(chan struct{}),
	}
	var err error
	if h.store, err = openStore(cfg.Storage.Directory); err != nil {
		return nil, fmt.Errorf("reading the instances: %w", err)
	}
	if h.roots, err = loadRoots(cfg.Instances.CAFile); err != nil {
		return nil, err
	}
	webCfg := cfg.Server()
	webCfg.Version = version
	h.server, err = web.NewSite(webCfg, config.GlobalConfig{
		DefaultTheme: cfg.Global.DefaultTheme, ShowVersion: cfg.Global.ShowVersion,
	}, cfg.Storage.Directory, web.Site{
		Name:   "kula-hub",
		Cookie: "kula_hub_session",
		Files:  files,
		Index:  "hub.html",
		Locale: func(lang string) ([]byte, error) { return locales.ReadFile("locales/" + lang + ".json") },
		Routes: h.routes,
	})
	if err != nil {
		return nil, err
	}
	h.overview = web.NewStream(h.snapshot)
	return h, nil
}

// Listen opens the hub's listener, which Serve then serves until Shutdown.
func (h *Hub) Listen() error { return h.server.Listen() }

// Serve serves the hub until Shutdown.
func (h *Hub) Serve() error { return h.server.Serve() }

// Start connects to every instance.
func (h *Hub) Start() {
	instances := h.store.all()
	h.mu.Lock()
	for _, in := range instances {
		h.conns[in.ID] = connect(newUpstream(in, h.roots), h.notify)
	}
	h.mu.Unlock()
	go h.publish()
	log.Printf("Watching %d instance(s)", len(instances))
}

// Shutdown stops serving and signs out of every instance.
func (h *Hub) Shutdown(ctx context.Context) error {
	close(h.stop)
	err := h.server.Shutdown(ctx)
	h.mu.Lock()
	conns := h.conns
	h.conns = make(map[string]*conn)
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Go(c.close)
	}
	wg.Wait()
	return err
}

// notify has the open overviews learn of a change at once.
func (h *Hub) notify() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

// publish sends the overview to the pages open on it, whenever a state
// changes and otherwise as often as the samples are read for it.
func (h *Hub) publish() {
	ticker := time.NewTicker(summaryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-h.stop:
			return
		case <-ticker.C:
		case <-h.changed:
			// Many change together, as when the network comes back.
			time.Sleep(100 * time.Millisecond)
		}
		if h.overview.Watched() {
			h.overview.Send(h.snapshot())
		}
	}
}

// snapshot is the overview as JSON: every instance, in the order they were
// added.
func (h *Hub) snapshot() []byte {
	views := []view{}
	for _, in := range h.store.all() {
		if c := h.conn(in.ID); c != nil {
			views = append(views, c.view())
		}
	}
	data, err := json.Marshal(map[string]any{"instances": views})
	if err != nil {
		log.Printf("The overview cannot be encoded: %v", err)
		return nil
	}
	return data
}

func (h *Hub) conn(id string) *conn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.conns[id]
}

// swap makes c the connection of its instance, and ends the one there was.
// With c nil it only ends it.
func (h *Hub) swap(id string, c *conn) {
	h.mu.Lock()
	old := h.conns[id]
	if c != nil {
		h.conns[id] = c
	} else {
		delete(h.conns, id)
	}
	h.mu.Unlock()
	if old != nil {
		go old.close() // waits for the instance to answer the sign-out
	}
	h.notify()
}

// routes registers the hub's API and the dashboards.
func (h *Hub) routes(r *web.SiteRoutes) {
	r.PublicAPI("/api/config", web.ReadOnly(h.handleConfig)) // the login form's too
	r.API("/api/hub/instances", h.handleInstances)
	r.API("/api/hub/instances/{id}", h.handleInstance)
	r.API("/api/hub/instances/{id}/retry", h.handleRetry)
	r.API("/ws", func(w http.ResponseWriter, req *http.Request) { h.server.ServeStream(w, req, h.overview) })

	r.Dashboard("/i/{id}", func(req *http.Request) web.Dashboard {
		id := req.PathValue("id")
		c := h.conn(id)
		if c == nil {
			return web.Dashboard{Home: "/"}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return web.Dashboard{
			Path: "/i/" + id, PrefScope: id, AIPanel: c.info.AI,
			Ready: c.stream != nil, Home: "/#/view/" + id,
		}
	})
	for path, route := range proxied {
		r.API("/i/{id}"+path, h.proxy(path, route))
	}
	r.API("/i/{id}/api/config", web.ReadOnly(h.handleInstanceConfig))
	r.API("/i/{id}/ws", h.handleInstanceStream)
}

// handleConfig answers what the page needs before it draws, under the names
// Kula's /api/config has for it.
func (h *Hub) handleConfig(w http.ResponseWriter, r *http.Request) {
	info := h.looks()
	if h.cfg.Global.ShowVersion && h.server.SignedIn(r) {
		info["version"] = h.version
	}
	web.WriteJSON(w, info)
}

// looks returns the settings that are the hub's everywhere in it, also in the
// dashboards.
func (h *Hub) looks() map[string]any {
	return map[string]any{
		"theme": h.cfg.Global.DefaultTheme,
		"lang":  map[string]any{"default": h.cfg.Web.Lang.Default, "force": h.cfg.Web.Lang.Force},
	}
}

// edit is what the page sends to add an instance or change one.
type edit struct {
	Name        string  `json:"name"`
	Group       string  `json:"group"`
	URL         string  `json:"url"`
	Username    string  `json:"username"`
	Password    *string `json:"password"` // null: the one it has
	Fingerprint string  `json:"fingerprint"`
	// Force keeps the instance although the hub cannot connect to it now.
	Force bool `json:"force"`
}

func (h *Hub) handleInstances(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		w.Header().Set("Content-Type", "application/json")
		// JSON (not text/html); the XSS rule doesn't apply.
		// nosemgrep: no-direct-write-to-responsewriter
		_, _ = w.Write(h.snapshot())
	case http.MethodPost:
		h.save(w, r, Instance{})
	default:
		web.MethodNotAllowed(w, "GET, HEAD, POST")
	}
}

func (h *Hub) handleInstance(w http.ResponseWriter, r *http.Request) {
	in, ok := h.store.get(r.PathValue("id"))
	if !ok {
		web.JSONError(w, "no such instance", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodPut:
		h.save(w, r, in)
	case http.MethodDelete:
		h.editing.Lock()
		defer h.editing.Unlock()
		if _, err := h.store.remove(in.ID); err != nil {
			storeFailed(w, err)
			return
		}
		h.swap(in.ID, nil)
		web.WriteJSON(w, map[string]string{"status": "removed"})
	default:
		web.MethodNotAllowed(w, "PUT, DELETE")
	}
}

// handleRetry has an instance the hub is waiting to try again tried now.
func (h *Hub) handleRetry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		web.MethodNotAllowed(w, http.MethodPost)
		return
	}
	c := h.conn(r.PathValue("id"))
	if c == nil {
		web.JSONError(w, "no such instance", http.StatusNotFound)
		return
	}
	c.retry()
	web.WriteJSON(w, map[string]string{"status": "retrying"})
}

func storeFailed(w http.ResponseWriter, err error) {
	log.Printf("The instances could not be saved: %v", err)
	web.JSONError(w, "the instances could not be saved", http.StatusInternalServerError)
}

// refuse answers with a mistake the page shows at its field, or with the
// problem of an instance the hub tried to connect to.
func refuse(w http.ResponseWriter, err error) {
	answer := map[string]any{"error": err.Error()}
	var input *inputError
	var p *problem
	switch {
	case errors.As(err, &input):
		answer["code"] = input.code
	case errors.As(err, &p):
		answer["error"], answer["code"], answer["problem"] = p.Detail, "not_connected", p
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(answer)
}

// save adds the instance r describes, or changes old, which has an id. It
// connects first, so that a mistake shows while the form is still open.
func (h *Hub) save(w http.ResponseWriter, r *http.Request, old Instance) {
	var e edit
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&e); err != nil {
		web.JSONError(w, "invalid request", http.StatusBadRequest)
		return
	}
	in := Instance{ID: old.ID, Name: e.Name, Group: e.Group, URL: e.URL, Username: e.Username, Fingerprint: e.Fingerprint}
	if e.Password != nil {
		in.Password = *e.Password
	} else if e.Username != "" {
		in.Password = old.Password
	}
	if err := in.normalize(); err != nil {
		refuse(w, err)
		return
	}
	// The password a user of the hub cannot read must not go to a server they
	// name instead. The certificate stands for the server as the URL does.
	if e.Password == nil && in.Password != "" && (origin(in.URL) != origin(old.URL) || in.Fingerprint != old.Fingerprint) {
		refuse(w, &inputError{"password_again", "enter the password again: the instance is at another address, or has another certificate"})
		return
	}
	old.Name, old.Group = in.Name, in.Group
	if in.ID != "" && in == old {
		// Only the labels changed, if anything: the connection stays.
		h.editing.Lock()
		defer h.editing.Unlock()
		if !h.keep(w, &in) {
			return
		}
		if c := h.conn(in.ID); c != nil {
			c.rename(in.Name, in.Group)
		}
		h.notify()
		web.WriteJSON(w, map[string]string{"id": in.ID})
		return
	}

	up := newUpstream(in, h.roots)
	if !e.Force {
		ctx, cancel := context.WithTimeout(r.Context(), 2*answerTimeout)
		defer cancel()
		if err := up.signIn(ctx); err != nil {
			up.signOut()
			refuse(w, asProblem(err))
			return
		}
	}
	h.editing.Lock()
	defer h.editing.Unlock()
	if !h.keep(w, &in) {
		up.signOut()
		return
	}
	up.in = in // with the id
	h.swap(in.ID, connect(up, h.notify))
	web.WriteJSON(w, map[string]string{"id": in.ID})
}

// keep stores in, which gets an id if it is new, and reports whether it did.
// Otherwise it has answered. The caller holds h.editing.
func (h *Hub) keep(w http.ResponseWriter, in *Instance) bool {
	if in.ID == "" {
		added, err := h.store.add(*in)
		if input := (*inputError)(nil); errors.As(err, &input) {
			refuse(w, err)
			return false
		} else if err != nil {
			storeFailed(w, err)
			return false
		}
		*in = added
		return true
	}
	found, err := h.store.replace(*in)
	if err != nil {
		storeFailed(w, err)
		return false
	}
	if !found {
		web.JSONError(w, "no such instance", http.StatusNotFound)
	}
	return found
}
