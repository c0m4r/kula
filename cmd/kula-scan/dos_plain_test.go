package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// These tests cover the probes of the TLS port without TLS: DOS-SILENT,
// DOS-PLAINSLOW and DOS-PLAINBOMB, against ports that answer TLS and plain
// HTTP each their own way.

// plainSideScanner is a -insecure scanner of target with -timeout timeout
// and -dos-wait dosWait.
func plainSideScanner(t *testing.T, target string, timeout, dosWait time.Duration) *Scanner {
	t.Helper()
	return tlsScanner(t, target, Options{Insecure: true, Timeout: timeout, DoSWait: dosWait})
}

// kulaLikePort sorts and serves a port as Kula's listener does with
// web.tls.redirect_http, its waits shortened to wait: the first byte read
// on a goroutine of each connection's own, a plain side that waits that long
// for headers and reads 8 KiB of them, and a TLS side whose handshake must
// end within that long.
func kulaLikePort(wait time.Duration) dualPort {
	plain := &http.Server{Handler: redirectLikeKula, ReadHeaderTimeout: wait, ReadTimeout: wait, MaxHeaderBytes: 8 << 10}
	plain.SetKeepAlivesEnabled(false)
	return dualPort{plain: plain, firstByteWait: wait, tlsReadTimeout: wait}
}

func TestSilentConnectionsToTheTLSPortAreDropped(t *testing.T) {
	t.Parallel()
	const wait = 300 * time.Millisecond
	cases := []struct {
		name     string
		target   string
		status   Status
		severity Severity
		says     string
	}{
		{"Kula's listener", dualTargetWith(t, kulaLikePort(wait)).URL, StatusPass, SevMedium,
			"dropped all 8 connections that never sent a byte, not even a ClientHello,"},
		// net/http's TLS listener, as Kula's with redirect_http off: the
		// handshake ends within its ReadTimeout.
		{"a handshake timeout", func() string {
			ts := httptest.NewUnstartedServer(http.NotFoundHandler())
			ts.Config.ReadTimeout = wait
			ts.Config.ErrorLog = discardLog()
			ts.StartTLS()
			t.Cleanup(ts.Close)
			return ts.URL
		}(), StatusPass, SevMedium, "dropped all 8"},
		{"no handshake timeout", tlsTarget(t, nil).URL, StatusFail, SevHigh,
			"none of 8 connections that never sent a byte, not even a ClientHello, were dropped within 1.5s"},
		// One silent connection holds up every other while its first byte
		// is read in the accept loop.
		{"a first byte read in the accept loop", dualTargetWith(t, dualPort{plain: &http.Server{Handler: redirectLikeKula}, serial: true, firstByteWait: 5 * time.Second}).URL,
			StatusFail, SevHigh, "a normal request to /health on a new connection failed: they hold up other clients"},
	}
	for _, c := range cases {
		f, _ := byID(runSilentConnCheck(plainSideScanner(t, c.target, time.Second, 1500*time.Millisecond)), "DOS-SILENT")
		if f.Status != c.status || f.Severity != c.severity || !strings.Contains(f.Detail, c.says) {
			t.Errorf("%s: DOS-SILENT = %s %s %q | %q; want %s %s saying %q", c.name, f.Status, f.Severity, f.Detail, f.Evidence, c.status, c.severity, c.says)
		}
		if f.Status == StatusFail && !strings.Contains(f.Remediation, "web.tls") {
			t.Errorf("%s: the remediation does not name web.tls: %q", c.name, f.Remediation)
		}
	}
}

func TestSlowPlainHTTPOnTheTLSPortIsDropped(t *testing.T) {
	t.Parallel()
	const wait = 300 * time.Millisecond
	cases := []struct {
		name     string
		target   string
		status   Status
		severity Severity
		says     string
	}{
		{"Kula's listener", dualTargetWith(t, kulaLikePort(wait)).URL, StatusPass, SevMedium,
			"dropped all 8 connections that sent plain HTTP to the TLS port and never ended its headers"},
		// Kula's with redirect_http off: net/http refuses it at once.
		{"net/http's TLS listener", tlsTarget(t, nil).URL, StatusPass, SevMedium, "dropped all 8"},
		{"a plain side without a header timeout", dualTargetWith(t, dualPort{plain: &http.Server{Handler: redirectLikeKula}, firstByteWait: wait}).URL,
			StatusFail, SevHigh, "none of 8 connections that sent plain HTTP to the TLS port and never ended its headers were dropped"},
	}
	for _, c := range cases {
		f, _ := byID(runPlainSlowCheck(plainSideScanner(t, c.target, time.Second, 1500*time.Millisecond)), "DOS-PLAINSLOW")
		if f.Status != c.status || f.Severity != c.severity || !strings.Contains(f.Detail, c.says) {
			t.Errorf("%s: DOS-PLAINSLOW = %s %s %q | %q; want %s %s saying %q", c.name, f.Status, f.Severity, f.Detail, f.Evidence, c.status, c.severity, c.says)
		}
	}
}

func TestOversizedPlainHTTPHeadersOnTheTLSPortAreRefused(t *testing.T) {
	const wait = 2 * time.Second
	cases := []struct {
		name     string
		target   string
		status   Status
		severity Severity
		says     string
	}{
		{"Kula's listener", dualTargetWith(t, kulaLikePort(wait)).URL, StatusPass, SevMedium, "is refused with 431"},
		{"net/http's TLS listener", tlsTarget(t, nil).URL, StatusPass, SevMedium, "is refused with 400"},
		{"a plain side that reads 1 MiB", dualTarget(t, redirectLikeKula).URL, StatusWarn, SevMedium,
			"read a whole 64 KiB header block sent in plain HTTP and answered it with 307"},
		{"a close", dualTarget(t, hijacked(func(c net.Conn) { _ = c.Close() })).URL, StatusPass, SevMedium, "it ended the connection"},
		{"a TLS alert", dualTarget(t, rawAnswer("\x15\x03\x03\x00\x02\x02\x46")).URL, StatusPass, SevMedium, "it ended the connection"},
		{"a 503", dualTarget(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})).URL, StatusError, SevInfo, "a refusal for another reason than its size"},
	}
	for _, c := range cases {
		f, _ := byID(runPlainBombCheck(plainSideScanner(t, c.target, wait, time.Second)), "DOS-PLAINBOMB")
		if f.Status != c.status || f.Severity != c.severity || !strings.Contains(f.Detail, c.says) {
			t.Errorf("%s: DOS-PLAINBOMB = %s %s %q | %q; want %s %s saying %q", c.name, f.Status, f.Severity, f.Detail, f.Evidence, c.status, c.severity, c.says)
		}
	}

	// A plain side that takes the block and says nothing holds the
	// connection.
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	silent := dualTarget(t, hijacked(func(c net.Conn) {
		<-held
		_ = c.Close()
	}))
	f, _ := byID(runPlainBombCheck(plainSideScanner(t, silent.URL, 300*time.Millisecond, time.Second)), "DOS-PLAINBOMB")
	if f.Status != StatusWarn || !strings.Contains(f.Detail, "neither answered nor closed the connection within 300ms") {
		t.Errorf("DOS-PLAINBOMB against a plain side that never answers = %s %q; want a WARN", f.Status, f.Detail)
	}
}

// TestPlainSideProbesSkipOverPlainHTTP: over plain HTTP, DOS-CONNFLOOD,
// DOS-SLOWLORIS and DOS-HEADERBOMB already make these probes, and they ask
// nothing.
func TestPlainSideProbesSkipOverPlainHTTP(t *testing.T) {
	address, dialed := unacceptedListener(t)
	s := plainSideScanner(t, "http://"+address, time.Second, time.Second)
	for id, run := range map[string]func(*Scanner) []Finding{
		"DOS-SILENT": runSilentConnCheck, "DOS-PLAINSLOW": runPlainSlowCheck, "DOS-PLAINBOMB": runPlainBombCheck,
	} {
		wantStatus(t, run(s), id, StatusSkip)
	}
	if dialed() {
		t.Errorf("a probe connected to a plain HTTP target")
	}
}

// TestHeldConnectionsBehindAProxyWarn: none of the held connections dropped
// within a -dos-wait shorter than a proxy's own timeout, behind what the
// responses name as a proxy, is a WARN that suggests a longer -dos-wait.
func TestHeldConnectionsBehindAProxyWarn(t *testing.T) {
	s := plainSideScanner(t, "https://kula-scan.invalid", time.Second, 30*time.Second)
	health := httpResult{status: http.StatusOK, header: http.Header{"Server": []string{"nginx"}}}
	probe := heldProbe{id: "DOS-SILENT", what: "never sent a byte", remediation: "web.tls"}
	if f := s.heldFinding(probe, health, 8, 0, 30*time.Second); f.Status != StatusWarn || !strings.Contains(f.Remediation, "-dos-wait 75s") {
		t.Errorf("none dropped behind a proxy = %s %q | fix %q; want a WARN suggesting a longer -dos-wait", f.Status, f.Detail, f.Remediation)
	}
	if f := s.heldFinding(probe, health, 8, 3, 30*time.Second); f.Status != StatusWarn || !strings.Contains(f.Detail, "only 3 of 8") {
		t.Errorf("some dropped = %s %q; want a WARN", f.Status, f.Detail)
	}
}
