package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// nginxBadGateway is the 502 nginx answers itself when the upstream's answer
// does not pass it.
func nginxBadGateway(w http.ResponseWriter) {
	w.Header().Set("Server", "nginx/1.30.6")
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = w.Write([]byte("<html>\r\n<head><title>502 Bad Gateway</title></head>\r\n<body>\r\n" +
		"<center><h1>502 Bad Gateway</h1></center>\r\n<hr><center>nginx/1.30.6</center>\r\n</body>\r\n</html>\r\n"))
}

func htmlHeader(pairs ...string) http.Header {
	h := http.Header{"Content-Type": {"text/html"}}
	for i := 0; i+1 < len(pairs); i += 2 {
		h.Set(pairs[i], pairs[i+1])
	}
	return h
}

// TestOracleTellsAGatewaysAnswerFromKulas: a 502 or 504 without Kula's JSON
// error is the answer of a gateway in front, which is no anomaly of Kula's
// (it was one, and a scan through a stock nginx failed on it); with Kula's
// JSON error it is Kula's own, and so is any other 5xx, whatever names
// itself in Server.
func TestOracleTellsAGatewaysAnswerFromKulas(t *testing.T) {
	get, head := http.MethodGet, http.MethodHead
	cases := []struct {
		name string
		r    httpResult
		want outcome
		why  string
	}{
		{"nginx's 502", httpResult{method: get, path: "/x", status: 502, header: htmlHeader("Server", "nginx/1.30.6"),
			body: "<html><center>nginx/1.30.6</center></html>"}, outGateway, "HTTP 502, Server: nginx/1.30.6"},
		{"nginx's 504", httpResult{method: get, path: "/api/history", status: 504, header: htmlHeader("Server", "nginx/1.30.6"),
			body: "<html><center>nginx/1.30.6</center></html>"}, outGateway, "HTTP 504, Server: nginx/1.30.6"},
		{"Caddy's 502, without a body", httpResult{method: get, path: "/x", status: 502, header: http.Header{"Server": {"Caddy"}}},
			outGateway, "HTTP 502, Server: Caddy"},
		{"a 502 that names nothing", httpResult{method: head, path: "/x", status: 502, header: textHeader()}, outGateway, "HTTP 502"},
		{"a gateway's JSON 502", httpResult{method: get, path: "/x", status: 502, header: jsonHeader("Via", "1.1 edge"),
			body: `{"message":"An invalid response was received from the upstream server"}`}, outGateway, "HTTP 502, Via: 1.1 edge"},

		{"Kula's 502 on another route", httpResult{method: get, path: "/api/current", status: 502, header: jsonHeader(),
			body: `{"code":"backend_unavailable","error":"AI backend unavailable"}`}, outAnomaly, "HTTP 502"},
		{"Kula's own 502, deliberate", httpResult{method: get, path: "/api/ollama/models", status: 502, header: jsonHeader(),
			body: `{"code":"backend_unavailable","error":"AI backend unavailable"}`}, outUnavailable, ""},
		{"a 500 through nginx", httpResult{method: get, path: "/x", status: 500, header: htmlHeader("Server", "nginx/1.30.6"),
			body: "<html><center>nginx/1.30.6</center></html>"}, outAnomaly, "HTTP 500"},
		{"a 503 through nginx", httpResult{method: get, path: "/x", status: 503, header: htmlHeader("Server", "nginx/1.30.6")},
			outAnomaly, "HTTP 503"},
	}
	for _, c := range cases {
		got := classify(c.r)
		if got.outcome != c.want || (c.why != "" && got.why != c.why) {
			t.Errorf("%s: outcome %d (%s), want %d (%s)", c.name, got.outcome, got.why, c.want, c.why)
		}
	}
}

// TestFuzzWarnsOfAGatewaysAnswers: requests a gateway answered for Kula are
// counted apart, and a probe with nothing else wrong warns of them and names
// the gateway and the requests; an anomaly of Kula's still fails it, and a
// probe the gateway answered every request of did not reach its target.
func TestFuzzWarnsOfAGatewaysAnswers(t *testing.T) {
	answered := httpResult{method: http.MethodGet, path: "/a", status: 404, header: textHeader(), body: "not found"}
	gateway := httpResult{method: http.MethodGet, path: "/b", status: 502, header: htmlHeader("Server", "nginx/1.30.6"), body: "<html></html>"}
	fault := httpResult{method: http.MethodGet, path: "/c", status: 500, header: textHeader(), body: "boom"}

	tally := func(results ...httpResult) *fuzzTally {
		tl := &fuzzTally{planned: len(results)}
		for _, r := range results {
			tl.record(r, "GET "+r.path, "")
		}
		return tl
	}

	tl := tally(answered, gateway, answered, gateway)
	f := tl.verdict("FUZZ-PATH", 7, tl.coverage("the server"), "")
	if f.Status != StatusWarn || f.Severity != SevLow {
		t.Errorf("two gateway answers among four = %s %s, want a LOW WARN: %s", f.Status, f.Severity, f.Detail)
	}
	for _, want := range []string{"a gateway in front of it answered 2 requests itself", "4 planned, 4 sent: 2 reached the server",
		"2 answered by a gateway in front and not by Kula (HTTP 502, Server: nginx/1.30.6)"} {
		if !strings.Contains(f.Detail, want) {
			t.Errorf("the detail lacks %q: %s", want, f.Detail)
		}
	}
	if f.Evidence != "seed=7 | GET /b | GET /b" {
		t.Errorf("the evidence does not list the requests the gateway answered: %q", f.Evidence)
	}
	if !strings.Contains(f.Remediation, "-connect") || !strings.Contains(f.Remediation, "proxy_buffer_size") {
		t.Errorf("the fix does not say to scan Kula directly, nor name nginx's limit: %q", f.Remediation)
	}

	tl = tally(answered, gateway, fault)
	if f := tl.verdict("FUZZ-PATH", 7, tl.coverage("the server"), ""); f.Status != StatusFail || !strings.Contains(f.Evidence, "HTTP 500 ← GET /c") ||
		strings.Contains(f.Evidence, "/b") {
		t.Errorf("a 500 beside a gateway answer = %s, evidence %q; want a FAIL on the 500 alone", f.Status, f.Evidence)
	}

	tl = tally(gateway, gateway)
	if f := tl.verdict("FUZZ-PATH", 7, tl.coverage("the server"), ""); f.Status != StatusError || !strings.Contains(f.Detail, "nothing reached the code under test") {
		t.Errorf("only gateway answers = %s %q, want an ERROR: nothing reached Kula", f.Status, f.Detail)
	}

	// A sum of tallies keeps them.
	total := &fuzzTally{}
	total.add(tally(answered, gateway))
	total.add(tally(answered))
	if total.gateway != 1 || total.gatewayBy == "" || len(total.gatewayReqs) != 1 {
		t.Errorf("a sum of tallies lost the gateway's answer: %+v", total)
	}
}

// TestFuzzPathThroughAProxyWithSmallBuffers: nginx takes 4 KiB of response
// headers from Kula by default, and answers 502 itself for a redirect that
// carries a longer path. FUZZ-PATH met those through a stock proxy_pass and
// failed HIGH; it now warns and says whose answers they are.
func TestFuzzPathThroughAProxyWithSmallBuffers(t *testing.T) {
	var refused atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/health":
			_, _ = w.Write([]byte("kula is healthy"))
		case r.URL.Path == "/api/auth/status":
			writeJSONResp(w, map[string]any{"auth_required": false})
		case len(r.RequestURI) > 2048:
			refused.Add(1)
			nginxBadGateway(w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	s := scannerForFuzz(t, ts, "", "")
	s.fuzzIter = 300

	f, _ := byID(fuzzProbe(runFuzzPath)(s), "FUZZ-PATH")
	if refused.Load() == 0 {
		t.Fatal("no fuzzed path was long enough for the proxy to refuse its answer; the test shows nothing")
	}
	if f.Status != StatusWarn || !strings.Contains(f.Detail, "answered by a gateway in front and not by Kula (HTTP 502, Server: nginx/1.30.6)") {
		t.Errorf("FUZZ-PATH through the proxy = %s %s, want a WARN naming the gateway: %s | %s", f.Status, f.Severity, f.Detail, f.Evidence)
	}
	// The gateway's answers are not Kula's: the server behind still serves.
	wantStatus(t, runFuzzLiveness(s), "FUZZ-LIVENESS", StatusPass)
}

// TestFuzzLivenessBlamesOnlyTheFuzzing: a target that no longer answers
// /health at the end of the run was stopped by the fuzzing only when it
// answered before the first fuzz probe and a fuzz request was sent to it.
// It was a CRITICAL FAIL in every case: also for a target that went away
// before the fuzz probes, each of which then sent nothing.
func TestFuzzLivenessBlamesOnlyTheFuzzing(t *testing.T) {
	newTarget := func(t *testing.T) (*httptest.Server, *Scanner) {
		t.Helper()
		ts := httptest.NewServer(secureMock())
		t.Cleanup(ts.Close)
		return ts, scannerForFuzz(t, ts, "", "")
	}
	liveness := func(s *Scanner) Finding {
		f, _ := byID(runFuzzLiveness(s), "FUZZ-LIVENESS")
		return f
	}

	t.Run("alive", func(t *testing.T) {
		t.Parallel()
		_, s := newTarget(t)
		fuzzProbe(runFuzzPath)(s)
		if f := liveness(s); f.Status != StatusPass {
			t.Errorf("FUZZ-LIVENESS of a target that serves = %s %q", f.Status, f.Detail)
		}
	})
	t.Run("stopped after fuzz requests reached it", func(t *testing.T) {
		t.Parallel()
		ts, s := newTarget(t)
		wantStatus(t, fuzzProbe(runFuzzPath)(s), "FUZZ-PATH", StatusPass)
		ts.Close()
		f := liveness(s)
		if f.Status != StatusFail || f.Severity != SevCritical || !strings.Contains(f.Detail, "fuzz requests sent") {
			t.Errorf("FUZZ-LIVENESS = %s %s %q, want a CRITICAL FAIL", f.Status, f.Severity, f.Detail)
		}
	})
	t.Run("stopped before the fuzz probes", func(t *testing.T) {
		t.Parallel()
		ts, s := newTarget(t)
		ts.Close() // as during the probes that run before them
		wantStatus(t, fuzzProbe(runFuzzPath)(s), "FUZZ-PATH", StatusError)
		f := liveness(s)
		if f.Status != StatusError || !strings.Contains(f.Detail, "unreachable before the fuzzing") {
			t.Errorf("FUZZ-LIVENESS = %s %q | %s, want an ERROR: the target was gone before the fuzzing", f.Status, f.Detail, f.Evidence)
		}
	})
	t.Run("answered before, and nothing was sent", func(t *testing.T) {
		t.Parallel()
		ts, s := newTarget(t)
		fuzzProbe(func(*Scanner) []Finding { return nil })(s) // the baseline alone
		ts.Close()
		wantStatus(t, runFuzzPath(s), "FUZZ-PATH", StatusError)
		f := liveness(s)
		if f.Status != StatusError || !strings.Contains(f.Detail, "none of the fuzz requests was sent") {
			t.Errorf("FUZZ-LIVENESS = %s %q, want an ERROR: nothing was sent", f.Status, f.Detail)
		}
	})
	t.Run("no fuzz probe ran", func(t *testing.T) {
		t.Parallel()
		ts, s := newTarget(t)
		ts.Close()
		f := liveness(s)
		if f.Status != StatusError || !strings.Contains(f.Detail, "no fuzz probe ran") {
			t.Errorf("FUZZ-LIVENESS = %s %q, want an ERROR: no fuzz probe ran", f.Status, f.Detail)
		}
	})
}

// TestFuzzProbesAskHealthOnce: the registry's fuzz probes are each preceded
// by the baseline, which only the first of them takes.
func TestFuzzProbesAskHealthOnce(t *testing.T) {
	t.Parallel()
	var health atomic.Int64
	mock := secureMock()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// FUZZ-METHODS sends /health its other methods.
		if r.URL.Path == "/health" && r.Method == http.MethodGet {
			health.Add(1)
		}
		mock.ServeHTTP(w, r)
	}))
	defer ts.Close()
	s := scannerForFuzz(t, ts, "", "")
	before := health.Load()
	for _, c := range fuzzChecks() {
		if slices.Contains(c.ids, "FUZZ-WS") {
			continue // asks /health itself, for its survival check
		}
		c.run(s)
	}
	if got := health.Load() - before; got != 1 {
		t.Errorf("the fuzz probes asked /health %d times, want once, before the first", got)
	}
	if s.fuzzBaseline == nil || !healthAnswered(*s.fuzzBaseline) || s.fuzzSent == 0 {
		t.Errorf("after the fuzz probes: baseline %+v, %d requests sent", s.fuzzBaseline, s.fuzzSent)
	}
}

// TestEveryFuzzProbeCountsWhatItSent: FUZZ-LIVENESS blames the fuzzing only
// for a target that was sent a fuzz request, so a probe that sends some and
// counts none would turn a crash it caused into an ERROR. Each probe of the
// registry, run alone against a Kula that answers, leaves its count.
func TestEveryFuzzProbeCountsWhatItSent(t *testing.T) {
	for _, c := range fuzzChecks() {
		t.Run(c.ids[0], func(t *testing.T) {
			t.Parallel()
			s, _ := newKulaMock(true, true).serve(t, Options{Username: kmUser, Password: kmPass})
			f, ok := byID(c.run(s), c.ids[0])
			if !ok || f.Status != StatusPass {
				t.Fatalf("%s against the mock = %s %q, want a PASS: the test shows nothing", c.ids[0], f.Status, f.Detail)
			}
			if s.fuzzSent == 0 {
				t.Errorf("%s passed and counted none of its requests into s.fuzzSent", c.ids[0])
			}
			if s.fuzzBaseline == nil || !healthAnswered(*s.fuzzBaseline) {
				t.Errorf("%s ran without the /health baseline: %+v", c.ids[0], s.fuzzBaseline)
			}
		})
	}
}
