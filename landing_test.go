package kula

import (
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"kula/internal/i18n"
)

// The landing page pins landing.js with a Subresource Integrity hash, and a
// browser refuses a script that no longer matches it: landing/gen_sri.sh must
// be run after every change to landing.js.
func TestLandingPagePinsItsScript(t *testing.T) {
	page, err := os.ReadFile("landing/index.html")
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("this tree has no landing page")
	}
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("landing/landing.js")
	if err != nil {
		t.Fatal(err)
	}
	pinned := regexp.MustCompile(`<script src="landing\.js" integrity="(sha384-[^"]+)"`).FindSubmatch(page)
	if pinned == nil {
		t.Fatal("landing/index.html does not load landing.js with an integrity hash")
	}
	sum := sha512.Sum384(script)
	if want := "sha384-" + base64.StdEncoding.EncodeToString(sum[:]); string(pinned[1]) != want {
		t.Errorf("landing/index.html pins landing.js as %s, the file is %s; run landing/gen_sri.sh", pinned[1], want)
	}
}

// A language missing from one of these places cannot be chosen there, and
// nothing else says so.
func TestEveryPageOffersEveryLanguage(t *testing.T) {
	for _, tt := range []struct{ file, list, code string }{
		{"internal/web/static/js/app/i18n.js", `supportedLangs: \[(.+)\]`, `'([\w-]+)'`},
		{"internal/web/static/index.html", `(?s)(.+)`, `data-lang="([\w-]+)"`},
		{"internal/hub/static/hub.html", `(?s)(.+)`, `data-lang="([\w-]+)"`},
		{"config.example.yaml", `(?s)Available ISO codes:(.+?)default:`, `\b([a-z]{2}(?:-[A-Z][a-z]+)?)\b`},
		{"landing/landing.js", `supportedLangs = \[(.+)\]`, `'([\w-]+)'`},
		{"landing/index.html", `(?s)(.+)`, `<option value="([\w-]+)"`},
		{"landing/index.html", `(?s)(.+)`, `hreflang="([\w-]+)" href="[^"]+\?lang=`},
	} {
		data, err := os.ReadFile(tt.file)
		if errors.Is(err, fs.ErrNotExist) && strings.HasPrefix(tt.file, "landing/") {
			continue // this tree has no landing page
		}
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		if list := regexp.MustCompile(tt.list).FindSubmatch(data); list != nil {
			for _, m := range regexp.MustCompile(tt.code).FindAllSubmatch(list[1], -1) {
				got = append(got, string(m[1]))
			}
		}
		slices.Sort(got)
		if want := slices.Sorted(slices.Values(i18n.SupportedLangs)); !slices.Equal(got, want) {
			t.Errorf("%s (%s) has %v, want %v", tt.file, tt.code, got, want)
		}
	}
}
