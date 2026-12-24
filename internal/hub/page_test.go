package hub

import (
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"kula/internal/i18n"
)

// TestPagesLoadEveryScriptWithIntegrity: as the test of that name for Kula's
// own page, over the wire: every script the hub's page and a dashboard in it
// load, directly or not, is named in the page with the hash of what is served.
func TestPagesLoadEveryScriptWithIntegrity(t *testing.T) {
	fake := startFake(t)
	// With the assistant, whose modules only a page that has it loads.
	fake.set("/api/config", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"ollama_enabled":true}`) })
	h := startHub(t, nil)
	id := h.add(`{"url":"` + fake.URL + `"}`)

	tags := regexp.MustCompile(`<(?:script|link)\b[^>]*\b(?:src|href)="([^"]+\.js)"[^>]*>`)
	integrity := regexp.MustCompile(`\bintegrity="([^"]+)"`)
	imports := regexp.MustCompile(`(?:\bfrom|\bimport)\s*\(?\s*["']([^"'\n]+\.js)["']`)
	for page, entry := range map[string]string{"/": "hub/main.js", "/i/" + id + "/": "js/app/main.js"} {
		resp, body := h.request("GET", page, "")
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s = %d, Cache-Control %q", page, resp.StatusCode, resp.Header.Get("Cache-Control"))
		}
		want := "frame-ancestors 'none'"
		if page != "/" {
			want = "frame-ancestors 'self'" // the hub's page frames it, and nobody else
		}
		if policy := resp.Header.Get("Content-Security-Policy"); !strings.Contains(policy, want) || strings.Contains(policy, "unsafe") {
			t.Errorf("%s: the policy is %q, want %s in it", page, policy, want)
		}

		hashes := map[string]string{}
		for _, tag := range tags.FindAllStringSubmatch(body, -1) {
			if hash := integrity.FindStringSubmatch(tag[0]); hash != nil {
				hashes[tag[1]] = html.UnescapeString(hash[1])
			}
		}
		queue, seen := []string{entry}, map[string]bool{}
		for len(queue) > 0 {
			script := queue[0]
			queue = queue[1:]
			if seen[script] {
				continue
			}
			seen[script] = true
			resp, source := h.request("GET", page+script, "")
			sum := sha512.Sum384([]byte(source))
			if got := "sha384-" + base64.StdEncoding.EncodeToString(sum[:]); resp.StatusCode != http.StatusOK || hashes[script] != got {
				t.Errorf("%s loads %s (%d) with the integrity %q, want %s", page, script, resp.StatusCode, hashes[script], got)
			}
			for _, spec := range imports.FindAllStringSubmatch(source, -1) {
				queue = append(queue, path.Join(path.Dir(script), spec[1]))
			}
		}
		if len(seen) < 5 {
			t.Errorf("%s loads only %v; the parsing above no longer matches the page", page, seen)
		}
	}
}

// TestLocales: every language has every string of the hub, with the
// placeholders of the English one, and the page asks for none that is missing.
func TestLocales(t *testing.T) {
	read := func(lang string) map[string]string {
		data, err := locales.ReadFile("locales/" + lang + ".json")
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s: %v", lang, err)
		}
		return out
	}
	placeholders := regexp.MustCompile(`\{\w+\}`)
	marks := func(text string) []string { return slices.Sorted(slices.Values(placeholders.FindAllString(text, -1))) }
	english := read("en")
	for _, lang := range i18n.SupportedLangs {
		strs := read(lang)
		for key, text := range english {
			if strings.TrimSpace(strs[key]) == "" || !slices.Equal(marks(strs[key]), marks(text)) {
				t.Errorf("%s: %s = %q, for %q", lang, key, strs[key], text)
			}
		}
		if len(strs) != len(english) {
			t.Errorf("%s has %d strings, English %d", lang, len(strs), len(english))
		}
	}

	kula := map[string]string{}
	if data, err := i18n.GetRawLocale("en"); err != nil || json.Unmarshal(data, &kula) != nil {
		t.Fatalf("Kula's English strings: %v", err)
	}
	var source strings.Builder
	if err := fs.WalkDir(os.DirFS("static"), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(filepath.Join("static", name))
		source.Write(data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Those named in full, and the states, whose names the API gives.
	used := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?:data-i18n(?:-[a-z-]+)?="|i18n\.(?:t|format)\('|'(?:hub_))([a-z0-9_]+)`).FindAllStringSubmatch(source.String(), -1) {
		key := m[1]
		if strings.HasPrefix(m[0], "'hub_") {
			key = "hub_" + key
		}
		used[key] = true
	}
	for _, state := range []string{stateConnecting, stateUnreachable, stateUntrusted, stateSignIn, stateLimited, stateRedirected, stateNotKula} {
		used["hub_state_"+state] = true
	}
	for key := range used {
		if english[key] == "" && kula[key] == "" {
			t.Errorf("the page shows %q, which no locale has", key)
		}
	}
	for key := range english {
		if !used[key] {
			t.Errorf("no page shows %q", key)
		}
	}
}
