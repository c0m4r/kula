package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"regexp"
	"strings"
	"testing"

	"kula/internal/config"
	"kula/internal/i18n"
)

func mustReadStatic(t *testing.T, name string) []byte {
	t.Helper()
	source, err := staticFS.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// embeddedWOFF2 returns the URL path of an embedded WOFF2 font, or "" when
// the tree ships none (addons/packaging/remove_fonts.sh deletes them all).
func embeddedWOFF2(t *testing.T) string {
	t.Helper()
	var found string
	err := fs.WalkDir(staticFS, "static", func(path string, d fs.DirEntry, err error) error {
		if err == nil && found == "" && !d.IsDir() && strings.HasSuffix(path, ".woff2") {
			found = strings.TrimPrefix(path, "static")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// Every font a stylesheet points at must be embedded, or the dashboard
// silently falls back to system fonts. The packaging helpers remove the game
// stylesheet and the fonts, so the sheets and fonts are taken from the tree.
func TestStylesheetFontsAreEmbedded(t *testing.T) {
	fontURL := regexp.MustCompile(`url\('(fonts/[^']+)'\)`)
	sheets, err := fs.Glob(staticFS, "static/*.css")
	if err != nil || len(sheets) == 0 {
		t.Fatalf("no embedded stylesheets (err %v)", err)
	}
	_, statErr := fs.Stat(staticFS, "static/fonts")
	fontsShipped := statErr == nil
	for _, sheet := range sheets {
		css, err := staticFS.ReadFile(sheet)
		if err != nil {
			t.Fatal(err)
		}
		matches := fontURL.FindAllStringSubmatch(string(css), -1)
		// Guards the pattern itself: a sheet that stops matching it would
		// otherwise pass without checking anything.
		if len(matches) == 0 && fontsShipped {
			t.Errorf("%s references no fonts", sheet)
		}
		for _, match := range matches {
			if _, err := fs.Stat(staticFS, "static/"+match[1]); err != nil {
				t.Errorf("%s references %s, which is not embedded: %v", sheet, match[1], err)
			}
		}
	}
}

func TestWOFF2FontServedWithoutGzip(t *testing.T) {
	font := embeddedWOFF2(t)
	if font == "" {
		t.Skip("no WOFF2 font is embedded (fonts removed for packaging)")
	}
	s := NewServer(config.WebConfig{UI: true, EnableCompression: true}, config.GlobalConfig{}, nil, nil, t.TempDir(), config.OllamaConfig{})
	handler := s.buildHandler()

	req := httptest.NewRequest(http.MethodGet, "http://localhost"+font, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET font = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "font/woff2" {
		t.Errorf("Content-Type = %q, want font/woff2", got)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want none for an already-compressed font", got)
	}
	if !strings.HasPrefix(rec.Body.String(), "wOF2") {
		t.Error("font body is not WOFF2")
	}

	// Other assets are still compressed.
	req = httptest.NewRequest(http.MethodGet, "http://localhost/style.css", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Errorf("style.css Content-Encoding = %q, want gzip", got)
	}
}

// Chart.js must stay off the render path: every Chart.js script is deferred,
// and deferred scripts run in document order before the app module that
// uses the Chart global.
func TestChartJSScriptsDeferred(t *testing.T) {
	page, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	source := string(page)
	scripts := regexp.MustCompile(`<script\b[^>]*>`).FindAllStringIndex(source, -1)
	appModule, chartScripts := -1, 0
	for _, loc := range scripts {
		tag := source[loc[0]:loc[1]]
		if strings.Contains(tag, `src="js/app/main.js"`) {
			appModule = loc[0]
		}
		if !strings.Contains(tag, `src="js/chartjs/`) {
			continue
		}
		chartScripts++
		if !regexp.MustCompile(`\sdefer[\s>]`).MatchString(tag) {
			t.Errorf("Chart.js script is render-blocking, want defer: %s", tag)
		}
		if appModule >= 0 {
			t.Errorf("Chart.js script loads after the app module: %s", tag)
		}
	}
	if chartScripts == 0 || appModule < 0 {
		t.Fatalf("found %d Chart.js scripts and app module at %d", chartScripts, appModule)
	}
}

// A browser checks a module's integrity only where the page names the module:
// the entry <script type="module"> carries its own, and every module it imports,
// directly or not, needs a <link rel="modulepreload"> with integrity, or it is
// fetched and run unchecked. Every page template is rendered, and every
// first-party script it loads or preloads must carry the hash of the bytes
// served for it.
func TestPagesLoadEveryScriptWithIntegrity(t *testing.T) {
	// With the assistant enabled, so the page carries its modules: main.js
	// imports them only then (TestAIPanelOnlyOnPagesThatMayUseIt).
	s := NewServer(config.WebConfig{UI: true, MinifyAssets: true, Security: config.SecurityConfig{Headers: true}},
		config.GlobalConfig{EasterEgg: true}, nil, nil, t.TempDir(),
		config.OllamaConfig{Enabled: true, URL: "http://localhost:11434", Model: "llama3", Timeout: "5s"})
	pages, err := fs.Glob(staticFS, "static/*.html")
	if err != nil || len(pages) == 0 {
		t.Fatalf("Glob(static/*.html) = %v, %v", pages, err)
	}
	tags := regexp.MustCompile(`<(script|link)\b[^>]*>`)
	attributes := regexp.MustCompile(`\s([a-zA-Z-]+)(?:\s*=\s*"([^"]*)")?`)
	// Read from the served (minified) bytes, which carry no comments. Only
	// specifiers naming a script count: a bare string after "from" does not.
	imports := regexp.MustCompile(`(?:\bfrom|\bimport)\s*\(?\s*["']([^"'\n]+\.m?js)["']`)
	modules := 0
	for _, page := range pages {
		name := strings.TrimPrefix(page, "static/")
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req = req.WithContext(context.WithValue(req.Context(), nonceKey, "nonce"))
		rec := httptest.NewRecorder()
		s.renderTemplate(rec, req, name)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s rendered with status %d", name, rec.Code)
		}

		var entries []string
		preloads := map[string]string{}
		for _, tag := range tags.FindAllStringSubmatch(rec.Body.String(), -1) {
			attrs := map[string]string{}
			for _, attr := range attributes.FindAllStringSubmatch(tag[0], -1) {
				attrs[strings.ToLower(attr[1])] = html.UnescapeString(attr[2])
			}
			switch {
			case tag[1] == "script" && attrs["src"] != "":
				if want := s.sriHashes[attrs["src"]]; want == "" || attrs["integrity"] != want {
					t.Errorf("%s: %s loads without the integrity of its served bytes: %s", name, attrs["src"], tag[0])
				}
				if attrs["type"] == "module" {
					entries = append(entries, attrs["src"])
				}
			case tag[1] == "script" && attrs["type"] == "module":
				t.Errorf("%s: an inline module's imports are not checked here; load it from a file: %s", name, tag[0])
			case tag[1] == "link" && attrs["rel"] == "modulepreload":
				// A preload fills the module map the page's imports and
				// entry scripts then take the module from, so a preload
				// without the right hash would let even an entry run
				// unchecked.
				if want := s.sriHashes[attrs["href"]]; want == "" || attrs["integrity"] != want {
					t.Errorf("%s: %s is preloaded without the integrity of its served bytes: %s", name, attrs["href"], tag[0])
				}
				preloads[attrs["href"]] = attrs["integrity"]
			}
		}

		// Walk the import graph from the entry modules, whose own tags carry
		// their integrity; every module they import needs a preload.
		isEntry := map[string]bool{}
		for _, entry := range entries {
			isEntry[entry] = true
		}
		seen := map[string]bool{}
		queue := append([]string(nil), entries...)
		for len(queue) > 0 {
			module := queue[0]
			queue = queue[1:]
			if seen[module] {
				continue
			}
			seen[module] = true
			modules++
			if _, preloaded := preloads[module]; !preloaded && !isEntry[module] {
				t.Errorf("%s loads %s without a <link rel=\"modulepreload\"> carrying its integrity", name, module)
			}
			source, err := s.readStatic("static/" + module)
			if err != nil {
				t.Errorf("%s loads %s, which is not embedded: %v", name, module, err)
				continue
			}
			for _, spec := range imports.FindAllSubmatch(source, -1) {
				target := string(spec[1])
				if !strings.HasPrefix(target, "./") && !strings.HasPrefix(target, "../") {
					t.Errorf("%s imports %q: first-party modules import each other by relative path", module, target)
					continue
				}
				queue = append(queue, path.Join(path.Dir(module), target))
			}
		}
	}
	if modules == 0 {
		t.Fatal("no page loads a module; the template parsing above no longer matches the pages")
	}
}

// A page carries its response's CSP nonce, so no page template may be stored
// by the browser or a shared cache, nor revalidated against an ETag.
func TestPagesAreNeverStored(t *testing.T) {
	s := NewServer(config.WebConfig{UI: true, EnableCompression: true, Security: config.SecurityConfig{Headers: true}},
		config.GlobalConfig{EasterEgg: true}, nil, nil, t.TempDir(), config.OllamaConfig{})
	pages, err := fs.Glob(staticFS, "static/*.html")
	if err != nil || len(pages) == 0 {
		t.Fatalf("Glob(static/*.html) = %v, %v", pages, err)
	}
	for _, page := range pages {
		name := strings.TrimPrefix(page, "static/")
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req = req.WithContext(context.WithValue(req.Context(), nonceKey, "nonce"))
		rec := httptest.NewRecorder()
		s.renderTemplate(rec, req, name)
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", name, got)
		}
	}
	// Through the routes and the gzip middleware, too.
	handler := s.buildHandler()
	for _, route := range []string{"/", "/index.html"} {
		req := httptest.NewRequest(http.MethodGet, "http://localhost"+route, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("ETag") != "" {
			t.Errorf("GET %s = %d, Cache-Control %q, ETag %q; want 200, no-store and no ETag",
				route, rec.Code, rec.Header().Get("Cache-Control"), rec.Header().Get("ETag"))
		}
	}
}

// The theme is resolved by a nonce'd inline script at the top of <body>, from
// the server default rendered into the page, before anything paints.
func TestIndexResolvesThemeBeforePaint(t *testing.T) {
	for _, tc := range []struct{ theme, want string }{
		{"light", `data-default-theme="light"`},
		{`"><script>alert(1)</script>`, `data-default-theme="&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt;"`},
	} {
		s := NewServer(config.WebConfig{UI: true, Security: config.SecurityConfig{Headers: true}}, config.GlobalConfig{DefaultTheme: tc.theme}, nil, nil, t.TempDir(), config.OllamaConfig{})
		rec := httptest.NewRecorder()
		s.securityMiddleware(http.HandlerFunc(s.handleIndex)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		body := rec.Body.String()

		start := strings.Index(body, "<body ")
		if start < 0 || !strings.HasPrefix(body[start:], "<body "+tc.want+">") {
			t.Fatalf("default theme %q: body tag not rendered as %s", tc.theme, tc.want)
		}
		nonce := regexp.MustCompile(`'nonce-([^']+)'`).FindStringSubmatch(rec.Header().Get("Content-Security-Policy"))
		if nonce == nil {
			t.Fatal("CSP has no nonce")
		}
		// The template HTML-escapes the base64 nonce ("+" becomes "&#43;").
		rest := html.UnescapeString(body[start:])
		script := strings.Index(rest, `<script nonce="`+nonce[1]+`">`)
		content := strings.Index(rest, "<div")
		if script < 0 || content < 0 || script > content {
			t.Fatalf("theme script (at %d) must precede the first element (at %d) and carry the CSP nonce", script, content)
		}
		if !strings.Contains(rest[script:content], "classList.add('light-mode')") {
			t.Error("theme script does not apply the light theme")
		}
	}
}

// Blocked site data makes every localStorage access throw, and a module that
// throws while it loads stops the dashboard, so modules keep preferences
// through prefs.js. tv-mode.js stays import-free for the Node tests and guards
// its own calls.
func TestDashboardStorageGoesThroughPrefs(t *testing.T) {
	modules, err := fs.Glob(staticFS, "static/js/app/*.js")
	if err != nil || len(modules) == 0 {
		t.Fatalf("Glob(static/js/app/*.js) = %v, %v", modules, err)
	}
	direct := regexp.MustCompile(`\blocalStorage\s*[.[]`)
	for _, module := range modules {
		if name := strings.TrimPrefix(module, "static/js/app/"); name == "prefs.js" || name == "tv-mode.js" {
			continue
		}
		source, err := staticFS.ReadFile(module)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", module, err)
		}
		if at := direct.FindIndex(source); at != nil {
			line := bytes.Count(source[:at[0]], []byte("\n")) + 1
			t.Errorf("%s:%d uses localStorage directly; read and write it through prefs.js", module, line)
		}
	}
}

// TestPageHasTheElementsItsModulesLookUp: a module goes on without an element
// it does not find, so an id changed on one side only leaves a dead button. An
// element that is not in the page is one a module makes, naming its id again.
func TestPageHasTheElementsItsModulesLookUp(t *testing.T) {
	page := string(mustReadStatic(t, "static/index.html"))
	modules, err := fs.Glob(staticFS, "static/js/app/*.js")
	if err != nil {
		t.Fatal(err)
	}
	var sources strings.Builder
	for _, module := range modules {
		sources.Write(mustReadStatic(t, module))
	}
	lookups := map[string]int{}
	for _, match := range regexp.MustCompile(`(?:getElementById\('|querySelector(?:All)?\('#)([\w-]+)'`).FindAllStringSubmatch(sources.String(), -1) {
		lookups[match[1]]++
	}
	for id, looked := range lookups {
		if !strings.Contains(page, `id="`+id+`"`) && !strings.Contains(sources.String(), `id="`+id+`"`) &&
			strings.Count(sources.String(), "'"+id+"'") <= looked {
			t.Errorf("a module looks up #%s, which is neither in the page nor made by a module", id)
		}
	}
	if len(lookups) < 80 {
		t.Errorf("found only %d ids: the way modules look up elements has changed", len(lookups))
	}
}

// TestPageSpeaksToScreenReaders: a button that shows a symbol alone has a
// translated name, and what an announcement says is read out.
func TestPageSpeaksToScreenReaders(t *testing.T) {
	page := string(mustReadStatic(t, "static/index.html"))
	tag, word := regexp.MustCompile(`<[^>]*>`), regexp.MustCompile(`[\pL\pN]`)
	buttons := regexp.MustCompile(`(?s)<button[^>]*>.*?</button>`).FindAllString(page, -1)
	for _, button := range buttons {
		named := strings.Contains(button, "data-i18n") || strings.Contains(button, "aria-labelledby") ||
			word.MatchString(tag.ReplaceAllString(button, ""))
		if !named && !strings.HasSuffix(button, "></button>") { // an empty one is filled by a module
			t.Errorf("this button has no name:\n%s", button)
		}
	}
	announcements := regexp.MustCompile(`<[^>]*id="[\w-]+-announcement"[^>]*>`).FindAllString(page, -1)
	for _, announcement := range announcements {
		if !strings.Contains(announcement, `aria-live="polite"`) {
			t.Errorf("this announcement is not a live region:\n%s", announcement)
		}
	}
	if len(buttons) < 50 || len(announcements) < 2 {
		t.Errorf("found %d buttons and %d announcements", len(buttons), len(announcements))
	}
}

// TestPagesAskOnlyForKnownTranslations: a key en.json does not have shows as the
// key itself, in every language. Keys a module computes are not seen here.
func TestPagesAskOnlyForKnownTranslations(t *testing.T) {
	raw, err := i18n.GetRawLocale("en")
	if err != nil {
		t.Fatal(err)
	}
	var english map[string]string
	if err := json.Unmarshal(raw, &english); err != nil {
		t.Fatal(err)
	}
	asked := []*regexp.Regexp{
		regexp.MustCompile(`data-i18n(?:-[a-z-]+)?="(\w+)"`),
		regexp.MustCompile(`\b(?:i18n\.t|i18n\.format|translate|t)\(\s*'(\w+)'`),
		regexp.MustCompile(`\b(?:i18n\.t|translate|t)\([^()]*\?\s*'(\w+)'\s*:\s*'(\w+)'\s*\)`),
	}
	// The system page looks up "si_" and the name, then the name alone.
	label := regexp.MustCompile(`\b(?:label|rawLabel|countedLabel)\('(\w+)'`)
	checked := 0
	err = fs.WalkDir(staticFS, "static", func(name string, _ fs.DirEntry, err error) error {
		if err != nil || (path.Ext(name) != ".html" && path.Dir(name) != "static/js/app") {
			return err
		}
		source := mustReadStatic(t, name)
		if path.Base(name) == "system-info.js" {
			for _, match := range label.FindAllSubmatch(source, -1) {
				checked++
				if key := string(match[1]); english["si_"+key] == "" && english[key] == "" {
					t.Errorf("%s asks for the label %q, which en.json does not have", name, key)
				}
			}
		}
		for _, pattern := range asked {
			for _, match := range pattern.FindAllSubmatch(source, -1) {
				for _, key := range match[1:] {
					checked++
					if english[string(key)] == "" {
						t.Errorf("%s asks for the translation %q, which en.json does not have", name, key)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 200 {
		t.Errorf("found only %d keys: the way pages ask for a translation has changed", checked)
	}
	t.Logf("%d keys checked", checked)
}

// Chart.js binds its dataset controllers again only in update(), which a chart
// that is off screen defers, so a chart that loses a dataset must update at
// once or its next live point throws and no chart is drawn again. Datasets are
// removed through dropDatasets (chart-envelope.js), which does that.
func TestChartDatasetsAreDroppedThroughTheHelper(t *testing.T) {
	modules, err := fs.Glob(staticFS, "static/js/app/*.js")
	if err != nil || len(modules) == 0 {
		t.Fatalf("Glob(static/js/app/*.js) = %v, %v", modules, err)
	}
	direct := regexp.MustCompile(`\.datasets\s*=[^=;\n]*\.(?:filter|slice)\(|\.datasets\.(?:splice|pop|shift)\(`)
	for _, module := range modules {
		source, err := staticFS.ReadFile(module)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", module, err)
		}
		if at := direct.FindIndex(source); at != nil {
			line := bytes.Count(source[:at[0]], []byte("\n")) + 1
			t.Errorf("%s:%d removes chart datasets directly; use dropDatasets from chart-envelope.js", module, line)
		}
	}
}

// Static assets revalidate with an ETag of the served bytes: a match is a 304
// with no body (and no gzip framing), anything else is the full asset. Every
// request for one is answered from the same bytes, compressed once: a copy or
// a compressor for each is memory a client holds while it takes no answer.
func TestStaticAssetsRevalidate(t *testing.T) {
	paths := []string{"/js/app/main.js", "/style.css"}
	if font := embeddedWOFF2(t); font != "" {
		paths = append(paths, font)
	}
	for _, compress := range []bool{true, false} {
		s := NewServer(config.WebConfig{UI: true, MinifyAssets: true, EnableCompression: compress}, config.GlobalConfig{}, nil, nil, t.TempDir(), config.OllamaConfig{})
		handler := s.buildHandler()
		get := func(path, ifNoneMatch string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			if ifNoneMatch != "" {
				req.Header.Set("If-None-Match", ifNoneMatch)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			return rec
		}

		for _, path := range paths {
			served, err := s.readStatic("static" + path)
			if err != nil {
				t.Fatal(err)
			}
			if again, _ := s.readStatic("static" + path); &again[0] != &served[0] {
				t.Errorf("%s is read anew for each request", path)
			}
			sum := sha256.Sum256(served)
			want := `W/"` + hex.EncodeToString(sum[:16]) + `"`

			rec := get(path, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("compress=%v GET %s = %d", compress, path, rec.Code)
			}
			etag := rec.Header().Get("ETag")
			if etag != want {
				t.Errorf("compress=%v %s ETag = %q, want %q (hash of the served bytes)", compress, path, etag, want)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
				t.Errorf("compress=%v %s Cache-Control = %q, want no-cache", compress, path, got)
			}
			body := rec.Body.Bytes()
			if rec.Header().Get("Content-Encoding") == "gzip" {
				if !bytes.Equal(body, s.gzipped["static"+path]) {
					t.Errorf("%s was compressed for this request", path)
				}
				zr, err := gzip.NewReader(bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				if body, err = io.ReadAll(zr); err != nil {
					t.Fatal(err)
				}
			}
			if !bytes.Equal(body, served) {
				t.Errorf("compress=%v %s body differs from the served asset", compress, path)
			}

			for _, match := range []string{etag, strings.TrimPrefix(etag, "W/"), `"other", ` + etag, "*"} {
				rec = get(path, match)
				if rec.Code != http.StatusNotModified {
					t.Errorf("compress=%v %s If-None-Match %s = %d, want 304", compress, path, match, rec.Code)
				}
				if rec.Body.Len() != 0 || rec.Header().Get("Content-Encoding") != "" {
					t.Errorf("compress=%v %s 304 carries a body (%d bytes) or Content-Encoding %q", compress, path, rec.Body.Len(), rec.Header().Get("Content-Encoding"))
				}
				if rec.Header().Get("ETag") != etag {
					t.Errorf("compress=%v %s 304 without its ETag", compress, path)
				}
			}
			if rec = get(path, `W/"stale"`); rec.Code != http.StatusOK {
				t.Errorf("compress=%v %s stale If-None-Match = %d, want 200", compress, path, rec.Code)
			}
		}

		// A proxy may ask for an upgrade with every request, as nginx does with
		// the guide's settings for the WebSocket.
		varies := 0
		if compress {
			varies = 1
		}
		for _, header := range [][2]string{{"Accept", "*/*"}, {"Connection", "upgrade"}, {"Accept", "text/event-stream"}} {
			req := httptest.NewRequest(http.MethodGet, "http://localhost/style.css", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			req.Header.Set(header[0], header[1])
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			vary, encoded := strings.Join(rec.Header().Values("Vary"), ","), rec.Header().Get("Content-Encoding") == "gzip"
			if strings.Count(vary, "Accept-Encoding") != varies || encoded != compress {
				t.Errorf("compress=%v, %s: %s: gzipped %v, Vary = %q", compress, header[0], header[1], encoded, vary)
			}
		}
	}

	// The tag follows the served bytes, so minifying changes it.
	minified := NewServer(config.WebConfig{UI: true, MinifyAssets: true}, config.GlobalConfig{}, nil, nil, t.TempDir(), config.OllamaConfig{})
	plain := NewServer(config.WebConfig{UI: true}, config.GlobalConfig{}, nil, nil, t.TempDir(), config.OllamaConfig{})
	if minified.etags["static/js/app/main.js"] == plain.etags["static/js/app/main.js"] {
		t.Error("minified and original main.js share an ETag")
	}
}

func TestEtagMatches(t *testing.T) {
	const tag = `W/"abc"`
	for header, want := range map[string]bool{
		`W/"abc"`:         true,
		`"abc"`:           true,
		`"x", W/"abc"`:    true,
		`*`:               true,
		`"abcd"`:          false,
		`W/"ab"`:          false,
		`"x",  "y"`:       false,
		`W/"abc"garbage"`: false,
	} {
		if got := etagMatches(header, tag); got != want {
			t.Errorf("etagMatches(%q) = %v, want %v", header, got, want)
		}
	}
}

// The gzip middleware takes a compressor only for a body: an empty response
// that never sent a header goes out unencoded, one whose header promised gzip
// gets a valid empty stream, and flushes before and between writes keep the
// stream decodable. Pooled writers must not leak one response into the next.
// A body its handler encoded is left alone, and so is every body while
// maxCompressing answers have a compressor: each keeps it until it is sent.
func TestGzipMiddlewareResponses(t *testing.T) {
	limits := newCompressorLimiter(config.WebConfig{})
	getFrom := func(client string, h http.HandlerFunc) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = net.JoinHostPort(client, "1234")
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		gzipMiddleware(h, "", limits).ServeHTTP(rec, req)
		return rec
	}
	get := func(h http.HandlerFunc) *httptest.ResponseRecorder { return getFrom("192.0.2.1", h) }
	decode := func(t *testing.T, rec *httptest.ResponseRecorder) string {
		t.Helper()
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("invalid gzip stream %q: %v", rec.Body.Bytes(), err)
		}
		body, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("invalid gzip stream: %v", err)
		}
		return string(body)
	}

	rec := get(func(http.ResponseWriter, *http.Request) {})
	if got := rec.Header().Get("Content-Encoding"); got != "" || rec.Body.Len() != 0 {
		t.Errorf("silent handler: Content-Encoding %q, body %q; want neither", got, rec.Body.Bytes())
	}

	rec = get(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	if rec.Code != http.StatusInternalServerError || decode(t, rec) != "" {
		t.Errorf("header-only response: status %d", rec.Code)
	}

	for _, status := range []int{http.StatusNotModified, http.StatusNoContent} {
		rec = get(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		if got := rec.Header().Get("Content-Encoding"); rec.Code != status || got != "" || rec.Body.Len() != 0 {
			t.Errorf("%d: Content-Encoding %q, body %q; want neither", status, got, rec.Body.Bytes())
		}
	}

	for i := range 3 {
		want := strings.Repeat(fmt.Sprintf("response %d ", i), 100)
		rec = get(func(w http.ResponseWriter, _ *http.Request) {
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, want[:50])
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, want[50:])
		})
		if got := decode(t, rec); got != want {
			t.Errorf("flushed response %d decoded to %q", i, got)
		}
	}

	plain := func(encoding string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			if encoding != "" {
				w.Header().Set("Content-Encoding", encoding)
			}
			w.Header().Set("Content-Length", "5")
			_, _ = io.WriteString(w, "as is")
		}
	}
	if rec = get(plain("br")); rec.Header().Get("Content-Encoding") != "br" || rec.Header().Get("Content-Length") != "5" || rec.Body.String() != "as is" {
		t.Errorf("a body its handler encoded: headers %v, body %q", rec.Header(), rec.Body.Bytes())
	}
	if limits.open != 0 {
		t.Fatalf("%d answers kept their compressor", limits.open)
	}
	// One client has its share, and all of them together no more than there are.
	clients := []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4"}
	for i, client := range clients {
		if rec = getFrom(client, plain("")); decode(t, rec) != "as is" || rec.Header().Get("Content-Length") != "" {
			t.Errorf("with the compressors of %d other clients in use: headers %v", i, rec.Header())
		}
		for range maxCompressing / len(clients) {
			if !limits.admit(client) {
				t.Fatalf("%s has fewer than %d compressors", client, maxCompressing/len(clients))
			}
		}
		if rec = getFrom(client, plain("")); rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Content-Length") != "5" || rec.Body.String() != "as is" {
			t.Errorf("with every compressor of its own in use: headers %v, body %q", rec.Header(), rec.Body.Bytes())
		}
	}
	if rec = getFrom("192.0.2.5", plain("")); rec.Header().Get("Content-Encoding") != "" {
		t.Errorf("with every compressor in use: headers %v", rec.Header())
	}
	limits.release(clients[0])
	if rec = get(plain("")); decode(t, rec) != "as is" {
		t.Errorf("with a compressor free again: headers %v", rec.Header())
	}
}

// The AI proxy streams uncompressed; that exclusion must hold under a base
// path, where the middleware sees the prefixed path.
func TestGzipSkipsOllamaUnderBasePath(t *testing.T) {
	for _, base := range []string{"", "/kula"} {
		s := NewServer(config.WebConfig{UI: true, EnableCompression: true, BasePath: base},
			config.GlobalConfig{}, nil, nil, t.TempDir(), config.OllamaConfig{})
		handler := s.buildHandler()
		for path, gzipped := range map[string]bool{"/api/ollama/models": false, "/style.css": true} {
			req := httptest.NewRequest(http.MethodGet, base+path, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if got := rec.Header().Get("Content-Encoding") == "gzip"; got != gzipped {
				t.Errorf("base %q %s: gzipped = %v, want %v", base, path, got, gzipped)
			}
		}
	}
}

// TestAIPanelOnlyOnPagesThatMayUseIt: the AI panel's markup and modules are
// left out of a page whose server has the assistant off, but only when auth
// is off too. Behind auth the public page cannot leave them out without
// telling every visitor whether the assistant is enabled.
func TestAIPanelOnlyOnPagesThatMayUseIt(t *testing.T) {
	enabled := config.OllamaConfig{Enabled: true, URL: "http://localhost:11434", Model: "llama3", Timeout: "5s"}
	for _, tc := range []struct {
		name   string
		auth   bool
		ollama config.OllamaConfig
		want   bool
	}{
		{"assistant off, no auth", false, config.OllamaConfig{}, false},
		{"assistant on, no auth", false, enabled, true},
		{"assistant off, auth", true, config.OllamaConfig{}, true},
		{"assistant on, auth", true, enabled, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			web := config.WebConfig{UI: true, Auth: config.AuthConfig{Enabled: tc.auth}}
			s := NewServer(web, config.GlobalConfig{}, nil, nil, t.TempDir(), tc.ollama)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req = req.WithContext(context.WithValue(req.Context(), nonceKey, "nonce"))
			rec := httptest.NewRecorder()
			s.renderTemplate(rec, req, "index.html")
			if rec.Code != http.StatusOK {
				t.Fatalf("index.html rendered with status %d", rec.Code)
			}
			page := rec.Body.String()
			for _, part := range []string{
				`id="ai-panel"`, `id="btn-ai"`,
				`href="js/app/ollama.js"`, `href="js/app/ai-stream.js"`,
				`href="js/app/ai-markdown.js"`, `href="js/app/ai-chart-csv.js"`,
			} {
				if got := strings.Contains(page, part); got != tc.want {
					t.Errorf("page has %s = %v, want %v", part, got, tc.want)
				}
			}
		})
	}
	// main.js must not import the panel statically, or every page loads it.
	main, err := fs.ReadFile(staticFS, "static/js/app/main.js")
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`from\s*["']\./ollama\.js["']`).Match(main) {
		t.Error("main.js imports ollama.js statically")
	}
}
