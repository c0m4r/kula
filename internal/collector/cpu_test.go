package collector

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"kula/internal/config"
)

func TestParseProcStat(t *testing.T) {
	procPath = "testdata/proc"

	c := New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	raw := c.parseProcStat()
	if len(raw) != 3 {
		t.Fatalf("expected 3 CPU records, got %d", len(raw))
	}

	if raw[0].id != "cpu" || raw[0].user != 2000 {
		t.Errorf("unexpected cpu total stats: %+v", raw[0])
	}
	if raw[1].id != "cpu0" || raw[1].user != 1000 {
		t.Errorf("unexpected cpu0 stats: %+v", raw[1])
	}
}

// TestParseProcStatStopsAfterCPUBlock verifies the early-break: CPU lines form
// a contiguous block at the top of /proc/stat, so parsing must stop at the
// first non-cpu line and never tokenise the large intr/softirq counters that
// follow. The trailing "cpu_bogus" line — placed AFTER intr — must NOT appear
// in the result; if it did, the loop kept scanning past the block.
func TestParseProcStatStopsAfterCPUBlock(t *testing.T) {
	dir := t.TempDir()
	stat := "cpu  2000 0 1000 50000 200 100 50 0 0 0\n" +
		"cpu0 1000 0 500 25000 100 50 25 0 0 0\n" +
		"cpu1 1000 0 500 25000 100 50 25 0 0 0\n" +
		"intr 1234567 1 2 3 4 5 6 7 8 9 10\n" +
		"ctxt 9876543\n" +
		"softirq 5000000 1 2 3 4 5 6 7 8 9 10\n" +
		"cpu_bogus 999 0 0 0 0 0 0 0 0 0\n"
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := procPath
	procPath = dir
	defer func() { procPath = orig }()

	c := New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	raw := c.parseProcStat()
	if len(raw) != 3 {
		t.Fatalf("expected 3 CPU records (cpu, cpu0, cpu1), got %d: %+v", len(raw), raw)
	}
	if raw[0].id != "cpu" || raw[0].user != 2000 {
		t.Errorf("unexpected aggregate record: %+v", raw[0])
	}
}

func TestCollectLoadAvg(t *testing.T) {
	procPath = "testdata/proc"

	c := New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	load := c.collectLoadAvg()
	if load.Load1 != 1.50 || load.Load5 != 1.25 || load.Load15 != 1.10 {
		t.Errorf("unexpected load avg: %+v", load)
	}
	if load.Running != 2 || load.Total != 500 {
		t.Errorf("unexpected process counts: %d running, %d total", load.Running, load.Total)
	}
}

func TestCollectCPU(t *testing.T) {
	procPath = "testdata/proc"

	c := New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	// First collect sets baseline
	stats := c.collectCPU(1.0)
	if stats.NumCores != 2 {
		t.Errorf("expected 2 cores, got %d", stats.NumCores)
	}
	// Total uses deltas, so on first run it should be 0s, or we can just ensure it doesn't panic
	if stats.Total.Usage != 0 {
		t.Errorf("expected 0 usage on first delta, got %v", stats.Total.Usage)
	}
}

// TestCPUPercentagesBetweenTwoReadings pins what each CPU figure is: the share
// one state has of all the time that passed between two readings of /proc/stat.
// Every column moves by an amount of its own, so none can stand in for another.
// Guest time is within user and nice time and is not added to them again.
func TestCPUPercentagesBetweenTwoReadings(t *testing.T) {
	c := diskTestEnvironment(t)
	for _, step := range []struct {
		name, line string // user nice system idle iowait irq softirq steal guest guest_nice
		want       CPUCoreStats
	}{
		{"first reading", "1000 1000 1000 1000 1000 1000 1000 1000 1000 1000", CPUCoreStats{}},
		{"1000 ticks later", "1100 1020 1150 1500 1080 1030 1070 1050 1060 1010",
			CPUCoreStats{User: 10, System: 15, IOWait: 8, IRQ: 3, SoftIRQ: 7, Steal: 5, Usage: 50}},
		// The kernel lets iowait step back; the other states still count.
		{"iowait stepping back", "1200 1020 1150 1620 1060 1030 1070 1050 1060 1010",
			CPUCoreStats{User: 50, Usage: 40}},
		{"no time passed", "1200 1020 1150 1620 1060 1030 1070 1050 1060 1010", CPUCoreStats{}},
		{"counters start over", "10 0 10 100 0 0 0 0 0 0", CPUCoreStats{}},
		{"after the reset", "20 0 40 160 0 0 0 0 0 0", CPUCoreStats{User: 10, System: 30, Usage: 40}},
	} {
		diskTestFile(t, procPath, "stat", "cpu  "+step.line+"\ncpu0 1 1 1 1 1 1 1 1 1 1\ncpu1 2 2 2 2 2 2 2 2 2 2\nctxt 7\n")
		got := c.collectCPU(1)
		if got.Total != step.want || got.NumCores != 2 {
			t.Errorf("%s: %+v on %d cores, want %+v on 2", step.name, got.Total, got.NumCores, step.want)
		}
	}
	// A CPU taken offline: the lines no longer match the last reading's.
	diskTestFile(t, procPath, "stat", "cpu  120 0 40 160 0 0 0 0 0 0\ncpu0 1 1 1 1 1 1 1 1 1 1\n")
	if got := c.collectCPU(1); got.Total != (CPUCoreStats{}) || got.NumCores != 1 {
		t.Errorf("with a core offline: %+v on %d cores, want no percentages on 1", got.Total, got.NumCores)
	}
}

// TestCPUTemperatureOfEveryKindOfHost pins which of a host's sensors are the
// CPU's, which of those is its temperature, and the critical temperature the
// graph is scaled to. AMD's Tctl is offset for the fans' sake: where the chip
// has physical sensors as well, it is left out.
func TestCPUTemperatureOfEveryKindOfHost(t *testing.T) {
	for _, tt := range []struct {
		name    string
		files   map[string]string // under /sys/class
		want    float64
		sensors []CPUTempSensor
		tjMax   float64
	}{
		{"Intel", map[string]string{
			"hwmon/hwmon0/name": "acpitz", "hwmon/hwmon0/temp1_input": "99000",
			"hwmon/hwmon1/name": "coretemp", "hwmon/hwmon1/temp1_label": "Core 0", "hwmon/hwmon1/temp1_input": "48000", "hwmon/hwmon1/temp1_crit": "105000",
			"hwmon/hwmon1/temp2_label": "Package id 0", "hwmon/hwmon1/temp2_input": "50129", "hwmon/hwmon1/temp2_crit": "100000",
			"thermal/thermal_zone0/type": "x86_pkg_temp", "thermal/thermal_zone0/temp": "99000",
		}, 50.13, []CPUTempSensor{{"Core 0", 48}, {"Package id 0", 50.13}}, 105},
		{"AMD with a sensor on the chiplet", map[string]string{
			"hwmon/hwmon0/name": "k10temp", "hwmon/hwmon0/temp1_label": "Tctl", "hwmon/hwmon0/temp1_input": "70000",
			"hwmon/hwmon0/temp3_label": "Tccd1", "hwmon/hwmon0/temp3_input": "45500", "hwmon/hwmon0/temp3_crit": "-1",
		}, 45.5, []CPUTempSensor{{"Tccd1", 45.5}}, 0},
		{"AMD with one on the die", map[string]string{
			"hwmon/hwmon0/name": "zenpower", "hwmon/hwmon0/temp1_label": "Tccd1", "hwmon/hwmon0/temp1_input": "45500",
			"hwmon/hwmon0/temp2_label": "Tdie", "hwmon/hwmon0/temp2_input": "60000", "hwmon/hwmon0/temp3_label": "Tctl", "hwmon/hwmon0/temp3_input": "70000",
		}, 60, []CPUTempSensor{{"Tccd1", 45.5}, {"Tdie", 60}}, 0},
		{"a Threadripper, its Tctl 27 °C above the die", map[string]string{
			"hwmon/hwmon0/name": "k10temp", "hwmon/hwmon0/temp1_label": "Tdie", "hwmon/hwmon0/temp1_input": "60000",
			"hwmon/hwmon0/temp2_label": "Tctl", "hwmon/hwmon0/temp2_input": "87000",
		}, 60, []CPUTempSensor{{"Tdie", 60}}, 0},
		{"AMD with Tctl alone", map[string]string{
			"hwmon/hwmon0/name": "k10temp", "hwmon/hwmon0/temp1_input": "30000", "hwmon/hwmon0/temp2_label": "Tctl", "hwmon/hwmon0/temp2_input": "70000",
			"hwmon/hwmon0/temp3_input": "unreadable",
		}, 70, []CPUTempSensor{{"k10temp_temp1", 30}, {"Tctl", 70}}, 0},
		{"a Raspberry Pi", map[string]string{
			"hwmon/hwmon0/name": "cpu_thermal", "hwmon/hwmon0/temp1_input": "55456",
		}, 55.46, []CPUTempSensor{{"cpu_thermal_temp1", 55.46}}, 0},
		{"thermal zones, one of them the CPU's", map[string]string{
			"thermal/cooling_device0/type": "cpu", "thermal/cooling_device0/temp": "99000",
			"thermal/thermal_zone0/type": "acpitz", "thermal/thermal_zone0/temp": "30000", "thermal/thermal_zone1/type": "x86_pkg_temp", "thermal/thermal_zone1/temp": "61000",
		}, 61, []CPUTempSensor{{"x86_pkg_temp", 61}}, 0},
		{"the thermal zones of an ARM chip", map[string]string{
			"thermal/thermal_zone0/type": "gpu-thermal", "thermal/thermal_zone0/temp": "99000", "thermal/thermal_zone1/type": "cpu-thermal", "thermal/thermal_zone1/temp": "55000",
		}, 55, []CPUTempSensor{{"cpu-thermal", 55}}, 0},
		{"thermal zones, none named for the CPU", map[string]string{
			"thermal/thermal_zone0/type": "soc", "thermal/thermal_zone0/temp": "40000", "thermal/thermal_zone1/type": "gpu", "thermal/thermal_zone1/temp": "99000",
		}, 40, []CPUTempSensor{{"thermal_zone0", 40}}, 0},
		{"a virtual machine without sensors", nil, 0, nil, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := diskTestEnvironment(t)
			for name, value := range tt.files {
				diskTestFile(t, sysPath, "class/"+name, value+"\n")
			}
			got, sensors := c.collectCPUTemperature()
			if got != tt.want || !slices.Equal(sensors, tt.sensors) || c.DetectTjMax() != tt.tjMax {
				t.Errorf("%v °C of %v, critical at %v; want %v °C of %v, critical at %v", got, sensors, c.DetectTjMax(), tt.want, tt.sensors, tt.tjMax)
			}
		})
	}
}

// TestCPUTempSensorsDiscoveredOnceAcrossGoroutines: the collection loop and
// the /api/config handler (DetectTjMax) reach the sensor cache concurrently;
// under -race this fails if the cache is not synchronized.
func TestCPUTempSensorsDiscoveredOnceAcrossGoroutines(t *testing.T) {
	orig := sysPath
	t.Cleanup(func() { sysPath = orig })
	sysPath = "testdata/sys"
	c := New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = c.collectCPUTemperature() }()
		go func() { defer wg.Done(); _ = c.DetectTjMax() }()
	}
	wg.Wait()
	if temp, _ := c.collectCPUTemperature(); temp != 45.12 {
		t.Errorf("temperature = %v, want 45.12", temp)
	}
}
