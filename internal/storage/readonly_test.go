package storage

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"kula/internal/config"
)

func readOnlyTestConfig(dir string, maxBytes int64) config.StorageConfig {
	return config.StorageConfig{
		Directory: dir,
		Tiers: []config.TierConfig{
			{Resolution: time.Second, MaxBytes: maxBytes},
		},
	}
}

func writeCPUSamples(t *testing.T, store *Store, start time.Time, count int, usage float64) {
	t.Helper()
	for i := 0; i < count; i++ {
		if err := store.WriteSample(makeSampleWithCPU(start.Add(time.Duration(i)*time.Second), usage)); err != nil {
			t.Fatalf("WriteSample(%d): %v", i, err)
		}
	}
}

func queryAll(t *testing.T, store *Store, from, to time.Time) []*AggregatedSample {
	t.Helper()
	result, err := store.QueryRangeWithMeta(from, to, 7200)
	if err != nil {
		t.Fatalf("QueryRangeWithMeta: %v", err)
	}
	return result.Samples
}

func TestReadOnlyStoreFollowsOwningWriter(t *testing.T) {
	cfg := readOnlyTestConfig(t.TempDir(), 1024*1024)
	owner, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = owner.Close() }()

	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	writeCPUSamples(t, owner, start, 30, 25)

	reader, err := OpenReadOnly(cfg)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = reader.Close() }()
	if !reader.ReadOnly() || owner.ReadOnly() {
		t.Fatalf("ReadOnly() = reader %v, owner %v; want true, false", reader.ReadOnly(), owner.ReadOnly())
	}

	end := start.Add(2 * time.Minute)
	if got := queryAll(t, reader, start, end); len(got) != 30 {
		t.Fatalf("reader saw %d samples before new writes, want 30", len(got))
	}

	writeCPUSamples(t, owner, start.Add(30*time.Second), 30, 75)
	if err := reader.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	samples := queryAll(t, reader, start, end)
	if len(samples) != 60 {
		t.Fatalf("reader saw %d samples after refresh, want 60", len(samples))
	}
	if got := samples[len(samples)-1].Data.CPU.Total.Usage; got != 75 {
		t.Fatalf("newest CPU usage = %v, want 75", got)
	}
	ranges, _ := reader.RetainedRanges()
	if len(ranges) != 1 || !ranges[0].To.Equal(start.Add(59*time.Second)) {
		t.Fatalf("RetainedRanges() = %+v, want newest %s", ranges, start.Add(59*time.Second))
	}
}

func TestReadOnlyStoreNeverWrites(t *testing.T) {
	for _, readerBytes := range []int64{1024 * 1024, 32 * 1024 * 1024, 256 * 1024} {
		t.Run(fmt.Sprintf("configured %d bytes", readerBytes), func(t *testing.T) {
			testReadOnlyStoreNeverWrites(t, readerBytes)
		})
	}
}

// testReadOnlyStoreNeverWrites reads a tier the owner wrote at 1 MiB through
// a config naming readerBytes: an owner would grow a tier to a larger size on
// open, but a read-only store must leave the file alone either way.
func testReadOnlyStoreNeverWrites(t *testing.T, readerBytes int64) {
	cfg := readOnlyTestConfig(t.TempDir(), 1024*1024)
	owner, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	writeCPUSamples(t, owner, start, 10, 40)
	if err := owner.Close(); err != nil {
		t.Fatalf("owner Close: %v", err)
	}

	path := filepath.Join(cfg.Directory, "tier_0.dat")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	reader, err := OpenReadOnly(readOnlyTestConfig(cfg.Directory, readerBytes))
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	if got := queryAll(t, reader, start, start.Add(time.Minute)); len(got) != 10 {
		t.Fatalf("reader saw %d samples, want 10", len(got))
	}
	if err := reader.WriteSample(makeSample(start.Add(time.Hour))); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("WriteSample error = %v, want ErrReadOnly", err)
	}
	if err := reader.tiers[0].Write(&AggregatedSample{Timestamp: start, Data: makeSample(start)}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Tier.Write error = %v, want ErrReadOnly", err)
	}
	if err := reader.tiers[0].Flush(); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Tier.Flush error = %v, want ErrReadOnly", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("reader Close: %v", err)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("read-only store modified the tier file")
	}
}

// A legacy JSON (v1) tier is read as it is: an owner migrates it to v2 on
// open, a read-only store must not.
func TestReadOnlyStoreReadsLegacyTierWithoutMigrating(t *testing.T) {
	cfg := readOnlyTestConfig(t.TempDir(), 64*1024)
	path := filepath.Join(cfg.Directory, "tier_0.dat")
	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	var samples []*AggregatedSample
	for i := 0; i < 5; i++ {
		ts := start.Add(time.Duration(i) * time.Second)
		samples = append(samples, &AggregatedSample{Timestamp: ts, Duration: time.Second, Data: makeSampleWithCPU(ts, float64(10*i))})
	}
	writeLegacyJSONTier(t, path, cfg.Tiers[0].MaxBytes-headerSize, samples...)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	reader, err := OpenReadOnly(cfg)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	got, err := reader.tiers[0].ReadRange(start, start.Add(time.Minute))
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if len(got) != 5 || got[4].Data.CPU.Total.Usage != 40 {
		t.Fatalf("read %d legacy samples (want 5, last usage 40)", len(got))
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("read-only store rewrote a legacy tier")
	}
	if matches, _ := filepath.Glob(filepath.Join(cfg.Directory, "*")); len(matches) != 1 {
		t.Fatalf("read-only store left files behind: %v", matches)
	}
}

func TestReadOnlyStoreMissingDirectoryIsEmptyAndCreatesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-yet")
	cfg := readOnlyTestConfig(dir, 1024*1024)

	reader, err := OpenReadOnly(cfg)
	if err != nil {
		t.Fatalf("OpenReadOnly on a missing directory: %v", err)
	}
	defer func() { _ = reader.Close() }()

	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	if got := queryAll(t, reader, start, start.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("empty reader returned %d samples", len(got))
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read-only open created %s (stat error %v)", dir, err)
	}

	// The owner may start after the viewer; a refresh adopts its new files.
	owner, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = owner.Close() }()
	writeCPUSamples(t, owner, start, 5, 10)
	if err := reader.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got := queryAll(t, reader, start, start.Add(time.Minute)); len(got) != 5 {
		t.Fatalf("reader saw %d samples after the owner started, want 5", len(got))
	}
}

func TestReadOnlyStoreReopensReplacedTier(t *testing.T) {
	cfg := readOnlyTestConfig(t.TempDir(), 1024*1024)
	first, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	writeCPUSamples(t, first, start, 10, 10)

	reader, err := OpenReadOnly(cfg)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = reader.Close() }()

	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path := filepath.Join(cfg.Directory, "tier_0.dat")
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	second, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore after replacing the tier: %v", err)
	}
	defer func() { _ = second.Close() }()
	later := start.Add(time.Hour)
	writeCPUSamples(t, second, later, 3, 90)

	if err := reader.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	samples := queryAll(t, reader, start, later.Add(time.Minute))
	if len(samples) != 3 {
		t.Fatalf("reader saw %d samples, want the replacement's 3", len(samples))
	}
	for _, sample := range samples {
		if sample.Data.CPU.Total.Usage != 90 {
			t.Fatalf("reader returned a sample from the replaced file: %+v", sample.Data.CPU.Total)
		}
	}
}

func TestReadOnlyStoreFollowsWrappingRing(t *testing.T) {
	// A small ring wraps many times; every refresh must describe exactly the
	// records the owner retains.
	cfg := readOnlyTestConfig(t.TempDir(), 8*1024)
	owner, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = owner.Close() }()
	reader, err := OpenReadOnly(cfg)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = reader.Close() }()

	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	from, to := start.Add(-time.Minute), start.Add(24*time.Hour)
	next := start
	for round := 0; round < 12; round++ {
		writeCPUSamples(t, owner, next, 37, float64(round))
		next = next.Add(37 * time.Second)
		if err := reader.Refresh(); err != nil {
			t.Fatalf("round %d Refresh: %v", round, err)
		}

		want := queryAll(t, owner, from, to)
		got := queryAll(t, reader, from, to)
		if len(got) != len(want) {
			t.Fatalf("round %d: reader saw %d samples, owner %d", round, len(got), len(want))
		}
		for i := range want {
			if !got[i].Timestamp.Equal(want[i].Timestamp) ||
				got[i].Data.CPU.Total.Usage != want[i].Data.CPU.Total.Usage {
				t.Fatalf("round %d sample %d: reader %s/%v, owner %s/%v", round, i,
					got[i].Timestamp, got[i].Data.CPU.Total.Usage,
					want[i].Timestamp, want[i].Data.CPU.Total.Usage)
			}
		}
	}
	if !owner.tiers[0].wrapped && owner.tiers[0].writeCycle == 0 {
		t.Fatal("test ring never wrapped; shrink the tier or write more rounds")
	}
}

// TestReadOnlyStoreReadsAgainWhatTheOwnerOverwrote: a view whose snapshot the
// owner has overwritten answers a query from a new one, not with an error.
func TestReadOnlyStoreReadsAgainWhatTheOwnerOverwrote(t *testing.T) {
	cfg := readOnlyTestConfig(t.TempDir(), 32*1024)
	owner, err := NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	writeCPUSamples(t, owner, start, 300, 10)
	view, err := OpenReadOnly(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	writeCPUSamples(t, owner, start.Add(300*time.Second), 300, 20) // more than a lap of the ring

	from, to := start, start.Add(time.Hour)
	if _, err := view.tiers[0].ReadRange(from, to); !errors.Is(err, errHistorySnapshotExpired) {
		t.Fatalf("precondition: the snapshot still reads: %v", err)
	}
	if view, err = OpenReadOnly(cfg); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	writeCPUSamples(t, owner, start.Add(600*time.Second), 300, 30)
	got, err := view.QueryRangeWithMeta(from, to, 7200)
	if err != nil {
		t.Fatalf("the query of an overwritten snapshot: %v", err)
	}
	want, err := owner.QueryRangeWithMeta(from, to, 7200)
	if err != nil || len(want.Samples) == 0 {
		t.Fatalf("the owner reads %d samples: %v", len(want.Samples), err)
	}
	if !reflect.DeepEqual(got.Samples, want.Samples) {
		t.Errorf("the view read %d samples, the owner %d", len(got.Samples), len(want.Samples))
	}
}

// The owner keeps writing, from its own Store as another process would,
// while a read-only store reads the whole ring: every sample returned must be
// one the owner wrote, with the value written for its timestamp and in order.
// A scan the owner overtakes is retried or reported, never returned torn.
func TestReadOnlyStoreReadsWhileOwnerWrites(t *testing.T) {
	cfg := readOnlyTestConfig(t.TempDir(), 32*1024)
	owner, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = owner.Close() }()
	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	usage := func(i int) float64 { return float64(i % 97) }
	write := func(i int) {
		if err := owner.WriteSample(makeSampleWithCPU(start.Add(time.Duration(i)*time.Second), usage(i))); err != nil {
			t.Errorf("WriteSample(%d): %v", i, err)
		}
	}
	next := 0
	for ; next < 1000; next++ {
		write(next) // wraps the ring several times
	}
	if !owner.tiers[0].wrapped {
		t.Fatal("test ring never wrapped; shrink the tier or write more")
	}

	reader, err := OpenReadOnly(cfg)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = reader.Close() }()

	// Bursts overwrite the oldest records under running scans; the pauses
	// let scans complete, even under the race detector.
	stop := make(chan struct{})
	done := make(chan struct{})
	stopWriting := sync.OnceFunc(func() {
		close(stop)
		<-done
	})
	defer stopWriting() // before the stores close, also when a check fails
	go func() {
		defer close(done)
		for {
			for burst := 0; burst < 20; burst++ {
				write(next)
				next++
			}
			select {
			case <-stop:
				return
			case <-time.After(15 * time.Millisecond):
			}
		}
	}()

	verify := func(samples []*AggregatedSample) {
		t.Helper()
		for i, sample := range samples {
			n := int(sample.Timestamp.Sub(start) / time.Second)
			if sample.Data == nil || sample.Data.CPU.Total.Usage != usage(n) {
				t.Fatalf("sample at %s carries a value the owner never wrote there", sample.Timestamp)
			}
			if i > 0 && !sample.Timestamp.After(samples[i-1].Timestamp) {
				t.Fatalf("sample at %s follows %s", sample.Timestamp, samples[i-1].Timestamp)
			}
		}
	}
	var completed, abandoned int
	for deadline := time.Now().Add(1500 * time.Millisecond); time.Now().Before(deadline); {
		if err := reader.Refresh(); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
		if oldest, newest := reader.tiers[0].OldestTimestamp(), reader.tiers[0].NewestTimestamp(); oldest.After(newest) {
			t.Fatalf("a refresh adopted a ring from %s to %s", oldest, newest)
		}
		// The raw tier scan, unretried: abandoning it is fine, tearing is not.
		raw, err := reader.tiers[0].ReadRange(start, start.Add(24*time.Hour))
		switch {
		case errors.Is(err, errHistorySnapshotExpired):
			abandoned++
		case err != nil:
			t.Fatalf("ReadRange: %v", err)
		default:
			verify(raw)
			completed++
		}
		// The history query over the whole retained ring at native resolution,
		// through the batched scanner and the store's retries.
		ranges, _ := reader.RetainedRanges()
		if len(ranges) == 0 {
			continue
		}
		result, err := reader.QueryRangeWithMeta(ranges[0].From, ranges[0].To, 7200)
		switch {
		case errors.Is(err, errHistorySnapshotExpired):
			abandoned++
		case err != nil:
			t.Fatalf("QueryRangeWithMeta: %v", err)
		default:
			verify(result.Samples)
			completed++
		}
	}
	stopWriting()
	t.Logf("%d reads completed, %d abandoned while the owner wrote", completed, abandoned)
	if completed == 0 {
		t.Fatal("no read completed while the owner wrote")
	}
}

// recordRun is the first and the last of consecutive records, numbered from 0.
// {0, -1} is none.
type recordRun struct{ first, last int }

// readRun reads records of a tier whose record n lies n seconds after base.
// What it returns must be consecutive.
func readRun(t *testing.T, tier *Tier, base time.Time, from, to int) (recordRun, error) {
	t.Helper()
	samples, err := tier.ReadRange(base.Add(time.Duration(from)*time.Second), base.Add(time.Duration(to)*time.Second))
	run := recordRun{0, -1}
	for i, sample := range samples {
		n := int(sample.Timestamp.Sub(base) / time.Second)
		if i == 0 {
			run.first = n
		} else if n != run.last+1 {
			t.Fatalf("record %d follows record %d", n, run.last)
		}
		run.last = n
	}
	return run, err
}

// The owner stops after every write it makes to the file, as it does when it
// is not scheduled for a while. A view that opens the file there reads the
// records the ring holds, whole and in order. One that adopted the ring earlier
// reads what it held then or learns that the owner overtook it, and what it
// indexed meanwhile does not mislead its later scans.
func TestReadOnlyViewBetweenTheOwnersWrites(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	// Stride 0 writes records of one size, which line up from pass to pass.
	// The others vary it: the oldest record rarely starts where the owner
	// writes, and a pass can end with the last records of the older one still
	// past the writer, at the sentinel (stride 6), half under it (2) or
	// beyond it (1).
	for _, stride := range []int{0, 1, 2, 6} {
		t.Run(fmt.Sprintf("size stride %d", stride), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tier_0.dat")
			owner, err := OpenTier(path, 8*1024)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = owner.Close() }()
			adopt := func() *Tier {
				t.Helper()
				view := &Tier{path: path, readOnly: true}
				if err := view.reloadReadOnly(); err != nil {
					t.Fatal(err)
				}
				return view
			}

			// The writes one record can take: the header drops what is left of
			// the older pass, the sentinel, the header drops the records about
			// to be overwritten, length, payload, and the header lists it.
			const mostWrites = 6
			most, overtaken := 0, 0
			ring := recordRun{0, -1} // what the tier holds
			lapped := adopt()        // reads only as a pass begins, so a lap apart
			defer func() { _ = lapped.Close() }()
			for n := 0; owner.writeCycle < 3 || (stride > 0 && most < mostWrites); n++ {
				if owner.writeCycle > 50 {
					t.Fatal("precondition: no pass ended with records of the older one left")
				}
				// The views that adopt the ring before the write, one to read
				// first after each step of it, then those that adopt it there.
				var views []*Tier
				var adopted []recordRun
				for range mostWrites {
					views, adopted = append(views, adopt()), append(adopted, ring)
				}
				step := 0
				owner.wroteFile = func() {
					now := adopt()
					got, err := readRun(t, now, base, 0, n)
					if err != nil {
						t.Fatalf("record %d, write %d: %v", n, step, err)
					}
					if got.last >= 0 && (!now.OldestTimestamp().Equal(base.Add(time.Duration(got.first)*time.Second)) ||
						!now.NewestTimestamp().Equal(base.Add(time.Duration(got.last)*time.Second))) {
						t.Fatalf("record %d, write %d: a view of records %v says it holds %s to %s",
							n, step, got, now.OldestTimestamp(), now.NewestTimestamp())
					}
					latest, err := InspectLatestTierSample(path)
					if err != nil || (got.last >= 0 && !latest.Timestamp.Equal(base.Add(time.Duration(got.last)*time.Second))) {
						t.Fatalf("record %d, write %d: latest record %+v (%v), want record %d", n, step, latest, err, got.last)
					}

					views, adopted = append(views, now), append(adopted, got)
					for i, view := range views {
						if i != step && i < mostWrites {
							continue
						}
						switch got, err := readRun(t, view, base, 0, n); {
						case errors.Is(err, errHistorySnapshotExpired):
							overtaken++
						case err != nil:
							t.Fatalf("record %d, write %d: %v", n, step, err)
						case got != adopted[i]:
							t.Fatalf("record %d, write %d: a view of records %v read %v", n, step, adopted[i], got)
						}
					}

					if owner.writeOff == 0 && n > 1 {
						if err := lapped.reloadReadOnly(); err != nil {
							t.Fatal(err)
						}
						want := recordRun{n - 2, n - 1}
						if got, err := readRun(t, lapped, base, want.first, want.last); err != nil || got != want {
							t.Fatalf("record %d, write %d: a view a lap apart finds records %v (%v), want %v", n, step, got, err, want)
						}
					}
					step++
				}
				if err := owner.Write(varSample(base.Add(time.Duration(n)*time.Second), 1+(n*stride)%12)); err != nil {
					t.Fatal(err)
				}
				owner.wroteFile = nil
				most = max(most, step)

				// No view adopted a ring other than the one before the write or
				// the one after it, less the records it overwrites.
				after, err := readRun(t, owner, base, 0, n)
				if err != nil || after.last != n {
					t.Fatalf("the owner reads records %v after writing %d: %v", after, n, err)
				}
				for step, got := range adopted[mostWrites:] {
					if got.first < ring.first || got.first > after.first || (got.last != ring.last && got != after) {
						t.Fatalf("record %d, write %d: a view read records %v; the ring held %v before and %v after", n, step, got, ring, after)
					}
				}
				ring = after

				for i, view := range views {
					if err := view.reloadReadOnly(); err != nil {
						t.Fatal(err)
					}
					for _, want := range []recordRun{ring, {ring.first, min(ring.first+2, n)}, {(ring.first + n) / 2, n}, {n, n}} {
						if got, err := readRun(t, view, base, want.first, want.last); err != nil || got != want {
							t.Fatalf("record %d: view %d finds records %v (%v) after it, want %v", n, i, got, err, want)
						}
					}
					_ = view.Close()
				}
			}
			if overtaken == 0 {
				t.Fatal("precondition: the owner overtook no view")
			}
		})
	}
}

// Between two batches of a scan the owner overwrites the oldest records. The
// scan has handed those on already, so it goes on and returns every record it
// set out to; only when the owner reaches the first one still to be checked, or
// comes round the ring past it, is it abandoned.
func TestReadOnlyScanIsAbandonedOnlyWhenOvertaken(t *testing.T) {
	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	const batch = 4
	for _, tc := range []struct {
		laps, writes int
		overtaken    bool
	}{{0, 1, false}, {0, batch, false}, {0, batch + 1, true}, {1, batch, true}} {
		t.Run(fmt.Sprintf("%d laps and %d records after a batch of %d", tc.laps, tc.writes, batch), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tier_0.dat")
			owner, err := OpenTier(path, 16*1024)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = owner.Close() }()
			n := 0
			write := func() {
				t.Helper()
				if err := owner.Write(varSample(base.Add(time.Duration(n)*time.Second), 2)); err != nil {
					t.Fatal(err)
				}
				n++
			}
			for owner.writeCycle == 0 || owner.writeOff < owner.maxData/2 {
				write()
			}
			ring, err := readRun(t, owner, base, 0, n)
			if err != nil {
				t.Fatal(err)
			}

			view := &Tier{path: path, readOnly: true}
			defer func() { _ = view.Close() }()
			if err := view.reloadReadOnly(); err != nil {
				t.Fatal(err)
			}
			var got []*AggregatedSample
			_, err = view.scanRange(base, base.Add(time.Hour), batch, func(samples []*AggregatedSample) error {
				if len(got) == 0 {
					for range tc.laps*(ring.last-ring.first+1) + tc.writes {
						write()
					}
				}
				got = append(got, samples...)
				return nil
			})
			if tc.overtaken {
				if !errors.Is(err, errHistorySnapshotExpired) || len(got) != batch {
					t.Fatalf("an overtaken scan handed on %d records and returned %v", len(got), err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != ring.last-ring.first+1 {
				t.Fatalf("the scan returned %d records, want records %v", len(got), ring)
			}
			for i, sample := range got {
				if want := base.Add(time.Duration(ring.first+i) * time.Second); !sample.Timestamp.Equal(want) {
					t.Fatalf("record %d of the scan is at %s, want %s", i, sample.Timestamp, want)
				}
			}
		})
	}
}

func TestReadOnlyStoreReportsLayoutMismatch(t *testing.T) {
	cfg := readOnlyTestConfig(t.TempDir(), 1024*1024)
	owner, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	writeCPUSamples(t, owner, time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC), 3, 10)
	_ = owner.Close()

	open := func(cfg config.StorageConfig) string {
		reader, err := OpenReadOnly(cfg)
		if err != nil {
			t.Fatalf("OpenReadOnly: %v", err)
		}
		defer func() { _ = reader.Close() }()
		return reader.LayoutMismatch()
	}
	if note := open(cfg); note != "" {
		t.Fatalf("matching config reported %q", note)
	}
	if note := open(readOnlyTestConfig(cfg.Directory, 2*1024*1024)); !strings.Contains(note, "tier 0 is 1 MiB on disk but 2 MiB") {
		t.Fatalf("size mismatch reported %q", note)
	}
	none := readOnlyTestConfig(cfg.Directory, 1024*1024)
	none.Tiers = nil
	if note := open(none); !strings.Contains(note, "more tiers than the 0 configured") {
		t.Fatalf("extra tier file reported %q", note)
	}
}

func TestReadOnlyStoreReportsUnreadableTier(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	cfg := readOnlyTestConfig(t.TempDir(), 1024*1024)
	owner, err := NewStore(cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	writeCPUSamples(t, owner, time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC), 3, 10)
	if err := owner.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path := filepath.Join(cfg.Directory, "tier_0.dat")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	defer func() { _ = os.Chmod(path, 0o600) }()

	if _, err := OpenReadOnly(cfg); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("OpenReadOnly error = %v, want a permission error", err)
	}
}
