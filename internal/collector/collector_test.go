package collector

import (
	"os"
	"testing"
	"testing/synctest"
	"time"
)

// TestCollectFillsTheWholeSample collects twice, 2 s apart, on a host that has
// everything: no part of the sample is left out, rates are over the time that
// passed between the two, and the newest sample is what Latest gives.
func TestCollectFillsTheWholeSample(t *testing.T) {
	fakeStatfs(t)
	c := diskTestEnvironment(t)
	for dir, fixture := range map[string]string{procPath: "testdata/proc", sysPath: "testdata/sys"} {
		if err := os.CopyFS(dir, os.DirFS(fixture)); err != nil {
			t.Fatal(err)
		}
	}
	diskTestFile(t, sysPath, "class/power_supply/BAT0/type", "Battery\n")
	diskTestFile(t, sysPath, "class/power_supply/BAT0/capacity", "80\n")
	diskTestFile(t, sysPath, "class/drm/card0/device/gpu_busy_percent", "37\n")
	if err := os.Symlink("/sys/bus/pci/drivers/amdgpu", sysPath+"/class/drm/card0/device/driver"); err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		if c.Latest() != nil {
			t.Error("a sample before the first collection")
		}
		first := c.Collect()
		diskTestFile(t, procPath, "stat", "cpu  2050 0 1000 50050 200 100 50 0 0 0\ncpu0 1 1 1 1 1 1 1 1 1 1\ncpu1 1 1 1 1 1 1 1 1 1 1\n")
		diskTestFile(t, procPath, "net/dev", "Inter-|\n face |\n  eth0: 3500000 1000 0 0 0 0 0 0 500000 500 0 0 0 0 0 0\n")
		diskTestFile(t, procPath, "diskstats", "   8       0 sda 1200 0 20000 100 500 0 10000 50 0 150 150\n")
		time.Sleep(2 * time.Second)
		s := c.Collect()

		if passed := s.Timestamp.Sub(first.Timestamp); passed != 2*time.Second {
			t.Errorf("the samples are %s apart, want 2s", passed)
		}
		if c.Latest() != s {
			t.Error("Latest is not the sample collected last")
		}
		for part, ok := range map[string]bool{
			"CPU use":         s.CPU.Total.Usage == 50 && s.CPU.NumCores == 2,
			"CPU temperature": s.CPU.Temperature == 45.12 && len(s.CPU.Sensors) == 1,
			"load":            s.LoadAvg.Load1 == 1.5,
			"memory":          s.Memory.UsedPercent == 56.25,
			"swap":            s.Swap.Total == 4000000<<10,
			"network":         len(s.Network.Interfaces) == 1 && s.Network.Interfaces[0].RxMbps == 10,
			"sockets":         s.Network.Sockets.TCPInUse == 20,
			"disks":           len(s.Disks.Devices) == 1 && s.Disks.Devices[0].ReadsPerSec == 100,
			"filesystems":     len(s.Disks.FileSystems) == 1 && s.Disks.FileSystems[0].UsedPct == 50,
			"system":          s.System.Uptime == 123456.78 && s.System.UptimeHuman == "1d 10h 17m" && s.System.Hostname != "",
			"processes":       s.Process.Total == 2,
			"Kula itself":     s.Self.FDs == 1,
			"GPU":             len(s.GPU) == 1 && s.GPU[0].LoadPct == 37,
			"power supply":    len(s.PSU) == 1 && s.PSU[0].Capacity == 80,
		} {
			if !ok {
				t.Errorf("%s: missing or wrong in %+v", part, s)
			}
		}
	})
}
