package collector

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// A host without a GPU must not rediscover on every tick (a PATH lookup and a
// /sys/class/drm walk each second), but still finds a GPU whose driver loads
// later, within gpuRescan.
func TestGPUDiscoveryOnAHostWithoutAGPU(t *testing.T) {
	oldSys := sysPath
	sysPath = t.TempDir()
	t.Cleanup(func() { sysPath = oldSys })

	c := &Collector{}
	c.discoverGPUs()
	if c.gpus != nil || c.gpuScanAt.IsZero() {
		t.Fatalf("discovery on a host without GPUs: gpus %v, scanned %v", c.gpus, c.gpuScanAt)
	}

	// A GPU appears: amdgpu with a hwmon directory.
	device := filepath.Join(sysPath, "class", "drm", "card0", "device")
	if err := os.MkdirAll(filepath.Join(device, "hwmon", "hwmon3"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/sys/bus/pci/drivers/amdgpu", filepath.Join(device, "driver")); err != nil {
		t.Fatal(err)
	}
	c.discoverGPUs()
	if c.gpus != nil {
		t.Fatal("a host without GPUs rediscovered on the next tick")
	}

	c.gpuScanAt = time.Now().Add(-gpuRescan)
	c.discoverGPUs()
	if len(c.gpus) != 1 || c.gpus[0].Driver != "amdgpu" {
		t.Fatalf("a GPU whose driver loaded later was not found: %+v", c.gpus)
	}
}

// TestGPUFiguresOfEveryDriver puts four cards on one host and pins what each
// reports: AMD through sysfs, Intel with its power derived from an energy
// counter, NVIDIA's closed driver through nvidia.log (matched by PCI address,
// with fields the card lacks as [N/A]), and a display-only card nothing.
func TestGPUFiguresOfEveryDriver(t *testing.T) {
	c := diskTestEnvironment(t)
	c.storageDir = t.TempDir()
	card := func(name, driver string, files map[string]string) {
		t.Helper()
		device := "class/drm/" + name + "/device/"
		for file, content := range files {
			diskTestFile(t, sysPath, device+file, content+"\n")
		}
		if err := os.MkdirAll(filepath.Join(sysPath, device), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/sys/bus/pci/drivers/"+driver, filepath.Join(sysPath, device, "driver")); err != nil {
			t.Fatal(err)
		}
	}
	card("card0", "amdgpu", map[string]string{
		"uevent": "DRIVER=amdgpu\nPCI_SLOT_NAME=0000:03:00.0", "product_name": "Radeon RX 7600",
		"hwmon/hwmon3/temp1_input": "56000", "hwmon/hwmon3/power1_average": "45500000",
		"mem_info_vram_total": "8000", "mem_info_vram_used": "2000", "gpu_busy_percent": "37",
	})
	card("card0-DP-1", "amdgpu", map[string]string{"hwmon/hwmon9/temp1_input": "99000"}) // a connector, not a card
	card("card1", "i915", map[string]string{"hwmon/hwmon4/energy1_input": "1000000"})
	card("card2", "nvidia", map[string]string{"uevent": "DRIVER=nvidia\nPCI_SLOT_NAME=0000:0A:00.0"})
	card("card3", "simpledrm", map[string]string{"hwmon/hwmon5/temp1_input": "99000"})
	diskTestFile(t, procPath, "driver/nvidia/gpus/0000:0A:00.0/information", "Model: \t\t NVIDIA GeForce RTX 4070\nIRQ:   \t\t 97\n")
	diskTestFile(t, c.storageDir, "nvidia.log", "00000000:0A:00.0, 45, 30, 2048, 8192, 120.5\n00000000:0B:00.0, 99, 99, 99, 99, 99\n")

	amd := GPUStats{Index: 0, Name: "Radeon RX 7600", Driver: "amdgpu", Temperature: 56, PowerW: 45.5, VRAMTotal: 8000, VRAMUsed: 2000, VRAMUsedPct: 25, LoadPct: 37}
	intel := GPUStats{Index: 1, Name: "I915 GPU 1", Driver: "i915"} // no figure before a second reading: left out
	nvidia := GPUStats{Index: 2, Name: "NVIDIA GeForce RTX 4070", Driver: "nvidia", Temperature: 45, LoadPct: 30, VRAMUsed: 2048 << 20, VRAMTotal: 8192 << 20, VRAMUsedPct: 25, PowerW: 120.5}
	check := func(when string, want ...GPUStats) {
		t.Helper()
		if got := c.collectGPUs(2); !slices.Equal(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", when, got, want)
		}
	}
	check("the first reading", amd, nvidia)

	diskTestFile(t, sysPath, "class/drm/card1/device/hwmon/hwmon4/energy1_input", "31000000\n")
	diskTestFile(t, c.storageDir, "nvidia.log", "00000000:0A:00.0, 46, [N/A], N/A, [N/A], [N/A]\n")
	intel.PowerW = 15 // 30 J in 2 s
	check("2 s later", amd, intel, GPUStats{Index: 2, Name: nvidia.Name, Driver: "nvidia", Temperature: 46})

	// The energy counter started over, and nvidia-exporter.sh stopped.
	diskTestFile(t, sysPath, "class/drm/card1/device/hwmon/hwmon4/energy1_input", "5\n")
	stopped := time.Now().Add(-6 * time.Second)
	if err := os.Chtimes(filepath.Join(c.storageDir, "nvidia.log"), stopped, stopped); err != nil {
		t.Fatal(err)
	}
	check("after a driver reload, without the exporter", amd)
}

// nvidia.log is read only as a regular file of bounded size: a link put in
// its place is not followed, and a FIFO does not block GPU collection.
func TestNvidiaLogIsReadOnlyAsARegularFile(t *testing.T) {
	dir := t.TempDir()
	c := &Collector{storageDir: dir}
	path := filepath.Join(dir, "nvidia.log")
	line := "00000000:01:00.0, 45, 30, 1024, 8192, 120.5\n"

	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := c.parseNvidiaLog(); len(got) != 1 || got["0000:01:00.0"].Temperature != 45 {
		t.Fatalf("regular nvidia.log: %+v", got)
	}

	elsewhere := filepath.Join(t.TempDir(), "gpu.csv")
	if err := os.Rename(path, elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, path); err != nil {
		t.Fatal(err)
	}
	if got := c.parseNvidiaLog(); len(got) != 0 {
		t.Fatalf("a linked nvidia.log was followed: %+v", got)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan map[string]GPUStats, 1)
	go func() { done <- c.parseNvidiaLog() }()
	select {
	case got := <-done:
		if len(got) != 0 {
			t.Fatalf("a FIFO was read as nvidia.log: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading nvidia.log blocked on a FIFO")
	}
}
