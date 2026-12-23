package main

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// WebSocket safeguard probes: the /ws upgrade must require authentication (when
// auth is enabled) and must reject cross-origin upgrades (Cross-Site WebSocket
// Hijacking, CSWSH) regardless of auth, over HTTPS from the target's own host
// over plain HTTP too.

func wsChecks() []check {
	return []check{{
		ids: []string{"WS-000", "WS-001", "WS-002", "WS-003"},
		run: runWSChecks,
	}}
}

// wsRetryWait is how long wsDialRetry waits before it tries an upgrade
// refused with 429 again. It is a var so tests can shorten it.
var wsRetryWait = 500 * time.Millisecond

// wsCloseWait bounds how long closeWS waits for the target to end a
// connection; -timeout bounds it too, when shorter. wsCloseMessages bounds
// how many messages it reads past, those the target sent before it saw the
// close frame: Kula sends one a second.
const (
	wsCloseWait     = 2 * time.Second
	wsCloseMessages = 16
)

// wsDialRetry is wsDial with one more try when the target refuses the
// upgrade with 429, as Kula does past its per-address and global connection
// limits: the place may still be held by a connection the scanner has just
// closed, which the target, or a proxy in front of it, has not yet let go
// of. It waits wsRetryWait before the second try; an interrupt ends the
// wait, and the first refusal is returned.
func (s *Scanner) wsDialRetry(path string, headers http.Header) (*websocket.Conn, *http.Response, error) {
	conn, resp, err := s.wsDial(path, headers)
	if conn != nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		return conn, resp, err
	}
	timer := time.NewTimer(wsRetryWait)
	defer timer.Stop()
	select {
	case <-s.ctx.Done():
		return conn, resp, err
	case <-timer.C:
	}
	return s.wsDial(path, headers)
}

// closeWS ends a WebSocket the scanner is done with as a client should: it
// sends a close frame, reads until the target has answered with its own and
// ended the connection, and closes it. Kula frees the connection's place
// under its per-address limit (web.max_websocket_conns_per_ip) before it
// ends the connection, so the next upgrade does not find that place taken.
// A connection that is merely dropped is let go of later, through a proxy
// noticeably so. The wait is bounded by wsCloseWait, or by -timeout when
// shorter, and an interrupt ends it. A connection whose reading already
// failed, past the scanner's message limit for one, is closed at once.
func (s *Scanner) closeWS(conn *websocket.Conn) {
	deadline := time.Now().Add(min(wsCloseWait, s.timeout))
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), deadline)
	_ = conn.SetReadDeadline(deadline)
	var err error
	for range wsCloseMessages {
		if _, _, err = conn.NextReader(); err != nil {
			break
		}
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		// gorilla reads nothing past the target's close frame; the socket
		// itself shows when the target ends the connection, which comes
		// next.
		raw := conn.NetConn()
		_ = raw.SetReadDeadline(deadline)
		_, _ = raw.Read(make([]byte, 64))
	}
	_ = conn.Close()
}

// foreignOrigin is the Origin the cross-origin upgrade probe sends.
const foreignOrigin = "https://evil.example"

func runWSChecks(s *Scanner) []Finding {
	var out []Finding
	sameOrigin := s.base.Scheme + "://" + s.base.Host

	// WS-001: an unauthenticated upgrade is rejected when auth is enabled.
	if s.authEnabled {
		conn, resp, err := s.wsDialRetry("/ws", nil)
		if conn != nil {
			s.closeWS(conn)
		}
		switch {
		case err == nil:
			out = append(out, finding("WS-001", SevHigh, StatusFail,
				"an unauthenticated WebSocket upgrade succeeded; live metrics stream to anyone.").
				withRemediation("Ensure /ws sits behind AuthMiddleware when auth is enabled."))
		case resp == nil:
			out = append(out, finding("WS-001", SevInfo, StatusError,
				"could not attempt an unauthenticated WebSocket upgrade: "+err.Error()))
		case resp.StatusCode == http.StatusUnauthorized:
			out = append(out, finding("WS-001", SevHigh, StatusPass,
				"the WebSocket upgrade is rejected with 401 without a session."))
		default:
			out = append(out, finding("WS-001", SevMedium, StatusWarn,
				"the unauthenticated upgrade was rejected, but not with 401.").withEvidence("status=%s", statusOf(resp)))
		}
	}

	// WS-002: a cross-origin upgrade is rejected (CSWSH). Needs to get past auth
	// first, so use a valid session when auth is on.
	var hdr http.Header
	canTestOrigin := true
	if s.authEnabled {
		if s.ensureSession() {
			hdr = http.Header{}
			hdr.Set("Cookie", s.session)
		} else {
			canTestOrigin = false
		}
	}

	if !canTestOrigin {
		noSession := "auth is enabled and no session is available to test the WebSocket origin gate: " + s.noSessionReason() + "."
		out = append(out, finding("WS-002", SevInfo, StatusSkip, noSession))
		if s.https {
			out = append(out, finding("WS-003", SevInfo, StatusSkip, noSession))
		} else {
			out = append(out, plainOriginUpgradeSkip())
		}
		return out
	}

	out = append(out, foreignUpgradeFinding(s, hdr))

	out = append(out, plainOriginUpgradeFinding(s, hdr))

	// WS-000: positive control — a same-origin (authenticated) upgrade succeeds,
	// proving the gate is selective rather than blanket-rejecting everything.
	same := cloneHeader(hdr)
	same.Set("Origin", sameOrigin)
	cc, resp, err := s.wsDialRetry("/ws", same)
	if cc != nil {
		s.closeWS(cc)
	}
	switch {
	case err == nil:
		out = append(out, finding("WS-000", SevInfo, StatusPass,
			"a legitimate same-origin upgrade succeeds (the gate is selective, not blanket-deny)."))
	case resp == nil:
		out = append(out, finding("WS-000", SevInfo, StatusError,
			"could not attempt a same-origin WebSocket upgrade: "+err.Error()))
	default:
		out = append(out, finding("WS-000", SevInfo, StatusWarn,
			"a same-origin upgrade was rejected; the gate may be over-broad or the stream disabled.").
			withEvidence("status=%s; err=%v", statusOf(resp), err))
	}

	return out
}

// foreignUpgradeFinding is WS-002: an upgrade from another site is refused
// with 403, and so is one from an origin that looks like the target's own
// (lookalikeOrigins). hdr carries the session when auth is on. One that
// succeeds from the foreign site itself is judged by
// crossOriginUpgradeFinding. Refused there and let through for a look-alike,
// origin validation is on and has a hole: a FAIL.
func foreignUpgradeFinding(s *Scanner, hdr http.Header) Finding {
	origins := append([]string{foreignOrigin}, s.lookalikeOrigins()...)
	var admitted, unclear, unreached []string
	for i, origin := range origins {
		headers := cloneHeader(hdr)
		headers.Set("Origin", origin)
		conn, resp, err := s.wsDialRetry("/ws", headers)
		if conn != nil {
			s.closeWS(conn)
		}
		switch {
		case err == nil && i == 0:
			return crossOriginUpgradeFinding(s)
		case err == nil:
			admitted = append(admitted, origin)
		case resp == nil && i == 0:
			return finding("WS-002", SevInfo, StatusError,
				"could not attempt a cross-origin WebSocket upgrade: "+err.Error())
		case resp == nil:
			unreached = append(unreached, origin)
		case resp.StatusCode != http.StatusForbidden:
			unclear = append(unclear, origin+": "+statusOf(resp))
		}
	}
	switch {
	case len(admitted) > 0:
		severity := SevHigh
		if _, sent := s.sessionCookieCrossSite(); s.authEnabled && !sent {
			severity = SevMedium // the cookie still keeps other sites out of the session
		}
		return finding("WS-002", severity, StatusFail,
			"a WebSocket upgrade from "+foreignOrigin+" is rejected, but one from another foreign origin succeeded: "+strings.Join(admitted, ", ")+unreachedNote(unreached)+".").
			withRemediation("Compare the Origin's whole host and port with the request's in CheckOrigin, and refuse null.").
			expecting("origin-validation")
	case len(unreached) > 0:
		return finding("WS-002", SevInfo, StatusError,
			unansweredDetail(unreached, len(origins), "cross-origin WebSocket upgrades")+
				"; none of the others succeeded, which says nothing of them.")
	case len(unclear) > 0:
		return finding("WS-002", SevMedium, StatusWarn,
			"the cross-origin upgrade was rejected, but not with 403.").withEvidence("status=%s", strings.Join(unclear, " | "))
	default:
		return finding("WS-002", SevHigh, StatusPass,
			"a cross-origin WebSocket upgrade is rejected with 403, from null and look-alikes of the target's own origin too.")
	}
}

// plainOriginUpgradeSkip is WS-003 over plain HTTP, where an http:// origin
// is no other origin.
func plainOriginUpgradeSkip() Finding {
	return finding("WS-003", SevInfo, StatusSkip,
		"target is plain HTTP; an http:// origin is another origin only over HTTPS.")
}

// plainOriginUpgradeFinding is WS-003: over HTTPS, an upgrade whose Origin
// is the target's own host over plain HTTP comes from another origin, one
// that anybody on the network path can serve a page from, and is refused
// with 403, as Kula refuses it. hdr carries the session when auth is on.
// One that succeeds is a WARN that -expect origin-validation turns into a
// FAIL, as for CSRF-005: Kula compares the scheme only over HTTPS it can
// see, and a proxy it does not trust is the operator's choice. WS-000, the
// same-origin control, runs after it.
func plainOriginUpgradeFinding(s *Scanner, hdr http.Header) Finding {
	if !s.https {
		return plainOriginUpgradeSkip()
	}
	plainOrigin := "http://" + s.base.Host
	headers := cloneHeader(hdr)
	headers.Set("Origin", plainOrigin)
	conn, resp, err := s.wsDialRetry("/ws", headers)
	if conn != nil {
		s.closeWS(conn)
	}
	switch {
	case err == nil:
		return finding("WS-003", SevMedium, StatusWarn,
			"over HTTPS, a WebSocket upgrade from "+plainOrigin+", the target's own host over plain HTTP, succeeded: a page served in the clear under that name, which anybody on the network path can write, may open the live stream.").
			withRemediation("Keep web.security.origin_validation on. Kula refuses an http:// origin over HTTPS it can see: on its own listener (web.tls), or behind a TLS-terminating proxy only with web.trust_proxy on and the proxy sending X-Forwarded-Proto: https. Kula releases before the one that added web.tls do not compare the scheme: upgrade.").
			expecting("origin-validation")
	case resp == nil:
		return finding("WS-003", SevInfo, StatusError,
			"could not attempt a WebSocket upgrade from the target's own host over plain HTTP: "+err.Error())
	case resp.StatusCode == http.StatusForbidden:
		return finding("WS-003", SevMedium, StatusPass,
			"over HTTPS, a WebSocket upgrade from "+plainOrigin+", the target's own host over plain HTTP, is rejected with 403.")
	default:
		return finding("WS-003", SevMedium, StatusWarn,
			"the upgrade from the target's own host over plain HTTP was rejected, but not with 403.").
			withEvidence("status=%s", statusOf(resp))
	}
}

// sessionCookieCrossSite reports whether a browser may send Kula's session
// cookie with a request from another site, by the SameSite attribute the login
// gave it, which it names: not with Strict or Lax.
func (s *Scanner) sessionCookieCrossSite() (attribute string, sent bool) {
	sameSite := http.SameSiteDefaultMode
	if s.loginCookie != nil {
		sameSite = s.loginCookie.SameSite
	}
	return sameSiteAttribute(sameSite), sameSite != http.SameSiteStrictMode && sameSite != http.SameSiteLaxMode
}

// crossOriginUpgradeFinding judges a cross-origin upgrade that succeeded by
// what a page on another site can do with it. With auth off, any page opens
// the stream through its visitor's browser. With auth on, the probe got past
// auth with the scanner's own session cookie, which a browser sends with a
// cross-site WebSocket handshake only when the cookie is SameSite=None, or
// has no SameSite attribute (which some browsers treat as None). A Strict or
// Lax cookie keeps other sites out of the session, but then that attribute
// alone does: origin validation is off, which -expect origin-validation
// turns into a FAIL, as it does for CSRF-001 and CSRF-002.
func crossOriginUpgradeFinding(s *Scanner) Finding {
	if !s.authEnabled {
		return finding("WS-002", SevHigh, StatusFail,
			"a cross-origin WebSocket upgrade from "+foreignOrigin+" succeeded with auth off; any website a visitor opens can read the live stream through their browser.").
			withRemediation("Keep web.security.origin_validation enabled so CheckOrigin rejects foreign origins.")
	}
	attribute, sent := s.sessionCookieCrossSite()
	if !sent {
		return finding("WS-002", SevMedium, StatusWarn,
			"a cross-origin WebSocket upgrade from "+foreignOrigin+" succeeded with a session cookie: origin validation is off, and only the cookie's "+attribute+" keeps other sites from opening the live stream with a visitor's session.").
			withEvidence("session cookie: %s", attribute).
			withRemediation("Enable web.security.origin_validation so CheckOrigin rejects foreign origins.").
			expecting("origin-validation")
	}
	return finding("WS-002", SevHigh, StatusFail,
		"a cross-origin WebSocket upgrade from "+foreignOrigin+" succeeded, and the session cookie has "+attribute+", so a browser sends it cross-site: a malicious page can open the live stream with a visitor's session.").
		withEvidence("session cookie: %s", attribute).
		withRemediation("Enable web.security.origin_validation so CheckOrigin rejects foreign origins; with web.security.allowed_origins set, Kula issues SameSite=None cookies, so origin validation is the only guard.")
}
