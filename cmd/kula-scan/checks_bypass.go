package main

import (
	"fmt"
	"net"
	"net/http"
	"strings"
)

// Bypass / evasion probes:
//   - open redirect: can a crafted path make Kula redirect to a foreign host?
//   - X-Forwarded-For rate-limit evasion: can spoofed proxy headers defeat the
//     login throttle (trust_proxy enabled without a real trusted proxy)?

// ---- open redirect (safe, non-aggressive) -----------------------------------

func redirectChecks() []check {
	return []check{{ids: []string{"REDIR-001"}, run: runOpenRedirectCheck}}
}

// sameHostname reports whether host, a host name without a port, names the
// scan target's host (ignoring port, case and a trailing dot).
func (s *Scanner) sameHostname(host string) bool {
	norm := func(h string) string {
		return strings.TrimSuffix(strings.ToLower(strings.Trim(h, "[]")), ".")
	}
	return norm(host) == norm(s.base.Hostname())
}

// locationHost returns the host name a browser goes to for a Location header
// answering a request on the target, and offTarget true when it names a host
// at all: false means a path on the target itself. A browser strips leading
// and trailing control characters and spaces, drops tabs and newlines, and
// reads a backslash as a slash in an http(s) URL, which Go's url.Parse does
// not; so "/\host" is a host to a browser, not a path. A scheme other than
// http(s) yields that scheme in place of a host.
func locationHost(loc, baseScheme string) (host string, offTarget bool) {
	loc = browserLocation(loc)
	rest := loc
	if i := strings.IndexByte(loc, ':'); i > 0 && isScheme(loc[:i]) {
		scheme := strings.ToLower(loc[:i])
		if scheme != "http" && scheme != "https" {
			return scheme + ":", true
		}
		rest = loc[i+1:]
		slashes := len(rest) - len(strings.TrimLeft(rest, "/"))
		if scheme == strings.ToLower(baseScheme) && slashes < 2 {
			return "", false // "http:path" is a path relative to an http page
		}
	} else if !strings.HasPrefix(loc, "//") {
		return "", false // a path, query or fragment on the target
	}

	authority := strings.TrimLeft(rest, "/")
	if i := strings.IndexAny(authority, "/?#"); i >= 0 {
		authority = authority[:i]
	}
	if i := strings.LastIndexByte(authority, '@'); i >= 0 {
		authority = authority[i+1:]
	}
	host = authority
	if h, _, err := net.SplitHostPort(authority); err == nil {
		host = h
	}
	if host == "" {
		return "", false // no host: not a URL a browser follows
	}
	return host, true
}

// browserLocation returns a Location header as a browser reads it before it
// resolves it: leading and trailing control characters and spaces stripped,
// tabs and newlines dropped, a backslash read as a slash.
func browserLocation(loc string) string {
	loc = strings.TrimFunc(loc, func(r rune) bool { return r <= ' ' })
	return strings.Map(func(r rune) rune {
		switch r {
		case '\t', '\n', '\r':
			return -1
		case '\\':
			return '/'
		}
		return r
	}, loc)
}

// locationScheme returns the scheme a Location header names, lower-cased, as
// a browser reads it (browserLocation), or "" when it names none: a path, or
// a "//host" URL, which takes the scheme of the request it answers.
func locationScheme(loc string) string {
	loc = browserLocation(loc)
	if i := strings.IndexByte(loc, ':'); i > 0 && isScheme(loc[:i]) {
		return strings.ToLower(loc[:i])
	}
	return ""
}

// isScheme reports whether s is a URL scheme: a letter, then letters, digits,
// '+', '-' or '.'.
func isScheme(s string) bool {
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return s != ""
}

func runOpenRedirectCheck(s *Scanner) []Finding {
	// Paths that have historically tricked naive redirect helpers into sending
	// the browser to an attacker host.
	payloads := []string{
		"//evil.example/", "/%2f%2fevil.example/", "/%09/evil.example",
		"/https://evil.example", "https:/evil.example", "/.evil.example",
		"/%20//evil.example", "/..//evil.example", "//evil.example/%2e%2e",
		"/%5c%5cevil.example", "/%5c/evil.example",
	}
	if s.base.Path != "" {
		// The base-path redirect (bare prefix -> prefix+"/") is a known redirecting
		// code path; probe variants around it too.
		payloads = append(payloads, s.base.Path+"//evil.example", "//evil.example"+s.base.Path)
	}

	var bad, unanswered []string
	for _, p := range payloads {
		r := s.do(http.MethodGet, p, nil, "")
		if r.err != nil {
			unanswered = append(unanswered, p)
			continue
		}
		if r.status < 300 || r.status >= 400 {
			continue
		}
		loc := r.header.Get("Location")
		if loc == "" {
			continue
		}
		if host, off := locationHost(loc, s.base.Scheme); off && !s.sameHostname(host) {
			bad = append(bad, fmt.Sprintf("%s -> %d Location: %q (a browser goes to %s)", p, r.status, loc, host))
		}
	}

	switch {
	case len(bad) > 0:
		return []Finding{finding("REDIR-001", SevHigh, StatusFail,
			"a crafted path made the server emit a redirect to an attacker-controlled host (phishing / token leakage vector)"+unreachedNote(unanswered)+".").
			withEvidence("%s", strings.Join(bad, " | ")).
			withRemediation("Only ever redirect to validated, same-host, absolute-path targets; reject '//', '\\', and scheme-bearing inputs.")}
	case len(unanswered) == len(payloads):
		return []Finding{finding("REDIR-001", SevInfo, StatusError,
			"could not send any of the crafted paths.")}
	case len(unanswered) > 0:
		return []Finding{finding("REDIR-001", SevInfo, StatusError,
			unansweredDetail(unanswered, len(payloads), "requests for crafted paths")+
				"; no answer redirected to a foreign host, which says nothing of them.")}
	default:
		return []Finding{finding("REDIR-001", SevMedium, StatusPass,
			"crafted paths do not produce a redirect to a foreign host.")}
	}
}

// ---- X-Forwarded-For rate-limit bypass (aggressive) -------------------------

func bypassChecks() []check {
	return []check{{ids: []string{"BYPASS-XFF"}, run: runXFFBypassCheck}}
}

func (s *Scanner) randIP() string {
	return fmt.Sprintf("%d.%d.%d.%d", 1+s.randIntn(223), s.randIntn(256), s.randIntn(256), 1+s.randIntn(254))
}

// runXFFBypassCheck fires a burst of failed logins, each carrying a different
// spoofed X-Forwarded-For. If Kula keys its login rate limiter on that header
// (web.trust_proxy), every request lands on a fresh key and the throttle
// never fires. The pass needs the throttle seen firing (a 429) and every
// attempt answered: an attempt that got no answer, like one that got another
// answer, proves nothing either way.
//
// A limiter that follows the header is a WARN, not a FAIL: trust_proxy is
// the operator's setting, and right where a reverse proxy alone reaches the
// scanned address and sets the header itself, which is what a scan of the
// backend port (-connect) meets. Where clients reach that address too it is
// a brute-force bypass, and the scan cannot tell the two apart;
// -expect untrusted-xff declares that this address must not follow it.
func runXFFBypassCheck(s *Scanner) []Finding {
	if !s.authEnabled {
		return []Finding{finding("BYPASS-XFF", SevInfo, StatusSkip,
			"auth is disabled; the login rate limiter is not a relevant control here.")}
	}

	const burst = 12
	origin := s.base.Scheme + "://" + s.base.Host
	var t tally
	for i := 0; i < burst && s.ctx.Err() == nil; i++ {
		hdr := map[string]string{
			"Content-Type":    "application/json",
			"Origin":          origin,
			"X-Forwarded-For": s.randIP(),
		}
		t.add(s.do(http.MethodPost, "/api/login", hdr, `{"username":"xff-probe","password":"nope"}`))
	}
	// reached: requests that reached the credential check (401) rather than
	// being throttled (429).
	reached, limited := t.statuses[http.StatusUnauthorized], t.statuses[http.StatusTooManyRequests]

	switch {
	case t.failed == t.total:
		return []Finding{finding("BYPASS-XFF", SevInfo, StatusError,
			fmt.Sprintf("every login attempt of the burst failed, so the limiter was not exercised: %v", t.firstErr))}
	case reached >= burst-1:
		return []Finding{finding("BYPASS-XFF", SevHigh, StatusWarn,
			"rotating a spoofed X-Forwarded-For escaped the login rate limiter: Kula counts logins by the address that header names (web.trust_proxy). "+
				"That is right only where a reverse proxy alone reaches this address and sets the header itself; a client that reaches it directly can try passwords unthrottled.").
			withEvidence("%d/%d spoofed-IP attempts reached the credential check without throttling: %s", reached, burst, &t).
			withRemediation("If clients can reach this address, turn web.trust_proxy off, or keep them from it (bind Kula to loopback, or firewall its port to the proxy). " +
				"If only a trusted reverse proxy reaches it, keep the setting, which is what tells the proxy's clients apart, and scan through the proxy, " +
				"where a client's own X-Forwarded-For must not choose its address (-expect untrusted-xff).").
			expecting("untrusted-xff")}
	case t.failed > 0:
		return []Finding{finding("BYPASS-XFF", SevInfo, StatusError,
			fmt.Sprintf("%d of the %d spoofed-IP login attempts went unanswered, so the burst is inconclusive: %d reached the credential check and %d were throttled with 429, which says nothing of them.", t.failed, t.total, reached, limited)).
			withEvidence("%s", &t)}
	case limited > 0 && reached <= 6:
		return []Finding{finding("BYPASS-XFF", SevHigh, StatusPass,
			"spoofing X-Forwarded-For did not bypass the login throttle (the limiter keys on the real connection, not the header).").
			withEvidence("only %d/%d spoofed-IP attempts got through before throttling: %s", reached, burst, &t)}
	case limited == 0:
		return []Finding{finding("BYPASS-XFF", SevInfo, StatusError,
			fmt.Sprintf("the burst was inconclusive: %d of %d spoofed-IP attempts reached the credential check, and the rest were not throttled with 429 but got another answer.", reached, burst)).
			withEvidence("%s", &t)}
	default:
		return []Finding{finding("BYPASS-XFF", SevMedium, StatusWarn,
			"results were ambiguous; the login limiter may have been partially consumed before this probe.").
			withEvidence("%d/%d spoofed-IP attempts reached the credential check: %s", reached, burst, &t).
			withRemediation("Re-run in isolation (-only bypass) to confirm.")}
	}
}
