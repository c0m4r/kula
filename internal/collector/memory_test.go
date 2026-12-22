package collector

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCollectMemory(t *testing.T) {
	procPath = "testdata/proc"

	mem := collectMemory()
	// Total: 16000000 kB = 16384000000 bytes
	expectedTotal := uint64(16000000 * 1024)
	if mem.Total != expectedTotal {
		t.Errorf("expected Memory Total %d, got %d", expectedTotal, mem.Total)
	}

	expectedFree := uint64(4000000 * 1024)
	if mem.Free != expectedFree {
		t.Errorf("expected Memory Free %d, got %d", expectedFree, mem.Free)
	}
}

func TestCollectSwap(t *testing.T) {
	procPath = "testdata/proc"

	swap := collectSwap()
	expectedTotal := uint64(4000000 * 1024)
	if swap.Total != expectedTotal {
		t.Errorf("expected Swap Total %d, got %d", expectedTotal, swap.Total)
	}
	if swap.Used != 0 {
		t.Errorf("expected Swap Used 0, got %d", swap.Used) // Total = Free
	}
}

// TestMemoryFiguresFromMeminfo pins every memory and swap figure: the kernel's
// kB are KiB, and used memory is neither free nor buffers nor cache.
func TestMemoryFiguresFromMeminfo(t *testing.T) {
	diskTestEnvironment(t)
	diskTestFile(t, procPath, "meminfo", "MemTotal:       1000 kB\nMemFree:         100 kB\nMemAvailable:    600 kB\nBuffers:          50 kB\n"+
		"Cached:          200 kB\nSwapCached:        7 kB\nSwapTotal:       400 kB\nSwapFree:        300 kB\nShmem:            30 kB\n")
	mem, swap := collectMemSwap()
	wantMem := MemoryStats{Total: 1000 << 10, Free: 100 << 10, Available: 600 << 10, Buffers: 50 << 10, Cached: 200 << 10,
		Shmem: 30 << 10, Used: 650 << 10, UsedPercent: 65}
	if mem != wantMem {
		t.Errorf("memory %+v, want %+v", mem, wantMem)
	}
	if want := (SwapStats{Total: 400 << 10, Free: 300 << 10, Used: 100 << 10, UsedPercent: 25}); swap != want {
		t.Errorf("swap %+v, want %+v", swap, want)
	}
}

// TestMemoryUsedNeverWraps: meminfo whose parts exceed the total (it is not
// an atomic snapshot, and container views of it are synthesized) reads as
// nothing used, not as an unsigned wrap to about 1.8e19 bytes.
func TestMemoryUsedNeverWraps(t *testing.T) {
	orig := procPath
	t.Cleanup(func() { procPath = orig })
	procPath = t.TempDir()
	meminfo := "MemTotal: 1000 kB\nMemFree: 600 kB\nMemAvailable: 900 kB\nBuffers: 100 kB\nCached: 400 kB\n" +
		"SwapTotal: 100 kB\nSwapFree: 200 kB\n"
	if err := os.WriteFile(filepath.Join(procPath, "meminfo"), []byte(meminfo), 0o644); err != nil {
		t.Fatal(err)
	}
	mem, swap := collectMemSwap()
	if mem.Used != 0 || mem.UsedPercent != 0 || swap.Used != 0 || swap.UsedPercent != 0 {
		t.Fatalf("used memory %d (%.2f%%), swap %d (%.2f%%), want 0", mem.Used, mem.UsedPercent, swap.Used, swap.UsedPercent)
	}
}
