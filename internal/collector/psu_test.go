package collector

import (
	"slices"
	"testing"
	"time"

	"kula/internal/config"
)

// Power supplies are read at collection.power_supply_interval: the samples
// between repeat the last reading, each holding a copy of its own.
func TestPowerSuppliesAtTheirOwnInterval(t *testing.T) {
	oldSys := sysPath
	sysPath = t.TempDir()
	t.Cleanup(func() { sysPath = oldSys })
	c := New(config.GlobalConfig{}, config.CollectionConfig{Interval: time.Second}, config.ApplicationsConfig{}, "")
	battery := func(capacity string) {
		diskTestFile(t, sysPath, "class/power_supply/BAT1/type", "Battery\n")
		diskTestFile(t, sysPath, "class/power_supply/BAT1/status", "Discharging\n")
		diskTestFile(t, sysPath, "class/power_supply/BAT1/capacity", capacity)
	}

	battery("80\n")
	first := c.powerSupplies()
	if len(first) != 1 || first[0].Name != "BAT1" || first[0].Status != "Discharging" || first[0].Capacity != 80 {
		t.Fatalf("first reading: %+v", first)
	}
	battery("79\n")
	first[0].Capacity = 0
	if got := c.powerSupplies(); len(got) != 1 || got[0].Capacity != 80 {
		t.Fatalf("second reading: %+v, want the first repeated, unaffected by a change to it", got)
	}
}

// TestPowerSupplyFigures pins the units of every power supply file: sysfs has
// micro-units, and a battery that reports charge (µAh) in place of energy is
// converted with its voltage.
func TestPowerSupplyFigures(t *testing.T) {
	dir := t.TempDir()
	for name, files := range map[string]map[string]string{
		"AC": {"type": "Mains", "online": "1"},
		"BAT0": {"type": "Battery", "status": "Discharging", "capacity": "80", "voltage_now": "12100000", "current_now": "1500000",
			"power_now": "18150000", "energy_now": "40000000", "energy_full": "50000000", "charge_now": "1", "charge_full": "1"},
		"BAT1":    {"type": "Battery", "status": "Charging", "capacity": "101", "voltage_now": "10000000", "charge_now": "3000000", "charge_full": "4000000"},
		"BAT2":    {"type": "Battery", "status": "Unknown", "capacity": "0", "charge_now": "3000000"}, // no voltage: no energy
		"no-type": {"capacity": "50"},
	} {
		for file, value := range files {
			diskTestFile(t, dir, name+"/"+file, value+"\n")
		}
	}
	want := []PowerSupplyStats{
		{Name: "AC", Type: "Mains"},
		{Name: "BAT0", Type: "Battery", Status: "Discharging", Capacity: 80, VoltageV: 12.1, CurrentA: 1.5, PowerW: 18.15, EnergyWhNow: 40, EnergyWhFull: 50},
		{Name: "BAT1", Type: "Battery", Status: "Charging", VoltageV: 10, EnergyWhNow: 30, EnergyWhFull: 40},
		{Name: "BAT2", Type: "Battery", Status: "Unknown"},
	}
	if got := (&Collector{}).collectPSU(dir); !slices.Equal(got, want) {
		t.Errorf("power supplies\n got %+v\nwant %+v", got, want)
	}
}
