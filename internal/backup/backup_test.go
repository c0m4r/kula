package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"kula/internal/config"
)

// fakeStore is a minimal Snapshotter that emits deterministic bytes per tier.
type fakeStore struct {
	tiers int
	fail  int // tier index to fail on, or -1
}

func (f *fakeStore) TierCount() int { return f.tiers }

func (f *fakeStore) SnapshotTier(i int, dst io.WriterAt) (int64, error) {
	if i == f.fail {
		return 0, fmt.Errorf("induced failure on tier %d", i)
	}
	data := bytes.Repeat([]byte{byte('0' + i)}, 1024)
	n, err := dst.WriteAt(data, 0)
	return int64(n), err
}

// failsAt is a fakeStore whose every snapshot fails in one minute of the day,
// as in "10:30".
type failsAt struct {
	*fakeStore
	minute string
}

func (f failsAt) SnapshotTier(i int, dst io.WriterAt) (int64, error) {
	if time.Now().Format("15:04") == f.minute {
		return 0, fmt.Errorf("induced failure at %s", f.minute)
	}
	return f.fakeStore.SnapshotTier(i, dst)
}

func newSched(t *testing.T, store Snapshotter, cfg config.BackupConfig) (*Scheduler, string) {
	t.Helper()
	dir := t.TempDir()
	dur, err := parseRetentionForTest(cfg.Retention)
	if err != nil {
		t.Fatalf("retention: %v", err)
	}
	cfg.RetentionDur = dur
	s, err := New(store, dir, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := os.MkdirAll(s.backupDir, 0750); err != nil {
		t.Fatalf("mkdir backupDir: %v", err)
	}
	return s, dir
}

// parseRetentionForTest mirrors the tiny config parser without importing it
// indirectly; it keeps the test self-contained.
func parseRetentionForTest(s string) (time.Duration, error) {
	switch s {
	case "", "0":
		return 0, nil
	case "1d":
		return 24 * time.Hour, nil
	case "1h":
		return time.Hour, nil
	default:
		return 0, fmt.Errorf("unsupported test retention %q", s)
	}
}

func TestRunBackupCompressed(t *testing.T) {
	s, _ := newSched(t, &fakeStore{tiers: 3, fail: -1}, config.BackupConfig{
		Enabled: true, Cron: "0 0 * * *", MaxTier: 2, Retention: "1d", Compress: true,
	})

	now := time.Date(2026, 6, 4, 0, 0, 0, 0, time.Local)
	if err := s.RunBackup(now); err != nil {
		t.Fatalf("RunBackup: %v", err)
	}

	runDir := filepath.Join(s.backupDir, now.Format(runDirLayout))
	// maxtier=2 -> tier 0 and 1, compressed only.
	for i := 0; i < 2; i++ {
		gz := filepath.Join(runDir, fmt.Sprintf("tier_%d.dat.gz", i))
		raw := filepath.Join(runDir, fmt.Sprintf("tier_%d.dat", i))
		if _, err := os.Stat(gz); err != nil {
			t.Errorf("expected %s: %v", gz, err)
		}
		if _, err := os.Stat(raw); !os.IsNotExist(err) {
			t.Errorf("uncompressed %s should have been removed", raw)
		}
		// Verify decompressed content matches the fake snapshot.
		assertGzipContent(t, gz, bytes.Repeat([]byte{byte('0' + i)}, 1024))
	}
	// tier 2 must NOT be backed up (maxtier=2).
	if _, err := os.Stat(filepath.Join(runDir, "tier_2.dat.gz")); !os.IsNotExist(err) {
		t.Errorf("tier_2 should not be backed up with maxtier=2")
	}
	// No leftover temp dir.
	if _, err := os.Stat(runDir + tmpSuffix); !os.IsNotExist(err) {
		t.Errorf("temp dir should have been renamed away")
	}
}

func TestRunBackupUncompressed(t *testing.T) {
	s, _ := newSched(t, &fakeStore{tiers: 1, fail: -1}, config.BackupConfig{
		Enabled: true, Cron: "0 0 * * *", MaxTier: 5, Retention: "1d", Compress: false,
	})

	now := time.Date(2026, 6, 4, 0, 0, 0, 0, time.Local)
	if err := s.RunBackup(now); err != nil {
		t.Fatalf("RunBackup: %v", err)
	}
	runDir := filepath.Join(s.backupDir, now.Format(runDirLayout))
	raw := filepath.Join(runDir, "tier_0.dat")
	got, err := os.ReadFile(raw)
	if err != nil {
		t.Fatalf("read %s: %v", raw, err)
	}
	if !bytes.Equal(got, bytes.Repeat([]byte{'0'}, 1024)) {
		t.Errorf("tier_0.dat content mismatch")
	}
	// maxtier(5) clamped to available tiers(1): only tier_0 exists.
	if _, err := os.Stat(filepath.Join(runDir, "tier_1.dat")); !os.IsNotExist(err) {
		t.Errorf("only one tier should be backed up")
	}
}

// TestBackupFilesAreNeverOpenedThroughALink plants a symbolic link where a
// backup file is about to be created. Followed, the backup overwrote the file
// it points to with a copy of the tier.
func TestBackupFilesAreNeverOpenedThroughALink(t *testing.T) {
	for _, link := range []string{"tier_0.dat", "tier_0.dat.gz"} {
		t.Run(link, func(t *testing.T) {
			s, _ := newSched(t, &fakeStore{tiers: 1, fail: -1}, config.BackupConfig{
				Enabled: true, Cron: "0 0 * * *", MaxTier: 1, Retention: "1d", Compress: true,
			})
			victim := filepath.Join(t.TempDir(), "elsewhere")
			contents := []byte("not the backup's to write\n")
			if err := os.WriteFile(victim, contents, 0o600); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err := os.Symlink(victim, filepath.Join(dir, link)); err != nil {
				t.Fatal(err)
			}
			if err := s.backupTier(0, dir); err == nil {
				t.Fatalf("backupTier wrote %s through a symbolic link", link)
			}
			if got, err := os.ReadFile(victim); err != nil || !bytes.Equal(got, contents) {
				t.Fatalf("the file %s points to was changed: %q, %v", link, got, err)
			}
		})
	}
}

func TestRunBackupFailureLeavesNoPartial(t *testing.T) {
	s, _ := newSched(t, &fakeStore{tiers: 3, fail: 1}, config.BackupConfig{
		Enabled: true, Cron: "0 0 * * *", MaxTier: 3, Retention: "1d", Compress: true,
	})
	now := time.Date(2026, 6, 4, 0, 0, 0, 0, time.Local)
	if err := s.RunBackup(now); err == nil {
		t.Fatal("expected RunBackup to fail")
	}
	runDir := filepath.Join(s.backupDir, now.Format(runDirLayout))
	if _, err := os.Stat(runDir); !os.IsNotExist(err) {
		t.Errorf("failed run must not leave a committed dir")
	}
	if _, err := os.Stat(runDir + tmpSuffix); !os.IsNotExist(err) {
		t.Errorf("failed run must clean up its temp dir")
	}
}

func TestNewRefusesASettingItCannotFollow(t *testing.T) {
	for want, cfg := range map[string]config.BackupConfig{
		"backup.cron":    {Cron: "every night", MaxTier: 1},
		"backup.maxtier": {Cron: "0 0 * * *", MaxTier: 0},
	} {
		if s, err := New(&fakeStore{tiers: 1}, t.TempDir(), cfg); err == nil || s != nil || !strings.Contains(err.Error(), want) {
			t.Errorf("New(%+v) = %v, %v, want an error naming %s", cfg, s, err, want)
		}
	}
}

// TestRunFollowsTheSchedule lets the scheduler itself run for an hour of the
// test's own clock, started within a minute. It makes the backup directory,
// backs up once in each minute the schedule names, stamped with that minute,
// goes on after a run that failed, prunes as it goes and ends when told to.
func TestRunFollowsTheSchedule(t *testing.T) {
	for _, tt := range []struct {
		name      string
		retention time.Duration
		failAt    string // this run fails
		want      []string
	}{
		{"every quarter of an hour", 0, "", []string{"10:15", "10:30", "10:45", "11:00"}},
		{"a run that fails", 0, "10:30", []string{"10:15", "10:45", "11:00"}},
		{"kept for half an hour", 30 * time.Minute, "", []string{"10:30", "10:45", "11:00"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The first run falls on the first minute after the start.
				start := time.Date(2030, 6, 4, 10, 14, 40, 0, time.Local)
				time.Sleep(time.Until(start))
				dir := t.TempDir()
				s, err := New(failsAt{&fakeStore{tiers: 1, fail: -1}, tt.failAt}, dir, config.BackupConfig{Cron: "*/15 * * * *", MaxTier: 1, RetentionDur: tt.retention})
				if err != nil {
					t.Fatal(err)
				}

				ctx, cancel := context.WithCancel(t.Context())
				stopped := make(chan struct{})
				go func() {
					defer close(stopped)
					s.Run(ctx)
				}()
				time.Sleep(time.Hour)
				cancel()
				<-stopped

				entries, err := os.ReadDir(filepath.Join(dir, "backup"))
				if err != nil {
					t.Fatalf("the backup directory: %v", err)
				}
				var got []string
				for _, entry := range entries {
					at, err := time.ParseInLocation(runDirLayout, entry.Name(), time.Local)
					if err != nil || at.Second() != 0 || at.Format(time.DateOnly) != "2030-06-04" {
						t.Errorf("a run left %s", entry.Name())
					}
					got = append(got, at.Format("15:04"))
				}
				if !slices.Equal(got, tt.want) {
					t.Errorf("backups of %q, want %q", got, tt.want)
				}
			})
		})
	}
}

func TestCleanupPrunesExpired(t *testing.T) {
	s, _ := newSched(t, &fakeStore{tiers: 1, fail: -1}, config.BackupConfig{
		Enabled: true, Cron: "0 0 * * *", MaxTier: 1, Retention: "1d", Compress: false,
	})
	now := time.Date(2026, 6, 4, 0, 0, 0, 0, time.Local)

	old := now.Add(-48 * time.Hour).Format(runDirLayout)
	recent := now.Add(-1 * time.Hour).Format(runDirLayout)
	foreign := "not-a-backup"
	leftoverTmp := now.Format(runDirLayout) + tmpSuffix

	for _, name := range []string{old, recent, foreign, leftoverTmp} {
		if err := os.MkdirAll(filepath.Join(s.backupDir, name), 0750); err != nil {
			t.Fatal(err)
		}
	}

	s.cleanup(now)

	if _, err := os.Stat(filepath.Join(s.backupDir, old)); !os.IsNotExist(err) {
		t.Errorf("expired backup %s should be pruned", old)
	}
	if _, err := os.Stat(filepath.Join(s.backupDir, recent)); err != nil {
		t.Errorf("recent backup %s should be kept: %v", recent, err)
	}
	if _, err := os.Stat(filepath.Join(s.backupDir, foreign)); err != nil {
		t.Errorf("foreign dir %s must not be touched: %v", foreign, err)
	}
	if _, err := os.Stat(filepath.Join(s.backupDir, leftoverTmp)); !os.IsNotExist(err) {
		t.Errorf("leftover temp dir %s should be removed", leftoverTmp)
	}
}

func TestCleanupNoRetentionKeepsAll(t *testing.T) {
	s, _ := newSched(t, &fakeStore{tiers: 1, fail: -1}, config.BackupConfig{
		Enabled: true, Cron: "0 0 * * *", MaxTier: 1, Retention: "", Compress: false,
	})
	now := time.Date(2026, 6, 4, 0, 0, 0, 0, time.Local)
	old := now.Add(-1000 * time.Hour).Format(runDirLayout)
	if err := os.MkdirAll(filepath.Join(s.backupDir, old), 0750); err != nil {
		t.Fatal(err)
	}
	s.cleanup(now)
	if _, err := os.Stat(filepath.Join(s.backupDir, old)); err != nil {
		t.Errorf("with no retention, %s should be kept: %v", old, err)
	}
}

func assertGzipContent(t *testing.T, path string, want []byte) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader %s: %v", path, err)
	}
	defer func() { _ = gr.Close() }()
	got, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("read gzip %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s decompressed content mismatch", path)
	}
}
