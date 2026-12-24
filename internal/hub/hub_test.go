package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"kula/internal/collector"
	"kula/internal/config"
	"kula/internal/storage"
	"kula/internal/web"
)

func TestMain(m *testing.M) {
	summaryInterval, retryFirst, retryMost = 20*time.Millisecond, 20*time.Millisecond, 100*time.Millisecond
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

// waitFor waits for a condition another goroutine brings about.
func waitFor(t *testing.T, what string, holds func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if holds() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// login gives an auth section with one user.
func login(username, password string) config.AuthConfig {
	auth := config.DefaultConfig().Web.Auth
	auth.Enabled, auth.Username = true, username
	auth.Argon2 = config.Argon2Config{Time: 1, Memory: 1024, Threads: 1}
	auth.PasswordSalt = "00112233445566778899aabbccddeeff"
	auth.PasswordHash = web.HashPassword(password, auth.PasswordSalt, auth.Argon2)
	return auth
}

// testHub is a hub that serves, with a browser's view of it.
type testHub struct {
	*Hub
	t      *testing.T
	url    string
	client *http.Client
	csrf   string
}

func startHub(t *testing.T, change func(*config.HubConfig)) *testHub {
	t.Helper()
	cfg := config.DefaultHubConfig()
	cfg.Storage.Directory = t.TempDir()
	cfg.Web.Logging.Enabled = false
	if change != nil {
		change(cfg)
	}
	var h *Hub
	for try := 1; ; try++ { // another process may take the port first
		cfg.Web.Port = freePort(t)
		var err error
		if h, err = New(cfg, "1.2.3"); err != nil {
			t.Fatal(err)
		}
		if err = h.Listen(); err == nil {
			break
		} else if try == 5 {
			t.Fatal(err)
		}
	}
	go func() { _ = h.Serve() }()
	h.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
	})
	jar, _ := cookiejar.New(nil)
	return &testHub{Hub: h, t: t, url: fmt.Sprintf("http://127.0.0.1:%d", cfg.Web.Port) + cfg.Web.BasePath, client: &http.Client{
		Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// open sends what the hub's page would. The caller closes the answer's body.
func (h *testHub) open(method, path, body string) *http.Response {
	h.t.Helper()
	req, err := http.NewRequest(method, h.url+path, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Origin", origin(h.url))
	if h.csrf != "" {
		req.Header.Set("X-CSRF-Token", h.csrf)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

// request is open, with the answer read.
func (h *testHub) request(method, path, body string) (*http.Response, string) {
	h.t.Helper()
	resp := h.open(method, path, body)
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp, string(data)
}

func (h *testHub) signIn(username, password string) {
	h.t.Helper()
	resp, body := h.request("POST", "/api/login", fmt.Sprintf(`{"username":%q,"password":%q}`, username, password))
	var answer struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil || resp.StatusCode != http.StatusOK || answer.CSRF == "" {
		h.t.Fatalf("signing in to the hub: %d %s", resp.StatusCode, body)
	}
	h.csrf = answer.CSRF
}

// add adds an instance and returns its id once it is online.
func (h *testHub) add(fields string) string {
	h.t.Helper()
	resp, body := h.request("POST", "/api/hub/instances", fields)
	var added struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &added); err != nil || resp.StatusCode != http.StatusOK || added.ID == "" {
		h.t.Fatalf("adding %s: %d %s", fields, resp.StatusCode, body)
	}
	h.waitOnline(added.ID)
	return added.ID
}

func (h *testHub) waitOnline(id string) {
	h.t.Helper()
	waitFor(h.t, "instance "+id+" to be online", func() bool { return h.conn(id) != nil && h.conn(id).live() != nil })
}

func (h *testHub) dial(path string) (*websocket.Conn, *http.Response, error) {
	h.t.Helper()
	header := http.Header{"Origin": {origin(h.url)}}
	base, _ := url.Parse(h.url)
	for _, cookie := range h.client.Jar.Cookies(base) {
		header.Add("Cookie", cookie.String())
	}
	return websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.url, "http")+path, header)
}

// problemOf returns the problem of a refused request to save an instance.
func problemOf(t *testing.T, resp *http.Response, body string) *problem {
	t.Helper()
	var answer struct {
		Code    string   `json:"code"`
		Problem *problem `json:"problem"`
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil || resp.StatusCode != http.StatusUnprocessableEntity || answer.Problem == nil {
		t.Fatalf("got %d %s, want a 422 with a problem", resp.StatusCode, body)
	}
	return answer.Problem
}

// TestHubShowsARealKula goes the way of a user with the web server Kula has,
// behind its login and its self-signed certificate: whatever changes in how
// Kula signs in, names its cookies or streams, a hub has to follow.
func TestHubShowsARealKula(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Web.Listen, cfg.Web.Port, cfg.Web.TLS.Enabled = "127.0.0.1", freePort(t), true
	cfg.Web.Logging.Enabled = false
	cfg.Web.Auth = login("admin", "the kula password")
	cfg.Storage.Directory = dir
	for i := range cfg.Storage.Tiers {
		cfg.Storage.Tiers[i].MaxBytes = 1 << 20
	}
	cfg.Global.Hostname = "web-01"
	store, err := storage.NewStore(cfg.Storage)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	coll := collector.New(cfg.Global, config.CollectionConfig{}, config.ApplicationsConfig{}, dir)
	kula := web.NewServer(cfg.Web, cfg.Global, coll, store, dir, config.OllamaConfig{})
	if err := kula.Listen(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = kula.Serve() }()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			sample := coll.Collect()
			_ = store.WriteSample(sample)
			kula.BroadcastSample(sample)
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	defer func() {
		close(stop)
		<-stopped
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = kula.Shutdown(ctx)
	}()

	h := startHub(t, func(c *config.HubConfig) { c.Web.Auth = login("operator", "the hub password") })
	h.signIn("operator", "the hub password")
	at := fmt.Sprintf(`"url":"https://127.0.0.1:%d","username":"admin"`, cfg.Web.Port)

	resp, body := h.request("POST", "/api/hub/instances", `{`+at+`,"password":"the kula password"}`)
	untrusted := problemOf(t, resp, body)
	if untrusted.State != stateUntrusted || !fingerprintForm.MatchString(untrusted.Fingerprint) {
		t.Fatalf("a self-signed certificate: %+v, want it untrusted, with its fingerprint", untrusted)
	}
	other := strings.Repeat("00:", 31) + "00"
	resp, body = h.request("POST", "/api/hub/instances", `{`+at+`,"password":"the kula password","fingerprint":"`+other+`"}`)
	if p := problemOf(t, resp, body); p.State != stateUntrusted || p.Fingerprint != untrusted.Fingerprint {
		t.Fatalf("another certificate than the one accepted: %+v, want it untrusted, with its fingerprint", p)
	}
	at += fmt.Sprintf(`,"fingerprint":%q`, untrusted.Fingerprint)
	resp, body = h.request("POST", "/api/hub/instances", `{`+at+`,"password":"wrong"}`)
	if p := problemOf(t, resp, body); p.State != stateSignIn {
		t.Fatalf("a wrong password: %+v, want the state %q", p, stateSignIn)
	}
	id := h.add(`{` + at + `,"password":"the kula password","group":"Web"}`)

	if _, body = h.request("GET", "/api/hub/instances", ""); !strings.Contains(body, `"hostname":"web-01"`) || !strings.Contains(body, `"mem_total"`) {
		t.Errorf("the overview does not show the host: %s", body)
	}
	if strings.Contains(body, "the kula password") || !strings.Contains(body, `"has_password":true`) {
		t.Errorf("the overview must say that there is a password, and not which: %s", body)
	}
	kept := filepath.Join(h.cfg.Storage.Directory, "instances.json")
	if info, err := os.Stat(kept); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%s, which holds passwords: %v, %v; want mode 0600", kept, info.Mode(), err)
	}

	// The dashboard's own requests, and its live stream.
	for path, want := range map[string]string{
		"/":                    `window.KULA_PREF_SCOPE = "` + id + `"`,
		"/style.css":           "--bg-primary",
		"/api/auth/status":     `"auth_required":false`,
		"/api/config":          `"hostname":"web-01"`,
		"/api/current":         `"num_cores"`,
		"/api/history":         `"samples"`,
		"/api/system-info":     `{`,
		"/api/i18n?lang=pl":    `"sign_in"`,
		"/js/app/websocket.js": "WebSocket",
	} {
		if resp, body := h.request("GET", "/i/"+id+path, ""); resp.StatusCode != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("GET /i/<id>%s = %d %.200s; want 200 with %s", path, resp.StatusCode, body, want)
		}
	}
	ws, _, err := h.dial("/i/" + id + "/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	for range 3 { // the latest, and live ones
		if _, data, err := ws.ReadMessage(); err != nil || !bytes.Contains(data, []byte(`"num_cores"`)) {
			t.Fatalf("the live stream of the dashboard: %.200s, %v", data, err)
		}
	}

	if resp, body := h.request("DELETE", "/api/hub/instances/"+id, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("removing the instance: %d %s", resp.StatusCode, body)
	}
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	for err == nil {
		_, _, err = ws.ReadMessage()
	}
	if !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Errorf("the stream of a removed instance ended with %v, want the hub to close it", err)
	}
	if data, err := os.ReadFile(kept); err != nil || bytes.Contains(data, []byte("the kula password")) {
		t.Errorf("a removed instance leaves its password behind (%v)", err)
	}
}

// fakeKula answers as a Kula without a login, except where a test overrides a
// route, and records what the hub asked for.
type fakeKula struct {
	*httptest.Server
	mu       sync.Mutex
	drop     chan struct{} // closed: the live streams end
	override map[string]http.HandlerFunc
	seen     []*http.Request
	bodies   []string
}

func startFake(t *testing.T) *fakeKula {
	t.Helper()
	f := &fakeKula{override: map[string]http.HandlerFunc{}, drop: make(chan struct{})}
	f.Server = httptest.NewServer(http.HandlerFunc(f.answer))
	t.Cleanup(func() {
		f.breakOff()
		f.Close()
	})
	return f
}

func (f *fakeKula) set(path string, handler http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.override[path] = handler
}

// breakOff ends the live streams there are.
func (f *fakeKula) breakOff() {
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.drop)
	f.drop = make(chan struct{})
}

func (f *fakeKula) asked(path string) []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(f.seen), func(r *http.Request) bool { return r.URL.Path != path })
}

func (f *fakeKula) answer(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.seen = append(f.seen, r)
	f.bodies = append(f.bodies, string(body))
	handler, drop := f.override[r.URL.Path], f.drop
	f.mu.Unlock()
	if handler != nil {
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler(w, r)
		return
	}
	switch r.URL.Path {
	case "/api/auth/status":
		_, _ = io.WriteString(w, `{"auth_required":false,"authenticated":true}`)
	case "/api/config":
		_, _ = io.WriteString(w, `{"hostname":"fake","version":"0.22.0","theme":"dark","lang":{"default":"xx"}}`)
	case "/api/history":
		_, _ = io.WriteString(w, `{"samples":[]}`)
	case "/ws":
		up := websocket.Upgrader{}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()
		for {
			sample := fmt.Sprintf(`{"ts":%q,"cpu":{"total":{"usage":12.5}}}`, time.Now().Format(time.RFC3339Nano))
			if ws.WriteMessage(websocket.TextMessage, []byte(sample)) != nil {
				return
			}
			select {
			case <-drop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	default:
		http.NotFound(w, r)
	}
}

// TestOnlyDataOfAnInstanceReachesTheBrowser: an instance may be taken over,
// and must not reach the others through the hub. What it answers goes on as
// data or not at all, and what the browser sends the hub to prove who it is
// does not go to an instance.
func TestOnlyDataOfAnInstanceReachesTheBrowser(t *testing.T) {
	fake := startFake(t)
	h := startHub(t, func(c *config.HubConfig) { c.Web.Auth = login("operator", "pw") })
	h.signIn("operator", "pw")
	id := h.add(`{"url":"` + fake.URL + `"}`)

	fake.set("/api/current", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Set-Cookie", "kula_hub_session=chosen; Path=/")
		w.Header().Set("Content-Security-Policy", "default-src *")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Location", "/elsewhere")
		_, _ = io.WriteString(w, "<script>alert(1)</script>")
	})
	resp, _ := h.request("GET", "/i/"+id+"/api/current", "")
	if got := resp.Header.Get("Content-Type"); got != "application/json" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("a page of the instance is served as %q", got)
	}
	for _, name := range []string{"Set-Cookie", "Access-Control-Allow-Origin", "Location"} {
		if value := resp.Header.Get(name); value != "" {
			t.Errorf("the instance sets %s: %s", name, value)
		}
	}
	if policy := resp.Header.Get("Content-Security-Policy"); strings.Contains(policy, "*") {
		t.Errorf("the instance sets the policy: %s", policy)
	}
	for _, r := range fake.asked("/api/current") {
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-CSRF-Token") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("the instance is sent the visitor's credentials: %v", r.Header)
		}
	}

	for _, tc := range []struct {
		answers, want int
	}{
		{http.StatusUnauthorized, http.StatusServiceUnavailable}, // the hub signs in again, not the user
		{http.StatusFound, http.StatusBadGateway},
		{http.StatusTooManyRequests, http.StatusTooManyRequests},
		{http.StatusBadRequest, http.StatusBadRequest},
	} {
		fake.set("/api/history", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://192.0.2.1/")
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(tc.answers)
		})
		resp, _ := h.request("GET", "/i/"+id+"/api/history?points=5&from=x", "")
		if resp.StatusCode != tc.want || resp.Header.Get("Location") != "" {
			t.Errorf("the instance answers %d: the hub %d, Location %q; want %d and none", tc.answers, resp.StatusCode, resp.Header.Get("Location"), tc.want)
		}
	}
	if last := fake.asked("/api/history"); last[len(last)-1].URL.RawQuery != "points=5&from=x" {
		t.Errorf("the query arrives as %q", last[len(last)-1].URL.RawQuery)
	}

	// The assistant's answer goes on as it comes, not when it is complete.
	seen := make(chan struct{})
	fake.set("/api/ollama/chat", func(w http.ResponseWriter, r *http.Request) {
		question, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", question)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-seen:
			_, _ = io.WriteString(w, "event: done\n\n")
		case <-time.After(5 * time.Second):
		}
	})
	chat := h.open("POST", "/i/"+id+"/api/ollama/chat", "hello")
	first := make([]byte, 64)
	n, _ := chat.Body.Read(first)
	close(seen)
	rest, _ := io.ReadAll(chat.Body)
	_ = chat.Body.Close()
	if got := string(first[:n]); chat.Header.Get("Content-Type") != "text/event-stream" || got != "data: hello\n\n" || string(rest) != "event: done\n\n" {
		t.Errorf("the assistant answers %q, then %q, as %q", got, rest, chat.Header.Get("Content-Type"))
	}

	// The hub's looks, not the instance's; and nothing but the listed routes.
	if _, body := h.request("GET", "/i/"+id+"/api/config", ""); !strings.Contains(body, `"theme":"auto"`) || !strings.Contains(body, `"default":"en"`) {
		t.Errorf("the dashboard's config takes the looks of the instance: %s", body)
	}
	for _, path := range []string{"/metrics", "/game.html", "/api/login", "/api/new", "/js/app/evil.js", "/api/current/../logout"} {
		h.request("GET", "/i/"+id+path, "")
		if asked := fake.asked(path); len(asked) != 0 {
			t.Errorf("%s reaches the instance", path)
		}
	}
	if resp, _ := h.request("POST", "/i/"+id+"/api/current", "{}"); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST to a route of data = %d, want 405", resp.StatusCode)
	}
}

// TestTheHubNeedsItsLogin: every route of the hub but those of the login page
// refuses a visitor who is not signed in, and a change needs the token and the
// origin of the hub's page too.
func TestTheHubNeedsItsLogin(t *testing.T) {
	fake := startFake(t)
	h := startHub(t, func(c *config.HubConfig) {
		c.Web.Auth = login("operator", "pw")
		c.Web.BasePath = "/hub"
	})
	h.signIn("operator", "pw")
	id := h.add(`{"url":"` + fake.URL + `"}`)
	client, csrf := h.client, h.csrf

	h.client, h.csrf = &http.Client{CheckRedirect: client.CheckRedirect}, ""
	paths := []string{"/api/hub/instances", "/api/hub/instances/" + id, "/ws", "/api/other", "/i/" + id + "/ws", "/i/" + id + "/api/config", "/i/" + id + "/api/other"}
	for path := range proxied {
		paths = append(paths, "/i/"+id+path)
	}
	for _, path := range paths {
		if resp, body := h.request("GET", path, ""); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s signed out = %d %.100s, want 401", path, resp.StatusCode, body)
		}
	}
	if resp, _ := h.request("GET", "/i/"+id+"/", ""); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/hub/#/view/"+id {
		t.Errorf("a dashboard signed out = %d to %q, want a redirect to the hub's page", resp.StatusCode, resp.Header.Get("Location"))
	}
	if _, body := h.request("GET", "/api/config", ""); strings.Contains(body, "1.2.3") {
		t.Errorf("the hub tells its version to anyone: %s", body)
	}

	h.client = client
	if resp, _ := h.request("DELETE", "/api/hub/instances/"+id, ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a change without the CSRF token = %d, want 403", resp.StatusCode)
	}
	req, _ := http.NewRequest("DELETE", h.url+"/api/hub/instances/"+id, nil)
	req.Header.Set("Origin", "http://192.0.2.1")
	req.Header.Set("X-CSRF-Token", csrf)
	if resp, err := client.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("a change from another origin = %v, %v; want 403", resp, err)
	} else {
		_ = resp.Body.Close()
	}
	if len(h.store.all()) != 1 {
		t.Error("the instance is gone")
	}
}

// TestSaveNamesWhatIsWrong: the mistakes a user makes with an address, each
// told apart, with nothing kept of them.
func TestSaveNamesWhatIsWrong(t *testing.T) {
	fake, other := startFake(t), startFake(t)
	redirects := startFake(t)
	redirects.set("/api/auth/status", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://kula.example/api/auth/status", http.StatusTemporaryRedirect)
	})
	needsLogin := startFake(t)
	needsLogin.set("/api/auth/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"auth_required":true,"authenticated":false}`)
	})
	notKula := startFake(t)
	notKula.set("/api/auth/status", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") })
	h := startHub(t, nil)

	for body, want := range map[string]string{
		`{"url":""}`:                                       `"code":"bad_url"`,
		`{"url":"ftp://host"}`:                             `"code":"bad_url"`,
		`{"url":"http://user:pw@host"}`:                    `"code":"bad_url"`,
		`{"url":"http://"}`:                                `"code":"bad_url"`,
		`{"url":"host","name":"a\nb"}`:                     `"code":"bad_label"`,
		`{"url":"host","password":"pw"}`:                   `"code":"bad_credentials"`,
		`{"url":"https://host","fingerprint":"AB:CD"}`:     `"code":"bad_fingerprint"`,
		`{"url":"` + redirects.URL + `"}`:                  `"location":"https://kula.example"`,
		`{"url":"` + needsLogin.URL + `"}`:                 `"state":"signin"`,
		`{"url":"` + notKula.URL + `"}`:                    `"state":"not_kula"`,
		`{"url":"` + fake.URL + `/wrong/path"}`:            `"state":"not_kula"`,
		fmt.Sprintf(`{"url":"127.0.0.1:%d"}`, freePort(t)): `"state":"unreachable"`,
	} {
		if resp, got := h.request("POST", "/api/hub/instances", body); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(got, want) {
			t.Errorf("adding %s = %d %s; want 422 with %s", body, resp.StatusCode, got, want)
		}
	}
	if kept := h.store.all(); len(kept) != 0 {
		t.Fatalf("kept %+v", kept)
	}

	// One that is away can be kept all the same. Its dashboard is told to wait.
	resp, body := h.request("POST", "/api/hub/instances", fmt.Sprintf(`{"url":"127.0.0.1:%d","force":true}`, freePort(t)))
	if kept := h.store.all(); resp.StatusCode != http.StatusOK || len(kept) != 1 {
		t.Fatalf("saving anyway = %d %s, kept %+v", resp.StatusCode, body, kept)
	}
	away := h.store.all()[0].ID
	for _, path := range []string{"/api/current", "/api/config", "/ws"} {
		if resp, _ := h.request("GET", "/i/"+away+path, ""); resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
			t.Errorf("%s of an instance that is away = %d, want 503 and when to ask again", path, resp.StatusCode)
		}
	}

	// A user who may not read a password may not send it elsewhere either.
	id := h.add(`{"url":"` + fake.URL + `","username":"admin","password":"kept secret"}`)
	resp, body = h.request("PUT", "/api/hub/instances/"+id, `{"url":"`+other.URL+`","username":"admin","password":null}`)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "password_again") || len(other.asked("/api/auth/status")) != 0 {
		t.Errorf("another address with the kept password = %d %s, asked there %d times; want it refused before", resp.StatusCode, body, len(other.asked("/api/auth/status")))
	}
	before := h.conn(id)
	resp, body = h.request("PUT", "/api/hub/instances/"+id, `{"url":"`+fake.URL+`","username":"admin","password":null,"name":"Renamed"}`)
	if in, _ := h.store.get(id); resp.StatusCode != http.StatusOK || in.Password != "kept secret" || in.Name != "Renamed" || h.conn(id) != before {
		t.Errorf("renaming = %d %s: %+v; want the password kept, and the connection", resp.StatusCode, body, in)
	}
	if resp, body = h.request("PUT", "/api/hub/instances/"+id, `{"url":"`+other.URL+`","username":"admin","password":"new"}`); resp.StatusCode != http.StatusOK {
		t.Errorf("another address with its password = %d %s", resp.StatusCode, body)
	}
}

// TestAnInstanceComesOnlineWithItsSummary: the overview is sent out at once
// when an instance comes online, and its card needs figures to show.
func TestAnInstanceComesOnlineWithItsSummary(t *testing.T) {
	fake := startFake(t)
	made, first := make(chan *conn, 1), make(chan view, 1)
	var once sync.Once
	c := connect(newUpstream(Instance{ID: "a", URL: fake.URL}, nil), func() {
		once.Do(func() { first <- (<-made).view() })
	})
	defer c.close()
	made <- c
	if v := <-first; v.State != stateOnline || v.Summary == nil {
		t.Errorf("announced as %q (%+v) with the summary %+v, want it online with one", v.State, v.Problem, v.Summary)
	}
}

// TestAnInstanceThatComesBack: the hub finds its way back by itself, and after
// a session that ended signs in once, not at every try.
func TestAnInstanceThatComesBack(t *testing.T) {
	fake := startFake(t)
	var mu sync.Mutex
	session, logins := "", 0
	valid := func(r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		return session != "" && r.Header.Get("Authorization") == "Bearer "+session
	}
	fake.set("/api/auth/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"auth_required":true,"authenticated":%t}`, valid(r))
	})
	fake.set("/api/login", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		logins++
		session = fmt.Sprintf("token-%d", logins)
		http.SetCookie(w, &http.Cookie{Name: "__Host-kula_session", Value: session})
		_, _ = io.WriteString(w, `{}`)
	})
	h := startHub(t, nil)
	id := h.add(`{"url":"` + fake.URL + `","username":"admin","password":"pw"}`)
	if logins != 1 {
		t.Errorf("adding an instance signs in %d times, want once: Kula counts them", logins)
	}

	mu.Lock()
	session = "" // as when Kula lost its sessions
	mu.Unlock()
	before := h.conn(id).live()
	fake.breakOff()
	waitFor(t, "the instance to be back", func() bool { now := h.conn(id).live(); return now != nil && now != before })
	mu.Lock()
	defer mu.Unlock()
	if logins != 2 {
		t.Errorf("signed in %d times, want once more", logins)
	}
}

// TestStoreRefusesAFileItCannotKeep: starting with an empty list instead would
// have the next change overwrite what is there.
func TestStoreRefusesAFileItCannotKeep(t *testing.T) {
	for name, content := range map[string]string{
		"cut off":      `{"instances":[{"id":"a"`,
		"an id twice":  `{"instances":[{"id":"a","url":"http://x"},{"id":"a","url":"http://y"}]}`,
		"an id's path": `{"instances":[{"id":"../a","url":"http://x"}]}`,
		"no url":       `{"instances":[{"id":"a"}]}`,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "instances.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := openStore(dir); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
	dir := t.TempDir()
	if err := os.Symlink("/dev/null", filepath.Join(dir, "instances.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := openStore(dir); err == nil {
		t.Error("a link: opened")
	}
}

// TestTrend: the hour of a card is made of what the instance recorded, whose
// points can be of several minutes, and of the samples since.
func TestTrend(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 30, 0, time.UTC)
	var cpu trend
	if err := addHistory(&cpu, []byte(`{"samples":[
		{"ts":"2026-01-01T10:00:00Z","dur":60000000000,"data":{"cpu":{"total":{"usage":99}}}},
		{"ts":"2026-01-01T11:56:00Z","dur":120000000000,"data":{"cpu":{"total":{"usage":10}}}},
		{"ts":"2026-01-01T11:57:00Z","dur":60000000000,"data":null},
		{"ts":"2026-01-01T11:59:30Z","dur":60000000000,"data":{"cpu":{"total":{"usage":40}}}}]}`)); err != nil {
		t.Fatal(err)
	}
	cpu.add(now, 100, 10)
	cpu.add(now, 40, 20)
	values := cpu.values(now)
	if want := []int{-1, 10, 10, -1, -1, 40, 40, 60}; !slices.Equal(values[trendMinutes-len(want):], want) {
		t.Errorf("the last minutes are %v, want %v", values[trendMinutes-len(want):], want)
	}
	if i := slices.IndexFunc(values, func(v int) bool { return v >= 0 }); i != trendMinutes-7 {
		t.Errorf("the hour begins with a reading at %d: %v", i, values)
	}
}
