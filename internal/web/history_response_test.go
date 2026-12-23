package web

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kula/internal/collector"
	"kula/internal/config"
	"kula/internal/storage"
)

// writeHistoryJSON streams the samples but must send the bytes writeJSON
// sends for the whole payload, in one chunk or many.
func TestWriteHistoryJSONMatchesWriteJSON(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	result := &storage.HistoryResult{
		Samples: []*storage.AggregatedSample{
			{Timestamp: ts, Data: &collector.Sample{Timestamp: ts, System: collector.SystemStats{Hostname: `<b>"x"&</b>`}}},
			nil,
			{Timestamp: ts.Add(time.Second), Data: &collector.Sample{Timestamp: ts.Add(time.Second)}},
		},
		Tier: 1, Resolution: "1s", RequestedFrom: ts, RequestedTo: ts.Add(time.Minute),
		ValidAggregations: []string{"data"},
	}
	sections, ordered, err := parseHistorySections("sys,cpu")
	if err != nil {
		t.Fatal(err)
	}
	payloads := map[string]any{
		"whole":     result,
		"sectioned": selectHistorySections(result, sections, ordered),
		"empty":     &storage.HistoryResult{ValidAggregations: []string{"data"}},
	}
	defer func(chunk int) { historyStreamChunk = chunk }(historyStreamChunk)
	for name, payload := range payloads {
		want := httptest.NewRecorder()
		writeJSON(want, payload)
		for _, chunk := range []int{1, 1 << 20} {
			historyStreamChunk = chunk
			got := httptest.NewRecorder()
			writeHistoryJSON(got, payload)
			if got.Code != http.StatusOK || got.Body.String() != want.Body.String() {
				t.Errorf("%s, chunk %d: got %d %q\nwant %q", name, chunk, got.Code, got.Body.String(), want.Body.String())
			}
			if ct := got.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("%s: Content-Type %q", name, ct)
			}
		}
	}

	// A refused value is still a JSON 500 while nothing has been sent.
	historyStreamChunk = 1 << 20
	bad := &storage.HistoryResult{Samples: []*storage.AggregatedSample{{Coverage: math.NaN()}}}
	rec := httptest.NewRecorder()
	writeHistoryJSON(rec, bad)
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("NaN sample: status %d, want 500", rec.Code)
	}
}

// A window the store holds nothing of answers "samples":[], whole or by
// section, not null.
func TestHandleHistoryAnswersAnEmptyWindowWithAnEmptyList(t *testing.T) {
	store := newTestStoreWithSample(t)
	defer func() { _ = store.Close() }()
	s := newTestServer(t, store)
	for _, query := range []string{
		"from=2020-01-01T00:00:00Z&to=2020-01-02T00:00:00Z",
		"from=2020-01-01T00:00:00Z&to=2020-01-02T00:00:00Z&sections=cpu",
	} {
		rec := httptest.NewRecorder()
		s.handleHistory(rec, httptest.NewRequest(http.MethodGet, "/api/history?"+query, nil))
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), `{"samples":[],`) {
			t.Errorf("%s: %d %.120q, want 200 starting {\"samples\":[],", query, rec.Code, rec.Body.String())
		}
	}
}

// Only maxConcurrentHistory queries run at once, and maxHistoryPerClient of one
// client; a request that finds no slot waits, then is answered 503, and a
// released slot serves again. What waits for its own client's slot keeps none
// from the others.
func TestHistorySlotsBoundConcurrentQueries(t *testing.T) {
	s := NewServer(config.WebConfig{}, config.GlobalConfig{}, nil, nil, t.TempDir(), config.OllamaConfig{})
	defer func(wait time.Duration) { historySlotWait = wait }(historySlotWait)
	historySlotWait = 50 * time.Millisecond
	acquire := func(ctx context.Context, client string) func() { return s.historySlots.acquire(ctx, client) }

	var releases []func()
	for range maxHistoryPerClient {
		release := acquire(t.Context(), "192.0.2.1")
		if release == nil {
			t.Fatal("a free slot was refused")
		}
		releases = append(releases, release)
	}
	start := time.Now()
	if acquire(t.Context(), "192.0.2.1") != nil {
		t.Fatal("a client was granted a slot beyond maxHistoryPerClient")
	}
	if waited := time.Since(start); waited < historySlotWait {
		t.Errorf("refused after %v, before waiting %v", waited, historySlotWait)
	}
	rec := httptest.NewRecorder()
	s.handleHistory(rec, httptest.NewRequest(http.MethodGet, "/api/history", nil)) // from 192.0.2.1
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("busy history: status %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}

	historySlotWait = time.Hour
	waiting, leave := context.WithCancel(t.Context())
	left := make(chan bool)
	go func() { left <- acquire(waiting, "192.0.2.1") == nil }()
	// Clients that cannot be told apart have the other slot among them.
	soon, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release := acquire(soon, "")
	if release == nil {
		t.Fatal("one client has every slot")
	}
	releases = append(releases, release)
	leave()
	if !<-left {
		t.Error("a slot was granted to a request whose client went away")
	}
	historySlotWait = 50 * time.Millisecond
	if acquire(t.Context(), "192.0.2.2") != nil {
		t.Fatal("a slot was granted beyond maxConcurrentHistory")
	}

	for _, release := range releases {
		release()
	}
	if n := len(s.historySlots.clients); n != 0 || len(s.historySlots.slots) != 0 {
		t.Errorf("with every request over, %d clients are remembered and %d slots taken", n, len(s.historySlots.slots))
	}
	if acquire(t.Context(), "192.0.2.1") == nil {
		t.Error("a released slot was not granted again")
	}
}

// Behind a trusted proxy the clients are the ones it names, and without a name
// they are not limited one by one: all of them would share a single slot.
func TestHistoryClientBehindAProxy(t *testing.T) {
	for _, tc := range []struct {
		remote, forwarded string
		trustProxy        bool
		want              string
	}{
		{"192.0.2.1:1234", "", false, "192.0.2.1"},
		{"192.0.2.1:1234", "198.51.100.7", false, "192.0.2.1"}, // anybody can send the header
		{"127.0.0.1:1234", "198.51.100.7", true, "198.51.100.7"},
		{"127.0.0.1:1234", "", true, ""},
		{"@", "", false, ""}, // a Unix socket
	} {
		r := httptest.NewRequest(http.MethodGet, "/api/history", nil)
		r.RemoteAddr = tc.remote
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		if got := historyClientOf(r, tc.trustProxy); got != tc.want {
			t.Errorf("%+v: client %q", tc, got)
		}
	}
}
