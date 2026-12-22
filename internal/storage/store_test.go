package storage

import (
	"os"
	"sync"
	"testing"
	"time"

	"kula/internal/collector"
	"kula/internal/config"
)

// ---- Store helpers ----------------------------------------------------------

func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: "10MB", MaxBytes: 10 * 1024 * 1024},
		},
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore() error: %v", err)
	}
	return store
}

func newMultiTierStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: "10MB", MaxBytes: 10 * 1024 * 1024},
			{Resolution: time.Minute, MaxSize: "10MB", MaxBytes: 10 * 1024 * 1024},
			{Resolution: 5 * time.Minute, MaxSize: "10MB", MaxBytes: 10 * 1024 * 1024},
		},
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore() error: %v", err)
	}
	return store
}

func makeSample(ts time.Time) *collector.Sample {
	return &collector.Sample{
		Timestamp: ts,
		CPU: collector.CPUStats{
			Total: collector.CPUCoreStats{Usage: 42.0},
		},
		LoadAvg: collector.LoadAvg{Load1: 1.0, Load5: 0.8, Load15: 0.5},
		Memory:  collector.MemoryStats{Total: 1024, Used: 512},
		System:  collector.SystemStats{Hostname: "test"},
	}
}

func makeSampleWithCPU(ts time.Time, usage float64) *collector.Sample {
	s := makeSample(ts)
	s.CPU.Total.Usage = usage
	return s
}

func writeTierSample(t *testing.T, tier *Tier, ts time.Time, dur time.Duration, usage float64) {
	t.Helper()
	if err := tier.Write(&AggregatedSample{
		Timestamp: ts,
		Duration:  dur,
		Data:      makeSampleWithCPU(ts, usage),
	}); err != nil {
		t.Fatalf("Tier.Write(%s): %v", ts.Format(time.RFC3339), err)
	}
}

// ---- Basic CRUD -------------------------------------------------------------

func TestNewStore(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	if len(store.tiers) != 1 {
		t.Errorf("Tier count = %d, want 1", len(store.tiers))
	}
}

func TestNewStoreInvalidDirectory(t *testing.T) {
	cfg := config.StorageConfig{
		Directory: "/proc/nonexistent/kula_test_dir_that_cannot_be_created",
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: "1MB", MaxBytes: 1024 * 1024},
		},
	}
	_, err := NewStore(cfg)
	if err == nil {
		t.Error("NewStore() with unwritable directory should return error")
	}
}

func TestWriteAndQuerySample(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	now := time.Now()
	if err := store.WriteSample(makeSample(now)); err != nil {
		t.Fatalf("WriteSample() error: %v", err)
	}

	from := now.Add(-time.Minute)
	to := now.Add(time.Minute)
	results, err := store.QueryRange(from, to)
	if err != nil {
		t.Fatalf("QueryRange() error: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("QueryRange() returned no results")
	}
	if results[0].Data.CPU.Total.Usage != 42.0 {
		t.Errorf("CPU Usage = %f, want 42.0", results[0].Data.CPU.Total.Usage)
	}
}

func TestWriteMultipleSamples(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Now()
	for i := 0; i < 10; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(makeSample(ts)); err != nil {
			t.Fatalf("WriteSample(%d) error: %v", i, err)
		}
	}

	results, err := store.QueryRange(base.Add(-time.Second), base.Add(11*time.Second))
	if err != nil {
		t.Fatalf("QueryRange() error: %v", err)
	}
	if len(results) != 10 {
		t.Errorf("QueryRange() returned %d results, want 10", len(results))
	}
}

// ---- QueryLatest ------------------------------------------------------------

func TestQueryLatest(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	now := time.Now()
	if err := store.WriteSample(makeSample(now)); err != nil {
		t.Fatalf("WriteSample() error: %v", err)
	}
	if err := store.WriteSample(makeSample(now.Add(time.Second))); err != nil {
		t.Fatalf("WriteSample() error: %v", err)
	}

	latest, err := store.QueryLatest()
	if err != nil {
		t.Fatalf("QueryLatest() error: %v", err)
	}
	if latest == nil {
		t.Fatal("QueryLatest() returned nil")
	}
}

func TestQueryLatestEmptyStore(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	latest, err := store.QueryLatest()
	if err != nil {
		t.Fatalf("QueryLatest() on empty store error: %v", err)
	}
	// Should return nil, not an error
	if latest != nil {
		t.Errorf("QueryLatest() on empty store returned non-nil: %+v", latest)
	}
}

func TestQueryLatestUsesCache(t *testing.T) {
	// Verifies that after WriteSample the latestCache is set correctly
	// and QueryLatest returns that sample without a disk scan.
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	now := time.Now().Truncate(time.Second)
	sample := makeSampleWithCPU(now, 77.7)
	if err := store.WriteSample(sample); err != nil {
		t.Fatalf("WriteSample: %v", err)
	}

	last, err := store.QueryLatest()
	if err != nil {
		t.Fatalf("QueryLatest: %v", err)
	}
	if last == nil {
		t.Fatal("QueryLatest returned nil after WriteSample")
		return
	}
	if last.Data.CPU.Total.Usage != 77.7 {
		t.Errorf("QueryLatest CPU = %f, want 77.7", last.Data.CPU.Total.Usage)
	}

	// Write a second sample and verify the cache advances
	sample2 := makeSampleWithCPU(now.Add(time.Second), 88.8)
	if err := store.WriteSample(sample2); err != nil {
		t.Fatalf("WriteSample 2: %v", err)
	}
	last2, _ := store.QueryLatest()
	if last2 == nil || last2.Data.CPU.Total.Usage != 88.8 {
		t.Errorf("QueryLatest after second write: CPU = %v, want 88.8", last2)
	}
}

func TestQueryLatestAfterRestartUsesWarmCache(t *testing.T) {
	// Simulates a process restart: write samples, close the store,
	// reopen it, and verify warmLatestCache restores the latest sample
	// without an explicit WriteSample call.
	dir := t.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers:     []config.TierConfig{{Resolution: time.Second, MaxSize: "10MB", MaxBytes: 10 * 1024 * 1024}},
	}

	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	// First run — write and close
	{
		store1, err := NewStore(cfg)
		if err != nil {
			t.Fatalf("NewStore (first): %v", err)
		}
		for i := 0; i < 5; i++ {
			_ = store1.WriteSample(makeSampleWithCPU(base.Add(time.Duration(i)*time.Second), float64(i*10)))
		}
		_ = store1.Close()
	}

	// Second run — reopen, no WriteSample; warmLatestCache should restore data
	store2, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore (second): %v", err)
	}
	defer func() { _ = store2.Close() }()

	latest, err := store2.QueryLatest()
	if err != nil {
		t.Fatalf("QueryLatest after restart: %v", err)
	}
	if latest == nil {
		t.Fatal("QueryLatest after restart returned nil — warmLatestCache did not fire")
		return
	}
	// The last written sample had CPU = 40.0 (i=4)
	if latest.Data.CPU.Total.Usage != 40.0 {
		t.Errorf("After restart QueryLatest CPU = %f, want 40.0", latest.Data.CPU.Total.Usage)
	}
}

// ---- QueryRange edge cases --------------------------------------------------

func TestQueryRangeEmpty(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	results, err := store.QueryRange(time.Now(), time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("QueryRange() error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("Empty store should return 0 results, got %d", len(results))
	}
}

func TestQueryRangeOutOfBounds(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	// Write a sample at now
	now := time.Now()
	if err := store.WriteSample(makeSample(now)); err != nil {
		t.Fatalf("WriteSample() error: %v", err)
	}

	// Query in the distant future
	results, err := store.QueryRange(now.Add(time.Hour), now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("QueryRange() error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("Future query should return 0 results, got %d", len(results))
	}
}

func TestQueryRangePreservesChronologicalOrder(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	n := 20
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(makeSampleWithCPU(ts, float64(i))); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	results, err := store.QueryRange(base, base.Add(time.Duration(n)*time.Second))
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	for i := 1; i < len(results); i++ {
		if results[i].Timestamp.Before(results[i-1].Timestamp) {
			t.Errorf("Results not in chronological order at index %d: %v < %v",
				i, results[i].Timestamp, results[i-1].Timestamp)
		}
	}
}

// ---- Ring buffer wrap -------------------------------------------------------

func TestRingBufferWrapRead(t *testing.T) {
	dir := t.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: "128KB", MaxBytes: 128 * 1024},
		},
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore() error: %v", err)
	}
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	totalSamples := 500

	for i := 0; i < totalSamples; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(makeSample(ts)); err != nil {
			t.Fatalf("WriteSample(%d) error: %v", i, err)
		}
	}

	queryFrom := base.Add(time.Duration(totalSamples-10) * time.Second)
	queryTo := base.Add(time.Duration(totalSamples) * time.Second)
	results, err := store.QueryRange(queryFrom, queryTo)
	if err != nil {
		t.Fatalf("QueryRange() error: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("QueryRange() returned 0 results after ring buffer wrap")
	}
	if len(results) < 8 {
		t.Errorf("QueryRange() returned only %d results, expected ~10 recent samples", len(results))
	}
	t.Logf("QueryRange() returned %d results (expected ~10)", len(results))

	for _, r := range results {
		if r.Timestamp.Before(queryFrom) || r.Timestamp.After(queryTo) {
			t.Errorf("Sample timestamp %v outside query range [%v, %v]",
				r.Timestamp, queryFrom, queryTo)
		}
	}
}

func TestRingBufferOldestNewestTimestamp(t *testing.T) {
	dir := t.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: "64KB", MaxBytes: 64 * 1024},
		},
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	n := 300 // should cause wrap in 64KB

	first := base
	var last time.Time
	for i := 0; i < n; i++ {
		last = base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(makeSample(last)); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	tier := store.tiers[0]
	newest := tier.NewestTimestamp()
	oldest := tier.OldestTimestamp()

	if newest.IsZero() {
		t.Error("NewestTimestamp() is zero")
	}
	if oldest.IsZero() {
		t.Error("OldestTimestamp() is zero")
	}
	if !newest.Equal(last) {
		t.Errorf("NewestTimestamp = %v, want %v", newest, last)
	}
	// After wrap, oldest must be after the absolute first
	if oldest.Before(first) {
		t.Errorf("OldestTimestamp %v is before first written %v — stale oldest after wrap", oldest, first)
	}
	if !oldest.Before(last) {
		t.Errorf("OldestTimestamp %v should be before last %v", oldest, last)
	}
	t.Logf("After %d samples in 64KB ring: oldest=%v newest=%v", n, oldest, newest)
}

// ---- InspectTierFile --------------------------------------------------------

func TestInspectTierFile(t *testing.T) {
	store := newTestStore(t)

	now := time.Now().Truncate(time.Millisecond)
	for i := 0; i < 5; i++ {
		_ = store.WriteSample(makeSample(now.Add(time.Duration(i) * time.Second)))
	}
	_ = store.Close()

	path := store.tiers[0].path
	info, err := InspectTierFile(path)
	if err != nil {
		t.Fatalf("InspectTierFile() error: %v", err)
	}
	if info.Count == 0 {
		t.Error("InspectTierFile() returned Count = 0")
	}
	if info.Version != codecVersion2 {
		t.Errorf("InspectTierFile() Version = %d, want %d", info.Version, codecVersion2)
	}
	if info.NewestTS.IsZero() {
		t.Error("InspectTierFile() NewestTS is zero")
	}
	if info.Wrapped {
		t.Errorf("InspectTierFile() Wrapped = true; want false for a tier with 5 samples in 10MB")
	}
}

func TestInspectLatestTierSample(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().Truncate(time.Millisecond)
	if err := store.WriteSample(makeSampleWithCPU(now, 42)); err != nil {
		t.Fatalf("WriteSample() error: %v", err)
	}
	path := store.tiers[0].path
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}

	latest, err := InspectLatestTierSample(path)
	if err != nil {
		t.Fatalf("InspectLatestTierSample() error: %v", err)
	}
	if latest == nil || latest.Data == nil {
		t.Fatal("InspectLatestTierSample() returned no metric data")
	}
	if !latest.Timestamp.Equal(now) {
		t.Errorf("latest timestamp = %v, want %v", latest.Timestamp, now)
	}
	if latest.Data.CPU.Total.Usage != 42 {
		t.Errorf("latest CPU usage = %v, want 42", latest.Data.CPU.Total.Usage)
	}
}

func TestInspectLatestTierSampleEmpty(t *testing.T) {
	store := newTestStore(t)
	path := store.tiers[0].path
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}

	latest, err := InspectLatestTierSample(path)
	if err != nil {
		t.Fatalf("InspectLatestTierSample() error: %v", err)
	}
	if latest != nil {
		t.Fatalf("InspectLatestTierSample() = %#v, want nil", latest)
	}
}

// TestInspectTierFileWrapped verifies wrap detection after the ring buffer
// has cycled. Reproduces issue #24 where a full tier reported a tiny
// fullness percentage and Wrapped=false. The old heuristic compared the
// file's size against headerSize+maxData, which the file never quite
// reaches because the last record before a wrap typically leaves a gap.
func TestInspectTierFileWrapped(t *testing.T) {
	dir := t.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: "64KB", MaxBytes: 64 * 1024},
		},
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Write enough samples to force the 64KB tier to wrap at least once.
	for i := 0; i < 300; i++ {
		if err := store.WriteSample(makeSample(base.Add(time.Duration(i) * time.Second))); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	if !store.tiers[0].wrapped {
		t.Fatal("test precondition failed: tier did not wrap")
	}
	path := store.tiers[0].path
	_ = store.Close()

	info, err := InspectTierFile(path)
	if err != nil {
		t.Fatalf("InspectTierFile(): %v", err)
	}
	if !info.Wrapped {
		t.Errorf("InspectTierFile() Wrapped = false; want true for a tier that has cycled")
	}
	latest, err := InspectLatestTierSample(path)
	if err != nil {
		t.Fatalf("InspectLatestTierSample() on wrapped tier: %v", err)
	}
	wantLatest := base.Add(299 * time.Second)
	if latest == nil || !latest.Timestamp.Equal(wantLatest) {
		t.Fatalf("latest wrapped-tier timestamp = %v, want %v", latest, wantLatest)
	}

	// Re-open the store and confirm the runtime path (readHeader) also
	// detects the wrap. Without this, after a process restart on a wrapped
	// tier, subsequent writes would not refresh oldestTS and queries
	// could be routed to a coarser tier than necessary.
	store2, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore (reopen): %v", err)
	}
	defer func() { _ = store2.Close() }()
	if !store2.tiers[0].wrapped {
		t.Errorf("after reopen, tier.wrapped = false; want true")
	}
}

func TestInspectTierFileMissing(t *testing.T) {
	_, err := InspectTierFile("/nonexistent/path/tier.dat")
	if err == nil {
		t.Error("InspectTierFile() on missing file should error")
	}
}

func TestInspectTierFileCorrupted(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "corrupt_*.dat")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("this is not a valid tier file"))
	_ = f.Close()

	_, err = InspectTierFile(f.Name())
	if err == nil {
		t.Error("InspectTierFile() on corrupted file should error")
	}
}

// ---- Tier selection (QueryRangeWithMeta) ------------------------------------

func TestQueryRangeWithMetaReturnsTierInfo(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	now := time.Now()
	if err := store.WriteSample(makeSample(now)); err != nil {
		t.Fatalf("WriteSample: %v", err)
	}

	result, err := store.QueryRangeWithMeta(now.Add(-time.Minute), now.Add(time.Minute), 450)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta: %v", err)
	}
	if result.Tier != 0 {
		t.Errorf("Tier = %d, want 0 (single-tier store)", result.Tier)
	}
	if result.Resolution == "" {
		t.Error("Resolution is empty")
	}
	if len(result.Samples) == 0 {
		t.Error("Samples is empty, expected at least one")
	}
	if len(result.ValidAggregations) != 1 || result.ValidAggregations[0] != "data" {
		t.Errorf("ValidAggregations = %v, want [data] for an unbucketed raw sample", result.ValidAggregations)
	}
}

func TestQueryRangeWithMetaEmptyStore(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	from := time.Now().Add(-time.Minute)
	to := time.Now()
	result, err := store.QueryRangeWithMeta(
		from,
		to,
		450,
	)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta on empty store: %v", err)
	}
	if len(result.Samples) != 0 {
		t.Errorf("expected 0 samples, got %d", len(result.Samples))
	}
	if result.Complete {
		t.Error("empty result must not report complete coverage")
	}
	if result.ActualFrom != nil || result.ActualTo != nil {
		t.Errorf("empty result has actual bounds: from=%v to=%v", result.ActualFrom, result.ActualTo)
	}
	if !result.RequestedFrom.Equal(from) || !result.RequestedTo.Equal(to) {
		t.Errorf("empty result lost requested bounds: from=%s to=%s", result.RequestedFrom, result.RequestedTo)
	}
	if len(result.ValidAggregations) != 1 || result.ValidAggregations[0] != "data" {
		t.Errorf("empty result ValidAggregations = %v, want [data]", result.ValidAggregations)
	}
}

func TestQueryRangeWithMetaFallsBackToFullyCoveringTier(t *testing.T) {
	store := newMultiTierStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	from := base
	to := base.Add(10 * time.Minute)

	// The raw tier overlaps only the newest half of the requested window.
	writeTierSample(t, store.tiers[0], base.Add(5*time.Minute), time.Second, 50)
	writeTierSample(t, store.tiers[0], to, time.Second, 100)

	// The minute tier covers the complete window. Its first timestamp is one
	// bucket after from because aggregate timestamps mark the bucket end.
	for i := 1; i <= 10; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		writeTierSample(t, store.tiers[1], ts, time.Minute, float64(i))
	}

	result, err := store.QueryRangeWithMeta(from, to, 1000)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta: %v", err)
	}
	if result.Tier != 1 {
		t.Fatalf("Tier = %d, want 1 (tier 0 only partially covers the range)", result.Tier)
	}
	if !result.Complete {
		t.Fatal("Complete = false, want true for the fully covering minute tier")
	}
	if !result.ExactComplete {
		t.Fatal("ExactComplete = false, want true for exact source bounds")
	}
	if len(result.Samples) != 10 {
		t.Fatalf("samples = %d, want 10 from the fully covering minute tier", len(result.Samples))
	}
	if !result.RequestedFrom.Equal(from) || !result.RequestedTo.Equal(to) {
		t.Fatalf("requested bounds = [%s, %s], want [%s, %s]",
			result.RequestedFrom, result.RequestedTo, from, to)
	}
	if result.ActualFrom == nil || !result.ActualFrom.Equal(from) {
		t.Fatalf("ActualFrom = %v, want %s", result.ActualFrom, from)
	}
	if result.ActualTo == nil || !result.ActualTo.Equal(to) {
		t.Fatalf("ActualTo = %v, want %s", result.ActualTo, to)
	}
}

func TestQueryRangeWithMetaReportsPartialCoverage(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	from := base
	to := base.Add(10 * time.Minute)
	firstSample := base.Add(5 * time.Minute)
	writeTierSample(t, store.tiers[0], firstSample, time.Second, 50)
	writeTierSample(t, store.tiers[0], to, time.Second, 100)

	result, err := store.QueryRangeWithMeta(from, to, 1000)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta: %v", err)
	}
	if result.Complete {
		t.Fatal("Complete = true for a tier missing the first half of the range")
	}
	if result.ExactComplete {
		t.Fatal("ExactComplete = true for a tier missing the first half of the range")
	}
	if len(result.Samples) != 2 {
		t.Fatalf("samples = %d, want the two retained partial samples", len(result.Samples))
	}
	if result.ActualFrom == nil || !result.ActualFrom.Equal(firstSample.Add(-time.Second)) {
		t.Fatalf("ActualFrom = %v, want %s", result.ActualFrom, firstSample.Add(-time.Second))
	}
	if result.ActualTo == nil || !result.ActualTo.Equal(to) {
		t.Fatalf("ActualTo = %v, want %s", result.ActualTo, to)
	}
}

func TestQueryRangeWithMetaAllowsCoarseLiveEdgeLag(t *testing.T) {
	store := newMultiTierStore(t)
	defer func() { _ = store.Close() }()

	to := time.Date(2026, 1, 1, 6, 0, 0, 0, time.UTC)
	from := to.Add(-6 * time.Hour)

	// The raw tier has only the newest ten minutes, so it cannot serve the full
	// request even though it reaches the live edge.
	writeTierSample(t, store.tiers[0], to.Add(-10*time.Minute), time.Second, 50)
	writeTierSample(t, store.tiers[0], to, time.Second, 100)

	// The minute tier covers the retention edge, while its most recent completed
	// rollup is 65 seconds behind the requested live edge. This is normal after
	// restart or from accumulated collection jitter and must fit the two-bucket
	// right-edge tolerance.
	for i := 1; i <= 358; i++ {
		ts := from.Add(time.Duration(i) * time.Minute)
		writeTierSample(t, store.tiers[1], ts, time.Minute, float64(i))
	}
	writeTierSample(t, store.tiers[1], to.Add(-65*time.Second), time.Minute, 359)

	result, err := store.QueryRangeWithMeta(from, to, 450)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta: %v", err)
	}
	if result.Tier != 1 {
		t.Fatalf("Tier = %d, want 1", result.Tier)
	}
	if !result.Complete {
		t.Fatal("Complete = false for an expected 65-second minute-tier live-edge lag")
	}
	if result.ExactComplete {
		t.Fatal("ExactComplete = true despite a 65-second live-edge lag")
	}
}

func TestQueryRangeWithMetaStrictPointBound(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const total = 201
	for i := 0; i < total; i++ {
		if err := store.WriteSample(makeSampleWithCPU(
			base.Add(time.Duration(i)*time.Second),
			float64(i),
		)); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	const target = 100
	for _, sourceCount := range []int{target, target + 1, 150, 151, 199, 200, total} {
		result, err := store.QueryRangeWithMeta(
			base,
			base.Add(time.Duration(sourceCount-1)*time.Second),
			target,
		)
		if err != nil {
			t.Fatalf("sourceCount=%d: QueryRangeWithMeta: %v", sourceCount, err)
		}
		got := len(result.Samples)
		if got == 0 {
			t.Fatalf("sourceCount=%d: query returned no samples", sourceCount)
		}
		if got > target {
			t.Errorf("sourceCount=%d: returned %d samples, want at most %d", sourceCount, got, target)
		}
		if sourceCount <= target && got != sourceCount {
			t.Errorf("sourceCount=%d: returned %d samples without requiring downsampling", sourceCount, got)
		}
		wantLast := base.Add(time.Duration(sourceCount-1) * time.Second)
		if last := result.Samples[got-1].Timestamp; !last.Equal(wantLast) {
			t.Errorf("sourceCount=%d: last timestamp = %s, want %s", sourceCount, last, wantLast)
		}
	}
}

func TestQueryRangeWithMetaDescribesPresentationBuckets(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 4; i++ {
		if err := store.WriteSample(makeSampleWithCPU(
			base.Add(time.Duration(i)*time.Second),
			float64(i),
		)); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	result, err := store.QueryRangeWithMeta(base, base.Add(3*time.Second), 2)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta: %v", err)
	}
	if result.Resolution != "2s" || result.SourceResolution != "1s" || len(result.Samples) != 2 {
		t.Fatalf("resolution/source/samples = %s/%s/%d, want 2s/1s/2",
			result.Resolution, result.SourceResolution, len(result.Samples))
	}
	if !result.Downsampled {
		t.Fatal("Downsampled = false for 2s output from a 1s source")
	}
	for i, sample := range result.Samples {
		wantStart := base.Add(time.Duration(i*2) * time.Second)
		wantEnd := wantStart.Add(2 * time.Second)
		if !sample.BucketStart.Equal(wantStart) || !sample.BucketEnd.Equal(wantEnd) {
			t.Errorf("bucket %d = [%s, %s), want [%s, %s)", i,
				sample.BucketStart, sample.BucketEnd, wantStart, wantEnd)
		}
		wantCount := 2
		wantCoverage := 1.0
		if i == 1 {
			wantCount = 1
			wantCoverage = 0.5
		}
		if sample.SampleCount != wantCount {
			t.Errorf("bucket %d sample_count = %d, want %d source records", i, sample.SampleCount, wantCount)
		}
		if sample.Coverage != wantCoverage {
			t.Errorf("bucket %d coverage = %v, want %v", i, sample.Coverage, wantCoverage)
		}
	}

	passThrough, err := store.QueryRangeWithMeta(base, base.Add(3*time.Second), 4)
	if err != nil {
		t.Fatalf("pass-through QueryRangeWithMeta: %v", err)
	}
	if passThrough.Resolution != "1s" || len(passThrough.Samples) != 4 {
		t.Fatalf("pass-through resolution/samples = %s/%d, want 1s/4",
			passThrough.Resolution, len(passThrough.Samples))
	}
	if passThrough.Downsampled {
		t.Fatal("Downsampled = true for pass-through source records")
	}
	for i, sample := range passThrough.Samples {
		wantEnd := base.Add(time.Duration(i) * time.Second)
		if sample.SampleCount != 1 || sample.Coverage != 1 ||
			!sample.BucketStart.Equal(wantEnd.Add(-time.Second)) || !sample.BucketEnd.Equal(wantEnd) {
			t.Errorf("pass-through bucket %d metadata = %+v", i, sample)
		}
	}
}

func TestQueryRangeWithMetaReportsPartialBucketCoverage(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	writeTierSample(t, store.tiers[0], base, time.Second, 10)
	writeTierSample(t, store.tiers[0], base.Add(4*time.Second), time.Second, 20)

	result, err := store.QueryRangeWithMeta(base, base.Add(4*time.Second), 1)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta: %v", err)
	}
	if len(result.Samples) != 1 {
		t.Fatalf("samples = %d, want 1", len(result.Samples))
	}
	sample := result.Samples[0]
	if sample.SampleCount != 1 {
		t.Errorf("sample_count = %d, want 1", sample.SampleCount)
	}
	if sample.Coverage != 0.2 {
		t.Errorf("coverage = %v, want 0.2", sample.Coverage)
	}
}

func TestQueryRangeCacheKeepsExactSubsecondBounds(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	writeTierSample(t, store.tiers[0], base.Add(100*time.Millisecond), time.Second, 10)

	first, err := store.QueryRangeWithMeta(
		base.Add(50*time.Millisecond), base.Add(150*time.Millisecond), 100,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Samples) != 1 {
		t.Fatalf("first query = %d samples; want one sample", len(first.Samples))
	}

	secondFrom := base.Add(250 * time.Millisecond)
	secondTo := base.Add(350 * time.Millisecond)
	second, err := store.QueryRangeWithMeta(secondFrom, secondTo, 100)
	if err != nil {
		t.Fatalf("second query: %v", err)
	}
	if len(second.Samples) != 0 {
		t.Fatalf("second exact query reused cached samples: got %d, want 0", len(second.Samples))
	}
}

func TestRetainedRangesUseAllNonemptyTierHeaders(t *testing.T) {
	store := newMultiTierStore(t)
	defer func() { _ = store.Close() }()
	ranges, interval := store.RetainedRanges()
	if ranges == nil || len(ranges) != 0 || interval != time.Second {
		t.Fatalf("empty ranges/interval = %v/%s", ranges, interval)
	}
	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	writeTierSample(t, store.tiers[0], base, time.Second, 10)
	writeTierSample(t, store.tiers[0], base.Add(time.Second), time.Second, 20)
	older := base.Add(-7 * 24 * time.Hour)
	writeTierSample(t, store.tiers[2], older, 5*time.Minute, 5)
	ranges, _ = store.RetainedRanges()
	if len(ranges) != 2 || !ranges[0].From.Equal(base.Add(-time.Second)) ||
		!ranges[0].To.Equal(base.Add(time.Second)) ||
		!ranges[1].From.Equal(older.Add(-5*time.Minute)) || !ranges[1].To.Equal(older) {
		t.Fatalf("retained ranges = %+v", ranges)
	}
}

func TestDownsampleUsesEndTimestampedSourceIntervals(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	writeTierSample(t, store.tiers[0], base, time.Second, 10)
	writeTierSample(t, store.tiers[0], base.Add(time.Second), time.Second, 20)

	result, err := store.QueryRangeWithMeta(base, base.Add(2*time.Second), 1)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta: %v", err)
	}
	if len(result.Samples) != 1 {
		t.Fatalf("samples = %d, want 1", len(result.Samples))
	}
	sample := result.Samples[0]
	if !sample.BucketStart.Equal(base) || !sample.BucketEnd.Equal(base.Add(2*time.Second)) {
		t.Fatalf("bucket = %s..%s, want %s..%s", sample.BucketStart, sample.BucketEnd, base, base.Add(2*time.Second))
	}
	if sample.SampleCount != 1 || sample.Coverage != 0.5 {
		t.Fatalf("sample_count/coverage = %d/%v, want 1/0.5", sample.SampleCount, sample.Coverage)
	}
	if result.ActualFrom == nil || !result.ActualFrom.Equal(base) ||
		result.ActualTo == nil || !result.ActualTo.Equal(base.Add(time.Second)) {
		t.Fatalf("actual range = %v..%v, want %s..%s", result.ActualFrom, result.ActualTo, base, base.Add(time.Second))
	}
}

func TestQueryRangeMarksNativeStepReductionAsDownsampled(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	for _, offset := range []time.Duration{0, 200 * time.Millisecond, 800 * time.Millisecond} {
		if err := store.WriteSample(makeSample(base.Add(offset))); err != nil {
			t.Fatal(err)
		}
	}
	result, err := store.QueryRangeWithMeta(base, base.Add(time.Second), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Downsampled || result.Resolution != result.SourceResolution {
		t.Fatalf("native-step reduction metadata = downsampled:%v output:%s source:%s",
			result.Downsampled, result.Resolution, result.SourceResolution)
	}
}

func TestDownsampleSplitsJitteredSourceWeightsAcrossBoundaries(t *testing.T) {
	store := &Store{}
	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	samples := []*AggregatedSample{
		{
			Timestamp: base.Add(1500 * time.Millisecond),
			Duration:  time.Second,
			Data:      makeSampleWithCPU(base.Add(1500*time.Millisecond), 10),
		},
		{
			Timestamp: base.Add(2500 * time.Millisecond),
			Duration:  time.Second,
			Data:      makeSampleWithCPU(base.Add(2500*time.Millisecond), 30),
		},
	}

	result, step := store.downsampleHistory(
		samples, base, base.Add(4*time.Second), 2, time.Second, true,
	)
	if step != 2*time.Second || len(result) != 2 {
		t.Fatalf("step/samples = %s/%d, want 2s/2", step, len(result))
	}
	if result[0].SampleCount != 2 || result[0].Coverage != 0.75 {
		t.Fatalf("first count/coverage = %d/%v, want 2/0.75",
			result[0].SampleCount, result[0].Coverage)
	}
	if got := result[0].Data.CPU.Total.Usage; got < 16.666 || got > 16.667 {
		t.Fatalf("first weighted mean = %v, want 16.6667", got)
	}
	if result[1].SampleCount != 1 || result[1].Coverage != 0.25 ||
		result[1].Data.CPU.Total.Usage != 30 {
		t.Fatalf("second bucket = %+v, want one quarter-covered 30%% sample", result[1])
	}

	fragment := historyFragment(&AggregatedSample{
		Duration: time.Second,
		MeanStats: map[string]meanAccumulator{
			"metric": {Sum: 100, Weight: 2},
		},
	}, base, 0.25)
	if fragment.Duration != 250*time.Millisecond ||
		fragment.MeanStats["metric"].Sum != 25 ||
		fragment.MeanStats["metric"].Weight != 0.5 {
		t.Fatalf("scaled fragment = %+v / %+v", fragment.Duration, fragment.MeanStats)
	}
}

func TestDownsampleHandlesNegativeTargetPoints(t *testing.T) {
	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	samples := []*AggregatedSample{
		{
			Timestamp: base.Add(time.Second),
			Duration:  time.Second,
			Data:      makeSampleWithCPU(base.Add(time.Second), 10),
		},
	}

	result, _ := (&Store{}).downsampleHistory(
		samples, base, base.Add(2*time.Second), -1, time.Second, true,
	)
	if len(result) != 1 {
		t.Fatalf("samples = %d, want 1", len(result))
	}
}

func TestDownsampleOverlappingSourceIntervalsKeepUniqueOrderedBuckets(t *testing.T) {
	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	samples := []*AggregatedSample{
		{Timestamp: base.Add(2100 * time.Millisecond), Duration: time.Second,
			Data: makeSampleWithCPU(base.Add(2100*time.Millisecond), 10)},
		{Timestamp: base.Add(2200 * time.Millisecond), Duration: time.Second,
			Data: makeSampleWithCPU(base.Add(2200*time.Millisecond), 30)},
	}
	result, step := (&Store{}).downsampleHistory(samples, base, base.Add(4*time.Second), 2, time.Second, false)
	if step != 2*time.Second || len(result) != 2 {
		t.Fatalf("step/buckets = %s/%d, want 2s/2", step, len(result))
	}
	var duration time.Duration
	for i, bucket := range result {
		if !bucket.BucketStart.Equal(base.Add(time.Duration(i)*step)) || bucket.SampleCount != 2 {
			t.Fatalf("bucket %d has unexpected start/count: %s/%d", i, bucket.BucketStart, bucket.SampleCount)
		}
		duration += bucket.Duration
	}
	if duration != 2*time.Second {
		t.Fatalf("contributing duration = %s, want 2s", duration)
	}
}

func TestDownsampleRawJitterUsesObservedDurations(t *testing.T) {
	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	samples := []*AggregatedSample{
		{Timestamp: base.Add(2100 * time.Millisecond), Duration: 1100 * time.Millisecond,
			Data: makeSampleWithCPU(base.Add(2100*time.Millisecond), 10)},
		{Timestamp: base.Add(3 * time.Second), Duration: 900 * time.Millisecond,
			Data: makeSampleWithCPU(base.Add(3*time.Second), 30)},
	}
	result, _ := (&Store{}).downsampleHistory(samples, base, base.Add(4*time.Second), 2, time.Second, true)
	if len(result) != 2 || result[0].Coverage != 0.5 || result[1].Coverage != 0.5 {
		t.Fatalf("raw jitter should cover one second in each bucket: %+v", result)
	}
	if got := result[1].Data.CPU.Total.Usage; got < 27.999 || got > 28.001 {
		t.Fatalf("second bucket mean = %v, want 28", got)
	}
	from, to := observedHistoryBounds(samples, base, base.Add(4*time.Second), time.Second, true)
	if from == nil || to == nil || !from.Equal(base.Add(time.Second)) || !to.Equal(base.Add(3*time.Second)) {
		t.Fatalf("raw bounds = %v/%v, want 1s/3s", from, to)
	}
}

func TestQueryPlannerKeepsSourceTierIndependentOfPointBudget(t *testing.T) {
	store := newMultiTierStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const rawCount = 7400
	for i := 0; i < rawCount; i++ {
		writeTierSample(t, store.tiers[0], base.Add(time.Duration(i)*time.Second), time.Second, float64(i))
	}
	for i := 1; i <= 124; i++ {
		writeTierSample(t, store.tiers[1], base.Add(time.Duration(i)*time.Minute), time.Minute, float64(i))
	}

	from := base
	to := base.Add((rawCount - 1) * time.Second)
	wants := []struct {
		points     int
		resolution string
	}{
		{points: 800, resolution: "10s"},
		{points: 2000, resolution: "5s"},
		{points: 5000, resolution: "2s"},
	}
	for _, want := range wants {
		result, err := store.QueryRangeWithMeta(from, to, want.points)
		if err != nil {
			t.Fatalf("points=%d: QueryRangeWithMeta: %v", want.points, err)
		}
		if result.Tier != 0 {
			t.Errorf("points=%d: tier=%d, want raw tier 0", want.points, result.Tier)
		}
		if result.Resolution != want.resolution {
			t.Errorf("points=%d: resolution=%q, want %q", want.points, result.Resolution, want.resolution)
		}
		if result.SourceResolution != "1s" {
			t.Errorf("points=%d: source_resolution=%q, want 1s", want.points, result.SourceResolution)
		}
		if len(result.Samples) > want.points {
			t.Errorf("points=%d: returned %d samples", want.points, len(result.Samples))
		}
	}
}

func TestChooseHistoryStepStableAcrossAdjacentRanges(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, seconds := range []int{7200, 7260, 7380} {
		to := base.Add(time.Duration(seconds-1) * time.Second)
		if got := chooseHistoryStep(base, to, 800, time.Second); got != 10*time.Second {
			t.Errorf("window=%ds: step=%s, want 10s", seconds, got)
		}
	}
}

func TestEpochBucketStartUsesUnixBoundary(t *testing.T) {
	timestamp := time.Date(1969, 12, 29, 12, 0, 0, 0, time.UTC)
	start := epochBucketStart(timestamp, 5*24*time.Hour)
	if remainder := start.Unix() % int64((5 * 24 * time.Hour).Seconds()); remainder != 0 {
		t.Fatalf("bucket start %s is not aligned to a Unix epoch boundary", start)
	}
	if start.After(timestamp) || !start.Add(5*24*time.Hour).After(timestamp) {
		t.Fatalf("timestamp %s is outside bucket [%s, %s)", timestamp, start, start.Add(5*24*time.Hour))
	}
}

func TestChooseHistoryStepExtremeRangeStaysPositive(t *testing.T) {
	from := time.Unix(0, -1<<63)
	to := time.Unix(0, 1<<63-1)
	got := chooseHistoryStep(from, to, 1, time.Second)
	if got != time.Duration(1<<63-1) {
		t.Fatalf("extreme history step = %s (%d), want maximum positive duration", got, got)
	}
}

func TestQueryRangeWithMetaDataLessDownsampleIsEmpty(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if err := store.tiers[0].Write(&AggregatedSample{
			Timestamp: base.Add(time.Duration(i) * time.Second),
			Duration:  time.Second,
		}); err != nil {
			t.Fatalf("Tier.Write(%d): %v", i, err)
		}
	}

	result, err := store.QueryRangeWithMeta(base, base.Add(2*time.Second), 1)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta: %v", err)
	}
	if len(result.Samples) != 0 {
		t.Fatalf("samples = %d, want 0 for Data-less records", len(result.Samples))
	}
	if result.ActualFrom != nil || result.ActualTo != nil {
		t.Fatalf("Data-less result has actual bounds: from=%v to=%v", result.ActualFrom, result.ActualTo)
	}
	if result.Complete {
		t.Fatal("Data-less result must not report complete coverage")
	}
}

// ---- Multi-tier aggregation -------------------------------------------------

func TestMultiTierAggregation(t *testing.T) {
	store := newMultiTierStore(t)
	defer func() { _ = store.Close() }()

	// Write 60 consecutive 1-second samples ending on the minute: exactly one
	// wall-clock window, so exactly one tier-1 rollup.
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 60; i++ {
		ts := base.Add(time.Duration(i+1) * time.Second)
		if err := store.WriteSample(makeSampleWithCPU(ts, float64(i))); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	// Tier 1 should have exactly 1 aggregated sample after 60 tier-0 writes.
	tier1 := store.tiers[1]
	if tier1.Count() != 1 {
		t.Errorf("Tier 1 count = %d, want 1 after 60 tier-0 writes", tier1.Count())
	}

	// The aggregated CPU should be the average of 0..59 = 29.5.
	samples, err := tier1.ReadRange(base, base.Add(time.Minute))
	if err != nil {
		t.Fatalf("Tier 1 ReadRange: %v", err)
	}
	if len(samples) != 1 {
		t.Fatalf("Tier 1 returned %d samples, want 1", len(samples))
	}
	got := samples[0].Data.CPU.Total.Usage
	want := 29.5
	if got < want-0.5 || got > want+0.5 {
		t.Errorf("Aggregated CPU = %.2f, want ~%.2f", got, want)
	}
}

func TestMultiTierPeakPreservation(t *testing.T) {
	store := newMultiTierStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	peakUsage := 99.0
	for i := 0; i < 60; i++ {
		ts := base.Add(time.Duration(i+1) * time.Second) // one wall-clock minute
		usage := 10.0
		if i == 30 {
			usage = peakUsage // spike in the middle
		}
		if err := store.WriteSample(makeSampleWithCPU(ts, usage)); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	samples, err := store.tiers[1].ReadRange(base, base.Add(time.Minute))
	if err != nil {
		t.Fatalf("Tier 1 ReadRange: %v", err)
	}
	if len(samples) == 0 {
		t.Fatal("No samples in tier 1")
	}
	agg := samples[0]
	if agg.Max == nil {
		t.Fatal("Max is nil in aggregated sample")
	}
	if agg.Max.CPU.Total.Usage < peakUsage-0.1 {
		t.Errorf("Max CPU = %.2f, want >= %.2f (spike should be preserved)", agg.Max.CPU.Total.Usage, peakUsage)
	}
}

// ---- fmtRes -----------------------------------------------------------------

func TestFmtRes(t *testing.T) {
	cases := []struct {
		dur  time.Duration
		want string
	}{
		{time.Second, "1s"},
		{30 * time.Second, "30s"},
		{time.Minute, "1m"},
		{5 * time.Minute, "5m"},
		{time.Hour, "1h"},
		{3 * time.Hour, "3h"},
		// Non-round seconds fall through to d.String()
		{500 * time.Millisecond, "500ms"},
		{90*time.Second + 500*time.Millisecond, "1m30.5s"},
	}
	for _, tc := range cases {
		got := fmtRes(tc.dur)
		if got != tc.want {
			t.Errorf("fmtRes(%v) = %q, want %q", tc.dur, got, tc.want)
		}
	}
}

// ---- Concurrent writes ------------------------------------------------------

func TestConcurrentWrites(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	const goroutines = 8
	const writesPerGoroutine = 50

	base := time.Now()
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*writesPerGoroutine)

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < writesPerGoroutine; i++ {
				ts := base.Add(time.Duration(gid*1000+i) * time.Millisecond)
				if err := store.WriteSample(makeSample(ts)); err != nil {
					errCh <- err
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("Concurrent WriteSample error: %v", err)
	}

	results, err := store.QueryRange(base.Add(-time.Second), base.Add(10*time.Second))
	if err != nil {
		t.Fatalf("QueryRange error: %v", err)
	}
	t.Logf("Concurrent write test: %d/%d samples retrievable",
		len(results), goroutines*writesPerGoroutine)
}

// ============================================================================
// Benchmarks
// ============================================================================

// newBenchStore creates a temp store for benchmarks, failing the benchmark on error.
func newBenchStore(b *testing.B, size string, maxBytes int64) *Store {
	b.Helper()
	dir := b.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: size, MaxBytes: maxBytes},
		},
	}
	store, err := NewStore(cfg)
	if err != nil {
		b.Fatalf("NewStore: %v", err)
	}
	return store
}

// BenchmarkWrite measures sustained sequential write throughput.
func BenchmarkWrite(b *testing.B) {
	store := newBenchStore(b, "100MB", 100*1024*1024)
	defer func() { _ = store.Close() }()

	base := time.Now()
	sample := makeSample(base)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sample.Timestamp = base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(sample); err != nil {
			b.Fatalf("WriteSample: %v", err)
		}
	}
	b.SetBytes(int64(b.N)) // samples/op isn't bytes, but useful for rate display
}

// BenchmarkWriteWrapping benchmarks writes into a small (wrapping) ring buffer.
func BenchmarkWriteWrapping(b *testing.B) {
	store := newBenchStore(b, "128KB", 128*1024)
	defer func() { _ = store.Close() }()

	base := time.Now()
	sample := makeSample(base)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sample.Timestamp = base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(sample); err != nil {
			b.Fatalf("WriteSample: %v", err)
		}
	}
}

// BenchmarkWriteParallel measures concurrent write throughput and lock contention.
func BenchmarkWriteParallel(b *testing.B) {
	store := newBenchStore(b, "100MB", 100*1024*1024)
	defer func() { _ = store.Close() }()

	base := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			s := makeSample(base.Add(time.Duration(i) * time.Millisecond))
			if err := store.WriteSample(s); err != nil {
				b.Errorf("WriteSample: %v", err)
			}
			i++
		}
	})
}

// seedStore writes n samples starting at base and returns the store.
func seedStore(b *testing.B, store *Store, n int) time.Time {
	b.Helper()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(makeSample(ts)); err != nil {
			b.Fatalf("seed WriteSample(%d): %v", i, err)
		}
	}
	return base
}

// BenchmarkQueryRange_Small benchmarks a small read (last 60s of 300 samples).
func BenchmarkQueryRange_Small(b *testing.B) {
	store := newBenchStore(b, "50MB", 50*1024*1024)
	defer func() { _ = store.Close() }()

	base := seedStore(b, store, 300)
	from := base.Add(240 * time.Second)
	to := base.Add(300 * time.Second)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := store.QueryRange(from, to)
		if err != nil {
			b.Fatalf("QueryRange: %v", err)
		}
	}
}

// BenchmarkQueryRange_Large benchmarks a full-range read (all 3600 samples).
func BenchmarkQueryRange_Large(b *testing.B) {
	store := newBenchStore(b, "50MB", 50*1024*1024)
	defer func() { _ = store.Close() }()

	n := 3600
	base := seedStore(b, store, n)
	from := base
	to := base.Add(time.Duration(n) * time.Second)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		results, err := store.QueryRange(from, to)
		if err != nil {
			b.Fatalf("QueryRange: %v", err)
		}
		if len(results) == 0 {
			b.Fatal("QueryRange returned 0 results")
		}
	}
}

// BenchmarkQueryRange_Wrapped benchmarks reads after the ring buffer has wrapped.
func BenchmarkQueryRange_Wrapped(b *testing.B) {
	store := newBenchStore(b, "512KB", 512*1024)
	defer func() { _ = store.Close() }()

	// Write enough to wrap multiple times
	n := 2000
	base := seedStore(b, store, n)
	from := base.Add(time.Duration(n-60) * time.Second)
	to := base.Add(time.Duration(n) * time.Second)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := store.QueryRange(from, to)
		if err != nil {
			b.Fatalf("QueryRange: %v", err)
		}
	}
}

// BenchmarkQueryLatest_Cache benchmarks the warmed in-memory cache path.
// This is the steady-state hot path — called every second during live monitoring.
func BenchmarkQueryLatest_Cache(b *testing.B) {
	store := newBenchStore(b, "10MB", 10*1024*1024)
	defer func() { _ = store.Close() }()
	seedStore(b, store, 100) // ensures cache is populated

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := store.QueryLatest()
		if err != nil {
			b.Fatalf("QueryLatest: %v", err)
		}
	}
}

// BenchmarkQueryLatest_ColdDisk benchmarks the cold-start disk-scan path.
// This runs only once per process lifetime (warmLatestCache in NewStore).
// Kept to catch regressions in the full-scan fallback code path.
func BenchmarkQueryLatest_ColdDisk(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		store := newBenchStore(b, "10MB", 10*1024*1024)
		// Seed via tiers[0].Write directly to bypass the cache update in WriteSample
		base := time.Now()
		for j := 0; j < 100; j++ {
			ts := base.Add(time.Duration(j) * time.Second)
			as := &AggregatedSample{
				Timestamp: ts,
				Duration:  time.Second,
				Data:      makeSample(ts),
			}
			_ = store.tiers[0].Write(as)
		}
		// Nil the cache to simulate a cold read (before warmLatestCache)
		store.latestCache = nil
		b.StartTimer()
		_, _ = store.tiers[0].ReadLatest(1)
		b.StopTimer()
		_ = store.Close()
		b.StartTimer()
	}
}

// BenchmarkAggregateSamples benchmarks the aggregation path triggered by multi-tier writes.
func BenchmarkAggregateSamples(b *testing.B) {
	dir := b.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: "100MB", MaxBytes: 100 * 1024 * 1024},
			{Resolution: time.Minute, MaxSize: "100MB", MaxBytes: 100 * 1024 * 1024},
		},
	}
	store, err := NewStore(cfg)
	if err != nil {
		b.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	base := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Every 60th write triggers aggregateSamples
		ts := base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(makeSample(ts)); err != nil {
			b.Fatalf("WriteSample: %v", err)
		}
	}
}

// BenchmarkDownsampling separates actual decoding/reduction from cache-hit
// cloning. Both fixtures contain one hour of data and request 450 points.
func BenchmarkDownsampling(b *testing.B) {
	for _, fixture := range []struct {
		name   string
		sample func(time.Time) *collector.Sample
	}{
		{"Minimal", makeSample},
		{"AllSections", aggregationFixture},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			store := newBenchStore(b, "100MB", 100*1024*1024)
			defer func() { _ = store.Close() }()
			store.queryCacheTTL = time.Hour
			from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			to := from.Add(3599 * time.Second)
			for i := range 3600 {
				if err := store.WriteSample(fixture.sample(from.Add(time.Duration(i) * time.Second))); err != nil {
					b.Fatal(err)
				}
			}
			query := func(b *testing.B) {
				result, err := store.QueryRangeWithMeta(from, to, 450)
				if err != nil {
					b.Fatal(err)
				}
				if !result.Downsampled || len(result.Samples) == 0 || len(result.Samples) > 450 {
					b.Fatalf("downsampled=%v samples=%d, want 1..450 reduced points", result.Downsampled, len(result.Samples))
				}
			}
			b.Run("Cold", func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					store.queryCacheMu.Lock()
					clear(store.queryCache)
					store.queryCacheMu.Unlock()
					b.StartTimer()
					query(b)
				}
			})
			b.Run("Cache", func(b *testing.B) {
				query(b)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					query(b)
				}
			})
		})
	}
}

// BenchmarkQueryRange_SourceBudget measures a cold query at the fixed planner
// read budget. Cache entries are cleared outside the timed region so the
// benchmark includes tier decoding and policy reduction on every iteration.
func BenchmarkQueryRange_SourceBudget(b *testing.B) {
	store := newBenchStore(b, "200MB", 200*1024*1024)
	defer func() { _ = store.Close() }()

	base := seedStore(b, store, maxHistorySourceRecords)
	from := base
	to := base.Add((maxHistorySourceRecords - 1) * time.Second)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		store.queryCacheMu.Lock()
		store.queryCache = make(map[queryCacheKey]queryCacheEntry)
		store.queryCacheMu.Unlock()
		b.StartTimer()

		result, err := store.QueryRangeWithMeta(from, to, 800)
		if err != nil {
			b.Fatalf("QueryRangeWithMeta: %v", err)
		}
		if len(result.Samples) == 0 || len(result.Samples) > 800 {
			b.Fatalf("samples=%d, want 1..800", len(result.Samples))
		}
	}
}

// ============================================================================
// New feature tests
// ============================================================================

// ---- Query cache ------------------------------------------------------------

// TestQueryCacheHit verifies that a second identical query is served from the
// in-process cache and returns the same results.
// TestQueryCacheHit: the same query is answered from the cache until its entry
// expires.
func TestQueryCacheHit(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	store.queryCacheTTL = time.Hour

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := store.WriteSample(makeSample(base)); err != nil {
		t.Fatal(err)
	}
	resolution := func() string {
		t.Helper()
		result, err := store.QueryRangeWithMeta(base.Add(-time.Second), base.Add(time.Second), 100)
		if err != nil {
			t.Fatal(err)
		}
		return result.Resolution
	}
	read := resolution()

	// What only the cache holds shows where the answer came from.
	mark := func(expiresIn time.Duration) {
		for key, entry := range store.queryCache {
			entry.result.Resolution, entry.expiresAt = "cached", time.Now().Add(expiresIn)
			store.queryCache[key] = entry
		}
	}
	mark(time.Hour)
	if got := resolution(); got != "cached" {
		t.Errorf("the second query was read again: resolution %q", got)
	}
	mark(-time.Second)
	if got := resolution(); got != read {
		t.Errorf("an expired entry still answered: resolution %q, want %q", got, read)
	}
}

func TestQueryCacheCopiesActualBounds(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	store.queryCacheTTL = time.Minute

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		if err := store.WriteSample(makeSample(base.Add(time.Duration(i) * time.Second))); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	from := base.Add(-time.Second)
	to := base.Add(10 * time.Second)
	first, err := store.QueryRangeWithMeta(from, to, 100)
	if err != nil {
		t.Fatalf("first QueryRangeWithMeta: %v", err)
	}
	if first.ActualFrom == nil || first.ActualTo == nil {
		t.Fatalf("first result has nil bounds: from=%v to=%v", first.ActualFrom, first.ActualTo)
	}
	originalFrom := *first.ActualFrom
	originalTo := *first.ActualTo
	*first.ActualFrom = first.ActualFrom.Add(time.Hour)
	*first.ActualTo = first.ActualTo.Add(time.Hour)
	first.ValidAggregations[0] = "max"

	second, err := store.QueryRangeWithMeta(from, to, 100)
	if err != nil {
		t.Fatalf("second QueryRangeWithMeta: %v", err)
	}
	if second.ActualFrom == nil || !second.ActualFrom.Equal(originalFrom) {
		t.Fatalf("cached ActualFrom = %v after caller mutation, want %s", second.ActualFrom, originalFrom)
	}
	if second.ActualTo == nil || !second.ActualTo.Equal(originalTo) {
		t.Fatalf("cached ActualTo = %v after caller mutation, want %s", second.ActualTo, originalTo)
	}
	if len(second.ValidAggregations) != 1 || second.ValidAggregations[0] != "data" {
		t.Fatalf("cached ValidAggregations = %v after caller mutation, want [data]", second.ValidAggregations)
	}

	*second.ActualFrom = second.ActualFrom.Add(time.Hour)
	second.ValidAggregations[0] = "min"
	third, err := store.QueryRangeWithMeta(from, to, 100)
	if err != nil {
		t.Fatalf("third QueryRangeWithMeta: %v", err)
	}
	if third.ActualFrom == nil || !third.ActualFrom.Equal(originalFrom) {
		t.Fatalf("cache hits share ActualFrom: third=%v want=%s", third.ActualFrom, originalFrom)
	}
	if len(third.ValidAggregations) != 1 || third.ValidAggregations[0] != "data" {
		t.Fatalf("cache hits share ValidAggregations: third=%v want=[data]", third.ValidAggregations)
	}
}

// TestQueryCacheInvalidatedOnWrite verifies that WriteSample evicts cache
// entries whose window reaches the live edge, so the next fetch reflects the
// newly written sample and stale live results are never returned.
func TestQueryCacheInvalidatedOnWrite(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := store.WriteSample(makeSampleWithCPU(base, 10.0)); err != nil {
		t.Fatalf("WriteSample: %v", err)
	}

	from := base.Add(-time.Second)
	to := base.Add(3 * time.Second)

	// Populate the cache.
	r1, _ := store.QueryRangeWithMeta(from, to, 100)

	// A second write should clear the cache.
	if err := store.WriteSample(makeSampleWithCPU(base.Add(time.Second), 99.0)); err != nil {
		t.Fatalf("WriteSample 2: %v", err)
	}

	store.queryCacheMu.Lock()
	cacheSize := len(store.queryCache)
	store.queryCacheMu.Unlock()
	if cacheSize != 0 {
		t.Errorf("queryCache should be empty after WriteSample, got %d entries", cacheSize)
	}

	// Re-query: should now include the second sample.
	r2, err := store.QueryRangeWithMeta(from, to, 100)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta after invalidation: %v", err)
	}
	if len(r2.Samples) <= len(r1.Samples) {
		t.Errorf("expected more samples after cache invalidation: before=%d after=%d",
			len(r1.Samples), len(r2.Samples))
	}
}

// TestQueryCacheRetainsPastWindowOnWrite verifies that a cached query for a
// window ending before the live edge survives a subsequent WriteSample — past
// windows are immutable, so they no longer need to be discarded on every tick.
func TestQueryCacheRetainsPastWindowOnWrite(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(makeSampleWithCPU(ts, float64(i*10))); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	// Query a window that ends well before the newest sample (a past window).
	from := base
	to := base.Add(2 * time.Second)
	if _, err := store.QueryRangeWithMeta(from, to, 100); err != nil {
		t.Fatalf("QueryRangeWithMeta: %v", err)
	}

	store.queryCacheMu.Lock()
	populated := len(store.queryCache)
	store.queryCacheMu.Unlock()
	if populated == 0 {
		t.Fatal("expected past-window query to be cached")
	}

	// A later write at the live edge must not evict the past-window entry.
	if err := store.WriteSample(makeSampleWithCPU(base.Add(10*time.Second), 99.0)); err != nil {
		t.Fatalf("WriteSample (live edge): %v", err)
	}

	store.queryCacheMu.Lock()
	retained := len(store.queryCache)
	store.queryCacheMu.Unlock()
	if retained == 0 {
		t.Error("past-window cache entry should survive a write to the live edge")
	}
}

// ---- ts.After(to) early exit ------------------------------------------------

// TestReadRangeEarlyExitAfterWindow verifies that ReadRange returns only
// records within [from, to] and does not include records past 'to'.
func TestReadRangeEarlyExitAfterWindow(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const n = 20
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(makeSampleWithCPU(ts, float64(i))); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	from := base.Add(7 * time.Second)
	to := base.Add(12 * time.Second)

	results, err := store.tiers[0].ReadRange(from, to)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("ReadRange returned 0 results for mid-window query")
	}
	for _, r := range results {
		if r.Timestamp.Before(from) || r.Timestamp.After(to) {
			t.Errorf("result timestamp %v outside window [%v, %v]",
				r.Timestamp, from, to)
		}
	}
}

// ---- Timestamp propagation --------------------------------------------------

// TestBinaryTimestampPropagation verifies that collector.Sample.Timestamp is
// correctly set after binary encode→decode. This was the bug that caused the
// dashboard to display all historical points at year 1.
func TestBinaryTimestampPropagation(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	want := time.Date(2026, 3, 19, 1, 0, 0, 0, time.UTC)
	if err := store.WriteSample(makeSample(want)); err != nil {
		t.Fatalf("WriteSample: %v", err)
	}

	results, err := store.tiers[0].ReadRange(want.Add(-time.Second), want.Add(time.Second))
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("ReadRange returned no results")
	}

	got := results[0]
	if got.Timestamp.IsZero() {
		t.Error("AggregatedSample.Timestamp is zero after decode")
	}
	if !got.Timestamp.Equal(want) {
		t.Errorf("AggregatedSample.Timestamp = %v, want %v", got.Timestamp, want)
	}
	if got.Data == nil {
		t.Fatal("AggregatedSample.Data is nil")
	}
	// Key regression: collector.Sample.Timestamp must be propagated from the outer ts.
	if got.Data.Timestamp.IsZero() {
		t.Error("collector.Sample.Timestamp is zero after decode — this was the dashboard bug")
	}
	if !got.Data.Timestamp.Equal(want) {
		t.Errorf("collector.Sample.Timestamp = %v, want %v", got.Data.Timestamp, want)
	}
}

// ---- Ratio caching ----------------------------------------------------------

// TestRatioCachingMultiTier verifies that ratio1/ratio2 are computed once at
// NewStore and match the configured tier resolutions.
func TestRatioCachingMultiTier(t *testing.T) {
	dir := t.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: "10MB", MaxBytes: 10 * 1024 * 1024},
			{Resolution: time.Minute, MaxSize: "10MB", MaxBytes: 10 * 1024 * 1024},
			{Resolution: 5 * time.Minute, MaxSize: "10MB", MaxBytes: 10 * 1024 * 1024},
		},
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	// ratio1 = tier1.Resolution / tier0.Resolution = 60s / 1s = 60
	if store.ratio1 != 60 {
		t.Errorf("ratio1 = %d, want 60", store.ratio1)
	}
	// ratio2 = tier2.Resolution / tier1.Resolution = 5m / 1m = 5
	if store.ratio2 != 5 {
		t.Errorf("ratio2 = %d, want 5", store.ratio2)
	}
}

// TestRatioCachingSingleTier verifies that a single-tier store (no
// aggregation) has both ratios set to 0.
func TestRatioCachingSingleTier(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	if store.ratio1 != 0 {
		t.Errorf("single-tier store ratio1 = %d, want 0", store.ratio1)
	}
	if store.ratio2 != 0 {
		t.Errorf("single-tier store ratio2 = %d, want 0", store.ratio2)
	}
}

// ---- Segment-1 skip for wrapped tiers ---------------------------------------

// TestWrappedTierRecentQueryCorrect verifies that after the ring buffer wraps,
// a query for the last N seconds returns only records from that window.
func TestWrappedTierRecentQueryCorrect(t *testing.T) {
	dir := t.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: "64KB", MaxBytes: 64 * 1024},
		},
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	total := 300
	for i := 0; i < total; i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		if err := store.WriteSample(makeSampleWithCPU(ts, float64(i))); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	if !store.tiers[0].wrapped {
		t.Skip("tier did not wrap — increase total or decrease MaxBytes")
	}

	from := base.Add(time.Duration(total-10) * time.Second)
	to := base.Add(time.Duration(total) * time.Second)

	results, err := store.tiers[0].ReadRange(from, to)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if len(results) < 8 {
		t.Errorf("ReadRange after wrap returned %d results, expected ~10", len(results))
	}
	for _, r := range results {
		if r.Timestamp.Before(from) || r.Timestamp.After(to) {
			t.Errorf("result timestamp %v outside window [%v, %v]",
				r.Timestamp, from, to)
		}
	}
}

// TestAggBufferBoundedOnTierWriteFailure verifies that if a lower tier's writes
// keep failing, the in-memory aggregation buffer stays bounded (a stuck disk
// must not OOM the process). Raw samples remain safe in tier 0.
func TestAggBufferBoundedOnTierWriteFailure(t *testing.T) {
	dir := t.TempDir()
	cfg := config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxSize: "1MB", MaxBytes: 1024 * 1024},
			{Resolution: 2 * time.Second, MaxSize: "1MB", MaxBytes: 1024 * 1024},
		},
	}
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Break tier 1 so every tier-1 flush fails.
	_ = store.tiers[1].file.Close()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 2000; i++ {
		// Errors are expected once tier-1 flushing starts failing; tier 0 still
		// stores the raw sample.
		_ = store.WriteSample(makeVarSample(base.Add(time.Duration(i)*time.Second), 2))
	}

	if store.ratio1 <= 0 {
		t.Fatalf("precondition: ratio1 should be > 0, got %d", store.ratio1)
	}
	cap1 := store.ratio1 * maxAggBufferFactor
	if got := len(store.tier1Buf); got > cap1 {
		t.Errorf("tier1Buf grew to %d after 2000 failing writes; expected bounded by %d", got, cap1)
	}
	// Tier 0 must still hold the data despite tier-1 failures.
	if n := store.tiers[0].Count(); n == 0 {
		t.Error("tier 0 lost data during tier-1 failures")
	}
}

// ---- Power-supply aggregation -----------------------------------------------

// TestAggregatePSU verifies battery gauges are averaged (not just carried over
// from the last sample) and that min/max blocks track the real extremes, so a
// history query landing on tier 1 or 2 still shows a battery curve.
func TestAggregatePSU(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	capacities := []int{90, 80, 70}
	powers := []float64{10, 20, 30}
	samples := make([]*collector.Sample, 0, len(capacities))
	for i := range capacities {
		s := makeSample(base.Add(time.Duration(i) * time.Second))
		s.PSU = []collector.PowerSupplyStats{{
			Name: "BAT0", Type: "Battery", Status: "Discharging",
			Capacity: capacities[i], PowerW: powers[i], EnergyWhNow: float64(capacities[i]) / 2,
		}}
		samples = append(samples, s)
	}

	agg := store.aggregateSamples(samples, time.Minute)
	if agg == nil || agg.Data == nil {
		t.Fatal("aggregateSamples returned no data")
	}
	if len(agg.Data.PSU) != 1 {
		t.Fatalf("aggregated PSU count = %d, want 1", len(agg.Data.PSU))
	}
	if got := agg.Data.PSU[0].Capacity; got != 80 {
		t.Errorf("averaged capacity = %d, want 80", got)
	}
	if got := agg.Data.PSU[0].PowerW; got != 20 {
		t.Errorf("averaged power = %v, want 20", got)
	}
	if agg.Data.PSU[0].Status != "Discharging" {
		t.Errorf("status = %q, want Discharging", agg.Data.PSU[0].Status)
	}
	// The source samples must not be mutated by in-place averaging.
	if samples[0].PSU[0].Capacity != 90 {
		t.Errorf("source sample mutated: capacity = %d, want 90", samples[0].PSU[0].Capacity)
	}

	if agg.Min == nil || agg.Max == nil {
		t.Fatal("expected min/max blocks for a multi-sample window")
	}
	if got := agg.Min.PSU[0].Capacity; got != 70 {
		t.Errorf("min capacity = %d, want 70", got)
	}
	if got := agg.Max.PSU[0].Capacity; got != 90 {
		t.Errorf("max capacity = %d, want 90", got)
	}
	if got := agg.Max.PSU[0].PowerW; got != 30 {
		t.Errorf("max power = %v, want 30", got)
	}
}

// TestAggregatePSUMissingSupply verifies a supply that disappears mid-window
// (hotplugged UPS) does not drag the minimum down to a reading that never
// happened.
func TestAggregatePSUMissingSupply(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	withBat := makeSample(base)
	withBat.PSU = []collector.PowerSupplyStats{{Name: "BAT0", Type: "Battery", Capacity: 55}}
	noBat := makeSample(base.Add(time.Second))
	noBat.PSU = []collector.PowerSupplyStats{{Name: "AC", Type: "Mains"}}

	agg := store.aggregateSamples([]*collector.Sample{withBat, noBat}, time.Minute)
	if agg == nil || agg.Min == nil {
		t.Fatal("aggregateSamples returned no min block")
	}
	if len(agg.Min.PSU) != 2 || agg.Min.PSU[0].Name != "BAT0" || agg.Min.PSU[1].Name != "AC" {
		t.Fatalf("min PSU = %+v, want the BAT0/AC identity union", agg.Min.PSU)
	}
	if got := agg.Min.PSU[0].Capacity; got != 55 {
		t.Errorf("min capacity = %d, want 55 (absent supply must not read as 0%%)", got)
	}
}

// TestQueryRangePreservesPSU is the end-to-end guard for the reported bug:
// battery charts only ever showed the live tail because power-supply metrics
// never reached disk, so every history reload (or time-preset change) came back
// without them. Covers the direct read and strict point-budget downsample path
// a wide time range takes.
func TestQueryRangePreservesPSU(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const n = 200
	for i := 0; i < n; i++ {
		s := makeSample(base.Add(time.Duration(i) * time.Second))
		s.PSU = []collector.PowerSupplyStats{{
			Name: "BAT0", Type: "Battery", Status: "Discharging",
			Capacity: 100 - i/4, PowerW: 12.5, VoltageV: 11.1,
		}}
		if err := store.WriteSample(s); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}

	for _, points := range []int{n, 10} { // n: no downsampling; 10: downsampled
		result, err := store.QueryRangeWithMeta(base, base.Add(n*time.Second), points)
		if err != nil {
			t.Fatalf("QueryRangeWithMeta(points=%d): %v", points, err)
		}
		if len(result.Samples) == 0 {
			t.Fatalf("points=%d: no samples returned", points)
		}
		for _, agg := range result.Samples {
			if agg.Data == nil || len(agg.Data.PSU) != 1 {
				t.Fatalf("points=%d: sample at %s has no PSU data", points,
					agg.Timestamp.Format(time.RFC3339))
			}
			ps := agg.Data.PSU[0]
			if ps.Name != "BAT0" || ps.Capacity <= 0 || ps.PowerW <= 0 {
				t.Fatalf("points=%d: PSU decoded as %+v", points, ps)
			}
		}
	}
}

// downsampleHistory reduces a whole in-memory sample set in one pass. The
// streaming history reader reduces the same records batch by batch; tests use
// this as the reference its result must equal.
func (s *Store) downsampleHistory(
	samples []*AggregatedSample,
	from, to time.Time,
	targetPoints int,
	sourceResolution time.Duration,
	trustedRawSource bool,
) ([]*AggregatedSample, time.Duration) {
	step := chooseHistoryStep(from, to, targetPoints, sourceResolution)
	if step <= sourceResolution && len(samples) <= targetPoints {
		setSourceBucketMetadata(samples, sourceResolution, trustedRawSource)
		return samples, sourceResolution
	}
	return s.reduceHistoryBuckets(samples, from, to, targetPoints, sourceResolution, trustedRawSource, step), step
}
