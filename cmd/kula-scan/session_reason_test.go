package main

import (
	"net/http"
	"strings"
	"testing"
)

// TestWebSocketProbesSayWhyThereIsNoSession: a WebSocket probe or a
// limiter probe that needs a session and has none asks for credentials only
// when none were supplied; when the supplied ones were refused, it says so.
func TestWebSocketProbesSayWhyThereIsNoSession(t *testing.T) {
	for _, c := range []struct {
		user, pass, want, not string
	}{
		{"", "", "supply -username/-password to open one", "did not log in"},
		{kmUser, "wrong", "the supplied credentials did not log in: the target refused them (HTTP 401)", "supply -username/-password"},
	} {
		for _, probe := range []struct {
			id  string
			run func(*Scanner) []Finding
		}{
			{"WS-002", runWSChecks},
			{"WS-MSGBOMB", runWSMsgBombCheck},
			{"WS-FLOOD", runWSFloodCheck},
			{"RATE-OLLAMA", runOllamaRateCheck},
		} {
			m := newKulaMock(true, true)
			s, _ := m.serve(t, Options{Username: c.user, Password: c.pass})
			f, _ := byID(probe.run(s), probe.id)
			if f.Status != StatusSkip || !strings.Contains(f.Detail, c.want) || strings.Contains(f.Detail, c.not) {
				t.Errorf("%s with credentials %q/%q: %s %q; want a SKIP saying %q", probe.id, c.user, c.pass, f.Status, f.Detail, c.want)
			}
		}
	}
}

// TestRefusedLoginSaysWhy: a login Kula answers with neither 200, 401 nor 429
// carries its reason in Kula's JSON error, and AUTH-005 quotes it. "invalid
// origin" for the scanner's own Origin means that the Host Kula received is
// not the one the URL names, as behind a proxy that rewrites it: the finding
// says what to change, and the text report shows that for an ERROR too.
func TestRefusedLoginSaysWhy(t *testing.T) {
	m := newKulaMock(true, false)
	// A proxy that passes its upstream's name on as Host.
	rewritten := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "kula.internal:27960"
		m.ServeHTTP(w, r)
	})
	t.Setenv(passwordEnv, kmPass)

	code, stdout, stderr := runCaptured(t, "-no-color", "-only", "auth", "-username", kmUser, newServer(t, rewritten))
	if code != exitInconclusive {
		t.Errorf("exit %d, want %d; stderr:\n%s", code, exitInconclusive, stderr)
	}
	for _, want := range []string{
		`could not log in with the supplied credentials: the login request answered HTTP 403 ("invalid origin")`,
		"fix: Kula refused the scanner's own Origin",
		"proxy_set_header Host $http_host",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the text report does not say %q:\n%s", want, stdout)
		}
	}

	// Another refusal is quoted too, without that advice; and what the
	// target says is never trusted to be short or printable.
	m = newKulaMock(true, false)
	m.override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/login" {
			return false
		}
		kmJSONError(w, "login is closed \x1b[2J"+strings.Repeat("x", 400), http.StatusForbidden)
		return true
	}
	s, _ := m.serve(t, Options{Username: kmUser, Password: kmPass})
	f, _ := byID(runAuthChecks(s), "AUTH-005")
	if f.Status != StatusError || !strings.Contains(f.Detail, `HTTP 403 ("login is closed \x1b[2Jxxx`) || f.Remediation != "" {
		t.Errorf("AUTH-005 = %s %q | fix %q; want an ERROR quoting the refusal, without advice", f.Status, f.Detail, f.Remediation)
	}
	if len(f.Detail) > 400 {
		t.Errorf("AUTH-005 quotes %d bytes of the target's answer", len(f.Detail))
	}

	// A refusal without Kula's JSON has no reason to quote.
	m = newKulaMock(true, false)
	m.override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/login" {
			return false
		}
		http.Error(w, "<html>forbidden</html>", http.StatusForbidden)
		return true
	}
	s, _ = m.serve(t, Options{Username: kmUser, Password: kmPass})
	f, _ = byID(runAuthChecks(s), "AUTH-005")
	if f.Status != StatusError || !strings.Contains(f.Detail, "the login request answered HTTP 403;") {
		t.Errorf("AUTH-005 = %s %q; want an ERROR naming the status alone", f.Status, f.Detail)
	}
}

// TestSameSiteIsNamedNotNumbered: AUTH-008's evidence names the cookie's
// SameSite attribute as Set-Cookie writes it, not Go's number for it.
func TestSameSiteIsNamedNotNumbered(t *testing.T) {
	m := newKulaMock(true, false) // its session cookie is SameSite=Strict
	s, _ := m.serve(t, Options{Username: kmUser, Password: kmPass})
	f, _ := byID(runAuthChecks(s), "AUTH-008")
	if f.Status != StatusPass || f.Evidence != "SameSite=Strict" {
		t.Errorf("AUTH-008 = %s, evidence %q; want a PASS with SameSite=Strict", f.Status, f.Evidence)
	}
	for mode, want := range map[http.SameSite]string{
		http.SameSiteStrictMode:  "SameSite=Strict",
		http.SameSiteLaxMode:     "SameSite=Lax",
		http.SameSiteNoneMode:    "SameSite=None",
		http.SameSiteDefaultMode: "no SameSite attribute",
	} {
		if got := sameSiteAttribute(mode); got != want {
			t.Errorf("sameSiteAttribute(%d) = %q, want %q", mode, got, want)
		}
	}
}

// TestSecureCookieNeedsItsPrefixToo: over HTTPS, AUTH-009 fails a session
// cookie that is not Secure, and warns of one that is but has a name any
// http:// page under the host name can set too.
func TestSecureCookieNeedsItsPrefixToo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		secure   bool
		status   Status
		severity Severity
	}{
		{"kula_session", false, StatusFail, SevHigh},
		{"kula_session", true, StatusWarn, SevLow},
		{"__Host-kula_session", true, StatusPass, SevMedium},
		{"__Secure-kula_session", true, StatusPass, SevMedium},
	} {
		s := &Scanner{https: true, loginCookie: &http.Cookie{Name: tc.name, Value: "tok", Secure: tc.secure}}
		f, _ := byID(cookieAttributeFindings(s), "AUTH-009")
		if f.Status != tc.status || f.Severity != tc.severity || (f.Remediation == "") != (tc.status == StatusPass) {
			t.Errorf("%s, Secure %t: AUTH-009 = %s %s, fix %q; want %s %s", tc.name, tc.secure, f.Status, f.Severity, f.Remediation, tc.status, tc.severity)
		}
	}
}
