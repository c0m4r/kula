package collector

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeContainer is a container of a fakeRuntime: its cgroup directory under
// cgroupRoot, its first process under procPath.
type fakeContainer struct {
	id, name    string
	networkMode string
	pid         int
}

func (c fakeContainer) cgroupDir() string {
	return filepath.Join(cgroupRoot, "system.slice", "docker-"+c.id+".scope")
}

func (c fakeContainer) netDev() string {
	return filepath.Join(procPath, strconv.Itoa(c.pid), "net", "dev")
}

// fakeRuntime answers the Docker API on a Unix socket for containers whose
// cgroups and processes it makes in a temporary cgroupRoot and procPath.
type fakeRuntime struct {
	t    *testing.T
	sock string

	mu       sync.Mutex
	listed   []fakeContainer          // what /containers/json lists, in this order
	known    map[string]fakeContainer // what inspect answers for, listed or not
	failing  map[string]int           // inspect answers HTTP 500 this many more times
	inspects map[string]int           // inspect requests, by container ID
}

func newFakeRuntime(t *testing.T) *fakeRuntime {
	t.Helper()
	origRoot, origProc := cgroupRoot, procPath
	cgroupRoot, procPath = t.TempDir(), t.TempDir()
	t.Cleanup(func() { cgroupRoot, procPath = origRoot, origProc })

	f := &fakeRuntime{
		t:        t,
		sock:     filepath.Join(t.TempDir(), "docker.sock"),
		known:    make(map[string]fakeContainer),
		failing:  make(map[string]int),
		inspects: make(map[string]int),
	}
	listener, err := net.Listen("unix", f.sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", f.list)
	mux.HandleFunc("/containers/{id}/json", f.inspect)
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return f
}

func (f *fakeRuntime) list(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var entries []string
	for _, c := range f.listed {
		entries = append(entries, fmt.Sprintf(`{"Id":%q,"Names":["/%s"],"State":"running"}`, c.id, c.name))
	}
	_, _ = fmt.Fprintf(w, "[%s]", strings.Join(entries, ","))
}

func (f *fakeRuntime) inspect(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	f.mu.Lock()
	f.inspects[id]++
	failing := f.failing[id] > 0
	if failing {
		f.failing[id]--
	}
	c, ok := f.known[id]
	f.mu.Unlock()
	switch {
	case failing:
		http.Error(w, "the runtime is busy", http.StatusInternalServerError)
	case !ok:
		http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
	default:
		_, _ = fmt.Fprintf(w, `{"Id":%q,"State":{"Pid":%d},"HostConfig":{"NetworkMode":%q}}`, c.id, c.pid, c.networkMode)
	}
}

// add makes a container's cgroup and first process, with its counters at
// zero, and lets inspect answer for it. A listed one is listed after those
// before it.
func (f *fakeRuntime) add(c fakeContainer, listed bool) {
	f.t.Helper()
	if err := os.MkdirAll(c.cgroupDir(), 0o755); err != nil {
		f.t.Fatal(err)
	}
	f.setCgroup(c, "/"+filepath.ToSlash(strings.TrimPrefix(c.cgroupDir(), cgroupRoot+"/")))
	f.setCounters(c, 0, 0, 0, 0, 0)
	f.know(c)
	if listed {
		f.mu.Lock()
		f.listed = append(f.listed, c)
		f.mu.Unlock()
	}
}

// know lets inspect answer for a container that has no cgroup or process.
func (f *fakeRuntime) know(c fakeContainer) {
	f.mu.Lock()
	f.known[c.id] = c
	f.mu.Unlock()
}

// setCgroup writes the cgroup path /proc/<pid>/cgroup names.
func (f *fakeRuntime) setCgroup(c fakeContainer, path string) {
	f.t.Helper()
	dir := filepath.Join(procPath, strconv.Itoa(c.pid))
	if err := os.MkdirAll(filepath.Join(dir, "net"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte("0::"+path+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// setCounters writes a container's cumulative counters: CPU time in
// microseconds, bytes read and written, bytes received and sent. The net/dev
// file is rewritten in place, so one linked to it reads the same.
func (f *fakeRuntime) setCounters(c fakeContainer, cpuUsec, read, written, rx, tx uint64) {
	f.t.Helper()
	files := map[string]string{
		filepath.Join(c.cgroupDir(), "cpu.stat"): fmt.Sprintf("usage_usec %d\nuser_usec 0\n", cpuUsec),
		filepath.Join(c.cgroupDir(), "io.stat"):  fmt.Sprintf("8:0 rbytes=%d wbytes=%d rios=1 wios=1\n", read, written),
		c.netDev():                               netDevContent(rx, tx),
	}
	for path, content := range files {
		if _, err := os.Stat(filepath.Dir(path)); err != nil {
			continue // a cgroup removed on purpose
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

// netDevContent is a /proc/<pid>/net/dev with these counters on eth0.
func netDevContent(rx, tx uint64) string {
	return "Inter-|   Receive                |  Transmit\n" +
		" face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed\n" +
		"    lo: 900 9 0 0 0 0 0 0 900 9 0 0 0 0 0 0\n" +
		fmt.Sprintf("  eth0: %d 1 0 0 0 0 0 0 %d 1 0 0 0 0 0 0\n", rx, tx)
}

// takeInspects returns the inspect requests since the last call, by ID.
func (f *fakeRuntime) takeInspects() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.inspects
	f.inspects = make(map[string]int)
	return got
}

// failInspect makes inspect answer HTTP 500 for a container n times.
func (f *fakeRuntime) failInspect(id string, n int) {
	f.mu.Lock()
	f.failing[id] = n
	f.mu.Unlock()
}

// byName returns a snapshot's containers by name, and their names in order.
func byName(stats []ContainerStats) (map[string]ContainerStats, string) {
	got := make(map[string]ContainerStats)
	var order []string
	for _, s := range stats {
		got[s.Name] = s
		order = append(order, s.Name)
	}
	return got, strings.Join(order, ",")
}

// TestContainerInAHostNetworkContainersNamespaceReportsNoTraffic: Docker
// reports a container started with --network container:<other> as
// "container:<id of other>", and under rootless Docker the host network is
// RootlessKit's namespace, not PID 1's, so a container in the namespace of
// one on the host's network read all its traffic as its own. The reference
// is followed through inspect, a few containers at most, and the answer kept
// with the rest of what inspect said, unless the runtime failed to give it.
func TestContainerInAHostNetworkContainersNamespaceReportsNoTraffic(t *testing.T) {
	rt := newFakeRuntime(t)
	id := func(n int) string { return fmt.Sprintf("%064x", n) }
	mode := func(n int) string { return "container:" + id(n) }

	host := fakeContainer{id: id(1), name: "host", networkMode: "host", pid: 101}
	joiner := fakeContainer{id: id(2), name: "joiner", networkMode: mode(1), pid: 102}
	second := fakeContainer{id: id(3), name: "second", networkMode: mode(2), pid: 103}
	bridged := fakeContainer{id: id(4), name: "bridged", networkMode: mode(90), pid: 104}
	orphan := fakeContainer{id: id(5), name: "orphan", networkMode: mode(91), pid: 105}
	self := fakeContainer{id: id(6), name: "self", networkMode: mode(6), pid: 106}
	flaky := fakeContainer{id: id(7), name: "flaky", networkMode: mode(92), pid: 107}
	far := fakeContainer{id: id(8), name: "far", networkMode: mode(93), pid: 108}
	listed := []fakeContainer{host, joiner, second, bridged, orphan, self, flaky, far}
	for _, c := range listed {
		rt.add(c, true)
	}
	// Known to inspect, not collected: a container on a bridge, one whose
	// inspect fails once before it says "host", and a chain of five more
	// references that ends on the host's network, one past the bound. 91 is
	// gone.
	rt.know(fakeContainer{id: id(90), networkMode: "bridge", pid: 190})
	rt.know(fakeContainer{id: id(92), networkMode: "host", pid: 192})
	rt.failInspect(id(92), 1)
	for n := 93; n < 97; n++ {
		rt.know(fakeContainer{id: id(n), networkMode: mode(n + 1), pid: 100 + n})
	}
	rt.know(fakeContainer{id: id(97), networkMode: "host", pid: 197})
	// The joiners are in the host container's namespace: the same net/dev
	// file. None is PID 1's.
	for _, c := range []fakeContainer{joiner, second} {
		if err := os.Remove(c.netDev()); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(host.netDev(), c.netDev()); err != nil {
			t.Fatal(err)
		}
	}
	pid1 := fakeContainer{pid: 1}
	if err := os.MkdirAll(filepath.Dir(pid1.netDev()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pid1.netDev(), []byte("Inter-|\n face |\n  eth0: 7 1 0 0 0 0 0 0 7 1 0 0 0 0 0 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cc := newContainerCollector(ContainersCollectorConfig{Enabled: true, SocketPath: rt.sock})
	cc.socket, cc.mode = rt.sock, containerModeSocket
	var sent uint64
	cycle := func() map[string]ContainerStats {
		t.Helper()
		sent += 1_000
		for _, c := range listed {
			rt.setCounters(c, 0, 0, 0, sent, sent)
		}
		cc.collect()
		got, _ := byName(cc.Latest())
		if len(got) != len(listed) {
			t.Fatalf("collected %+v, want %d containers", cc.Latest(), len(listed))
		}
		return got
	}
	check := func(when string, got map[string]ContainerStats, withTraffic ...string) {
		t.Helper()
		for _, c := range listed {
			s := got[c.name]
			if slices.Contains(withTraffic, c.name) {
				if s.NetRxBPS <= 0 || s.NetTxBPS <= 0 {
					t.Errorf("%s: %s read rx %v tx %v, want its traffic", when, c.name, s.NetRxBPS, s.NetTxBPS)
				}
			} else if s.NetRxBPS != 0 || s.NetTxBPS != 0 {
				t.Errorf("%s: %s, on the host's network, read rx %v tx %v, want none", when, c.name, s.NetRxBPS, s.NetTxBPS)
			}
		}
	}

	cycle()
	want := map[string]int{
		id(1): 3, id(2): 2, id(3): 1, // each once, host also for both joiners, joiner for second
		id(4): 1, id(90): 1, // bridged, and the bridge container it names
		id(5): 1, id(91): 1, // orphan, and the 404 for the container gone
		id(6): 1,            // self: a reference to itself is a cycle, not asked again
		id(7): 1, id(92): 1, // flaky, and the container that failed to answer
		id(8): 1, id(93): 1, id(94): 1, id(95): 1, id(96): 1, // far and four references; 97 is past the bound
	}
	if got := rt.takeInspects(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the first cycle inspected\n%v\nwant\n%v", got, want)
	}

	check("the second cycle", cycle(), "bridged", "orphan", "self", "far")
	// flaky's network was not known in the first cycle: it is inspected
	// again, found on the host's network, and kept so.
	if got, want := rt.takeInspects(), map[string]int{id(7): 1, id(92): 1}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the second cycle inspected %v, want %v: flaky and the container it names again", got, want)
	}
	check("the third cycle", cycle(), "bridged", "orphan", "self", "far")
	if got := rt.takeInspects(); len(got) != 0 {
		t.Errorf("the third cycle inspected %v, want nothing", got)
	}
	for _, c := range []fakeContainer{host, joiner, second, flaky} {
		if _, ok := cc.prevNet[c.id]; ok {
			t.Errorf("%s, on the host's network, kept a network baseline", c.name)
		}
	}
}
