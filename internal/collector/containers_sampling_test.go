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
	"sync/atomic"
	"testing"
	"time"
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
	listings int
	// inspectHangs: inspect does not answer until the client gives up
	inspectHangs bool
	listFail     string           // "": the list is answered; "500"; "hang": no answer until the client gives up
	hold         chan struct{}    // set: the next listing waits until it is closed
	onList       func()           // set: runs in each listing before it is answered
	entered      chan struct{}    // a held listing has begun
	events       http.HandlerFunc // set before the first request: answers /events
	stopped      chan struct{}    // closed by stop: nothing waits any more
	stopOnce     sync.Once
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
		entered:  make(chan struct{}, 1),
		stopped:  make(chan struct{}),
	}
	listener, err := net.Listen("unix", f.sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", f.list)
	mux.HandleFunc("/containers/{id}/json", f.inspect)
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		if f.events == nil {
			http.NotFound(w, r)
			return
		}
		f.events(w, r)
	})
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	t.Cleanup(f.stop) // runs first
	return f
}

// stop ends every wait of a held or hanging listing.
func (f *fakeRuntime) stop() {
	f.stopOnce.Do(func() { close(f.stopped) })
}

func (f *fakeRuntime) list(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.listings++
	fail, hold, onList := f.listFail, f.hold, f.onList
	f.hold = nil
	var entries []string
	for _, c := range f.listed {
		entries = append(entries, fmt.Sprintf(`{"Id":%q,"Names":["/%s"],"State":"running"}`, c.id, c.name))
	}
	f.mu.Unlock()

	if hold != nil {
		f.entered <- struct{}{}
		select {
		case <-hold:
		case <-f.stopped:
		case <-r.Context().Done():
		}
	}
	if onList != nil {
		onList()
	}
	switch fail {
	case "500":
		http.Error(w, "the runtime is busy", http.StatusInternalServerError)
	case "hang":
		select {
		case <-r.Context().Done(): // the client gave up
		case <-f.stopped:
		}
	default:
		_, _ = fmt.Fprintf(w, "[%s]", strings.Join(entries, ","))
	}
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
	hangs := f.inspectHangs
	f.mu.Unlock()
	if hangs {
		select {
		case <-r.Context().Done():
		case <-f.stopped:
		}
		return
	}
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

func (f *fakeRuntime) setListing(fail string) {
	f.mu.Lock()
	f.listFail = fail
	f.mu.Unlock()
}

func (f *fakeRuntime) setListed(cs ...fakeContainer) {
	f.mu.Lock()
	f.listed = cs
	f.mu.Unlock()
}

// holdNextListing makes the next listing wait until release is called.
func (f *fakeRuntime) holdNextListing() (release func()) {
	hold := make(chan struct{})
	f.mu.Lock()
	f.hold = hold
	f.mu.Unlock()
	return func() { close(hold) }
}

// takeInspects returns the inspect requests since the last call, by ID.
func (f *fakeRuntime) takeInspects() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.inspects
	f.inspects = make(map[string]int)
	return got
}

func (f *fakeRuntime) listingCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listings
}

// collector returns a socket-mode collector on the runtime whose clock is
// clock seconds. Its HTTP timeout is a minute, so that only a listing told to
// hang meets it.
func (f *fakeRuntime) collector(clock *atomic.Int64, filter ...string) *tickedCollector {
	cc := ticked(newContainerCollector(ContainersCollectorConfig{Enabled: true, SocketPath: f.sock, Containers: filter, Interval: time.Minute}))
	cc.socket, cc.mode = f.sock, containerModeSocket
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cc.now = func() time.Time { return base.Add(time.Duration(clock.Load()) * time.Second) }
	return cc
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

// TestContainerRatesWhateverTheRuntimeDoes: every tick reads the counters
// itself, so each sample has the rate of its own second, whether the listing it
// asked for came at once, late, ticks later or not at all.
func TestContainerRatesWhateverTheRuntimeDoes(t *testing.T) {
	rt := newFakeRuntime(t)
	web := fakeContainer{id: strings.Repeat("a1", 32), name: "web", networkMode: "bridge", pid: 4101}
	rt.add(web, true)
	var clock atomic.Int64
	cc := rt.collector(&clock)
	cc.disc.cfg.Interval = 250 * time.Millisecond // a tick waits 50 ms for a listing
	stop := cc.discover()
	defer func() { rt.stop(); stop() }()

	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var tx uint64
	tick := func(second int, sent uint64) {
		t.Helper()
		tx += sent
		rt.setCounters(web, 0, 0, 0, 0, tx)
		now := base.Add(time.Duration(second) * time.Second)
		cc.Prepare(now)
		got := cc.Collect(now, 1)
		if len(got) != 1 {
			t.Fatalf("second %d: %+v", second, got)
		}
		if second > 0 && got[0].NetTxBPS != float64(sent) {
			t.Errorf("second %d read %v B/s, want its own %d", second, got[0].NetTxBPS, sent)
		}
	}
	growth := []uint64{0, 300_000, 1_000, 4_000_000, 15_000, 92_000, 2_600_000, 0, 53_000, 5_000_000}
	for s, g := range growth[:3] {
		tick(s, g)
		cc.idle()
	}
	release := rt.holdNextListing()
	tick(3, growth[3])
	<-rt.entered
	before := rt.listingCount()
	tick(4, growth[4])
	tick(5, growth[5])
	if n := rt.listingCount(); n != before {
		t.Errorf("%d listings asked for while one ran", n-before)
	}
	release()
	cc.idle()
	rt.setListing("500")
	tick(6, growth[6])
	cc.idle()
	rt.setListing("")
	for s, g := range growth[7:] {
		tick(7+s, g)
		cc.idle()
	}
}

// TestContainersOfTheLastListingStayWhileItFails: rootless Podman's API can
// take longer than the timeout to list containers (during `podman exec`), and
// every container dropped out of that sample, its rate baselines with it. A
// cycle whose listing fails now collects the containers of the last listing
// that worked, under the same filter and cut, from their cgroups and
// processes, without another request to the runtime; one whose cgroup is
// gone has stopped, and drops out instead of reading zero.
func TestContainersOfTheLastListingStayWhileItFails(t *testing.T) {
	logs := captureLog(t)
	origMax := maxContainers
	maxContainers = 3
	defer func() { maxContainers = origMax }()

	rt := newFakeRuntime(t)
	web := fakeContainer{id: strings.Repeat("c1", 32), name: "web", networkMode: "bridge", pid: 4301}
	db := fakeContainer{id: strings.Repeat("c2", 32), name: "db", networkMode: "bridge", pid: 4302}
	gone := fakeContainer{id: strings.Repeat("c3", 32), name: "gone", networkMode: "bridge", pid: 4303}
	zz := fakeContainer{id: strings.Repeat("c4", 32), name: "zz", networkMode: "bridge", pid: 4304}       // past the cut
	other := fakeContainer{id: strings.Repeat("c5", 32), name: "other", networkMode: "bridge", pid: 4305} // filtered out
	all := []fakeContainer{web, db, gone, zz, other}
	for _, c := range all {
		rt.add(c, true)
	}

	var clock atomic.Int64
	cc := rt.collector(&clock, "web", "db", "gone", "zz")
	var cpu, tx uint64
	// cycle has every container use cpuPct of a core and send txBPS for a
	// second, then collects.
	cycle := func(cpuPct, txBPS uint64) map[string]ContainerStats {
		t.Helper()
		clock.Add(1)
		cpu += cpuPct * 10_000
		tx += txBPS
		for _, c := range all {
			rt.setCounters(c, cpu, 0, tx, 0, tx)
		}
		cc.collect()
		got, _ := byName(cc.Latest())
		return got
	}
	// expect checks the containers collected, in order, their CPU and the
	// network rate of each.
	expect := func(what string, got map[string]ContainerStats, order string, cpuPct float64, txBPS map[string]float64) {
		t.Helper()
		if _, names := byName(cc.Latest()); names != order {
			t.Fatalf("%s: collected %s, want %s", what, names, order)
		}
		for name, s := range got {
			if s.CPUPct != cpuPct || s.NetTxBPS != txBPS[name] {
				t.Errorf("%s: %s read %v%% and %v B/s, want %v%% and %v B/s", what, name, s.CPUPct, s.NetTxBPS, cpuPct, txBPS[name])
			}
		}
	}
	logged := 0
	since := func() []string {
		var lines []string
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			if strings.Contains(line, "[containers]") {
				lines = append(lines, line)
			}
		}
		defer func() { logged = len(lines) }()
		return lines[logged:]
	}

	cycle(5, 1_000) // the baseline
	if got := rt.takeInspects(); len(got) != 3 || got[web.id]+got[db.id]+got[gone.id] != 3 {
		t.Fatalf("the first cycle inspected %v, want web, db and gone once", got)
	}
	if lines := strings.Join(since(), "\n"); !strings.Contains(lines, "4 containers found; monitoring 3") {
		t.Fatalf("the first cycle logged %q, want the cut", lines)
	}
	expect("a cycle that listed", cycle(10, 2_000), "db,gone,web", 10,
		map[string]float64{"db": 2_000, "gone": 2_000, "web": 2_000})

	// The runtime fails. gone stops meanwhile, and db's first process
	// leaves its cgroup: the PID inspect gave is no longer its own, and with
	// no PID db reports no network I/O.
	rt.setListing("500")
	if err := os.RemoveAll(gone.cgroupDir()); err != nil {
		t.Fatal(err)
	}
	rt.setCgroup(db, "/system.slice/elsewhere.scope")
	expect("a cycle whose listing failed", cycle(20, 4_000), "db,web", 20, map[string]float64{"web": 4_000})
	if lines := since(); len(lines) != 1 || !strings.Contains(lines[0], "listing containers: HTTP 500") {
		t.Errorf("the failed listing logged %q, want one line", lines)
	}
	if _, ok := cc.prevCPU[gone.id]; ok {
		t.Error("the stopped container kept its baseline")
	}
	expect("a second cycle whose listing failed", cycle(30, 8_000), "db,web", 30, map[string]float64{"web": 8_000})
	if lines := since(); len(lines) != 0 {
		t.Errorf("the second failed listing logged %q, want nothing", lines)
	}

	// No answer at all, past the client's timeout (shortened for the test).
	rt.setListing("hang")
	cc.disc.client.Timeout = 200 * time.Millisecond
	expect("a cycle whose listing timed out", cycle(40, 16_000), "db,web", 40, map[string]float64{"web": 16_000})
	cc.disc.client.Timeout = time.Minute
	if lines := since(); len(lines) != 1 || !strings.Contains(lines[0], "Client.Timeout exceeded") {
		t.Errorf("the timed-out listing logged %q, want one line", lines)
	}
	if got := rt.takeInspects(); len(got) != 0 {
		t.Errorf("cycles whose listing failed inspected %v, want nothing asked of the runtime", got)
	}

	// The runtime answers again, without the container that stopped; db is
	// inspected again for its PID, and zz is within the cut.
	rt.setListing("")
	rt.setListed(web, db, zz, other)
	rt.setCgroup(db, "/system.slice/docker-"+db.id+".scope")
	got := cycle(50, 32_000)
	if _, names := byName(cc.Latest()); names != "web,db,zz" {
		t.Fatalf("the cycle that listed again collected %s, want web,db,zz", names)
	}
	if got["web"].CPUPct != 50 || got["web"].NetTxBPS != 32_000 || got["db"].CPUPct != 50 || got["db"].NetTxBPS != 0 || got["zz"].CPUPct != 0 {
		t.Errorf("the cycle that listed again read %+v; want web 50%% and 32000 B/s, db 50%% and no network baseline yet, zz no baseline", got)
	}
	if got := rt.takeInspects(); len(got) != 1 || got[zz.id] != 1 {
		t.Errorf("the cycle that listed again inspected %v, want zz once: db's process is its own again", got)
	}
	lines := strings.Join(since(), "\n")
	for _, want := range []string{"listing containers again", "monitoring all of them again"} {
		if strings.Count(lines, want) != 1 {
			t.Errorf("listing again logged %q, want %q once", lines, want)
		}
	}
	expect("the cycle after", cycle(60, 64_000), "web,db,zz", 60,
		map[string]float64{"web": 64_000, "db": 64_000, "zz": 64_000})
}

// TestFirstFailedContainerListingCollectsNothing: with no listing that
// worked before, there is nothing to collect again.
func TestFirstFailedContainerListingCollectsNothing(t *testing.T) {
	rt := newFakeRuntime(t)
	web := fakeContainer{id: strings.Repeat("d1", 32), name: "web", networkMode: "bridge", pid: 4401}
	rt.add(web, true)
	rt.setListing("500")
	var clock atomic.Int64
	cc := rt.collector(&clock)
	cc.collect()
	if got := cc.Latest(); len(got) != 0 {
		t.Fatalf("a first listing that failed collected %+v", got)
	}
	if got := rt.takeInspects(); len(got) != 0 {
		t.Fatalf("a first listing that failed inspected %v", got)
	}
	rt.setListing("")
	cc.collect()
	if got := cc.Latest(); len(got) != 1 || got[0].Name != "web" {
		t.Fatalf("listing again collected %+v", got)
	}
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

	var clock atomic.Int64
	cc := rt.collector(&clock)
	var sent uint64
	cycle := func() map[string]ContainerStats {
		t.Helper()
		clock.Add(1)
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
				if s.NetRxBPS != 1_000 || s.NetTxBPS != 1_000 {
					t.Errorf("%s: %s read rx %v tx %v, want 1000 each", when, c.name, s.NetRxBPS, s.NetTxBPS)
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

// TestWaitingForAListingMovesNoRate: a tick reads the containers it knows before
// it waits for a listing, so the wait adds nothing to their rates, and the
// sample still has what that listing changed.
func TestWaitingForAListingMovesNoRate(t *testing.T) {
	rt := newFakeRuntime(t)
	web := fakeContainer{id: strings.Repeat("c1", 32), name: "web", networkMode: "bridge", pid: 4701}
	job := fakeContainer{id: strings.Repeat("c2", 32), name: "job", networkMode: "bridge", pid: 4702}
	rt.add(web, true)
	rt.add(job, false)
	var clock atomic.Int64
	cc := rt.collector(&clock)
	cc.collect()
	stop := cc.discover()
	defer func() { rt.stop(); stop() }()

	// The listing of this tick names web by another name, and job. It ends
	// once the tick waits for it, and web has sent more by then.
	renamed := web
	renamed.name = "www"
	rt.setListed(renamed, job)
	rt.setCounters(web, 0, 0, 0, 0, 1_000)
	release := rt.holdNextListing()
	clock.Add(1)
	cc.Prepare(cc.now())
	<-rt.entered
	go func() {
		defer release()
		for waits := false; !waits; time.Sleep(time.Millisecond) {
			cc.disc.mu.Lock()
			waits = cc.disc.awaited
			cc.disc.mu.Unlock()
		}
		rt.setCounters(web, 0, 0, 0, 0, 1_300)
	}()
	listing := cc.listing
	got := cc.Collect(cc.now(), 1)
	if len(got) == 0 || got[0].NetTxBPS != 1_000 {
		t.Errorf("the tick that waited read %+v, want the 1000 B/s of its own second", got)
	}
	if _, names := byName(got); cc.listing != listing && names != "www,job" {
		t.Errorf("the sample has %q, want the containers of the listing it waited for, www,job", names)
	}
	cc.idle()

	rt.setCounters(web, 0, 0, 0, 0, 2_000)
	clock.Add(1)
	if got := cc.Collect(cc.now(), 1); len(got) != 2 || got[0].NetTxBPS != 1_000 {
		t.Errorf("the tick after read %+v, want 1000 B/s again", got)
	}
}

// TestHungRuntimeHoldsUpOneTick: a tick waits briefly for the listing it asked
// for, and the ticks after it not at all, however long the runtime hangs.
func TestHungRuntimeHoldsUpOneTick(t *testing.T) {
	rt := newFakeRuntime(t)
	web := fakeContainer{id: strings.Repeat("f1", 32), name: "web", networkMode: "bridge", pid: 4601}
	rt.add(web, true)
	var clock atomic.Int64
	cc := rt.collector(&clock)
	cc.collect()
	stop := cc.discover()
	defer func() { rt.stop(); stop() }()
	rt.holdNextListing()

	tick := func() time.Duration {
		clock.Add(1)
		began := time.Now()
		cc.Prepare(cc.now())
		if got := cc.Collect(cc.now(), 1); len(got) != 1 {
			t.Fatalf("collected %+v while the runtime hangs", got)
		}
		return time.Since(began)
	}
	most := statfsWait(cc.disc.cfg.Interval)
	if d := tick(); d < most {
		t.Errorf("the tick that asked waited %v, want %v", d, most)
	}
	began := time.Now()
	for range 20 {
		tick()
	}
	if d := time.Since(began); d >= 20*most {
		t.Errorf("20 ticks while the runtime hangs took %v: each waited", d)
	}
}

// TestSilentRuntimeIsAskedOnce: once inspect is not answered, the containers
// left are not asked about in turn, each until the timeout.
func TestSilentRuntimeIsAskedOnce(t *testing.T) {
	rt := newFakeRuntime(t)
	for n := range 5 {
		rt.add(fakeContainer{id: fmt.Sprintf("%064x", n+1), name: fmt.Sprintf("c%d", n), networkMode: "bridge", pid: 4700 + n}, true)
	}
	var clock atomic.Int64
	cc := rt.collector(&clock)
	cc.disc.client.Timeout = 100 * time.Millisecond
	rt.mu.Lock()
	rt.inspectHangs = true
	rt.mu.Unlock()
	cc.collect()
	if got := rt.takeInspects(); len(got) != 1 {
		t.Errorf("%d containers were asked about, want one", len(got))
	}
	if got := cc.Latest(); len(got) != 5 {
		t.Errorf("collected %+v, want all five from their cgroups", got)
	}
	rt.mu.Lock()
	rt.inspectHangs = false
	rt.mu.Unlock()
	cc.disc.client.Timeout = time.Minute
	clock.Add(1)
	cc.collect()
	if got := rt.takeInspects(); len(got) != 5 {
		t.Errorf("%d containers were asked about once the runtime answered, want five", len(got))
	}
}
