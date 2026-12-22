package collector

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// eventRuntime is a fakeRuntime with an event stream the test drives.
type eventRuntime struct {
	*fakeRuntime
	send   chan struct{} // one event for each
	end    chan struct{} // ends the open stream
	status atomic.Int64  // what /events answers
	opens  atomic.Int64
}

func newEventRuntime(t *testing.T) *eventRuntime {
	rt := &eventRuntime{fakeRuntime: newFakeRuntime(t), send: make(chan struct{}), end: make(chan struct{})}
	rt.status.Store(http.StatusOK)
	rt.events = func(w http.ResponseWriter, r *http.Request) {
		rt.opens.Add(1)
		if f := r.URL.Query().Get("filters"); !strings.Contains(f, `"die"`) || !strings.Contains(f, `"container"`) {
			t.Errorf("events asked for with the filter %q", f)
		}
		w.WriteHeader(int(rt.status.Load()))
		w.(http.Flusher).Flush()
		if rt.status.Load() != http.StatusOK {
			return
		}
		for {
			select {
			case <-rt.send:
				_, _ = fmt.Fprintln(w, `{"Type":"container","Action":"start"}`)
				w.(http.Flusher).Flush()
			case <-rt.end:
				return
			case <-r.Context().Done():
				return
			}
		}
	}
	return rt
}

// follow has cc follow the events until the test ends.
func (rt *eventRuntime) follow(cc *tickedCollector) {
	rt.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cc.disc.events = &containerEvents{client: &http.Client{Transport: cc.disc.transport(eventsAnswerTimeout)}}
	done := make(chan struct{})
	go func() { defer close(done); cc.disc.events.run(ctx) }()
	rt.t.Cleanup(func() { cancel(); <-done })
}

func (rt *eventRuntime) until(what string, ok func() bool) {
	rt.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			rt.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// state returns whether the stream is open, and the listings due.
func (e *containerEvents) state() (open bool, due int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.open, e.due
}

func (rt *eventRuntime) event(cc *tickedCollector) {
	rt.t.Helper()
	rt.send <- struct{}{}
	rt.until("the event to be read", func() bool { _, due := cc.disc.events.state(); return due == 2 })
}

// TestContainersAreListedWhenTheyChange: with the event stream open and quiet
// Kula asks the runtime for nothing and still reads every container each
// cycle; it lists when an event comes, when a container leaves its cgroup,
// when the last listing is old, and every cycle while the stream is closed.
func TestContainersAreListedWhenTheyChange(t *testing.T) {
	rt := newEventRuntime(t)
	web := fakeContainer{id: strings.Repeat("a1", 32), name: "web", networkMode: "bridge", pid: 5101}
	db := fakeContainer{id: strings.Repeat("a2", 32), name: "db", networkMode: "bridge", pid: 5102}
	rt.add(web, true)
	rt.add(db, true)

	var clock atomic.Int64
	cc := rt.collector(&clock)
	var tx uint64
	all := []fakeContainer{web, db}
	// cycle collects after a second in which each container sent 1000 bytes,
	// and requires so many listings of it, and these containers at that rate.
	cycle := func(what string, listings int, want string) {
		t.Helper()
		clock.Add(1)
		tx += 1_000
		for _, c := range all {
			rt.setCounters(c, 0, 0, 0, 0, tx)
		}
		before := rt.listingCount()
		cc.collect()
		if n := rt.listingCount() - before; n != listings {
			t.Fatalf("%s: %d listings, want %d", what, n, listings)
		}
		got, names := byName(cc.Latest())
		if names != want {
			t.Fatalf("%s: collected %s, want %s", what, names, want)
		}
		if clock.Load() > 1 && got["web"].NetTxBPS != 1_000 {
			t.Errorf("%s: web read %v B/s, want 1000", what, got["web"].NetTxBPS)
		}
	}

	cycle("before the stream", 1, "web,db")
	cycle("before the stream", 1, "web,db")
	rt.follow(cc)
	rt.until("the stream to open", func() bool { open, _ := cc.disc.events.state(); return open })
	cycle("the stream opened", 1, "web,db")
	cycle("the cycle after", 1, "web,db")
	rt.takeInspects()
	for range 20 {
		cycle("a quiet stream", 0, "web,db")
	}

	// A container starts: listed in this cycle and the next.
	cron := fakeContainer{id: strings.Repeat("a3", 32), name: "cron", networkMode: "bridge", pid: 5103}
	rt.add(cron, true)
	all = append(all, cron)
	cycle("a start no event told of yet", 0, "web,db")
	rt.event(cc)
	cycle("an event", 1, "web,db,cron")
	cycle("the cycle after an event", 1, "web,db,cron")
	cycle("quiet again", 0, "web,db,cron")

	// The listing fails: it stays due.
	rt.event(cc)
	rt.setListing("500")
	cycle("a listing that failed", 1, "web,db,cron")
	cycle("a listing that failed again", 1, "web,db,cron")
	rt.setListing("")
	cycle("listing again", 1, "web,db,cron")
	cycle("the second listing of the event", 1, "web,db,cron")
	cycle("quiet again", 0, "web,db,cron")

	// One stops and no event comes.
	rt.setListed(web, cron)
	if err := os.RemoveAll(db.cgroupDir()); err != nil {
		t.Fatal(err)
	}
	cycle("a container that left its cgroup", 1, "web,cron")
	cycle("quiet again", 0, "web,cron")

	// One restarts and no event comes: another process, the same cgroup.
	cron.pid = 5104
	rt.setCgroup(fakeContainer{pid: 5103}, "/system.slice/elsewhere.scope")
	rt.setCgroup(cron, "/system.slice/docker-"+cron.id+".scope")
	rt.know(cron)
	all = []fakeContainer{web, db, cron}
	cycle("a container that restarted", 1, "web,cron")
	cycle("quiet again", 0, "web,cron")
	if pid := cc.disc.asked[cron.id].pid; pid != 5104 {
		t.Errorf("after a restart cron is read through process %d, want 5104", pid)
	}

	// The last listing gets old.
	clock.Add(int64(containerListEvery/time.Second) - 3)
	rt.setCounters(web, 0, 0, 0, 0, tx+uint64(containerListEvery/time.Second-3)*1_000)
	tx += uint64(containerListEvery/time.Second-3) * 1_000
	cycle("a listing almost old", 0, "web,cron")
	rt.setListing("500")
	cycle("an old listing", 1, "web,cron")
	cycle("still old, since the new one failed", 1, "web,cron")
	rt.setListing("")
	cycle("a new listing", 1, "web,cron")
	cycle("quiet again", 0, "web,cron")

	// The stream ends: every cycle lists until it is open again.
	rt.status.Store(http.StatusForbidden)
	logs := captureLog(t)
	rt.end <- struct{}{}
	rt.until("the stream to close", func() bool { open, _ := cc.disc.events.state(); return !open })
	for range 5 {
		cycle("no stream", 1, "web,cron")
	}
	opens := rt.opens.Load()
	rt.until("two refused streams", func() bool { return rt.opens.Load() >= opens+2 })
	if n := strings.Count(logs.String(), "HTTP 403"); n != 1 {
		t.Errorf("the refused streams were logged %d times, want once:\n%s", n, logs)
	}
	if got := rt.takeInspects(); len(got) != 1 || got[cron.id] != 2 {
		t.Errorf("inspected %v since the start, want cron once for each of its processes", got)
	}
}

// TestStartFollowsTheRuntimesEvents: Start asks for the first listing at once,
// not at a tick, and opens the event stream, without which every tick lists.
// Ticks no closer than a listing stands list each time, and need no stream.
func TestStartFollowsTheRuntimesEvents(t *testing.T) {
	for interval, follows := range map[time.Duration]bool{time.Second: true, containerListEvery: false} {
		t.Run(interval.String(), func(t *testing.T) {
			rt := newEventRuntime(t)
			rt.add(fakeContainer{id: strings.Repeat("a1", 32), name: "web", networkMode: "bridge", pid: 5101}, true)
			cc := newContainerCollector(ContainersCollectorConfig{Enabled: true, SocketPath: rt.sock, Interval: interval})
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			cc.Start(ctx)
			rt.until("the first listing", func() bool { return cc.disc.listedSince(0) })
			if list, _ := cc.disc.containers(); len(list) != 1 || list[0].name != "web" {
				t.Errorf("listed %+v, want web", list)
			}
			if got := cc.disc.events != nil; got != follows {
				t.Fatalf("follows the runtime's events: %v, want %v", got, follows)
			}
			if follows {
				rt.until("the stream to open", func() bool { open, _ := cc.disc.events.state(); return open })
			}
		})
	}
}

// TestUnresolvedContainersAreInspectedEverLessOften: where no container's
// process or cgroup can be seen, inspect was asked for each with every sample.
func TestUnresolvedContainersAreInspectedEverLessOften(t *testing.T) {
	rt := newFakeRuntime(t)
	web := fakeContainer{id: strings.Repeat("b1", 32), name: "web", networkMode: "bridge", pid: 5201}
	rt.add(web, true)
	if err := os.RemoveAll(web.cgroupDir()); err != nil {
		t.Fatal(err)
	}
	rt.setCgroup(web, "/../docker-"+web.id+".scope")
	var clock atomic.Int64
	cc := rt.collector(&clock)
	var at []int64
	for range 300 {
		clock.Add(1)
		cc.collect()
		if len(rt.takeInspects()) > 0 {
			at = append(at, clock.Load())
		}
		if got := cc.Latest(); len(got) != 1 || got[0].Name != "web" {
			t.Fatalf("collected %+v", got)
		}
	}
	if got, want := fmt.Sprint(at), "[1 2 3 5 9 17 33 65 125 185 245]"; got != want {
		t.Errorf("inspected at %s, want %s", got, want)
	}
	if !strings.Contains(cc.cgroupErr, cgroupNamespaceHint) {
		t.Error("the cgroup outside Kula's namespace was forgotten between two inspects")
	}
}

// TestEventStreamThatEndsAtOnce is logged once, and Kula lists every tick.
func TestEventStreamThatEndsAtOnce(t *testing.T) {
	logs := captureLog(t)
	rt := newEventRuntime(t)
	rt.events = func(w http.ResponseWriter, _ *http.Request) { rt.opens.Add(1); w.WriteHeader(http.StatusOK) }
	var clock atomic.Int64
	cc := rt.collector(&clock)
	rt.follow(cc)
	rt.until("two streams", func() bool { return rt.opens.Load() >= 2 })
	rt.until("the second to end", func() bool { open, _ := cc.disc.events.state(); return !open })
	for range 3 {
		clock.Add(1)
		before := rt.listingCount()
		cc.collect()
		if n := rt.listingCount() - before; n != 1 {
			t.Fatalf("%d listings in a tick without a stream, want 1", n)
		}
	}
	if n := strings.Count(logs.String(), "the stream ended at once"); n != 1 {
		t.Errorf("logged %d times, want once:\n%s", n, logs)
	}
}
