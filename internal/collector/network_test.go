package collector

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"kula/internal/config"
)

func TestParseNetDev(t *testing.T) {
	procPath = "testdata/proc"

	c := New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	raw := c.parseNetDev()
	if len(raw) != 1 {
		t.Fatalf("expected 1 interface, got %d", len(raw))
	}

	eth0, ok := raw["eth0"]
	if !ok {
		t.Fatalf("missing eth0 from parseNetDev")
	}
	if eth0.rxBytes != 1000000 || eth0.txBytes != 500000 {
		t.Errorf("unexpected eth0 stats: %+v", eth0)
	}
}

func TestParseSocketStats(t *testing.T) {
	procPath = "testdata/proc"

	sock := parseSocketStats()
	if sock.TCPInUse != 20 || sock.TCPTw != 5 || sock.UDPInUse != 10 {
		t.Errorf("unexpected socket stats: %+v", sock)
	}
}

func TestReadTCPRaw(t *testing.T) {
	procPath = "testdata/proc"

	// RetransSegs is in the Tcp line too; /proc/net/netstat has no such
	// counter, which left the retransmit rate 0 on every real host.
	raw, ok := readTCPRaw()
	if !ok || raw.currEstab != 100 || raw.inErrs != 2 || raw.outRsts != 10 || raw.retrans != 50 {
		t.Errorf("unexpected tcp raw stats: %+v (ok %v)", raw, ok)
	}
}

func TestCollectNetwork(t *testing.T) {
	procPath = "testdata/proc"

	c := New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	// First collect sets baseline
	stats := c.collectNetwork(1.0)
	if len(stats.Interfaces) != 1 {
		t.Errorf("expected 1 interface, got %d", len(stats.Interfaces))
	}
}

// TestParseNetDevFiltering verifies that virtual interfaces are skipped in
// auto-discovery and that an explicit interfaces config bypasses all filters.
func TestParseNetDevFiltering(t *testing.T) {
	// Swap in the richer testdata file that includes lo, veth, docker, br-, virbr, tun, tap
	origDev := "testdata/proc/net/dev"
	richDev := "testdata/proc/net/dev_with_virtual"

	// Save original and replace for this test
	orig, err := os.ReadFile(origDev)
	if err != nil {
		t.Fatal(err)
	}
	rich, err := os.ReadFile(richDev)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(origDev, rich, 0644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(origDev, orig, 0644) })

	procPath = "testdata/proc"

	t.Run("auto-discovery skips virtual interfaces", func(t *testing.T) {
		c := New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
		raw := c.parseNetDev()
		// Only eth0 should survive; lo, veth0, docker0, br-abc, virbr0, tun0, tap0 must be skipped
		if len(raw) != 1 {
			t.Errorf("expected 1 interface (eth0), got %d: %v", len(raw), mapKeys(raw))
		}
		if _, ok := raw["eth0"]; !ok {
			t.Errorf("eth0 missing from results")
		}
		for _, name := range []string{"lo", "veth0", "docker0", "br-abc", "virbr0", "tun0", "tap0"} {
			if _, ok := raw[name]; ok {
				t.Errorf("virtual interface %q should have been filtered", name)
			}
		}
	})

	t.Run("explicit config allows any interface including virtual", func(t *testing.T) {
		c := New(config.GlobalConfig{}, config.CollectionConfig{
			Interfaces: []string{"eth0", "lo"},
		}, config.ApplicationsConfig{}, "")
		raw := c.parseNetDev()
		if len(raw) != 2 {
			t.Errorf("expected 2 interfaces (eth0, lo), got %d: %v", len(raw), mapKeys(raw))
		}
		if _, ok := raw["lo"]; !ok {
			t.Errorf("lo should be allowed when explicitly configured")
		}
	})
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// TestTCPRatesFromABaseline walks the TCP counters through a quiet boot (all
// zero), a first burst, a failed read and a reset. Only a tick whose previous
// read succeeded gives rates: the first burst counts although the counters
// were zero before it, and the read after a failure does not report the
// whole counter as one second's worth.
func TestTCPRatesFromABaseline(t *testing.T) {
	orig := procPath
	t.Cleanup(func() { procPath = orig })
	procPath = t.TempDir()
	snmp := filepath.Join(procPath, "net", "snmp")
	if err := os.MkdirAll(filepath.Dir(snmp), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(retrans, inErrs, outRsts uint64) {
		t.Helper()
		body := fmt.Sprintf("Tcp: RtoAlgorithm CurrEstab RetransSegs InErrs OutRsts\nTcp: 1 3 %d %d %d\n", retrans, inErrs, outRsts)
		if err := os.WriteFile(snmp, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	steps := []struct {
		name  string
		setup func()
		want  TCPStats
	}{
		{"first read: no baseline yet", func() { write(0, 0, 0) }, TCPStats{CurrEstab: 3}},
		{"quiet tick", func() { write(0, 0, 0) }, TCPStats{CurrEstab: 3}},
		{"first burst after a quiet boot", func() { write(40, 6, 20) }, TCPStats{CurrEstab: 3, Retrans: 20, InErrs: 3, OutRsts: 10}},
		{"failed read", func() { _ = os.Remove(snmp) }, TCPStats{}},
		{"read after a failure: baseline only", func() { write(100, 10, 50) }, TCPStats{CurrEstab: 3}},
		{"steady", func() { write(110, 12, 54) }, TCPStats{CurrEstab: 3, Retrans: 5, InErrs: 1, OutRsts: 2}},
		{"reset", func() { write(1, 0, 0) }, TCPStats{CurrEstab: 3}},
		{"after the reset", func() { write(3, 2, 4) }, TCPStats{CurrEstab: 3, Retrans: 1, InErrs: 1, OutRsts: 2}},
	}
	for _, step := range steps {
		step.setup()
		if got := c.collectTCPStats(2); got != step.want {
			t.Errorf("%s: got %+v, want %+v", step.name, got, step.want)
		}
	}
}

// TestInterfaceRatesBetweenTwoReadings pins the network figures: totals as the
// kernel counts them, Mbps in megabits (not bytes) and packets per second, over
// the time that passed. Every column of /proc/net/dev has a value of its own.
// The first reading of an interface, and one whose counters started over, give
// no rate.
func TestInterfaceRatesBetweenTwoReadings(t *testing.T) {
	c := diskTestEnvironment(t)
	diskTestFile(t, procPath, "net/sockstat", "sockets: used 300\nTCP: inuse 20 orphan 1 tw 5 alloc 30 mem 9\nUDP: inuse 10 mem 4\n")
	diskTestFile(t, procPath, "net/snmp", "Tcp: CurrEstab InErrs OutRsts RetransSegs\nTcp: 12 0 0 0\n")
	// bytes packets errs drop fifo frame compressed multicast, received then sent
	read := func(lines ...string) NetworkStats {
		t.Helper()
		diskTestFile(t, procPath, "net/dev", "Inter-|   Receive | Transmit\n face |bytes ...\n"+strings.Join(lines, "\n")+"\n")
		return c.collectNetwork(2)
	}
	check := func(what string, got NetworkStats, want ...NetInterface) {
		t.Helper()
		if !slices.Equal(got.Interfaces, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", what, got.Interfaces, want)
		}
	}

	first := read("  eth0: 1000000 1000 1 2 90 91 92 93 2000000 3000 3 4 94 95 96 97")
	check("the first reading", first,
		NetInterface{Name: "eth0", RxBytes: 1000000, RxPkts: 1000, RxErrs: 1, RxDrop: 2, TxBytes: 2000000, TxPkts: 3000, TxErrs: 3, TxDrop: 4})
	if want := (SocketStats{TCPInUse: 20, TCPTw: 5, UDPInUse: 10}); first.Sockets != want || first.TCP.CurrEstab != 12 {
		t.Errorf("sockets %+v, %d connections; want %+v, 12", first.Sockets, first.TCP.CurrEstab, want)
	}

	// The kernel leaves no space after the colon of a long counter.
	check("2 s later, with a new interface",
		read("  eth0:3500000 1600 5 6 90 91 92 93 2500000 3100 7 8 94 95 96 97", " wlan0: 7000000 700 0 0 0 0 0 0 80 8 0 0 0 0 0 0"),
		NetInterface{Name: "eth0", RxBytes: 3500000, RxPkts: 1600, RxErrs: 5, RxDrop: 6, TxBytes: 2500000, TxPkts: 3100, TxErrs: 7, TxDrop: 8,
			RxMbps: 10, TxMbps: 2, RxPPS: 300, TxPPS: 50},
		NetInterface{Name: "wlan0", RxBytes: 7000000, RxPkts: 700, TxBytes: 80, TxPkts: 8})

	check("after the counters of eth0 started over",
		read("  eth0: 100 10 0 0 0 0 0 0 200 20 0 0 0 0 0 0", " wlan0: 7000000 700 0 0 0 0 0 0 1000080 1008 0 0 0 0 0 0"),
		NetInterface{Name: "eth0", RxBytes: 100, RxPkts: 10, TxBytes: 200, TxPkts: 20},
		NetInterface{Name: "wlan0", RxBytes: 7000000, RxPkts: 700, TxBytes: 1000080, TxPkts: 1008, TxMbps: 4, TxPPS: 500})
}

// TestCollectNetworkListsInterfacesInNameOrder: interfaces come from a map;
// every sample must still list them in one stable order.
func TestCollectNetworkListsInterfacesInNameOrder(t *testing.T) {
	orig := procPath
	t.Cleanup(func() { procPath = orig })
	procPath = t.TempDir()
	if err := os.MkdirAll(filepath.Join(procPath, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	dev := "Inter-|   Receive\n face |bytes\n"
	for _, name := range []string{"wlan0", "eth1", "enp3s0", "eth0", "bond0"} {
		dev += fmt.Sprintf("%7s: 100 1 0 0 0 0 0 0 100 1 0 0 0 0 0 0\n", name)
	}
	if err := os.WriteFile(filepath.Join(procPath, "net", "dev"), []byte(dev), 0o644); err != nil {
		t.Fatal(err)
	}
	c := New(config.GlobalConfig{}, config.CollectionConfig{}, config.ApplicationsConfig{}, "")
	want := []string{"bond0", "enp3s0", "eth0", "eth1", "wlan0"}
	for i := 0; i < 20; i++ {
		var got []string
		for _, iface := range c.collectNetwork(1).Interfaces {
			got = append(got, iface.Name)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("sample %d lists %v, want %v", i, got, want)
		}
	}
}
