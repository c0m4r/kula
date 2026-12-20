package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExpectAuthFailsWhateverFailOn(t *testing.T) {
	var loginHits, chatHits atomic.Int64
	mock := authOffMock(false, &loginHits, &chatHits)

	code, report, stderr := scanJSON(t, mock, "-fail-on", "critical")
	if code != exitClean {
		t.Fatalf("without -expect: exit %d, want 0; stderr:\n%s", code, stderr)
	}
	wantStatus(t, report.Findings, "AUTH-000", StatusWarn)
	if f, _ := byID(report.Findings, "AUTH-000"); f.Expectation != "" {
		t.Errorf("an undeclared expectation shows in the report: %q", f.Expectation)
	}

	code, report, stderr = scanJSON(t, mock, "-fail-on", "critical", "-expect", "AUTH")
	if code != exitFailing {
		t.Fatalf("-expect auth against auth off: exit %d, want 1; stderr:\n%s", code, stderr)
	}
	f, _ := byID(report.Findings, "AUTH-000")
	if f.Status != StatusFail || f.Expectation != "auth" {
		t.Errorf("AUTH-000 = %s, expectation %q; want FAIL against auth", f.Status, f.Expectation)
	}
	if !strings.Contains(stderr, "expected posture not met: auth (AUTH-000)") {
		t.Errorf("the closing line does not name the expectation:\n%s", stderr)
	}

	// Ignoring the one finding that judges it leaves the expectation
	// unjudged, which the command line refuses (TestUnjudgedExpectationsAreUsageErrors).
	if code, _, _ := runCaptured(t, "-expect", "auth", "-ignore", "AUTH-000", "http://kula-scan.invalid"); code != exitUsage {
		t.Errorf("-expect auth -ignore AUTH-000: exit %d, want %d", code, exitUsage)
	}
}

func TestUnknownExpectKeyIsAUsageError(t *testing.T) {
	code, _, stderr := runCaptured(t, "-expect", "auth,host-checks", "http://kula-scan.invalid")
	if code != exitUsage || !strings.Contains(stderr, `"host-checks"`) || !strings.Contains(stderr, "origin-validation") {
		t.Errorf("exit %d, stderr:\n%s", code, stderr)
	}
}

func TestExpectTLSOnPlainHTTP(t *testing.T) {
	code, report, _ := scanJSON(t, secureMock(), "-expect", "tls", "-only", "discovery,tls")
	if code != exitFailing {
		t.Errorf("exit %d, want 1", code)
	}
	for _, id := range []string{"DISC-002", "TLS-001"} {
		f, _ := byID(report.Findings, id)
		if f.Status != StatusFail || f.Expectation != "tls" {
			t.Errorf("%s = %s, expectation %q; want FAIL against tls", id, f.Status, f.Expectation)
		}
	}
	// Without -expect tls, plain HTTP has no TLS layer to judge.
	_, report, _ = scanJSON(t, secureMock(), "-only", "tls")
	wantStatus(t, report.Findings, "TLS-001", StatusSkip)
}

// TestExpectationTags: every -expect key is carried by the finding that
// contradicts it.
func TestExpectationTags(t *testing.T) {
	var loginHits, chatHits atomic.Int64
	weakCSP := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte("kula is healthy"))
		case "/api/auth/status":
			writeJSONResp(w, map[string]any{"auth_required": false})
		default:
			w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'nonce-"+randToken(8)+"'")
			_, _ = w.Write([]byte("<html></html>"))
		}
	})
	cases := []struct {
		key, id string
		handler http.Handler
		// serverTLS serves the handler over TLS with this configuration
		// (httptest's certificate when it names none); nil, plain HTTP.
		serverTLS *tls.Config
		run       func(*Scanner) []Finding
	}{
		{"auth", "AUTH-000", authOffMock(false, &loginHits, &chatHits), nil, runAuthChecks},
		{"origin-validation", "CSRF-001", insecureMock(), nil, runCSRFChecks},
		{"origin-validation", "CSRF-002", insecureMock(), nil, runCSRFChecks},
		{"metrics-token", "PROM-001", insecureMock(), nil, runMetricsChecks},
		{"host-check", "HOST-001", authOffMock(false, &loginHits, &chatHits), nil, runHostCheck},
		{"frame-protection", "HDR-007", weakCSP, nil, runHeaderChecks},
		{"hsts", "HDR-008", weakCSP, &tls.Config{}, runHeaderChecks},
		{"tls", "DISC-002", secureMock(), nil, func(s *Scanner) []Finding { return s.discover() }},
		{"tls", "TLS-001", secureMock(), nil, runTLSChecks},
		// Go's defaults speak TLS 1.2 too.
		{"tls13", "TLS-005", secureMock(), &tls.Config{}, runTLSChecks},
		{"pq", "TLS-006", secureMock(), &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}}, runTLSChecks},
		// A limiter that counts logins by X-Forwarded-For.
		{"untrusted-xff", "BYPASS-XFF", xffMock(true), nil, func(s *Scanner) []Finding {
			s.authEnabled = true
			return runXFFBypassCheck(s)
		}},
	}
	for _, c := range cases {
		var ts *httptest.Server
		if c.serverTLS != nil {
			ts = httptest.NewUnstartedServer(c.handler)
			ts.TLS = c.serverTLS
			ts.Config.ErrorLog = discardLog() // the refused handshakes
			ts.StartTLS()
		} else {
			ts = httptest.NewServer(c.handler)
		}
		s, err := NewScanner(Options{Target: ts.URL, Timeout: 5 * time.Second, Insecure: true, Expect: []string{c.key}})
		if err != nil {
			t.Fatal(err)
		}
		s.discover()
		findings := c.run(s)
		s.applyExpectations(findings)
		ts.Close()
		f, ok := byID(findings, c.id)
		if !ok || f.Status != StatusFail || f.Expectation != c.key {
			t.Errorf("-expect %s: %s = %+v, want a FAIL against %s", c.key, c.id, f, c.key)
		}
	}
	// Each key of the table has a case.
	for _, key := range expectKeyNames() {
		found := false
		for _, c := range cases {
			found = found || c.key == key
		}
		if !found {
			t.Errorf("-expect %s has no tagged finding under test", key)
		}
	}
}

func TestApplyExpectationsOnlyJudgesDeclaredKeys(t *testing.T) {
	s, err := NewScanner(Options{Target: "http://kula-scan.invalid", Expect: []string{"hsts"}})
	if err != nil {
		t.Fatal(err)
	}
	findings := []Finding{
		finding("HDR-008", SevLow, StatusWarn, "").expecting("hsts"),
		finding("AUTH-000", SevMedium, StatusWarn, "").expecting("auth"),
		finding("HDR-008", SevLow, StatusPass, "").expecting("hsts"),
	}
	s.applyExpectations(findings)
	if findings[0].Status != StatusFail || findings[0].StatusStr != "FAIL" || findings[0].Expectation != "hsts" {
		t.Errorf("a declared WARN: %+v, want a FAIL against hsts", findings[0])
	}
	if findings[1].Status != StatusWarn || findings[1].Expectation != "" {
		t.Errorf("an undeclared WARN: %+v, want an untagged WARN", findings[1])
	}
	if findings[2].Status != StatusPass {
		t.Errorf("a declared PASS: %+v, want it unchanged", findings[2])
	}

	var out strings.Builder
	newReport("http://t", findings).writeText(&out, true)
	if !strings.Contains(out.String(), "HSTS over TLS [LOW] (expected: hsts)") {
		t.Errorf("the text report does not mark the expectation:\n%s", out.String())
	}
	// A FAIL against a declared expectation gates even below -fail-on.
	if code := newReport("t", findings[:1]).exitCode(SevCritical); code != exitFailing {
		t.Errorf("exit %d, want 1", code)
	}
}

// TestExpectationNothingJudgedIsAnError: a declared key whose findings were
// all skipped holds only because nothing looked: /metrics is off under
// -expect metrics-token. The run is inconclusive, as it is when the key is
// left out of the run at the command line, and the SKIP says so as an ERROR.
// A key one of its findings judged keeps its SKIPs.
func TestExpectationNothingJudgedIsAnError(t *testing.T) {
	mock := newKulaMock(false, false)
	noMetrics := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			http.NotFound(w, r)
			return
		}
		mock.ServeHTTP(w, r)
	})

	// Undeclared, a /metrics that is off is a SKIP and a clean run.
	code, report, stderr := scanJSON(t, noMetrics, "-only", "metrics")
	if code != exitClean {
		t.Errorf("without -expect: exit %d; stderr:\n%s", code, stderr)
	}
	wantStatus(t, report.Findings, "PROM-001", StatusSkip)

	code, report, stderr = scanJSON(t, noMetrics, "-only", "metrics", "-expect", "metrics-token")
	f, _ := byID(report.Findings, "PROM-001")
	if code != exitInconclusive || f.Status != StatusError || f.StatusStr != "ERROR" || f.Expectation != "metrics-token" ||
		f.Detail != "-expect metrics-token cannot be judged: /metrics is not enabled on this instance." {
		t.Errorf("-expect metrics-token with /metrics off: exit %d, PROM-001 = %s (%q) %q; want exit %d and an ERROR saying it cannot be judged\nstderr:\n%s",
			code, f.StatusStr, f.Expectation, f.Detail, exitInconclusive, stderr)
	}
	if report.Summary.Error != 1 || !strings.Contains(stderr, "these probes could not complete: PROM-001") {
		t.Errorf("summary %+v; stderr:\n%s", report.Summary, stderr)
	}
	// PROM-003, which judges no expectation, stays a SKIP.
	wantStatus(t, report.Findings, "PROM-003", StatusSkip)

	// With auth off the login limiter is no control: nothing judges
	// untrusted-xff.
	code, report, _ = scanJSON(t, mock, "-aggressive", "-only", "BYPASS-XFF", "-expect", "untrusted-xff")
	if f, _ := byID(report.Findings, "BYPASS-XFF"); code != exitInconclusive || f.Status != StatusError ||
		!strings.HasPrefix(f.Detail, "-expect untrusted-xff cannot be judged: auth is disabled") {
		t.Errorf("-expect untrusted-xff with auth off: exit %d, BYPASS-XFF = %s %q", code, f.Status, f.Detail)
	}

	// One finding of the key judged is enough: over plain HTTP CSRF-005 does
	// not apply, and CSRF-001 and CSRF-002 show the origin validation.
	code, report, stderr = scanJSON(t, mock, "-only", "csrf", "-expect", "origin-validation")
	if code != exitClean {
		t.Errorf("-expect origin-validation: exit %d; stderr:\n%s", code, stderr)
	}
	wantStatus(t, report.Findings, "CSRF-001", StatusPass)
	wantStatus(t, report.Findings, "CSRF-005", StatusSkip)

	// An ignored finding judges nothing, here as at the command line.
	code, report, _ = scanJSON(t, mock, "-only", "csrf", "-expect", "origin-validation", "-ignore", "CSRF-001,CSRF-002")
	if f, _ := byID(report.Findings, "CSRF-005"); code != exitInconclusive || f.Status != StatusError {
		t.Errorf("judged by ignored findings alone: exit %d, CSRF-005 = %s %q; want exit %d and an ERROR", code, f.Status, f.Detail, exitInconclusive)
	}
}

// TestRequireJudged covers the rule finding by finding.
func TestRequireJudged(t *testing.T) {
	skip := func(id string) Finding { return finding(id, SevInfo, StatusSkip, "does not apply.") }
	ignored := func(f Finding) Finding { f.Ignored = true; return f }
	for _, tc := range []struct {
		name     string
		expect   []string
		findings []Finding
		want     map[string]Status
	}{
		{"an undeclared key", nil,
			[]Finding{skip("PROM-001")}, map[string]Status{"PROM-001": StatusSkip}},
		{"a skipped key", []string{"host-check"},
			[]Finding{skip("HOST-001"), skip("PROM-001")}, map[string]Status{"HOST-001": StatusError, "PROM-001": StatusSkip}},
		{"every finding of a key skipped", []string{"origin-validation"},
			[]Finding{skip("CSRF-005"), skip("WS-002"), skip("WS-003")},
			map[string]Status{"CSRF-005": StatusError, "WS-002": StatusError, "WS-003": StatusError}},
		{"one finding judged", []string{"origin-validation"},
			[]Finding{finding("CSRF-001", SevMedium, StatusPass, ""), skip("CSRF-005"), skip("WS-002")},
			map[string]Status{"CSRF-001": StatusPass, "CSRF-005": StatusSkip, "WS-002": StatusSkip}},
		{"a failing finding judges", []string{"tls"},
			[]Finding{finding("TLS-001", SevHigh, StatusFail, "").expecting("tls"), skip("TLS-004")},
			map[string]Status{"TLS-001": StatusFail, "TLS-004": StatusSkip}},
		{"an ERROR already says so", []string{"tls13"},
			[]Finding{finding("TLS-005", SevInfo, StatusError, "")}, map[string]Status{"TLS-005": StatusError}},
		{"judged by an ignored finding alone", []string{"tls"},
			[]Finding{ignored(finding("TLS-001", SevMedium, StatusPass, "")), skip("TLS-004")},
			map[string]Status{"TLS-001": StatusPass, "TLS-004": StatusError}},
		{"an ignored SKIP is left alone", []string{"tls"},
			[]Finding{ignored(skip("TLS-001")), skip("TLS-004")},
			map[string]Status{"TLS-001": StatusSkip, "TLS-004": StatusError}},
		{"nothing of the key reported", []string{"auth"},
			[]Finding{finding("AUTH-001", SevHigh, StatusPass, "")}, map[string]Status{"AUTH-001": StatusPass}},
	} {
		s, err := NewScanner(Options{Target: "http://kula-scan.invalid", Expect: tc.expect})
		if err != nil {
			t.Fatal(err)
		}
		s.requireJudged(tc.findings)
		for _, f := range tc.findings {
			if f.Status != tc.want[f.ID] || f.StatusStr != f.Status.String() {
				t.Errorf("%s: %s = %s (%q), want %s", tc.name, f.ID, f.Status, f.StatusStr, tc.want[f.ID])
			}
			if f.Status == StatusError && f.Detail != "" {
				key := expectKeyOf(f.ID)
				if f.Expectation != key || f.Detail != "-expect "+key+" cannot be judged: does not apply." {
					t.Errorf("%s: %s is tagged %q and says %q", tc.name, f.ID, f.Expectation, f.Detail)
				}
			}
		}
	}
}
