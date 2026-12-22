package tui

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"kula/internal/collector"
	"kula/internal/i18n"
)

func newTestSample() *collector.Sample {
	return &collector.Sample{
		Timestamp: time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC),
		CPU: collector.CPUStats{
			Total: collector.CPUCoreStats{
				User:    10.5,
				System:  5.2,
				IOWait:  0.3,
				IRQ:     0.1,
				SoftIRQ: 0.2,
				Steal:   0,
				Usage:   16.3,
			},
			NumCores:    4,
			Temperature: 55,
			Sensors:     []collector.CPUTempSensor{{Name: "core0", Value: 54}},
		},
		LoadAvg: collector.LoadAvg{
			Load1: 0.5, Load5: 0.8, Load15: 1, Running: 2, Total: 200,
		},
		Memory: collector.MemoryStats{
			Total:       16 * 1024 * 1024 * 1024,
			Used:        8 * 1024 * 1024 * 1024,
			Free:        4 * 1024 * 1024 * 1024,
			Available:   5 * 1024 * 1024 * 1024,
			Cached:      2 * 1024 * 1024 * 1024,
			Buffers:     512 * 1024 * 1024,
			Shmem:       256 * 1024 * 1024,
			UsedPercent: 50,
		},
		Swap: collector.SwapStats{
			Total:       4 * 1024 * 1024 * 1024,
			Used:        1 * 1024 * 1024 * 1024,
			Free:        3 * 1024 * 1024 * 1024,
			UsedPercent: 25,
		},
		Network: collector.NetworkStats{
			Interfaces: []collector.NetInterface{{
				Name: "eth0", RxMbps: 10.5, TxMbps: 2.3,
				RxPPS: 500, TxPPS: 100, RxDrop: 1,
			}},
			TCP: collector.TCPStats{
				CurrEstab: 42, InErrs: 0.01, OutRsts: 0.05, Retrans: 0.2,
			},
			Sockets: collector.SocketStats{TCPInUse: 30, TCPTw: 5, UDPInUse: 10},
		},
		Disks: collector.DiskStats{
			Devices: []collector.DiskDevice{{
				Name: "nvme0n1", ReadsPerSec: 10, WritesPerSec: 5,
				ReadBytesPS: 2e6, WriteBytesPS: 1e6,
				Utilization: 30, Temperature: 38,
			}},
			FileSystems: []collector.FileSystemInfo{
				{
					Device: "/dev/nvme0n1p2", MountPoint: "/", FSType: "ext4",
					Total: 100e9, Used: 40e9, UsedPct: 40,
				},
				{
					Device: "/dev/nvme0n1p3", MountPoint: "/home", FSType: "ext4",
					Total: 500e9, Used: 200e9, UsedPct: 40,
				},
			},
		},
		System: collector.SystemStats{
			Hostname: "testhost", Uptime: 3600, UptimeHuman: "1h 0m",
			ClockSync: true, ClockSource: "ntp", Entropy: 3500, UserCount: 2,
		},
		Process: collector.ProcessStats{
			Total: 200, Running: 2, Sleeping: 198, Threads: 800,
		},
		Self: collector.SelfStats{
			CPUPercent: 0.5, MemRSS: 10 * 1024 * 1024, FDs: 15,
		},
		GPU: []collector.GPUStats{{
			Index: 0, Name: "NVIDIA RTX 4090", Driver: "nvidia",
			LoadPct: 45, Temperature: 55,
			VRAMUsed: 4 * 1024 * 1024 * 1024, VRAMTotal: 24 * 1024 * 1024 * 1024,
			VRAMUsedPct: 16.7, PowerW: 120,
		}},
	}
}

func newTestModel(width, height int) model {
	sample := newTestSample()
	m := model{
		width:          width,
		height:         height,
		sample:         sample,
		now:            time.Date(2026, 7, 30, 14, 30, 0, 0, time.UTC),
		lastUpdated:    time.Date(2026, 7, 30, 14, 30, 0, 0, time.UTC),
		refreshRate:    time.Second,
		osName:         "Test Linux",
		kernelVersion:  "6.1.0-test",
		cpuArch:        "amd64",
		version:        "1.0.0",
		showSystemInfo: true,
		t:              i18n.NewTranslator("en"),
		histCPU:        newRing(),
		histMem:        newRing(),
		histSwap:       newRing(),
		histNetRx:      newRing(),
		histNetTx:      newRing(),
		histDisk:       newRing(),
		histRunning:    newRing(),
		histTimes:      newTimestampRing(defaultHistoryLen),
	}
	m.pushSample(sample)
	return m
}

func runeKey(character rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{character}}
}

func stripped(value string) string {
	return ansi.Strip(value)
}

func assertFrameFits(t *testing.T, m model) {
	t.Helper()
	view := m.View()
	lines := strings.Split(view, "\n")
	if len(lines) != m.height {
		t.Fatalf("frame has %d lines, want %d", len(lines), m.height)
	}
	for index, line := range lines {
		if got := lipgloss.Width(line); got != m.width {
			t.Errorf("line %d has width %d, want %d: %q", index+1, got, m.width, stripped(line))
		}
	}
}

func TestMetricRingChronologyAndCapacity(t *testing.T) {
	ring := newRing(3)
	for _, value := range []float64{1, 2, 3, 4, 5} {
		ring.push(value)
	}
	got := ring.getAll()
	want := []float64{3, 4, 5}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("history[%d] = %.0f, want %.0f", index, got[index], want[index])
		}
	}
}

func TestMetricRingZeroCapacityIsSafe(t *testing.T) {
	ring := metricRing{}
	ring.push(1)
	if values := ring.getAll(); values != nil {
		t.Fatalf("zero-capacity history = %v, want nil", values)
	}
}

func TestPushSamplePopulatesAllTrends(t *testing.T) {
	m := newTestModel(80, 24)
	sample := newTestSample()
	sample.Network.Interfaces = append(sample.Network.Interfaces,
		collector.NetInterface{RxMbps: 1.5, TxMbps: 0.7})
	sample.Disks.Devices = append(sample.Disks.Devices,
		collector.DiskDevice{Utilization: 50})

	before := m.histCPU.len
	m.pushSample(sample)
	if m.histCPU.len != before+1 || m.histMem.len != before+1 ||
		m.histNetRx.len != before+1 || m.histDisk.len != before+1 {
		t.Fatal("pushSample did not advance every trend")
	}
	rx := m.histNetRx.getAll()
	if rx[len(rx)-1] != 12 {
		t.Fatalf("aggregate receive = %.1f, want 12.0", rx[len(rx)-1])
	}
	disk := m.histDisk.getAll()
	if disk[len(disk)-1] != 40 {
		t.Fatalf("average disk utilization = %.1f, want 40.0", disk[len(disk)-1])
	}

	m.pushSample(nil)
}

func TestViewFillsRepresentativeTerminalSizes(t *testing.T) {
	sizes := [][2]int{
		{32, 8},
		{40, 12},
		{50, 18},
		{80, 24},
		{120, 35},
		{180, 50},
	}
	for _, size := range sizes {
		t.Run(strings.Join([]string{
			strconv.Itoa(size[0]), "x", strconv.Itoa(size[1]),
		}, ""), func(t *testing.T) {
			for tab := tabID(0); tab < numTabs; tab++ {
				m := newTestModel(size[0], size[1])
				m.activeTab = tab
				assertFrameFits(t, m)
			}
		})
	}
}

func TestViewTooSmallIsUsefulAndBounded(t *testing.T) {
	for _, size := range [][2]int{{20, 5}, {31, 7}, {12, 2}} {
		m := newTestModel(size[0], size[1])
		assertFrameFits(t, m)
		if size[0] >= 20 && size[1] >= 5 &&
			!strings.Contains(stripped(m.View()), "Terminal too small") {
			t.Errorf("%dx%d fallback lacks guidance", size[0], size[1])
		}
	}
}

func TestViewBeforeWindowSizeIsEmpty(t *testing.T) {
	m := newTestModel(0, 0)
	if view := m.View(); view != "" {
		t.Fatalf("pre-size View = %q, want empty", view)
	}
}

func TestOverviewFitsStandardTerminalWithoutScrolling(t *testing.T) {
	m := newTestModel(80, 24)
	if got := m.maxScroll(); got != 0 {
		t.Fatalf("80x24 overview needs %d lines of scrolling", got)
	}
	view := stripped(m.View())
	for _, want := range []string{
		"SYSTEM STATUS", "CPU", "MEMORY", "TRAFFIC", "STORAGE", "HOST",
		"testhost", "NVIDIA",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("overview missing %q", want)
		}
	}
}

func TestNavigationAlwaysExposesViews(t *testing.T) {
	wide := newTestModel(80, 24)
	wideTabs := stripped(wide.renderTabBar())
	for _, want := range []string{"1 Overview", "2 CPU", "7 GPU", "8 History"} {
		if !strings.Contains(wideTabs, want) {
			t.Errorf("standard tab bar missing %q", want)
		}
	}

	narrow := newTestModel(40, 18)
	narrow.activeTab = tabNetwork
	narrowTabs := stripped(narrow.renderTabBar())
	for _, want := range []string{"3 Memory", "4 Network", "5 Storage"} {
		if !strings.Contains(narrowTabs, want) {
			t.Errorf("compact tab bar missing %q", want)
		}
	}
	if lipgloss.Width(narrow.renderTabBar()) > narrow.width {
		t.Fatal("compact tab bar overflows")
	}
}

func TestKeyboardTabNavigationAndDirectJump(t *testing.T) {
	m := newTestModel(80, 24)
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if got := next.(model).activeTab; got != tabCPU {
		t.Fatalf("Tab selected %d, want CPU", got)
	}

	previous, _ := next.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	if got := previous.(model).activeTab; got != tabOverview {
		t.Fatalf("Shift+Tab selected %d, want Overview", got)
	}

	m.activeTab = tabHistory
	wrapped, _ := m.Update(tea.KeyMsg{Type: tea.KeyRight})
	if got := wrapped.(model).activeTab; got != tabOverview {
		t.Fatalf("right-arrow wrap selected %d, want Overview", got)
	}

	for key := '1'; key <= '8'; key++ {
		jumped, _ := m.Update(runeKey(key))
		if got, want := jumped.(model).activeTab, tabID(key-'1'); got != want {
			t.Errorf("%c selected %d, want %d", key, got, want)
		}
	}
}

func TestSelectingViewResetsScroll(t *testing.T) {
	m := newTestModel(80, 24)
	m.scroll = 9
	m.selectTab(tabMemory)
	if m.activeTab != tabMemory || m.scroll != 0 {
		t.Fatalf("selectTab left tab=%d scroll=%d", m.activeTab, m.scroll)
	}
}

func TestLongViewsScrollAndClamp(t *testing.T) {
	m := newTestModel(80, 16)
	m.activeTab = tabDisk
	for index := 0; index < 20; index++ {
		m.sample.Disks.FileSystems = append(m.sample.Disks.FileSystems,
			collector.FileSystemInfo{
				MountPoint: "/srv/volume-" + strconv.Itoa(index),
				Total:      100e9,
				Used:       50e9,
				UsedPct:    50,
			})
	}
	if m.maxScroll() <= 0 {
		t.Fatal("long storage view unexpectedly fits without scrolling")
	}

	down, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if got := down.(model).scroll; got != 1 {
		t.Fatalf("down scroll = %d, want 1", got)
	}

	bottom, _ := down.Update(runeKey('G'))
	if got, want := bottom.(model).scroll, bottom.(model).maxScroll(); got != want {
		t.Fatalf("bottom scroll = %d, want %d", got, want)
	}

	top, _ := bottom.Update(runeKey('g'))
	if got := top.(model).scroll; got != 0 {
		t.Fatalf("top scroll = %d, want 0", got)
	}

	m.scroll = 10_000
	m.width = 120
	m.height = 40
	resized, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	if got, maxScroll := resized.(model).scroll, resized.(model).maxScroll(); got > maxScroll {
		t.Fatalf("resize left scroll %d beyond max %d", got, maxScroll)
	}
}

func TestFooterReportsScrollPosition(t *testing.T) {
	m := newTestModel(80, 12)
	m.activeTab = tabCPU
	if m.maxScroll() == 0 {
		t.Fatal("test needs overflowing content")
	}
	if footer := stripped(m.renderFooter()); !strings.Contains(footer, "1/") {
		t.Fatalf("footer lacks scroll position: %q", footer)
	}
}

func TestPauseHelpAndQuitControls(t *testing.T) {
	m := newTestModel(80, 24)
	paused, command := m.Update(runeKey(' '))
	if command != nil {
		t.Fatal("pausing without a collector should not start a command")
	}
	pm := paused.(model)
	if !pm.paused || !strings.Contains(stripped(pm.renderHeader()), "PAUSED") {
		t.Fatal("space did not expose paused state")
	}

	help, _ := pm.Update(runeKey('?'))
	hm := help.(model)
	if !hm.showHelp || !strings.Contains(stripped(hm.View()), "keyboard") {
		t.Fatal("? did not open keyboard help")
	}

	closed, _ := hm.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if closed.(model).showHelp {
		t.Fatal("escape did not close help")
	}

	hm.showHelp = true
	_, quit := hm.Update(runeKey('q'))
	if quit == nil {
		t.Fatal("q from help should quit")
	}
}

func TestHelpRemainsCompleteInSmallTerminals(t *testing.T) {
	for _, size := range [][2]int{{32, 8}, {50, 18}, {80, 24}} {
		m := newTestModel(size[0], size[1])
		m.showHelp = true
		assertFrameFits(t, m)
		view := stripped(m.View())
		for _, want := range []string{"KULA", "q"} {
			if !strings.Contains(view, want) {
				t.Errorf("%dx%d help missing %q", size[0], size[1], want)
			}
		}
	}
}

func TestHeaderShowsPausedAgeAndStaleSamples(t *testing.T) {
	m := newTestModel(80, 24)
	m.now = m.lastUpdated.Add(5 * time.Second)
	if header := stripped(m.renderHeader()); !strings.Contains(header, "STALE 5s") {
		t.Fatalf("stale header = %q", header)
	}

	m.paused = true
	if header := stripped(m.renderHeader()); !strings.Contains(header, "PAUSED 5s") {
		t.Fatalf("paused header = %q", header)
	}
}

func TestSampleMessageUpdatesStateAndHistory(t *testing.T) {
	m := newTestModel(80, 24)
	m.sample = nil
	m.collecting = true
	before := m.histCPU.len
	finished := time.Date(2026, 7, 30, 15, 0, 0, 0, time.UTC)

	next, command := m.Update(sampleMsg{
		sample:      newTestSample(),
		finishedAt:  finished,
		collectTime: 25 * time.Millisecond,
	})
	if command != nil {
		t.Fatal("sample completion should not create a second timer")
	}
	got := next.(model)
	if got.collecting || got.sample == nil || got.lastUpdated != finished ||
		got.collectTime != 25*time.Millisecond {
		t.Fatalf("sample state not applied: %+v", got)
	}
	if got.histCPU.len != before+1 {
		t.Fatalf("history length = %d, want %d", got.histCPU.len, before+1)
	}
}

func TestTickKeepsTimerAliveWhilePaused(t *testing.T) {
	m := newTestModel(80, 24)
	m.paused = true
	now := time.Date(2026, 7, 30, 15, 1, 0, 0, time.UTC)
	next, command := m.Update(tickMsg(now))
	if command == nil {
		t.Fatal("tick should schedule the next timer")
	}
	if got := next.(model).now; got != now {
		t.Fatalf("clock = %v, want %v", got, now)
	}
}

func TestLoadingState(t *testing.T) {
	m := newTestModel(80, 24)
	m.sample = nil
	m.collecting = true
	view := stripped(m.View())
	if !strings.Contains(view, "Collecting data") ||
		!strings.Contains(view, "STARTING") {
		t.Fatalf("loading frame lacks feedback: %q", view)
	}
	assertFrameFits(t, m)
}

func TestSystemInfoCanBeHidden(t *testing.T) {
	m := newTestModel(80, 24)
	m.showSystemInfo = false
	view := stripped(m.View())
	for _, hidden := range []string{"testhost", "Test Linux", "6.1.0-test", "amd64"} {
		if strings.Contains(view, hidden) {
			t.Errorf("hidden system info leaked %q", hidden)
		}
	}
}

func TestEveryDetailedViewContainsOperationalData(t *testing.T) {
	m := newTestModel(100, 40)
	tests := []struct {
		tab   tabID
		wants []string
	}{
		{tabCPU, []string{"TIME SHARE", "I/O wait", "LOAD AVERAGE", "THERMALS"}},
		{tabMemory, []string{"MEMORY", "Available", "Cached", "SWAP"}},
		{tabNetwork, []string{"NETWORK", "eth0", "TCP / SOCKETS", "Retrans"}},
		{tabDisk, []string{"STORAGE I/O", "nvme0n1", "FILESYSTEMS", "/home"}},
		{tabProcesses, []string{"PROCESSES", "Running", "Zombie", "KULA PROCESS"}},
		{tabGPU, []string{"NVIDIA RTX 4090", "Core", "VRAM", "Temperature", "Power"}},
	}
	for _, test := range tests {
		m.activeTab = test.tab
		content := stripped(strings.Join(m.contentLines(m.contentWidth()), "\n"))
		for _, want := range test.wants {
			if !strings.Contains(content, want) {
				t.Errorf("%s view missing %q", tabNames[test.tab], want)
			}
		}
	}
}

func TestEmptyHardwareStatesAreExplicit(t *testing.T) {
	m := newTestModel(80, 24)
	m.sample.GPU = nil
	m.activeTab = tabGPU
	if content := stripped(strings.Join(m.contentLines(m.contentWidth()), "\n")); !strings.Contains(content, "No GPUs detected") {
		t.Fatalf("empty GPU state = %q", content)
	}

	m.sample.Network.Interfaces = nil
	m.activeTab = tabNetwork
	if content := stripped(strings.Join(m.contentLines(m.contentWidth()), "\n")); !strings.Contains(content, "No active interfaces") {
		t.Fatalf("empty network state = %q", content)
	}
}

// TestHealthAssessment pins every limit of the health line: nothing is said
// just below the first, and at each it names the figure and how bad it is.
func TestHealthAssessment(t *testing.T) {
	if level, findings := assessHealth(newTestSample()); level != healthOK || len(findings) != 0 {
		t.Fatalf("a healthy host: level %d, %q", level, findings)
	}

	type limit struct {
		at    float64
		level healthLevel
		says  string
	}
	for _, tt := range []struct {
		set    func(s *collector.Sample, value float64)
		limits []limit
	}{
		{func(s *collector.Sample, v float64) { s.CPU.Total.Usage = v }, []limit{{75, healthWatch, "CPU 75%"}, {90, healthCritical, "CPU 90%"}}},
		{func(s *collector.Sample, v float64) { s.Memory.UsedPercent = v }, []limit{{75, healthWatch, "memory 75%"}, {90, healthCritical, "memory 90%"}}},
		{func(s *collector.Sample, v float64) { s.Swap.UsedPercent = v }, []limit{{75, healthWatch, "swap 75%"}, {90, healthCritical, "swap 90%"}}},
		{func(s *collector.Sample, v float64) { s.LoadAvg.Load1 = v * float64(s.CPU.NumCores) }, []limit{{1, healthWatch, "load 1.0/core"}, {1.5, healthCritical, "load 1.5/core"}}},
		{func(s *collector.Sample, v float64) { s.Disks.Devices[0].Utilization = v }, []limit{{80, healthWatch, "nvme0n1 80% busy"}, {95, healthCritical, "nvme0n1 95% busy"}}},
		{func(s *collector.Sample, v float64) { s.Disks.FileSystems[0].UsedPct = v }, []limit{{80, healthWatch, "disk / 80% full"}, {90, healthCritical, "disk / 90% full"}}},
		{func(s *collector.Sample, v float64) { s.CPU.Temperature = v }, []limit{{80, healthWatch, "CPU 80°C"}, {90, healthCritical, "CPU 90°C"}}},
		{func(s *collector.Sample, v float64) { s.GPU[0].Temperature = v }, []limit{{82, healthWatch, "GPU 82°C"}, {90, healthCritical, "GPU 90°C"}}},
		{func(s *collector.Sample, v float64) { s.Process.Zombie = int(v) }, []limit{{1, healthWatch, "1 zombie"}}},
		{func(s *collector.Sample, v float64) { s.Process.Blocked = int(v) }, []limit{{1, healthWatch, "1 blocked"}}},
		{func(s *collector.Sample, v float64) { s.Network.TCP.Retrans = v }, []limit{{10, healthWatch, "10.0 TCP retrans/s"}}},
	} {
		before := healthOK
		for _, l := range tt.limits {
			sample := newTestSample()
			tt.set(sample, l.at-0.01)
			if level, findings := assessHealth(sample); level != before || (len(findings) > 0) != (before != healthOK) {
				t.Errorf("just below %q: level %d, %q; want level %d", l.says, level, findings, before)
			}
			tt.set(sample, l.at)
			if level, findings := assessHealth(sample); level != l.level || !slices.Equal(findings, []string{l.says}) {
				t.Errorf("level %d, %q; want level %d, %q alone", level, findings, l.level, l.says)
			}
			before = l.level
		}
	}

	// The worst of several counts, wherever it stands. Swap and load need
	// something to be measured against.
	sample := newTestSample()
	sample.CPU.Total.Usage, sample.System.ClockSync = 95, false
	sample.Swap.Total, sample.Swap.UsedPercent = 0, 100
	sample.CPU.NumCores, sample.LoadAvg.Load1 = 0, 100
	want := []string{"CPU 95%", "clock not synchronized"}
	if level, findings := assessHealth(sample); level != healthCritical || !slices.Equal(findings, want) {
		t.Errorf("level %d, %q; want level %d, %q", level, findings, healthCritical, want)
	}
}

func TestSparklineWidthAndInvalidValues(t *testing.T) {
	values := []float64{0, 25, 50, 75, 100, math.NaN(), math.Inf(1)}
	for _, width := range []int{1, 4, 12} {
		line := sparkline(values, width, 0, 100)
		if got := lipgloss.Width(line); got != width {
			t.Errorf("sparkline width = %d, want %d (%q)", got, width, stripped(line))
		}
	}
}

func TestGaugeClampsPercent(t *testing.T) {
	for _, value := range []float64{-10, 0, 50, 110, math.NaN()} {
		line := stripped(strings.Join(renderGauge("CPU", value, "", 60), "\n"))
		if strings.Contains(line, "NaN") {
			t.Errorf("gauge exposed invalid value: %q", line)
		}
	}
	if line := stripped(strings.Join(renderGauge("CPU", 110, "", 60), "\n")); !strings.Contains(line, "100.0%") {
		t.Fatalf("high gauge not clamped: %q", line)
	}
}

func TestFormattingHelpers(t *testing.T) {
	byteTests := map[uint64]string{
		0:                         "0 B",
		1024:                      "1.0 KiB",
		1536:                      "1.5 KiB",
		1024 * 1024:               "1.0 MiB",
		1024 * 1024 * 1024:        "1.0 GiB",
		1024 * 1024 * 1024 * 1024: "1.0 TiB",
	}
	for input, want := range byteTests {
		if got := fmtBytes(input); got != want {
			t.Errorf("fmtBytes(%d) = %q, want %q", input, got, want)
		}
	}

	rateTests := map[float64]string{
		0:      "0 bit/s",
		0.0005: "500 bit/s",
		0.5:    "500 kbit/s",
		1:      "1.0 Mbit/s",
		1200:   "1.20 Gbit/s",
	}
	for input, want := range rateTests {
		if got := fmtBitRate(input); got != want {
			t.Errorf("fmtBitRate(%v) = %q, want %q", input, got, want)
		}
	}
}

func TestDisplayWidthHelpersHandleUnicode(t *testing.T) {
	value := "磁盘-alpha"
	for _, width := range []int{2, 5, 12} {
		right := padRight(value, width)
		left := padLeft(value, width)
		if lipgloss.Width(right) != width || lipgloss.Width(left) != width {
			t.Errorf("unicode padding width %d: left=%d right=%d",
				width, lipgloss.Width(left), lipgloss.Width(right))
		}
	}

	styled := sCrit.Render("critical")
	if got := lipgloss.Width(fitLine(styled, 15)); got != 15 {
		t.Fatalf("styled fit width = %d, want 15", got)
	}
}

func TestTrendWindowUsesConfiguredRefresh(t *testing.T) {
	m := newTestModel(80, 24)
	m.refreshRate = 2 * time.Second
	m.histCPU = newRing()
	m.histCPU.push(1)
	m.histCPU.push(2)
	m.histCPU.push(3)
	if got := m.trendWindow(); got != "last 4s" {
		t.Fatalf("trend window = %q, want last 4s", got)
	}
}

func TestTrendWindowUsesActualSampleSpan(t *testing.T) {
	m := newTestModel(80, 24)
	m.histCPU = newRing()
	m.histTimes = newTimestampRing(defaultHistoryLen)
	start := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	m.histCPU.push(1)
	m.histTimes.push(start)
	m.histCPU.push(2)
	m.histTimes.push(start.Add(9 * time.Second))
	if got := m.trendWindow(); got != "last 9s" {
		t.Fatalf("trend window = %q, want last 9s", got)
	}
}

func TestMetricGridAlignsValuesWithoutCuttingLabels(t *testing.T) {
	items := []metricItem{
		{"Established", "17"},
		{"Retrans / s", "0.00"},
		{"Input errors / s", "0.00"},
		{"UDP in use", "6"},
	}
	for _, width := range []int{46, 76, 116} {
		lines := metricGrid(items, width, responsiveColumns(width, 2, 4))
		plain := stripped(strings.Join(lines, "\n"))
		for _, item := range items {
			if !strings.Contains(plain, item.label+" ") {
				t.Errorf("width %d cut label %q:\n%s", width, item.label, plain)
			}
		}
		if len(lines) > 1 {
			// Values are right-aligned: their last digits share a column.
			first, second := stripped(lines[0]), stripped(lines[1])
			if strings.Index(first, "17")+len("17") != strings.Index(second, "0.00")+len("0.00") {
				t.Errorf("width %d values not aligned:\n%s\n%s", width, first, second)
			}
		}
	}
}

// barSpan returns the first and last cell of a gauge's bar.
func barSpan(line string) (int, int) {
	cells := []rune(stripped(line))
	first, last := -1, -1
	for index, cell := range cells {
		if cell == '━' || cell == '─' {
			if first < 0 {
				first = index
			}
			last = index
		}
	}
	return first, last
}

func TestGaugesShareBarGeometryAndKeepDetails(t *testing.T) {
	for _, width := range []int{46, 76, 116} {
		withDetail := renderGauge("VRAM", 22.5, "922.2 MiB / 24.0 GiB", width)
		bare := renderGauge("Core", 17, "", width)
		a0, a1 := barSpan(withDetail[0])
		b0, b1 := barSpan(bare[0])
		if a0 != b0 || a1 != b1 || a0 < 0 {
			t.Errorf("width %d bars differ: [%d,%d] vs [%d,%d]", width, a0, a1, b0, b1)
		}
		joined := stripped(strings.Join(withDetail, "\n"))
		if !strings.Contains(joined, "922.2 MiB / 24.0 GiB") {
			t.Errorf("width %d truncated the detail: %q", width, joined)
		}
		for _, line := range withDetail {
			if lipgloss.Width(line) > width {
				t.Errorf("width %d gauge overflows: %q", width, stripped(line))
			}
		}
	}
	if lines := renderGauge("RAM", 50, "7.2 GiB / 27.3 GiB", 116); len(lines) != 1 {
		t.Fatalf("wide gauge split its detail onto %d lines", len(lines))
	}
}

func TestProcessStatesAccountForEveryTask(t *testing.T) {
	m := newTestModel(80, 30)
	m.activeTab = tabProcesses
	m.sample.Process = collector.ProcessStats{Total: 200, Running: 2, Sleeping: 148, Threads: 900}
	content := stripped(strings.Join(m.contentLines(m.contentWidth()), "\n"))
	if !strings.Contains(content, "Other") || !strings.Contains(content, "25.0%") {
		t.Fatalf("idle kernel threads not accounted for:\n%s", content)
	}

	m.sample.Process = collector.ProcessStats{Total: 150, Running: 2, Sleeping: 148}
	if content := stripped(strings.Join(m.contentLines(m.contentWidth()), "\n")); strings.Contains(content, "Other") {
		t.Fatal("empty Other row shown when the states add up")
	}

	for _, width := range []int{32, 46, 76} {
		line := renderStateGauge("Sleeping", 225, 361, width, sText, sBarRest)
		if lipgloss.Width(line) > width || !strings.Contains(stripped(line), "62.3%") {
			t.Errorf("width %d state gauge lost its share: %q", width, stripped(line))
		}
	}
}

func TestHealthWrapsInsteadOfTruncating(t *testing.T) {
	findings := []string{
		"CPU 95%", "memory 92%", "load 2.1/core", "disk /var/lib/docker 97% full",
		"nvme0n1 99% busy", "3 zombie", "clock not synchronized",
	}
	lines := renderHealth(healthCritical, findings, 60)
	if len(lines) < 2 || len(lines) > 3 {
		t.Fatalf("health used %d lines, want 2-3", len(lines))
	}
	joined := stripped(strings.Join(lines, "\n"))
	shown := 0
	for _, finding := range findings {
		if strings.Contains(joined, finding) {
			shown++
		}
	}
	if shown < len(findings) && !strings.Contains(joined, fmt.Sprintf("+%d more", len(findings)-shown)) {
		t.Fatalf("hid %d findings without saying so:\n%s", len(findings)-shown, joined)
	}
	for _, line := range lines {
		if lipgloss.Width(line) != 60 {
			t.Errorf("health line width %d: %q", lipgloss.Width(line), stripped(line))
		}
	}
	if single := renderHealth(healthOK, nil, 60); len(single) != 1 ||
		!strings.Contains(stripped(single[0]), "NOMINAL") {
		t.Fatalf("nominal health = %q", single)
	}

	sample := newTestSample()
	sample.Disks.FileSystems[0].UsedPct = 88
	if _, got := assessHealth(sample); len(got) != 1 || got[0] != "disk / 88% full" {
		t.Fatalf("filesystem finding = %q, want a labelled mount point", got)
	}
}

func TestTrafficTrendsShareOneScale(t *testing.T) {
	m := newTestModel(80, 24)
	m.histNetRx, m.histNetTx = newRing(), newRing()
	for index := 0; index < 10; index++ {
		m.histNetRx.push(900)
		m.histNetTx.push(1)
	}
	if got := m.trafficScale(); got != 1000 {
		t.Fatalf("traffic scale = %v, want the receive peak rounded to 1000", got)
	}
	m.activeTab = tabNetwork
	content := stripped(strings.Join(m.contentLines(m.contentWidth()), "\n"))
	if !strings.Contains(content, "Shared scale 0 – 1.00 Gbit/s") {
		t.Fatalf("shared scale not labelled:\n%s", content)
	}
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "↑ ") && strings.ContainsAny(line, "▂▃▄▅▆▇█") {
			t.Fatalf("1 Mbit/s transmit drawn tall beside 900 Mbit/s receive: %q", line)
		}
	}
}

func TestTallTerminalsGrowTrendCharts(t *testing.T) {
	short := newTestModel(80, 24)
	tall := newTestModel(120, 40)
	if short.trendRows() != 1 || short.overviewTrendRows() != 1 {
		t.Fatal("an 80x24 terminal should keep one-line sparklines")
	}
	if tall.trendRows() < 3 || tall.overviewTrendRows() < 3 {
		t.Fatalf("a 120x40 terminal left trend rows at %d/%d", tall.trendRows(), tall.overviewTrendRows())
	}
	tall.activeTab = tabCPU
	content := stripped(strings.Join(tall.contentLines(tall.contentWidth()), "\n"))
	if !strings.Contains(content, " 100%") {
		t.Fatalf("tall CPU trend lacks its scale:\n%s", content)
	}
	for _, tab := range []tabID{tabOverview, tabCPU, tabMemory, tabNetwork, tabDisk, tabProcesses} {
		tall.activeTab = tab
		if got := tall.maxScroll(); got != 0 {
			t.Errorf("%s needs %d lines of scrolling at 120x40", tabNames[tab], got)
		}
	}
}

func TestZeroValuesAreMuted(t *testing.T) {
	for _, zero := range []string{"0", "0.00", "0.0%", "0 B/s", "0 bit/s", "0 B", " 0 "} {
		if !isZeroValue(zero) {
			t.Errorf("%q should read as zero", zero)
		}
		if valueStyle(zero, sStrong).GetForeground() != clrMuted {
			t.Errorf("%q not muted", zero)
		}
	}
	for _, value := range []string{"12", "0.5", "0.01%", "0 / 1520", "361 · 1 running", "synced · tsc", "—", ""} {
		if isZeroValue(value) {
			t.Errorf("%q should not read as zero", value)
		}
		if valueStyle(value, sStrong).GetForeground() != sStrong.GetForeground() {
			t.Errorf("%q lost its emphasis", value)
		}
	}
}

func TestWideTerminalsCentreACappedFrame(t *testing.T) {
	m := newTestModel(220, 40)
	assertFrameFits(t, m)
	margin := (220 - maxFrameWidth) / 2
	lines := strings.Split(stripped(m.View()), "\n")
	if got := strings.Index(lines[0], "KULA"); got != margin {
		t.Fatalf("header starts at column %d, want the %d-column margin", got, margin)
	}
	if got := m.contentWidth(); got != maxFrameWidth-4 {
		t.Fatalf("content width %d, want the capped %d", got, maxFrameWidth-4)
	}
	for tab := tabID(0); tab < numTabs; tab++ {
		m.activeTab = tab
		assertFrameFits(t, m)
	}
	if narrow := newTestModel(100, 30); narrow.frameWidth() != 100 {
		t.Fatal("terminals under the cap must use their full width")
	}
}

func TestStandardTabBarKeepsRoomyGaps(t *testing.T) {
	m := newTestModel(80, 24)
	bar := stripped(m.renderTabBar())
	if !strings.Contains(bar, "1 Overview  2 CPU") || !strings.Contains(bar, "7 GPU  8 History") {
		t.Fatalf("80-column tab bar lost its two-space gaps: %q", bar)
	}
	if lipgloss.Width(m.renderTabBar()) > 80 {
		t.Fatal("tab bar overflows 80 columns")
	}
}

func TestTemperaturesShareGaugeColumns(t *testing.T) {
	for _, width := range []int{46, 76, 116} {
		temperature := renderTemperature("Package", 41.5, width)
		gauge := renderGauge("Total", 41.5, "", width)[0]
		t0, t1 := barSpan(temperature)
		g0, g1 := barSpan(gauge)
		if t0 != g0 || t1 != g1 || t0 < 0 {
			t.Errorf("width %d temperature bar [%d,%d], gauge bar [%d,%d]", width, t0, t1, g0, g1)
		}
		if !strings.Contains(stripped(temperature), "41.5°C") || lipgloss.Width(temperature) > width {
			t.Errorf("width %d temperature row: %q", width, stripped(temperature))
		}
	}
}
