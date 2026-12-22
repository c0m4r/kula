package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// containerDiscovery keeps the list of running containers in a goroutine of
// its own: which there are, by what name, and each one's first process. The
// sampling tick asks for a new list when one is due, and reads the last.
type containerDiscovery struct {
	cfg    ContainersCollectorConfig
	socket string
	client *http.Client
	events *containerEvents // nil: a listing is due every tick
	wake   chan time.Time   // a request, with the tick that made it

	mu       sync.Mutex
	list     []listedContainer
	listing  int           // counts the listings that worked: which one list is of
	listedAt time.Time     // the tick that asked for list
	retry    time.Time     // when to ask again about a container inspect did not settle; zero: none
	running  chan struct{} // while a listing runs: closed when it ends
	awaited  bool          // a tick has waited for the one that runs

	// The rest belongs to the goroutine.
	asked     map[string]inspectAnswer // what inspect said, by container ID
	lastCount int                      // previous container count; log only on change
	listErr   string                   // last listing failure logged, "" when listing works
	badIDs    int                      // containers last skipped for an ID that is not one
	overCap   int                      // containers last left out past maxContainers
}

// inspectAnswer is what inspect said of a container. A settled one is kept
// while the process is the container's; another is asked for again at retry.
type inspectAnswer struct {
	containerProc
	settled bool
	retry   time.Time
	wait    time.Duration
}

func (d *containerDiscovery) init(cfg ContainersCollectorConfig, socket string) {
	timeout := tickInterval(cfg.Interval)
	d.cfg, d.socket, d.lastCount = cfg, socket, -1
	d.wake = make(chan time.Time, 1)
	d.asked = make(map[string]inspectAnswer)
	d.client = &http.Client{Timeout: timeout, Transport: d.transport(timeout)}
}

func (d *containerDiscovery) transport(timeout time.Duration) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: timeout}).DialContext(ctx, "unix", d.socket)
		},
		ResponseHeaderTimeout: timeout,
	}
}

// Start runs the discovery and the event stream until ctx ends, and asks for
// the first listing.
func (cc *containerCollector) Start(ctx context.Context) {
	if cc.mode != containerModeSocket {
		return
	}
	d := &cc.disc
	if tickInterval(d.cfg.Interval) < containerListEvery {
		d.events = &containerEvents{client: &http.Client{Transport: d.transport(eventsAnswerTimeout)}}
		go d.events.run(ctx)
	}
	go d.run(ctx)
	d.request(time.Now())
}

func (d *containerDiscovery) run(ctx context.Context) {
	for {
		select {
		case now := <-d.wake:
			d.refresh(now)
		case <-ctx.Done():
			return
		}
	}
}

// due reports whether the containers have to be listed at this tick: always,
// unless the event stream is open. Then the last listing stands until an event
// comes, it is old, or inspect is to be asked again. A listing that fails
// leaves what made it due as it was.
func (d *containerDiscovery) due(now time.Time) bool {
	if !d.events.quiet() {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.listedAt.IsZero() || now.Sub(d.listedAt) >= containerListEvery || !d.retry.IsZero() && !now.Before(d.retry)
}

// request asks for a listing. One that still runs is not asked for again:
// requests do not queue behind a slow runtime. It reports whether it asked.
func (d *containerDiscovery) request(now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running != nil {
		return false
	}
	d.running, d.awaited = make(chan struct{}), false
	d.wake <- now // never blocks: running admits one
	return true
}

// wait waits briefly for a listing that runs, one tick only for each: a
// runtime that hangs does not hold up every sample.
func (d *containerDiscovery) wait() {
	d.mu.Lock()
	running, awaited := d.running, d.awaited
	d.awaited = true
	d.mu.Unlock()
	if running == nil || awaited {
		return
	}
	timer := time.NewTimer(statfsWait(d.cfg.Interval))
	defer timer.Stop()
	select {
	case <-running:
	case <-timer.C:
	}
}

// containers returns the last list, and which listing it is of.
func (d *containerDiscovery) containers() (list []listedContainer, listing int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.list, d.listing
}

// listedSince reports whether there is a newer list than that of listing.
func (d *containerDiscovery) listedSince(listing int) bool {
	_, last := d.containers()
	return last != listing
}

// refresh lists the containers for the tick at now and publishes them. When
// the runtime does not answer, the last list stands: its containers are read
// as before, and one that stopped is missed by its cgroup.
func (d *containerDiscovery) refresh(now time.Time) {
	due := d.events.begin()
	list, err := d.listContainers()
	d.events.done(due, err == nil)
	var retry time.Time
	if err != nil {
		d.reportList(err.Error())
	} else {
		d.reportList("")
		retry = d.inspectAll(list, now)
	}
	d.mu.Lock()
	if err == nil {
		d.list, d.listedAt, d.retry = list, now, retry
		d.listing++
	}
	close(d.running)
	d.running = nil
	d.mu.Unlock()
}

// inspectRetryMin and inspectRetryMax bound the wait before inspect is asked
// again about a container its answer did not settle. The first retry comes
// with the next tick.
const (
	inspectRetryMin = time.Second / 2
	inspectRetryMax = time.Minute
)

// inspectAll fills in what inspect says of the containers listed, and returns
// when to ask again. Inspect is a round trip for each (more for one in
// another's network namespace, see onHostNetwork), so an answer is kept while
// the process it named is still the container's; the network mode is fixed
// when a container is created.
//
// An answer that settles nothing is asked for again ever less often: where Kula
// cannot see the container's process or cgroup (a Kula in a container with
// namespaces of its own, a host on cgroup v1) the next is no better. Once the
// runtime does not answer at all, the containers left are not asked about, or
// each would wait for the timeout before any of them is collected.
func (d *containerDiscovery) inspectAll(list []listedContainer, now time.Time) (retry time.Time) {
	kept := make(map[string]inspectAnswer, len(list))
	silent := false
	for i := range list {
		id := list[i].id
		a, asked := d.asked[id]
		if asked && a.settled && cgroupDirFromPid(a.pid, id) == "" {
			a, asked = inspectAnswer{}, false // the container restarted
		}
		if !asked || !a.settled && !now.Before(a.retry) {
			var proc containerProc
			final := false
			if !silent {
				proc, final, silent = d.inspect(id)
			}
			a = inspectAnswer{
				containerProc: proc,
				settled:       final && cgroupDirFromPid(proc.pid, id) != "",
				wait:          min(max(2*a.wait, inspectRetryMin), inspectRetryMax),
			}
			a.retry = now.Add(a.wait)
		}
		if !a.settled && (retry.IsZero() || a.retry.Before(retry)) {
			retry = a.retry
		}
		list[i].containerProc, list[i].settled = a.containerProc, a.settled
		kept[id] = a
	}
	d.asked = kept
	return retry
}

// reportList logs a failure to list containers when it changes, and the
// recovery once, so a socket that stops answering is reported but not every
// time. msg "" means the list was read.
func (d *containerDiscovery) reportList(msg string) {
	if msg == d.listErr {
		return
	}
	if msg != "" {
		log.Printf("[containers] %s", msg)
	} else {
		log.Printf("[containers] listing containers again")
	}
	d.listErr = msg
}

// listContainers asks the runtime for its containers and returns those Kula
// collects: running, under a full container ID, matching the filter, within
// the cap.
func (d *containerDiscovery) listContainers() ([]listedContainer, error) {
	resp, err := d.client.Get("http://localhost/containers/json")
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("listing containers: HTTP %d", resp.StatusCode)
	}

	containers, err := decodeContainerList(resp.Body)
	if err != nil {
		return nil, err
	}

	// Log only on state transitions (count changes) to avoid per-cycle spam.
	if len(containers) != d.lastCount {
		log.Printf("[containers] discovered %d containers via socket", len(containers))
		d.lastCount = len(containers)
	}

	var targets []listedContainer
	badIDs := 0
	for _, c := range containers {
		if c.State != "running" {
			continue
		}
		// The ID becomes part of the inspect URL and of cgroup paths, and the
		// socket may be a proxy, a shim or another user's daemon.
		if !isContainerID(c.ID) {
			badIDs++
			continue
		}
		name := c.ID[:12]
		if len(c.Names) > 0 {
			name = BoundString(strings.TrimPrefix(c.Names[0], "/"))
		}
		if !matchFilter(d.cfg.Containers, c.ID, name) {
			continue
		}
		targets = append(targets, listedContainer{id: c.ID, name: name})
	}
	d.reportBadIDs(badIDs)
	return capContainers(&d.overCap, targets, func(t listedContainer) string { return t.name }), nil
}

// reportBadIDs logs, when the number changes, how many running containers the
// runtime listed with an ID Kula does not accept (see isContainerID).
func (d *containerDiscovery) reportBadIDs(n int) {
	if n == d.badIDs {
		return
	}
	if n > 0 {
		log.Printf("[containers] skipping %d running containers whose IDs are not 64 hex digits", n)
	}
	d.badIDs = n
}

// capContainers returns at most maxContainers of found, those whose key sorts
// first, and logs when the number left out changes.
func capContainers[T any](cut *int, found []T, key func(T) string) []T {
	over := max(len(found)-maxContainers, 0)
	if over != *cut {
		if over > 0 {
			log.Printf("[containers] %d containers found; monitoring %d, the first by name", len(found), maxContainers)
		} else {
			log.Printf("[containers] %d containers found; monitoring all of them again", len(found))
		}
		*cut = over
	}
	if over == 0 {
		return found
	}
	slices.SortFunc(found, func(a, b T) int { return strings.Compare(key(a), key(b)) })
	return found[:maxContainers]
}

// containerInspect is what Kula reads of the runtime's inspect answer.
type containerInspect struct {
	State struct {
		Pid int `json:"Pid"`
	} `json:"State"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
}

// errNoSuchContainer is the runtime's answer (404) for a container it does
// not know.
var errNoSuchContainer = errors.New("no such container")

// inspectContainer asks the runtime's Docker-compatible inspect endpoint about
// one container. id is a full container ID (isContainerID).
func (d *containerDiscovery) inspectContainer(id string) (containerInspect, error) {
	var info containerInspect
	resp, err := d.client.Get(fmt.Sprintf("http://localhost/containers/%s/json", id))
	if err != nil {
		return info, err
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return info, errNoSuchContainer
	default:
		return info, fmt.Errorf("inspect: HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info); err != nil {
		return info, err
	}
	return info, nil
}

// inspect queries the runtime for a container's host PID and whether it is on
// the host's network. The PID is 0 when inspect is unavailable. final reports
// whether the answer may be kept for as long as the process is the
// container's (see inspectAll): not when the runtime failed to answer about a
// container whose network namespace this one shares. silent reports that the
// runtime did not answer the request at all.
func (d *containerDiscovery) inspect(id string) (proc containerProc, final, silent bool) {
	info, err := d.inspectContainer(id)
	if err != nil {
		var unanswered net.Error // a timeout, a refused connection
		return containerProc{}, false, errors.As(err, &unanswered)
	}
	hostNet, final := d.onHostNetwork(id, info.HostConfig.NetworkMode)
	return containerProc{pid: info.State.Pid, hostNet: hostNet}, final, false
}

// maxNetworkHops bounds how many containers onHostNetwork follows from one
// started in another's network namespace. Docker lets the chain go on (C in
// B's namespace, B in A's), and names in each the next by its full ID.
const maxNetworkHops = 4

// onHostNetwork reports whether a container whose network mode is mode is on
// the host's network: mode is "host", or "container:<id>" of a container that
// is. Docker reports a container started with --network container:<other> so,
// and under rootless Docker only inspect can tell: its host network is
// RootlessKit's namespace, not PID 1's, which readNetIO compares with. (Podman
// reports "host" itself for a container in a host-network container's
// namespace.)
//
// The references are followed through inspect, at most maxNetworkHops of
// them; the containers named need not be ones Kula collects. The walk ends,
// not on the host's network, as before Kula followed them, at a reference
// that is not a full container ID, one to a container already met (a cycle),
// one past the bound, and one to a container the runtime does not know (one
// removed since: Docker lets it go). known is false when the runtime failed
// to answer about one: the container then reports no network I/O, which may
// be the host's, and is inspected again (see inspectAll) instead of being
// kept as not on the host's network.
func (d *containerDiscovery) onHostNetwork(id, mode string) (hostNet, known bool) {
	met := map[string]bool{id: true}
	for hops := 0; ; hops++ {
		if mode == "host" {
			return true, true
		}
		ref, ok := strings.CutPrefix(mode, "container:")
		if !ok || !isContainerID(ref) || met[ref] || hops == maxNetworkHops {
			return false, true
		}
		met[ref] = true
		info, err := d.inspectContainer(ref)
		switch {
		case errors.Is(err, errNoSuchContainer):
			return false, true
		case err != nil:
			return true, false
		}
		mode = info.HostConfig.NetworkMode
	}
}
