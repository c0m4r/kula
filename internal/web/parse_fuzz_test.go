package web

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"kula/internal/config"
)

// Fuzz coverage for request-header parsers on the security path: the CSRF
// origin check and the client-IP extractor (which feeds rate-limiter keys and
// logs). Both consume fully attacker-controlled header values. So does the
// HTTPS port's answer to plain HTTP, which puts the request's Host and target
// into a redirect.

// FuzzValidateOrigin asserts the CSRF origin gate never accepts a cross-origin
// request. With no allow-list configured, the only safe "true" is an
// Origin/Referer whose host equals the request Host; the fuzzer hunts for any
// crafted header that slips a foreign host past that check.
func FuzzValidateOrigin(f *testing.F) {
	const host = "kula.example:27960"

	for _, s := range [][2]string{
		{"http://kula.example:27960", ""},
		{"https://evil.com", ""},
		{"", "http://kula.example:27960/dashboard"},
		{"null", ""},
		{"http://kula.example:27960@evil.com", ""},
		{"http://kula.example:27960.evil.com", ""},
		{"HTTP://KULA.EXAMPLE:27960", ""},
		{"http://kula.example", ""},
		{"http:\\\\kula.example:27960", ""},
		{"http://kula.example:27960\t", "http://evil"},
	} {
		f.Add(s[0], s[1])
	}

	am := NewAuthManager(config.AuthConfig{}, "", false, config.SecurityConfig{OriginValidation: true})

	f.Fuzz(func(t *testing.T, origin, referer string) {
		r := httptest.NewRequest(http.MethodPost, "http://"+host+"/api/x", nil)
		r.Host = host
		r.Header.Set("Origin", origin)
		r.Header.Set("Referer", referer)

		if !am.ValidateOrigin(r) {
			return // rejected — safe
		}

		// Accepted. Re-derive the effective source the same way ValidateOrigin
		// does (Origin, falling back to Referer) and confirm its host really is
		// our own Host — otherwise the CSRF guard let a foreign origin through.
		eff := origin
		if eff == "" {
			eff = referer
		}
		u, err := url.Parse(eff)
		if err != nil {
			t.Fatalf("ValidateOrigin accepted origin=%q referer=%q but url.Parse(%q) errors: %v", origin, referer, eff, err)
		}
		if !strings.EqualFold(u.Host, host) {
			t.Fatalf("ValidateOrigin accepted cross-origin: origin=%q referer=%q parsed host=%q want %q", origin, referer, u.Host, host)
		}
	})
}

// FuzzGetClientIP ensures the client-IP extractor never panics on hostile
// RemoteAddr / X-Forwarded-For values and honors its documented contract: when
// the proxy is trusted and the rightmost (trusted) XFF segment is an address,
// that address is returned; otherwise the connection's.
func FuzzGetClientIP(f *testing.F) {
	f.Add("203.0.113.5:1234", "10.0.0.1, 192.168.1.1", true)
	f.Add("[2001:db8::1]:443", "", false)
	f.Add("garbage-no-port", "x", true)
	f.Add("", "  1.2.3.4 , 5.6.7.8  ", true)
	f.Add("1.2.3.4:5", ",,,", true)

	f.Fuzz(func(t *testing.T, remoteAddr, xff string, trustProxy bool) {
		r := httptest.NewRequest(http.MethodGet, "http://example/", nil)
		r.RemoteAddr = remoteAddr
		r.Header.Set("X-Forwarded-For", xff)

		ip := getClientIP(r, trustProxy) // must not panic

		want, ok := "", false
		if trustProxy && xff != "" {
			parts := strings.Split(xff, ",")
			want, ok = forwardedAddr(strings.TrimSpace(parts[len(parts)-1]))
		}
		if !ok {
			want = remoteAddr
			if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
				want = host
			}
		}
		if ip != want {
			t.Fatalf("getClientIP = %q, want %q (remote %q, xff %q, trusted %v)", ip, want, remoteAddr, xff, trustProxy)
		}
	})
}

// FuzzRedirectToHTTPS feeds the HTTPS port's plain side whatever a client
// writes there, parsed as its server parses it. The answer is a redirect or
// a 400 and nothing else, and carries nothing of Kula's. A redirect is given
// only to a GET or HEAD without credentials, and leads to https:// on the
// very Host the request named, however a browser reads the Location: the
// fuzzer hunts for a Host, path or query that sends it anywhere else, or
// that splits the header.
func FuzzRedirectToHTTPS(f *testing.F) {
	for _, seed := range []string{
		"GET / HTTP/1.1\r\nHost: kula.example:27960\r\n\r\n",
		"HEAD /kula/?range=1h#x HTTP/1.1\r\nHost: [2001:db8::1]:27960\r\n\r\n",
		"GET /health HTTP/1.1\r\nHost: kula.example\r\nAuthorization: Bearer token\r\n\r\n",
		"POST /api/login HTTP/1.1\r\nHost: kula.example\r\nContent-Length: 2\r\n\r\n{}",
		"GET //evil.example/ HTTP/1.1\r\nHost: kula.example\r\n\r\n",
		"GET /\\evil.example/ HTTP/1.1\r\nHost: kula.example\r\n\r\n",
		"GET /%2f%2fevil.example HTTP/1.1\r\nHost: kula.example\r\n\r\n",
		"GET /?next=//evil.example HTTP/1.1\r\nHost: kula.example\r\n\r\n",
		"GET http://evil.example/ HTTP/1.1\r\nHost: kula.example\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: kula.example@evil.example\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: evil.example/\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: kula.example\\@evil.example\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: kula.example?x\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: kula.example#x\r\n\r\n",
		"GET / HTTP/1.1\r\nHost:\r\n\r\n",
		"GET / HTTP/1.0\r\n\r\n",
		"OPTIONS * HTTP/1.1\r\nHost: kula.example\r\n\r\n",
		"CONNECT kula.example:443 HTTP/1.1\r\nHost: kula.example:443\r\n\r\n",
		"GET /a%0d%0aSet-Cookie:x=1 HTTP/1.1\r\nHost: kula.example\r\n\r\n",
		"GET /\xff\xfe?\x80 HTTP/1.1\r\nHost: kula.example\r\n\r\n",
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(string(raw))))
		if err != nil {
			return // net/http answers what it cannot parse itself
		}
		w := httptest.NewRecorder()
		redirectToHTTPS(w, r)

		if got := w.Header().Get("Connection"); got != "close" {
			t.Fatalf("%q: Connection is %q, want close", raw, got)
		}
		location := w.Header().Get("Location")
		switch w.Code {
		case http.StatusBadRequest:
			if location != "" || w.Body.String() != plainHTTPRefusal+"\n" {
				t.Fatalf("%q: a refusal carries Location %q and the body %q", raw, location, w.Body.String())
			}
			return
		case http.StatusTemporaryRedirect:
		default:
			t.Fatalf("%q: answered %d, want a 307 or a 400", raw, w.Code)
		}

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			t.Fatalf("%q: a %s is redirected", raw, r.Method)
		}
		if r.Header.Get("Authorization") != "" {
			t.Fatalf("%q: a request with credentials is redirected", raw)
		}
		if w.Body.Len() != 0 {
			t.Fatalf("%q: the redirect has a body: %q", raw, w.Body.String())
		}
		// What follows https:// up to the first character that ends an
		// authority, for a browser a backslash too, is the host it goes to.
		rest, ok := strings.CutPrefix(location, "https://")
		if !ok {
			t.Fatalf("%q: redirected to %q, which is not an https:// URL", raw, location)
		}
		end := strings.IndexAny(rest, "/\\?#")
		if end < 0 || rest[end] != '/' {
			t.Fatalf("%q: the Location %q has no path after its host", raw, location)
		}
		if authority := rest[:end]; authority != r.Host || authority == "" || strings.ContainsAny(authority, "@ ") {
			t.Fatalf("%q: redirected to the host %q, the request named %q", raw, authority, r.Host)
		}
		// A control character would split the header or be dropped by a
		// browser before it reads the URL.
		for i := 0; i < len(location); i++ {
			if c := location[i]; c < 0x20 || c == 0x7f {
				t.Fatalf("%q: the Location %q carries the control character %#x", raw, location, c)
			}
		}
		if u, err := url.Parse(location); err == nil && (u.Scheme != "https" || u.Host != r.Host || u.User != nil) {
			t.Fatalf("%q: the Location %q parses to scheme %q, host %q, user %v", raw, location, u.Scheme, u.Host, u.User)
		}
	})
}
