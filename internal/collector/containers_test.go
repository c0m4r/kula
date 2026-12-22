package collector

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestContainerCollector(t *testing.T) {
	sockPath := "/tmp/container_test.sock"
	defer func() { _ = os.Remove(sockPath) }()

	// Make the inspect PID resolve to a Quadlet split-payload cgroup.
	origRoot, origProc := cgroupRoot, procPath
	cgroupRoot, procPath = t.TempDir(), t.TempDir()
	defer func() { cgroupRoot, procPath = origRoot, origProc }()

	id := strings.Repeat("c1", 32)
	cgroupRel := filepath.Join("system.slice", "test.service", "libpod-payload-"+id)
	cgroupDir := filepath.Join(cgroupRoot, cgroupRel)
	if err := os.MkdirAll(cgroupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"memory.current": "104857600\n",
		"memory.max":     "209715200\n",
		"memory.stat":    "inactive_file 0\n",
	} {
		if err := os.WriteFile(filepath.Join(cgroupDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(procPath, "123"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(procPath, "123", "cgroup"),
		[]byte("0::/"+filepath.ToSlash(cgroupRel)+"\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	// Mock Docker/Podman socket server
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to listen on unix socket: %v", err)
	}
	defer func() { _ = listener.Close() }()

	go func() {
		mux := http.NewServeMux()
		// List containers
		mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `[{"Id":"%s","Names":["/test-container"],"State":"running"}]`, id)
		})
		// Container inspect (for PID)
		mux.HandleFunc("/containers/"+id+"/json", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"State":{"Pid":123}}`)
		})
		server := http.Server{Handler: mux}
		_ = server.Serve(listener)
	}()

	cfg := ContainersCollectorConfig{
		Enabled:    true,
		SocketPath: sockPath,
	}

	cc := ticked(newContainerCollector(cfg))
	// Mock mode to socket since resolveSocket might fail if stat doesn't work on /tmp socket immediately
	cc.socket = sockPath
	cc.mode = containerModeSocket

	// Perform collection with retries since the mock server is async
	var stats []ContainerStats
	for i := 0; i < 10; i++ {
		cc.collect()
		stats = cc.Latest()
		if len(stats) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	if len(stats) == 0 {
		t.Fatal("No container stats collected")
	}

	s := stats[0]
	if s.Name != "test-container" {
		t.Errorf("Expected test-container, got %s", s.Name)
	}
	if !strings.HasPrefix(id, s.ID) {
		t.Errorf("Expected s.ID to be a prefix of the mock ID, got %s", s.ID)
	}
	if s.MemUsed != 104857600 {
		t.Errorf("MemUsed = %d, want 104857600", s.MemUsed)
	}
}

func TestReadContainerMemory(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Point host-meminfo lookup at a fixture so the fallback is deterministic.
	origProc := procPath
	procPath = filepath.Join(dir, "proc")
	if err := os.MkdirAll(procPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procPath, "meminfo"), []byte("MemTotal: 4000000 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() { procPath = origProc }()
	const hostTotal = 4000000 * 1024

	t.Run("unlimited subtracts cache and falls back to host total", func(t *testing.T) {
		// memory.current includes a large reclaimable file cache.
		write("memory.current", "5599784960\n")
		write("memory.stat", "anon 565674000\ninactive_file 5034110976\nactive_file 64589824\n")
		write("memory.max", "max\n")

		used, limit := readContainerMemory(dir, parseMemInfo().memTotal)
		if want := uint64(5599784960 - 5034110976); used != want {
			t.Errorf("used = %d, want %d", used, want)
		}
		if limit != hostTotal {
			t.Errorf("limit = %d, want host total %d", limit, hostTotal)
		}
	})

	t.Run("explicit limit is used directly", func(t *testing.T) {
		write("memory.current", "32145408\n")
		write("memory.stat", "inactive_file 1048576\n")
		write("memory.max", "104857600\n")

		used, limit := readContainerMemory(dir, parseMemInfo().memTotal)
		if want := uint64(32145408 - 1048576); used != want {
			t.Errorf("used = %d, want %d", used, want)
		}
		if limit != 104857600 {
			t.Errorf("limit = %d, want 104857600", limit)
		}
	})
}

// TestContainerFiguresBetweenTwoReadings pins every figure of a container: CPU
// as a share of one core, memory as docker stats counts it, network of all its
// interfaces but loopback, and disk I/O of all its devices.
func TestContainerFiguresBetweenTwoReadings(t *testing.T) {
	diskTestEnvironment(t)
	dir := t.TempDir()
	id := strings.Repeat("ab", 32)
	cc := newContainerCollector(ContainersCollectorConfig{Enabled: true})
	cc.hostMem = 1 << 40
	source := containerSource{listedContainer: listedContainer{id: id, name: "db", pid: 321}, dir: dir}
	read := func(cpu, eth0, eth1, sda, sdb string) ContainerStats {
		t.Helper()
		diskTestFile(t, dir, "cpu.stat", "usage_usec "+cpu+"\nuser_usec 1\nsystem_usec 2\n")
		diskTestFile(t, dir, "io.stat", "8:0 "+sda+" rios=9 wios=9 dbytes=9 dios=9\n8:16 "+sdb+" rios=9 wios=9 dbytes=9 dios=9\n")
		diskTestFile(t, procPath, "321/net/dev", "Inter-|\n face |\n    lo: 777 1 0 0 0 0 0 0 777 1 0 0 0 0 0 0\n"+
			"  eth0: "+eth0+" 1 0 0 0 0 0 0\n  eth1: "+eth1+" 1 0 0 0 0 0 0\n")
		return cc.readContainer(source, 2)
	}
	diskTestFile(t, dir, "memory.current", "700\n")
	diskTestFile(t, dir, "memory.stat", "anon 5\ninactive_file 200\n")
	diskTestFile(t, dir, "memory.max", "2000\n")

	want := ContainerStats{ID: id[:12], Name: "db", MemUsed: 500, MemLimit: 2000, MemPct: 25}
	if got := read("1000000", "100 1 0 0 0 0 0 0 1000", "10 1 0 0 0 0 0 0 20", "rbytes=1000 wbytes=5000", "rbytes=1 wbytes=2"); got != want {
		t.Errorf("first reading %+v, want %+v", got, want)
	}
	want.CPUPct = 150 // 3 s of CPU in 2 s
	want.NetRxBPS, want.NetTxBPS = 55, 110
	want.DiskRBPS, want.DiskWBPS = 1500, 250
	if got := read("4000000", "200 1 0 0 0 0 0 0 1200", "20 1 0 0 0 0 0 0 40", "rbytes=3000 wbytes=5400", "rbytes=1001 wbytes=102"); got != want {
		t.Errorf("2 s later %+v, want %+v", got, want)
	}
	// Restarted under the same id, all counters start over.
	want = ContainerStats{ID: id[:12], Name: "db", MemUsed: 500, MemLimit: 2000, MemPct: 25}
	if got := read("5", "1 1 0 0 0 0 0 0 1", "1 1 0 0 0 0 0 0 1", "rbytes=1 wbytes=1", "rbytes=1 wbytes=1"); got != want {
		t.Errorf("after the counters started over %+v, want %+v", got, want)
	}
}

func TestContainerCollectorCgroupDetect(t *testing.T) {
	// Temporarily clear auto-detect paths to force cgroup fallback
	oldPaths := knownSocketPaths
	knownSocketPaths = func() []string { return nil }
	defer func() { knownSocketPaths = oldPaths }()

	cfg := ContainersCollectorConfig{
		Enabled:    true,
		SocketPath: "/nonexistent/socket",
	}
	cc := ticked(newContainerCollector(cfg))
	// On most systems /sys/fs/cgroup exists, so it should be modeCgroup or modeNone
	// We just want to ensure it doesn't crash and handles the nonexistent socket.
	if cc.mode == containerModeSocket {
		t.Error("Should not be in socket mode for nonexistent socket")
	}
}

func TestCgroupDirFromPidNormalizesContainerRoot(t *testing.T) {
	origRoot, origProc := cgroupRoot, procPath
	cgroupRoot, procPath = t.TempDir(), t.TempDir()
	defer func() { cgroupRoot, procPath = origRoot, origProc }()

	tests := []struct {
		name string
		pid  int
		id   string
		root string
		leaf string
	}{
		{
			name: "quadlet payload running systemd",
			pid:  100,
			id:   strings.Repeat("a", 64),
			root: filepath.Join("system.slice", "myapp.service", "libpod-payload-"+strings.Repeat("a", 64)),
			leaf: "init.scope",
		},
		{
			name: "rootless quadlet custom slice",
			pid:  101,
			id:   strings.Repeat("b", 64),
			root: filepath.Join(
				"user.slice", "user-1000.slice", "user@1000.service", "apps.slice",
				"myapp.service", "libpod-payload-"+strings.Repeat("b", 64),
			),
			leaf: filepath.Join("system.slice", "worker.service"),
		},
		{
			name: "docker payload running systemd",
			pid:  102,
			id:   strings.Repeat("c", 64),
			root: filepath.Join("system.slice", "docker-"+strings.Repeat("c", 64)+".scope"),
			leaf: "init.scope",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := filepath.Join(cgroupRoot, tt.root)
			if err := os.MkdirAll(filepath.Join(root, tt.leaf), 0o755); err != nil {
				t.Fatal(err)
			}
			pidDir := filepath.Join(procPath, fmt.Sprint(tt.pid))
			if err := os.MkdirAll(pidDir, 0o755); err != nil {
				t.Fatal(err)
			}
			content := "12:pids:/ignored-v1-path\n0::/" + filepath.ToSlash(filepath.Join(tt.root, tt.leaf)) + "\n"
			if err := os.WriteFile(filepath.Join(pidDir, "cgroup"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}

			if got := cgroupDirFromPid(tt.pid, tt.id); got != root {
				t.Errorf("cgroupDirFromPid(%d) = %q, want %q", tt.pid, got, root)
			}
			if got := cgroupDirFromPid(tt.pid, strings.Repeat("d", 64)); got != "" {
				t.Errorf("cgroupDirFromPid with mismatched ID = %q, want empty", got)
			}
		})
	}

	if got := cgroupDirFromPid(99999, strings.Repeat("e", 64)); got != "" {
		t.Errorf("cgroupDirFromPid for missing process = %q, want empty", got)
	}
}

func TestCollectContainerMetricsFallsBackWithoutInspect(t *testing.T) {
	origRoot := cgroupRoot
	cgroupRoot = t.TempDir()
	defer func() { cgroupRoot = origRoot }()

	id := strings.Repeat("d", 64)
	dir := filepath.Join(cgroupRoot, "system.slice", "docker-"+id+".scope")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"memory.current": "67108864\n",
		"memory.max":     "134217728\n",
		"memory.stat":    "inactive_file 0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cc := &containerCollector{
		prevCPU:  make(map[string]containerCPURaw),
		prevNet:  make(map[string]containerNetRaw),
		prevDisk: make(map[string]containerDiskRaw),
	}
	cc.disc.list = []listedContainer{{id: id, name: "fallback-test"}}
	sources, _ := cc.locate()
	got := cc.readSources(sources, nil, 1)[0]
	if got.MemUsed != 67108864 || got.MemLimit != 134217728 {
		t.Errorf("fallback memory = %d/%d, want 67108864/134217728", got.MemUsed, got.MemLimit)
	}
}

// TestContainerRatesSkipAnUnresolvedCycle: a cycle that cannot find the
// container's cgroup reads no counters, so the next cycle has no baseline
// rather than one two intervals old (which read 200% for a container using
// one core). Without a PID the network counters go unread too.
func TestContainerRatesSkipAnUnresolvedCycle(t *testing.T) {
	origRoot := cgroupRoot
	cgroupRoot = t.TempDir()
	defer func() { cgroupRoot = origRoot }()

	id := strings.Repeat("e", 64)
	dir := filepath.Join(cgroupRoot, "system.slice", "docker-"+id+".scope")
	hidden := dir + ".hidden"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cc := &containerCollector{
		prevCPU:  make(map[string]containerCPURaw),
		prevNet:  make(map[string]containerNetRaw),
		prevDisk: make(map[string]containerDiskRaw),
	}
	cycle := func(usageUsec int, resolved bool) float64 {
		t.Helper()
		where := dir
		if !resolved {
			where = hidden
		}
		stat := fmt.Sprintf("usage_usec %d\n", usageUsec)
		if err := os.WriteFile(filepath.Join(where, "cpu.stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
		cc.disc.list = []listedContainer{{id: id, name: "web"}}
		cc.seen = make(map[string]bool)
		sources, _ := cc.locate()
		read := cc.readSources(sources, nil, 1)
		cc.forgetUnseen()
		if len(read) == 0 {
			return 0
		}
		s := read[0]
		return s.CPUPct
	}
	cycle(1_000_000, true)
	if got := cycle(2_000_000, true); got != 100 {
		t.Fatalf("one core for one second: %v%%, want 100", got)
	}
	if err := os.Rename(dir, hidden); err != nil {
		t.Fatal(err)
	}
	cycle(3_000_000, false)
	if err := os.Rename(hidden, dir); err != nil {
		t.Fatal(err)
	}
	if got := cycle(4_000_000, true); got != 0 {
		t.Fatalf("first cycle after an unresolved one: %v%%, want 0 (no baseline)", got)
	}
	if got := cycle(5_000_000, true); got != 100 {
		t.Fatalf("second cycle after an unresolved one: %v%%, want 100", got)
	}

	// No runtime PID (inspect unavailable): no network baseline is kept.
	cc.prevNet[id] = containerNetRaw{}
	cycle(6_000_000, true)
	if _, ok := cc.prevNet[id]; ok {
		t.Fatal("a cycle without a PID kept a network baseline")
	}
}

func TestCollectViaCgroupsDiscoversQuadlets(t *testing.T) {
	origRoot := cgroupRoot
	cgroupRoot = t.TempDir()
	defer func() { cgroupRoot = origRoot }()

	rootfulID := strings.Repeat("a", 64)
	rootlessID := strings.Repeat("b", 64)
	scopeID := strings.Repeat("c", 64)
	uid := strconv.Itoa(os.Geteuid())
	for _, dir := range []string{
		filepath.Join(cgroupRoot, "system.slice", "rootful.service", "libpod-payload-"+rootfulID),
		filepath.Join(
			cgroupRoot, "user.slice", "user-"+uid+".slice", "user@"+uid+".service",
			"app.slice", "rootless.service", "libpod-payload-"+rootlessID,
		),
		filepath.Join(cgroupRoot, "system.slice", "libpod-"+scopeID+".scope"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cc := &containerCollector{
		prevCPU:  make(map[string]containerCPURaw),
		prevDisk: make(map[string]containerDiskRaw),
	}
	stats := cc.collectViaCgroups(1)

	ids := make(map[string]bool)
	for _, stat := range stats {
		ids[stat.ID] = true
	}
	for _, id := range []string{rootfulID[:12], rootlessID[:12], scopeID[:12]} {
		if !ids[id] {
			t.Errorf("container %s not discovered; got %+v", id, stats)
		}
	}
	if len(stats) != 3 {
		t.Errorf("got %d containers, want 3: %+v", len(stats), stats)
	}
}

// The runtime's container IDs become part of the inspect URL and of cgroup
// paths, and the socket may be a proxy, a shim or another user's daemon. Only
// full 64-hex IDs are collected; short, empty and path-like ones are skipped
// without panicking the collector goroutine.
func TestCollectViaSocketSkipsInvalidContainerIDs(t *testing.T) {
	origRoot := cgroupRoot
	cgroupRoot = t.TempDir()
	defer func() { cgroupRoot = origRoot }()

	sockPath := filepath.Join(t.TempDir(), "short_id.sock")
	valid := strings.Repeat("9", 64)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to listen on unix socket: %v", err)
	}
	defer func() { _ = listener.Close() }()

	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[`+
				`{"Id":"abc","Names":[],"State":"running"},`+
				`{"Id":"","Names":[],"State":"running"},`+
				`{"Id":"../../../../home/u/x","Names":["/traversal"],"State":"running"},`+
				`{"Id":"`+strings.Repeat("A", 64)+`","Names":["/upper"],"State":"running"},`+
				`{"Id":"`+valid+`","Names":[],"State":"running"}`+
				`]`)
		})
		server := http.Server{Handler: mux}
		_ = server.Serve(listener)
	}()

	cc := ticked(newContainerCollector(ContainersCollectorConfig{Enabled: true, SocketPath: sockPath}))
	cc.socket = sockPath
	cc.mode = containerModeSocket

	var stats []ContainerStats
	for i := 0; i < 10; i++ {
		cc.collect() // must not panic
		stats = cc.Latest()
		if len(stats) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	if len(stats) != 1 {
		t.Fatalf("got %d stats, want only the container with a 64-hex ID: %+v", len(stats), stats)
	}
	if stats[0].ID != valid[:12] || stats[0].Name != valid[:12] {
		t.Errorf("collected %+v, want ID and name %q", stats[0], valid[:12])
	}
	if cc.disc.badIDs != 4 {
		t.Errorf("badIDs = %d, want the 4 invalid IDs counted", cc.disc.badIDs)
	}
}

// TestContainerSocketPathsSharedOrder pins the one candidate list the
// collector and the sandbox share: configured socket first, then Docker,
// rootful Podman and the rootless Podman sockets of the running user, and
// never another user's.
func TestContainerSocketPathsSharedOrder(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	paths := ContainerSocketPaths("/srv/podman.sock")
	if paths[0] != "/srv/podman.sock" {
		t.Fatalf("configured socket is not tried first: %v", paths)
	}
	for _, want := range []string{
		"/var/run/docker.sock",
		"/run/podman/podman.sock",
		filepath.Join(runtimeDir, "podman", "podman.sock"),
		rootlessPodmanSocket(os.Getuid()),
	} {
		if !slices.Contains(paths, want) {
			t.Errorf("candidates lack %s: %v", want, paths)
		}
	}
	for _, path := range paths {
		var owner int
		if _, err := fmt.Sscanf(path, "/run/user/%d/", &owner); err == nil && owner != os.Getuid() {
			t.Errorf("candidates include another user's rootless socket %s", path)
		}
	}
	seen := map[string]bool{}
	for _, path := range ContainerSocketPaths("/var/run/docker.sock") {
		if seen[path] {
			t.Fatalf("candidate %s listed twice", path)
		}
		seen[path] = true
	}
}

func TestSocketAccessErrorNamesRootlessOwner(t *testing.T) {
	var out strings.Builder
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)

	logSocketAccessError(rootlessPodmanSocket(os.Getuid()+4242), os.ErrPermission)
	if !strings.Contains(out.String(), "another user's rootless Podman") {
		t.Errorf("rootless socket of another user: %q", out.String())
	}
	out.Reset()
	logSocketAccessError("/var/run/docker.sock", os.ErrPermission)
	if !strings.Contains(out.String(), "docker/podman group") {
		t.Errorf("rootful socket: %q", out.String())
	}
}

// A container's PID comes from inspect, one runtime round trip per container.
// It is kept while /proc/<pid>/cgroup still places that process in the
// container, and asked again once a restart moves the container elsewhere.
// Containers that leave the list take their rate baselines with them.
func TestContainerPIDsAreInspectedOncePerProcess(t *testing.T) {
	origRoot, origProc := cgroupRoot, procPath
	cgroupRoot, procPath = t.TempDir(), t.TempDir()
	defer func() { cgroupRoot, procPath = origRoot, origProc }()

	id := strings.Repeat("f", 64)
	if err := os.MkdirAll(filepath.Join(cgroupRoot, "system.slice", "docker-"+id+".scope"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgroupRoot, "system.slice", "docker-"+id+".scope", "cpu.stat"), []byte("usage_usec 100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setCgroup := func(pid int, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(procPath, strconv.Itoa(pid)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(procPath, strconv.Itoa(pid), "cgroup"), []byte("0::"+path+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setCgroup(4242, "/system.slice/docker-"+id+".scope")

	var inspects atomic.Int32
	var listed atomic.Bool
	listed.Store(true)
	pid := atomic.Int32{}
	pid.Store(4242)
	sockPath := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
		if listed.Load() {
			_, _ = fmt.Fprintf(w, `[{"Id":%q,"Names":["/web"],"State":"running"}]`, id)
		} else {
			_, _ = fmt.Fprint(w, `[]`)
		}
	})
	mux.HandleFunc("/containers/"+id+"/json", func(w http.ResponseWriter, r *http.Request) {
		inspects.Add(1)
		_, _ = fmt.Fprintf(w, `{"State":{"Pid":%d}}`, pid.Load())
	})
	server := http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()

	cc := ticked(newContainerCollector(ContainersCollectorConfig{Enabled: true, SocketPath: sockPath}))
	cc.socket = sockPath
	cc.mode = containerModeSocket
	for range 3 {
		cc.collect()
	}
	if n := inspects.Load(); n != 1 {
		t.Fatalf("3 cycles inspected the container %d times, want once", n)
	}
	if got := cc.Latest(); len(got) != 1 || got[0].Name != "web" {
		t.Fatalf("collected %+v", got)
	}

	// The container restarts: its old PID now belongs to another cgroup.
	setCgroup(4242, "/system.slice/other.service")
	setCgroup(5151, "/system.slice/docker-"+id+".scope")
	pid.Store(5151)
	cc.collect()
	cc.collect()
	if n := inspects.Load(); n != 2 || cc.disc.asked[id].pid != 5151 {
		t.Fatalf("after a restart: %d inspects, cached PID %d; want 2 and 5151", n, cc.disc.asked[id].pid)
	}

	listed.Store(false)
	cc.collect()
	if len(cc.prevCPU)+len(cc.prevDisk)+len(cc.prevNet)+len(cc.disc.asked) != 0 {
		t.Fatalf("a removed container left state behind: cpu %v disk %v net %v pids %v",
			cc.prevCPU, cc.prevDisk, cc.prevNet, cc.disc.asked)
	}
}

// TestUnreadableContainerCgroupsAreReportedOnce: a Kula in a container with a
// cgroup namespace of its own reads every other container's cgroup path from
// outside it ("/../docker-<id>.scope"), finds none under /sys/fs/cgroup and
// reported each container at zero without a word. It now says so once, with
// what to start Kula with, and once more when the cgroups are read again; a
// cgroup missing for another reason is told apart.
func TestUnreadableContainerCgroupsAreReportedOnce(t *testing.T) {
	origRoot, origProc := cgroupRoot, procPath
	cgroupRoot, procPath = t.TempDir(), t.TempDir()
	defer func() { cgroupRoot, procPath = origRoot, origProc }()
	var logged bytes.Buffer
	origLog := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(origLog)

	ids := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
	pids := map[string]int{ids[0]: 4242, ids[1]: 4343}
	setCgroup := func(id, path string) {
		t.Helper()
		dir := filepath.Join(procPath, strconv.Itoa(pids[id]))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte("0::"+path+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range ids {
		scope := filepath.Join(cgroupRoot, "system.slice", "docker-"+id+".scope")
		if err := os.MkdirAll(scope, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scope, "memory.current"), []byte("1048576\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sockPath := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"Id":%q,"Names":["/web"],"State":"running"},{"Id":%q,"Names":["/db"],"State":"running"}]`, ids[0], ids[1])
	})
	for _, id := range ids {
		mux.HandleFunc("/containers/"+id+"/json", func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"State":{"Pid":%d}}`, pids[id])
		})
	}
	server := http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()

	cc := ticked(newContainerCollector(ContainersCollectorConfig{Enabled: true, SocketPath: sockPath}))
	cc.socket = sockPath
	cc.mode = containerModeSocket
	// lines returns what three cycles logged about cgroups.
	lines := func() []string {
		t.Helper()
		logged.Reset()
		for range 3 {
			cc.collect()
		}
		var out []string
		for _, line := range strings.Split(strings.TrimSpace(logged.String()), "\n") {
			if strings.Contains(line, "cgroup") {
				out = append(out, line)
			}
		}
		return out
	}
	memory := func() (used uint64) {
		for _, c := range cc.Latest() {
			used += c.MemUsed
		}
		return used
	}

	// As Docker shows them to a container with its own cgroup namespace. The
	// scopes under cgroupRoot stand for another runtime's: the path names
	// none of them.
	for _, id := range ids {
		setCgroup(id, "/../docker-"+id+".scope")
	}
	for _, id := range ids {
		if err := os.Rename(filepath.Join(cgroupRoot, "system.slice", "docker-"+id+".scope"), filepath.Join(cgroupRoot, "hidden-"+id)); err != nil {
			t.Fatal(err)
		}
	}
	got := lines()
	if len(got) != 1 || !strings.Contains(got[0], "cgroup namespace of its own") || !strings.Contains(got[0], "--cgroupns host") || !strings.Contains(got[0], "cgroup: host") {
		t.Fatalf("three cycles outside the cgroup namespace logged %q, want one line naming it and the fix", got)
	}
	if len(cc.Latest()) != 2 || memory() != 0 {
		t.Fatalf("collected %+v, want both containers, at zero", cc.Latest())
	}

	// One container found again is no longer "none".
	if err := os.Rename(filepath.Join(cgroupRoot, "hidden-"+ids[0]), filepath.Join(cgroupRoot, "system.slice", "docker-"+ids[0]+".scope")); err != nil {
		t.Fatal(err)
	}
	setCgroup(ids[0], "/system.slice/docker-"+ids[0]+".scope")
	if got := lines(); len(got) != 1 || !strings.Contains(got[0], "reading container cgroups again") {
		t.Fatalf("with one cgroup found again, three cycles logged %q, want the recovery once", got)
	}
	if memory() != 1048576 {
		t.Fatalf("collected %+v, want the memory of the container found", cc.Latest())
	}

	// Missing for another reason: inside the namespace, but not there.
	for _, id := range ids {
		setCgroup(id, "/system.slice/elsewhere.scope")
	}
	_ = os.RemoveAll(filepath.Join(cgroupRoot, "system.slice", "docker-"+ids[0]+".scope"))
	got = lines()
	if len(got) != 1 || !strings.Contains(got[0], "no container's cgroup was found under "+cgroupRoot) || strings.Contains(got[0], "namespace") {
		t.Fatalf("with no cgroup inside the namespace, three cycles logged %q, want one line that does not blame the namespace", got)
	}
}

// TestCgroupOutsideNamespace: the kernel writes a cgroup outside the reader's
// namespace from the namespace's root upwards.
func TestCgroupOutsideNamespace(t *testing.T) {
	origProc := procPath
	procPath = t.TempDir()
	defer func() { procPath = origProc }()
	for pid, tt := range map[int]struct {
		cgroup string
		want   bool
	}{
		11: {"0::/../docker-" + strings.Repeat("a", 64) + ".scope\n", true},
		12: {"0::/../../init.scope\n", true},
		13: {"0::/..\n", true},
		14: {"0::/system.slice/docker-" + strings.Repeat("a", 64) + ".scope\n", false},
		15: {"0::/\n", false},
		16: {"0::/..data/x\n", false},
		17: {"1:name=systemd:/../x\n", false}, // cgroup v1
		18: {"", false},
	} {
		if err := os.MkdirAll(filepath.Join(procPath, strconv.Itoa(pid)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(procPath, strconv.Itoa(pid), "cgroup"), []byte(tt.cgroup), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := cgroupOutsideNamespace(pid); got != tt.want {
			t.Errorf("cgroupOutsideNamespace with %q = %t, want %t", tt.cgroup, got, tt.want)
		}
	}
	if cgroupOutsideNamespace(0) || cgroupOutsideNamespace(999) {
		t.Error("a process that cannot be read is reported outside the namespace")
	}
}

// TestDecodeContainerListPastTheOldCap: a list far beyond the former 1 MiB
// cap (which truncated it and lost every container) decodes whole, and one
// past the current cap is refused by name rather than as broken JSON.
func TestDecodeContainerListPastTheOldCap(t *testing.T) {
	padding := strings.Repeat("x", 2500) // about the size of a real entry
	var b strings.Builder
	b.WriteString("[")
	const n = 2000
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"Id":"c%04d","Names":["/c%04d"],"State":"running","Labels":{"pad":%q}}`, i, i, padding)
	}
	b.WriteString("]")
	body := b.String()
	if len(body) <= 1<<20 {
		t.Fatalf("test list is only %d bytes", len(body))
	}

	containers, err := decodeContainerList(strings.NewReader(body))
	if err != nil || len(containers) != n || containers[n-1].ID != fmt.Sprintf("c%04d", n-1) {
		t.Fatalf("decoded %d containers, err %v", len(containers), err)
	}

	saved := maxContainerListBytes
	maxContainerListBytes = 1 << 20
	defer func() { maxContainerListBytes = saved }()
	if _, err := decodeContainerList(strings.NewReader(body)); err == nil || !strings.Contains(err.Error(), "larger than 1 MiB") {
		t.Fatalf("over-cap list: err = %v, want the cap named", err)
	}
	for body, want := range map[string]string{"null": "", "{}": "not an array", `[{"Id":"a"},`: "decoding the container list"} {
		got, err := decodeContainerList(strings.NewReader(body))
		if (want == "" && (err != nil || got != nil)) || (want != "" && (err == nil || !strings.Contains(err.Error(), want))) {
			t.Fatalf("decodeContainerList(%q) = %v, %v; want error %q", body, got, err, want)
		}
	}
	exact := `[{"Id":"a","Names":["/a"],"State":"running"}]`
	maxContainerListBytes = int64(len(exact))
	if got, err := decodeContainerList(strings.NewReader(exact)); err != nil || len(got) != 1 {
		t.Fatalf("list exactly at the cap: %v, %v", got, err)
	}
}

// Cgroups mode treats a directory as a container only when it is named after
// a full container ID, is a real directory, and is owned by root or Kula's own
// user. systemd delegates each user manager's subtree (and any service's with
// Delegate=yes) to its user, who could otherwise plant any number of
// "containers" with chosen names and erase the history their bytes displace.
func TestCgroupDiscoveryIgnoresPlantedDirectories(t *testing.T) {
	origRoot := cgroupRoot
	cgroupRoot = t.TempDir()
	defer func() { cgroupRoot = origRoot }()

	real := strings.Repeat("a", 64)
	other := strconv.Itoa(os.Geteuid() + 1)
	otherManager := filepath.Join(cgroupRoot, "user.slice", "user-"+other+".slice", "user@"+other+".service")
	for _, dir := range []string{
		filepath.Join(cgroupRoot, "system.slice", "docker-"+real+".scope"),
		// Another user's manager: the rootless layout, and a payload straight
		// under the manager, which the rootful nested-slice pattern once matched.
		filepath.Join(otherManager, "app.slice", "x.service", "libpod-payload-"+strings.Repeat("b", 64)),
		filepath.Join(otherManager, "libpod-payload-"+strings.Repeat("c", 64)),
		// Not a container ID.
		filepath.Join(cgroupRoot, "system.slice", "x.service", "libpod-payload-\x1b]0;owned\a<img onerror=1>"),
		filepath.Join(cgroupRoot, "system.slice", "docker-abc.scope"),
		filepath.Join(cgroupRoot, "system.slice", "docker-"+strings.Repeat("D", 64)+".scope"),
		filepath.Join(cgroupRoot, "machine.slice", "libpod-conmon-"+strings.Repeat("e", 64)+".scope"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A link where a scope would be.
	if err := os.Symlink(t.TempDir(), filepath.Join(cgroupRoot, "system.slice", "docker-"+strings.Repeat("f", 64)+".scope")); err != nil {
		t.Fatal(err)
	}

	cc := &containerCollector{
		prevCPU:  make(map[string]containerCPURaw),
		prevDisk: make(map[string]containerDiskRaw),
	}
	stats := cc.collectViaCgroups(1)
	if len(stats) != 1 || stats[0].ID != real[:12] {
		t.Fatalf("discovered %+v, want only the root- or self-owned scope %s", stats, real[:12])
	}

	// The same rule holds when socket mode falls back to searching for a
	// container's cgroup by ID.
	for _, id := range []string{strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("f", 64)} {
		if dir := cc.findCgroupDir(id); dir != "" {
			t.Errorf("findCgroupDir(%s…) = %q, want nothing", id[:4], dir)
		}
	}
	if dir := cc.findCgroupDir(real); dir == "" {
		t.Error("findCgroupDir lost the real scope")
	}
}

// Past maxContainers, the containers whose names sort first are kept, so the
// same ones stay from sample to sample, and the cut is logged when it changes.
func TestContainersPerSampleAreCapped(t *testing.T) {
	origRoot, origMax := cgroupRoot, maxContainers
	cgroupRoot, maxContainers = t.TempDir(), 3
	defer func() { cgroupRoot, maxContainers = origRoot, origMax }()

	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	var ids []string
	for _, digit := range []string{"5", "1", "4", "2", "3"} {
		id := strings.Repeat(digit, 64)
		ids = append(ids, id)
		if err := os.MkdirAll(filepath.Join(cgroupRoot, "system.slice", "docker-"+id+".scope"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cc := &containerCollector{
		prevCPU:  make(map[string]containerCPURaw),
		prevDisk: make(map[string]containerDiskRaw),
	}
	stats := cc.collectViaCgroups(1)
	var got []string
	for _, s := range stats {
		got = append(got, s.ID[:1])
	}
	if strings.Join(got, "") != "123" {
		t.Fatalf("kept %v, want the three IDs that sort first", got)
	}
	if !strings.Contains(logged.String(), "5 containers found; monitoring 3") {
		t.Errorf("the cut was not logged: %q", logged.String())
	}

	for _, id := range ids[:2] {
		if err := os.Remove(filepath.Join(cgroupRoot, "system.slice", "docker-"+id+".scope")); err != nil {
			t.Fatal(err)
		}
	}
	logged.Reset()
	if stats := cc.collectViaCgroups(1); len(stats) != 3 {
		t.Fatalf("3 containers under the cap: kept %d", len(stats))
	}
	if !strings.Contains(logged.String(), "monitoring all of them again") {
		t.Errorf("the end of the cut was not logged: %q", logged.String())
	}
}

// A container name from the runtime is bounded to what storage keeps, and the
// cap keeps the names that sort first.
func TestSocketContainerNamesAreBounded(t *testing.T) {
	origRoot, origMax := cgroupRoot, maxContainers
	cgroupRoot, maxContainers = t.TempDir(), 2
	defer func() { cgroupRoot, maxContainers = origRoot, origMax }()

	long := "/" + strings.Repeat("n", 32<<10)
	sockPath := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"Id":%q,"Names":["/web"],"State":"running"},`+
			`{"Id":%q,"Names":[%q],"State":"running"},`+
			`{"Id":%q,"Names":["/zz"],"State":"running"}]`,
			strings.Repeat("1", 64), strings.Repeat("2", 64), long, strings.Repeat("3", 64))
	})
	server := http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()

	cc := ticked(newContainerCollector(ContainersCollectorConfig{Enabled: true, SocketPath: sockPath}))
	cc.socket = sockPath
	cc.mode = containerModeSocket
	cc.collect()
	stats := cc.Latest()
	if len(stats) != 2 {
		t.Fatalf("kept %d containers, want 2: %+v", len(stats), stats)
	}
	if want := BoundString(long[1:]); stats[0].Name != want || len(stats[0].Name) > MaxStoredString {
		t.Errorf("long name kept as %d bytes, want it bounded to %d", len(stats[0].Name), len(want))
	}
	if stats[1].Name != "web" {
		t.Errorf("second container %q, want web (names sort first)", stats[1].Name)
	}
}

// Container files are read bounded, without following a final link or
// waiting for a FIFO's writer: the TUI often runs as root, and the paths
// derive from what a runtime reports.
func TestReadBoundedFile(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "cpu.stat")
	if err := os.WriteFile(plain, []byte("usage_usec 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if data, err := readBoundedFile(plain); err != nil || string(data) != "usage_usec 42\n" {
		t.Fatalf("regular file: %q, %v", data, err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(plain, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readBoundedFile(link); err == nil {
		t.Error("a symbolic link was followed")
	}

	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := readBoundedFile(fifo)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO was read as a file")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading a FIFO blocked")
	}

	big := filepath.Join(dir, "io.stat")
	if err := os.WriteFile(big, make([]byte, maxContainerFileBytes+4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if data, err := readBoundedFile(big); err != nil || len(data) != maxContainerFileBytes {
		t.Errorf("large file: read %d bytes, %v; want %d", len(data), err, maxContainerFileBytes)
	}
}

// TestContainerOnTheHostNetworkReportsNoTraffic: a container started with
// --network host is in the host's network namespace, whose counters are those
// of the host's own interfaces and of every other container's bridge and
// veth. Read as the container's they charted a busy network for a container
// that sent nothing. It reports none, whether the kernel shows the shared
// namespace (the net/dev file of PID 1) or only the runtime says "host", as
// rootless Docker does of a namespace that is not PID 1's.
func TestContainerOnTheHostNetworkReportsNoTraffic(t *testing.T) {
	origRoot, origProc := cgroupRoot, procPath
	cgroupRoot, procPath = t.TempDir(), t.TempDir()
	defer func() { cgroupRoot, procPath = origRoot, origProc }()

	netDev := func(pid int) string {
		return filepath.Join(procPath, strconv.Itoa(pid), "net", "dev")
	}
	// Rewrites the file in place, as the kernel's counters change: a file
	// linked to it reads the same.
	setCounters := func(pid int, rx, tx int) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(netDev(pid)), 0o755); err != nil {
			t.Fatal(err)
		}
		content := "Inter-|   Receive                |  Transmit\n" +
			" face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed\n" +
			"    lo: 900 9 0 0 0 0 0 0 900 9 0 0 0 0 0 0\n" +
			fmt.Sprintf("  eth0: %d 1 0 0 0 0 0 0 %d 1 0 0 0 0 0 0\n", rx, tx)
		if err := os.WriteFile(netDev(pid), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	type container struct {
		id, name, networkMode string
		pid                   int
	}
	own := container{strings.Repeat("a1", 32), "own", "bridge", 100}
	// In PID 1's namespace without the runtime saying "host": a member of a
	// Podman pod on the host's network joins its infra container's.
	shared := container{strings.Repeat("b2", 32), "shared", "container:" + strings.Repeat("d4", 32), 200}
	declared := container{strings.Repeat("c3", 32), "declared", "host", 300}
	containers := []container{own, shared, declared}

	setCounters(1, 1_000_000, 2_000_000)
	setCounters(own.pid, 1000, 2000)
	setCounters(declared.pid, 5_000_000, 6_000_000)
	if err := os.MkdirAll(filepath.Dir(netDev(shared.pid)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(netDev(1), netDev(shared.pid)); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	var list []string
	for _, c := range containers {
		scope := filepath.Join("system.slice", "docker-"+c.id+".scope")
		if err := os.MkdirAll(filepath.Join(cgroupRoot, scope), 0o755); err != nil {
			t.Fatal(err)
		}
		cgroup := filepath.Join(procPath, strconv.Itoa(c.pid), "cgroup")
		if err := os.WriteFile(cgroup, []byte("0::/"+scope+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		list = append(list, fmt.Sprintf(`{"Id":%q,"Names":["/%s"],"State":"running"}`, c.id, c.name))
		mux.HandleFunc("/containers/"+c.id+"/json", func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"State":{"Pid":%d},"HostConfig":{"NetworkMode":%q}}`, c.pid, c.networkMode)
		})
	}
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "[%s]", strings.Join(list, ","))
	})
	sockPath := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	server := http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()

	cc := ticked(newContainerCollector(ContainersCollectorConfig{Enabled: true, SocketPath: sockPath}))
	cc.socket = sockPath
	cc.mode = containerModeSocket

	cc.collect()
	setCounters(1, 1_500_000, 2_500_000)
	setCounters(own.pid, 3000, 5000)
	setCounters(declared.pid, 5_500_000, 6_500_000)
	cc.collect()

	got := make(map[string]ContainerStats)
	for _, s := range cc.Latest() {
		got[s.Name] = s
	}
	if len(got) != len(containers) {
		t.Fatalf("collected %+v, want %d containers", cc.Latest(), len(containers))
	}
	if s := got[own.name]; s.NetRxBPS <= 0 || s.NetTxBPS <= 0 {
		t.Errorf("a container in a network namespace of its own: rx %v tx %v, want both above 0", s.NetRxBPS, s.NetTxBPS)
	}
	for _, c := range []container{shared, declared} {
		if s := got[c.name]; s.NetRxBPS != 0 || s.NetTxBPS != 0 {
			t.Errorf("container %q on the host's network: rx %v tx %v, want none", c.name, s.NetRxBPS, s.NetTxBPS)
		}
		if _, ok := cc.prevNet[c.id]; ok {
			t.Errorf("container %q on the host's network kept a network baseline", c.name)
		}
	}
}

// TestNetDevFileIdentifiesTheNetworkNamespace checks against the running
// kernel what hostNetNS relies on: every process in a network namespace
// opens the same /proc/<pid>/net/dev, and a process in another namespace
// opens another file.
func TestNetDevFileIdentifiesTheNetworkNamespace(t *testing.T) {
	if os.Getenv("KULA_NETNS_HELPER") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin) // stay until the test is done
		return
	}

	// start runs this test binary as a process that waits, in this network
	// namespace or in a new one, and returns its net/dev file.
	start := func(newNamespace bool) (os.FileInfo, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestNetDevFileIdentifiesTheNetworkNamespace$")
		cmd.Env = append(os.Environ(), "KULA_NETNS_HELPER=1")
		if newNamespace {
			cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNET}
			if os.Getuid() != 0 {
				// Only root may make a network namespace, and a process is
				// root in a user namespace of its own.
				cmd.SysProcAttr.Cloneflags |= syscall.CLONE_NEWUSER
				cmd.SysProcAttr.UidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}}
				cmd.SysProcAttr.GidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}
			}
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			_ = stdin.Close()
		})
		_, info, err := readBoundedFileInfo(filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "net/dev"))
		return info, err
	}

	self, err := os.Stat("/proc/self/net/dev")
	if err != nil {
		t.Skipf("no /proc/self/net/dev: %v", err)
	}
	same, err := start(false)
	if err != nil {
		t.Fatalf("a process in this network namespace: %v", err)
	}
	if !os.SameFile(self, same) {
		t.Error("a process in this network namespace opens another net/dev file")
	}
	other, err := start(true)
	if err != nil {
		t.Skipf("cannot start a process in a new network namespace: %v", err)
	}
	if os.SameFile(self, other) {
		t.Error("a process in another network namespace opens the same net/dev file")
	}
}
