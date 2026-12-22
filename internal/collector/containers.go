package collector

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// containerDiscoveryMode describes how containers were discovered.
const (
	containerModeSocket = "socket"  // via Docker/Podman API socket
	containerModeCgroup = "cgroups" // fallback: cgroups-based discovery
	containerModeNone   = "none"    // no containers found / not available
)

// cgroupRoot is a variable so cgroup discovery and PID resolution can be
// exercised against temporary trees in tests.
var cgroupRoot = "/sys/fs/cgroup"

// containerCollector reads the containers' counters at every sampling tick,
// from files, and keeps the list of them in a goroutine of its own, which asks
// the runtime only when the containers may have changed (container_discovery.go).
// The runtime can therefore be slow, or fail, without a rate noticing.
//
// The fields down to disc belong to the goroutine that samples.
type containerCollector struct {
	cfg      ContainersCollectorConfig
	mode     string // one of containerMode* constants
	socket   string // resolved socket path
	prevCPU  map[string]containerCPURaw
	prevNet  map[string]containerNetRaw
	prevDisk map[string]containerDiskRaw
	hostNS   os.FileInfo     // the host's network namespace this tick (see hostNetNS)
	hostMem  uint64          // the host's memory, the limit of a container without one
	seen     map[string]bool // container IDs read this tick
	found    map[string]bool // container IDs whose cgroup was found since the last listing
	listing  int             // which listing that is

	debugDone bool   // set after the first tick
	overCap   int    // cgroups mode: containers last left out past maxContainers
	cgroupErr string // what reportCgroups last logged

	disc containerDiscovery
}

// cgroupNamespaceHint says why a Kula in a container reads no other
// container's cgroup, and what to start it with. On cgroup v2 Docker and
// Podman give a container a cgroup namespace of its own: /sys/fs/cgroup then
// holds its own subtree alone.
const cgroupNamespaceHint = "Kula runs in a container with a cgroup namespace of its own, where no other container's cgroup is visible; start it with the host's (docker run --cgroupns host, or cgroup: host in Compose)"

// maxContainers bounds the containers one sample carries. Each adds about 66
// bytes to every stored record, so a few thousand would shrink the history the
// tiers hold from days to minutes. Past it, the containers whose names sort
// first are kept, so the same ones stay from sample to sample. A variable so
// tests can lower it.
var maxContainers = 1024

// isContainerID reports whether id is a full Docker or Podman container ID:
// 64 lowercase hex digits. Every ID Kula collects is one, whether a runtime
// reported it or a cgroup directory is named after it, so none can carry a
// path, control characters or markup, and two containers cannot share one.
func isContainerID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ContainersCollectorConfig is the internal config needed by the container collector.
type ContainersCollectorConfig struct {
	Enabled    bool
	SocketPath string
	Containers []string
	DebugLog   bool
	Interval   time.Duration // collection interval, used for HTTP timeouts
}

// containerProc is what inspect says of a running container: the host PID of
// its first process, and whether it is on the host's network (--network host,
// or the namespace of a container that is) instead of in a network namespace
// of its own.
type containerProc struct {
	pid     int
	hostNet bool
}

// listedContainer is a running container as the runtime listed it, under the
// ID and name Kula collects it by, with what inspect said of it. settled is
// whether that answer placed its process in its cgroup, so that the process
// leaving it means that the container stopped or restarted.
type listedContainer struct {
	id, name string
	containerProc
	settled bool
}

type containerCPURaw struct {
	usageUsec uint64
}

type containerNetRaw struct {
	rxBytes uint64
	txBytes uint64
}

type containerDiskRaw struct {
	readBytes  uint64
	writeBytes uint64
}

// dockerContainer is a minimal representation from the Docker API.
type dockerContainer struct {
	ID    string   `json:"Id"`
	Names []string `json:"Names"`
	State string   `json:"State"`
}

// defaultSocketPaths lists the runtime sockets auto-detection tries, in order:
// Docker, rootful Podman, then the running user's rootless Podman
// ($XDG_RUNTIME_DIR, /run/user/<uid>).
//
// Another user's rootless socket is never tried: whoever runs it would choose
// the containers, IDs and PIDs Kula reads, and a root Kula (the TUI, often run
// with sudo) would follow them. Monitoring someone else's rootless Podman
// takes an explicit applications.containers.socket_path.
func defaultSocketPaths() []string {
	paths := []string{
		"/var/run/docker.sock",
		"/run/docker.sock",
		"/var/run/podman/podman.sock",
		"/run/podman/podman.sock",
	}
	add := func(path string) {
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(dir) {
		add(filepath.Join(dir, "podman", "podman.sock"))
	}
	add(rootlessPodmanSocket(os.Getuid()))
	return paths
}

func rootlessPodmanSocket(uid int) string {
	return fmt.Sprintf("/run/user/%d/podman/podman.sock", uid)
}

// knownSocketPaths is the auto-detection list; tests replace it.
var knownSocketPaths = defaultSocketPaths

// ContainerSocketPaths returns every socket the container collector may use,
// in the order it tries them: the configured path, then auto-detection. The
// sandbox derives its rule from the same list, so the two cannot drift.
func ContainerSocketPaths(configured string) []string {
	var paths []string
	if configured != "" {
		paths = append(paths, configured)
	}
	for _, path := range knownSocketPaths() {
		if path != configured {
			paths = append(paths, path)
		}
	}
	return paths
}

func newContainerCollector(cfg ContainersCollectorConfig) *containerCollector {
	cc := &containerCollector{
		cfg:      cfg,
		prevCPU:  make(map[string]containerCPURaw),
		prevNet:  make(map[string]containerNetRaw),
		prevDisk: make(map[string]containerDiskRaw),
	}
	cc.resolveSocket()
	cc.disc.init(cfg, cc.socket)
	return cc
}

// resolveSocket finds a usable container runtime socket.
func (cc *containerCollector) resolveSocket() {
	if cc.cfg.SocketPath != "" {
		// User-configured socket
		if _, err := os.Stat(cc.cfg.SocketPath); err != nil {
			log.Printf("[containers] configured socket %s not found (%v), falling back to auto-detect", cc.cfg.SocketPath, err)
		} else if err := probeSocket(cc.cfg.SocketPath); err != nil {
			logSocketAccessError(cc.cfg.SocketPath, err)
			log.Printf("[containers] configured socket %s cannot be used, falling back to auto-detect", cc.cfg.SocketPath)
		} else {
			cc.socket = cc.cfg.SocketPath
			cc.mode = containerModeSocket
			log.Printf("[containers] using configured socket: %s", cc.socket)
			return
		}
	}

	// Auto-detect
	for _, path := range knownSocketPaths() {
		if _, err := os.Stat(path); err == nil {
			if err := probeSocket(path); err != nil {
				logSocketAccessError(path, err)
				continue
			}
			cc.socket = path
			cc.mode = containerModeSocket
			log.Printf("[containers] discovered runtime socket: %s", cc.socket)
			return
		}
	}

	// Fallback to cgroups-based discovery (no name mapping)
	if _, err := os.Stat(cgroupRoot); err == nil {
		cc.mode = containerModeCgroup
		log.Printf("[containers] no runtime socket found, using cgroups-based discovery (container names unavailable)")
		// With the host's /proc, PID 1 is the host's: its cgroup outside
		// Kula's namespace means the containers' are too.
		if cgroupOutsideNamespace(1) {
			log.Printf("[containers] no container will be found: %s", cgroupNamespaceHint)
		}
		return
	}

	cc.mode = containerModeNone
	log.Printf("[containers] no runtime socket or cgroups found, container monitoring disabled")
}

// probeSocket attempts a dial on the Unix socket to verify access.
func probeSocket(path string) error {
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

// logSocketAccessError logs a socket access failure with a hint when the error is
// permission-related.
func logSocketAccessError(path string, err error) {
	var owner int
	if errors.Is(err, os.ErrPermission) {
		if _, scanErr := fmt.Sscanf(path, "/run/user/%d/", &owner); scanErr == nil && owner != os.Getuid() {
			// A group cannot help here: rootless sockets live in the owner's
			// private runtime directory.
			log.Printf("[containers] socket %s belongs to another user's rootless Podman — run Kula as that user, or set applications.containers.socket_path to a socket it can open", path)
		} else {
			// Under the sandbox, a socket that appeared after startup is
			// denied the same way: it is granted only once Kula restarts.
			log.Printf("[containers] socket %s found but permission denied — container names need the docker/podman group or root, which is root-equivalent on the host (cgroups mode needs neither); a socket created after Kula started needs a restart", path)
		}
	} else {
		log.Printf("[containers] socket %s found but not accessible: %v", path, err)
	}
}

// debugf logs a formatted message only when DebugLog is enabled AND only once.
func (cc *containerCollector) debugf(format string, args ...any) {
	if cc.cfg.DebugLog && !cc.debugDone {
		log.Printf(format, args...)
	}
}

// Prepare begins a tick: when the containers have to be listed, it asks for
// that now, so that the runtime answers while the other collectors run.
func (cc *containerCollector) Prepare(now time.Time) {
	if cc.mode == containerModeSocket && cc.disc.due(now) {
		cc.disc.request(now)
	}
}

// Collect reads every container's counters. elapsed is the time since the tick
// before, so the samples add up to the counters' growth. The containers already
// known are read first. Then a listing asked for is waited for briefly, as
// statfs is: a responsive runtime's lands in the sample of the tick that asked.
// The wait, or a later listing, changes only which containers a sample has.
func (cc *containerCollector) Collect(now time.Time, elapsed float64) []ContainerStats {
	var stats []ContainerStats
	cc.seen = make(map[string]bool)
	if cc.mode != containerModeNone {
		cc.hostMem = parseMemInfo().memTotal
	}
	switch cc.mode {
	case containerModeSocket:
		cc.hostNS = hostNetNS()
		sources, left := cc.locate()
		read := cc.readKnown(sources, elapsed)
		cc.disc.wait()
		if cc.disc.listedSince(cc.listing) {
			sources, left = cc.locate()
		}
		if left && cc.disc.request(now) {
			cc.disc.wait()
			sources, _ = cc.locate()
		}
		stats = cc.readSources(sources, read, elapsed)
	case containerModeCgroup:
		stats = cc.collectViaCgroups(elapsed)
	}
	cc.forgetUnseen()
	cc.debugDone = true
	return stats
}

// containerSource is where a container's counters are read this tick: its
// cgroup, "" when none was found, and its first process, 0 when it is not
// known to be the container's.
type containerSource struct {
	listedContainer
	dir     string
	left    bool // it is not where the listing placed it
	outside bool // the cgroup is outside Kula's cgroup namespace
}

// locate finds the counters of the containers listed. left reports whether one
// is no longer where it was: it stopped or restarted, and a listing is due.
func (cc *containerCollector) locate() (sources []containerSource, left bool) {
	list, listing := cc.disc.containers()
	if cc.found == nil || listing != cc.listing {
		cc.found, cc.listing = make(map[string]bool), listing
	}
	for _, t := range list {
		c := containerSource{listedContainer: t, dir: cgroupDirFromPid(t.pid, t.id)}
		if c.dir == "" {
			c.left = t.settled
			c.outside = cgroupOutsideNamespace(t.pid)
			c.dir, c.pid = cc.findCgroupDir(t.id), 0
		}
		if c.dir == "" && cc.found[t.id] {
			c.left = true
		}
		left = left || c.left
		sources = append(sources, c)
	}
	return sources, left
}

// readKnown reads, by ID, the containers that are where the last listing placed
// them. It runs before the tick waits for a listing: read after it, their
// counters would have grown for that much longer than elapsed, and for that
// much less at the next tick.
func (cc *containerCollector) readKnown(sources []containerSource, elapsed float64) map[string]ContainerStats {
	read := make(map[string]ContainerStats, len(sources))
	for _, c := range sources {
		if c.dir != "" && !c.left {
			read[c.id] = cc.readContainer(c, elapsed)
		}
	}
	return read
}

// readSources returns the containers found, and reads those that readKnown has
// not read at this tick. One whose cgroup was found since the
// listing that named it, and is not now, has stopped: it is left out until a
// listing names it again. One whose cgroup never was is reported at zero.
func (cc *containerCollector) readSources(sources []containerSource, read map[string]ContainerStats, elapsed float64) []ContainerStats {
	var stats []ContainerStats
	unresolved, outside := 0, false
	for _, c := range sources {
		cc.debugf("[containers] id=%s name=%s pid=%d hostNetwork=%t cgroupDir=%q", c.id, c.name, c.pid, c.hostNet, c.dir)
		if c.dir != "" {
			cc.found[c.id] = true
			cc.markSeen(c.id)
			s, ok := read[c.id]
			if !ok {
				s = cc.readContainer(c, elapsed)
			}
			s.Name = c.name // a listing since may have renamed it
			stats = append(stats, s)
			continue
		}
		if cc.found[c.id] {
			continue
		}
		unresolved++
		outside = outside || c.outside
		stats = append(stats, ContainerStats{ID: c.id[:12], Name: c.name})
	}
	cc.reportCgroups(len(stats), unresolved, outside)
	return stats
}

// maxContainerListBytes bounds the /containers/json response. An entry is
// about 2.5 KB, so this holds some 25,000 containers; the list is decoded as
// it streams, keeping only the few fields Kula reads, so a large one costs
// little memory. A variable so tests can lower it.
var maxContainerListBytes int64 = 64 << 20

// decodeContainerList reads a /containers/json body, refusing one past
// maxContainerListBytes instead of failing on its truncated JSON.
func decodeContainerList(body io.Reader) ([]dockerContainer, error) {
	limited := &io.LimitedReader{R: body, N: maxContainerListBytes + 1}
	containers, err := streamContainerList(json.NewDecoder(limited))
	if limited.N <= 0 {
		return nil, fmt.Errorf("container list is larger than %d MiB; not collecting containers", maxContainerListBytes>>20)
	}
	if err != nil {
		return nil, fmt.Errorf("decoding the container list: %w", err)
	}
	return containers, nil
}

// streamContainerList decodes a JSON array of containers one element at a
// time: Decode on the whole array would first buffer all of it, the full
// size of the list, before keeping the few fields Kula reads.
func streamContainerList(dec *json.Decoder) ([]dockerContainer, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil // null
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return nil, fmt.Errorf("not an array")
	}
	var containers []dockerContainer
	for dec.More() {
		var container dockerContainer
		if err := dec.Decode(&container); err != nil {
			return nil, err
		}
		containers = append(containers, container)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return containers, nil
}

// reportCgroups logs, when it changes, that none of the n containers
// collected has a cgroup Kula found, so that each reports zero for
// everything, and once when they are read again. A container or two without
// one is a container starting or stopping, and is not reported.
func (cc *containerCollector) reportCgroups(n, unresolved int, outsideNS bool) {
	if n == 0 {
		return
	}
	msg := ""
	switch {
	case unresolved < n:
	case outsideNS:
		msg = "no container's cgroup can be read, so each reports zero CPU, memory and disk: " + cgroupNamespaceHint
	default:
		msg = fmt.Sprintf("no container's cgroup was found under %s, so each reports zero CPU, memory and disk (container metrics need cgroup v2)", cgroupRoot)
	}
	if msg == cc.cgroupErr {
		return
	}
	if msg != "" {
		log.Printf("[containers] %s", msg)
	} else {
		log.Printf("[containers] reading container cgroups again")
	}
	cc.cgroupErr = msg
}

// quadletCgroupPatterns returns the common rootful, custom-slice, and rootless
// systemd layouts used by Podman containers running with cgroups=split.
//
// systemd delegates user.slice/user-<uid>.slice/user@<uid>.service to each
// logged-in user, who can create any directory there, so the rootless layout
// is searched for Kula's own user only, and the rootful ones never descend
// into user.slice.
func quadletCgroupPatterns(idPattern string) []string {
	payload := "libpod-payload-" + idPattern
	var patterns []string
	for _, slice := range systemSlices() {
		patterns = append(patterns,
			// Rootful/default: system.slice/<unit>.service/libpod-payload-<id>
			filepath.Join(slice, "*.service", payload),
			// Rootful service placed in a nested custom slice.
			filepath.Join(slice, "*.slice", "*.service", payload),
		)
	}
	// Rootless/default: user.slice/user-<uid>.slice/user@<uid>.service/
	// app.slice/<unit>.service/libpod-payload-<id>. The *.slice component
	// also permits a custom user slice.
	uid := strconv.Itoa(os.Geteuid())
	return append(patterns,
		filepath.Join(cgroupRoot, "user.slice", "user-"+uid+".slice", "user@"+uid+".service", "*.slice", "*.service", payload))
}

// systemSlices lists the top-level slices except user.slice, whose subtrees
// belong to the users logged in.
func systemSlices() []string {
	entries, err := os.ReadDir(cgroupRoot)
	if err != nil {
		return nil
	}
	var slices []string
	for _, entry := range entries {
		if name := entry.Name(); entry.IsDir() && strings.HasSuffix(name, ".slice") && name != "user.slice" {
			slices = append(slices, filepath.Join(cgroupRoot, name))
		}
	}
	return slices
}

// runtimeOwned reports whether dir is a directory, not a link, owned by root
// or by Kula's own user. The runtimes Kula monitors create their cgroups as
// one of those; a cgroup another user owns sits in a subtree delegated to
// them (a user manager, a service with Delegate=yes), where they can create
// any directory they like.
func runtimeOwned(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || int(stat.Uid) == os.Geteuid())
}

// containerIDFromCgroup returns what a cgroup directory name says the
// container ID is: docker-<id>.scope, libpod-<id>.scope or
// libpod-payload-<id>. The caller checks that it is one (isContainerID).
func containerIDFromCgroup(base string) string {
	for _, prefix := range []string{"docker-", "libpod-payload-", "libpod-"} {
		if id, ok := strings.CutPrefix(base, prefix); ok {
			return strings.TrimSuffix(id, ".scope")
		}
	}
	return base
}

// collectViaCgroups enumerates container cgroup directories without API socket.
// Container names are not available in this mode — IDs are used instead.
func (cc *containerCollector) collectViaCgroups(elapsed float64) []ContainerStats {
	patterns := []string{
		filepath.Join(cgroupRoot, "system.slice", "docker-*.scope"),
		filepath.Join(cgroupRoot, "system.slice", "libpod-*.scope"),
		filepath.Join(cgroupRoot, "machine.slice", "libpod-*.scope"),
	}
	patterns = append(patterns, quadletCgroupPatterns("*")...)

	type found struct{ dir, id string }
	var containers []found
	seen := make(map[string]bool)

	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, dir := range matches {
			// The directory is named after the container's ID. Anything else
			// matching a pattern (Podman's libpod-conmon-<id>.scope, a
			// directory a delegated user made) is not a container.
			id := containerIDFromCgroup(filepath.Base(dir))
			if !isContainerID(id) || seen[id] || !runtimeOwned(dir) {
				continue
			}
			seen[id] = true
			cc.debugf("[containers] found cgroup: %s (id: %s)", filepath.Base(dir), id)

			if !matchFilter(cc.cfg.Containers, id, id[:12]) {
				continue
			}
			containers = append(containers, found{dir: dir, id: id})
		}
	}
	containers = capContainers(&cc.overCap, containers, func(f found) string { return f.id })

	var stats []ContainerStats
	for _, f := range containers {
		stats = append(stats, cc.collectContainerMetricsCgroup(f.dir, f.id, f.id[:12], elapsed))
	}
	return stats
}

// matchFilter checks if a container matches the configured filter.
func matchFilter(filters []string, id, name string) bool {
	if len(filters) == 0 {
		return true // no filter = all containers
	}
	for _, filter := range filters {
		if filter == name || strings.HasPrefix(id, filter) {
			return true
		}
	}
	return false
}

// containerCgroupPath trims a process cgroup path back to the container root.
// A payload running systemd may move PID 1 into a child such as init.scope;
// reading metrics there would omit processes in sibling cgroups.
func containerCgroupPath(path, id string) string {
	if id == "" || !strings.HasPrefix(path, "/") {
		return ""
	}

	clean := filepath.Clean(path)
	parts := strings.Split(strings.TrimPrefix(clean, string(filepath.Separator)), string(filepath.Separator))
	for i, part := range parts {
		if part == id ||
			part == "docker-"+id+".scope" ||
			part == "libpod-"+id+".scope" ||
			part == "libpod-"+id ||
			part == "libpod-payload-"+id {
			return string(filepath.Separator) + filepath.Join(parts[:i+1]...)
		}
	}
	return ""
}

// cgroupDirFromPid resolves a process's cgroup v2 membership and normalizes it
// to the matching container root. This supports arbitrary Docker/Podman cgroup
// parents and Podman Quadlets, including rootless and custom-slice layouts.
func cgroupDirFromPid(pid int, id string) string {
	if pid <= 0 {
		return ""
	}

	data, err := readBoundedFile(filepath.Join(procPath, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return ""
	}

	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 || fields[0] != "0" || fields[1] != "" {
			continue
		}

		path := containerCgroupPath(fields[2], id)
		if path == "" {
			continue
		}
		dir := filepath.Join(cgroupRoot, strings.TrimPrefix(path, string(filepath.Separator)))
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	return ""
}

// cgroupOutsideNamespace reports whether the cgroup of process pid lies
// outside the cgroup namespace Kula runs in. The kernel then writes its path
// in /proc/<pid>/cgroup from the namespace's root upwards, starting with
// "/.." (cgroup_namespaces(7)), and nothing under cgroupRoot is that cgroup.
func cgroupOutsideNamespace(pid int) bool {
	if pid <= 0 {
		return false
	}
	data, err := readBoundedFile(filepath.Join(procPath, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) == 3 && fields[0] == "0" && fields[1] == "" {
			return fields[2] == "/.." || strings.HasPrefix(fields[2], "/../")
		}
	}
	return false
}

// forgetUnseen drops the baselines of containers this tick did not read, since
// rates must span consecutive reads: one kept across a tick that did not read
// it would divide two intervals' growth by one.
func (cc *containerCollector) forgetUnseen() {
	for id := range cc.prevCPU {
		if !cc.seen[id] {
			delete(cc.prevCPU, id)
		}
	}
	for id := range cc.prevNet {
		if !cc.seen[id] {
			delete(cc.prevNet, id)
		}
	}
	for id := range cc.prevDisk {
		if !cc.seen[id] {
			delete(cc.prevDisk, id)
		}
	}
}

// readContainer reads a container's counters from its cgroup directory, and
// its network's through its first process.
func (cc *containerCollector) readContainer(c containerSource, elapsed float64) ContainerStats {
	s := ContainerStats{ID: c.id[:12], Name: c.name}
	s.CPUPct = cc.readCPUUsage(c.dir, c.id, elapsed)
	s.MemUsed, s.MemLimit = readContainerMemory(c.dir, cc.hostMem) // as docker stats: without the file cache
	if s.MemLimit > 0 {
		s.MemPct = round2(float64(s.MemUsed) / float64(s.MemLimit) * 100)
	}
	// Network I/O is read through the container's process, and a container on
	// the host's network has none of its own.
	if c.pid > 0 && !c.hostNet {
		s.NetRxBPS, s.NetTxBPS = cc.readNetIO(c.pid, c.id, elapsed)
	} else {
		delete(cc.prevNet, c.id) // not read this tick
	}
	s.DiskRBPS, s.DiskWBPS = cc.readDiskIO(c.dir, c.id, elapsed)
	return s
}

// collectContainerMetricsCgroup gathers metrics using a known cgroup directory path.
func (cc *containerCollector) collectContainerMetricsCgroup(cgroupDir, id, shortID string, elapsed float64) ContainerStats {
	s := ContainerStats{
		ID:   shortID,
		Name: shortID, // no name available in cgroups-only mode
	}
	cc.markSeen(id)

	s.CPUPct = cc.readCPUUsage(cgroupDir, id, elapsed)
	s.MemUsed, s.MemLimit = readContainerMemory(cgroupDir, cc.hostMem)
	if s.MemLimit > 0 {
		s.MemPct = round2(float64(s.MemUsed) / float64(s.MemLimit) * 100)
	}
	s.DiskRBPS, s.DiskWBPS = cc.readDiskIO(cgroupDir, id, elapsed)

	return s
}

func (cc *containerCollector) markSeen(id string) {
	if cc.seen == nil {
		cc.seen = make(map[string]bool)
	}
	cc.seen[id] = true
}

// findCgroupDir locates the cgroup v2 directory for a container ID.
func (cc *containerCollector) findCgroupDir(id string) string {
	candidates := []string{
		filepath.Join(cgroupRoot, "system.slice", "docker-"+id+".scope"),
		filepath.Join(cgroupRoot, "system.slice", "libpod-"+id+".scope"),
		filepath.Join(cgroupRoot, "machine.slice", "libpod-"+id+".scope"),
		filepath.Join(cgroupRoot, "docker", id),
		filepath.Join(cgroupRoot, "libpod-"+id),
	}
	for _, path := range candidates {
		if runtimeOwned(path) {
			return path
		}
	}

	for _, pattern := range quadletCgroupPatterns(id) {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, path := range matches {
			if runtimeOwned(path) {
				return path
			}
		}
	}
	return ""
}

// readCPUUsage reads cpu.stat and computes CPU usage percentage.
func (cc *containerCollector) readCPUUsage(cgroupDir, id string, elapsed float64) float64 {
	data, err := readBoundedFile(filepath.Join(cgroupDir, "cpu.stat"))
	if err != nil {
		delete(cc.prevCPU, id) // no baseline across a failed read
		return 0
	}
	var usageUsec uint64
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "usage_usec ") {
			usageUsec, _ = strconv.ParseUint(strings.TrimPrefix(line, "usage_usec "), 10, 64)
			break
		}
	}

	cur := containerCPURaw{usageUsec: usageUsec}
	var cpuPct float64
	if prev, ok := cc.prevCPU[id]; ok && elapsed > 0 && cur.usageUsec >= prev.usageUsec {
		deltaUsec := cur.usageUsec - prev.usageUsec
		// Convert microseconds delta to percentage (100% = 1 full core)
		cpuPct = round2(float64(deltaUsec) / (elapsed * 1_000_000) * 100)
	}
	cc.prevCPU[id] = cur
	return cpuPct
}

// hostNetNS identifies the host's network namespace by the net/dev file of
// PID 1, or returns nil when that cannot be read.
//
// procfs keeps one net/dev file for each network namespace, so every process
// in a namespace opens the same file, device and inode, and os.SameFile tells
// whether two processes share one. The /proc/<pid>/ns/net link says the same,
// but reading it takes ptrace access to the process, which Kula has neither
// without root nor under Landlock.
func hostNetNS() os.FileInfo {
	info, err := os.Stat(filepath.Join(procPath, "1", "net/dev"))
	if err != nil {
		return nil
	}
	return info
}

// readNetIO reads network I/O for a container from /proc/<pid>/net/dev: the
// interfaces of the network namespace its first process is in.
//
// A container started on the host's network (--network host) is in the host's
// namespace, where the counters are those of the host's own interfaces and of
// every bridge and veth of the other containers. None of that can be told
// apart as this container's, so it reports no network I/O, as `docker stats`
// does. The check is on the file that was read; the network mode inspect
// reports (see onHostNetwork) also covers a runtime whose "host" is not PID
// 1's namespace, such as rootless Docker.
func (cc *containerCollector) readNetIO(pid int, id string, elapsed float64) (rxBPS, txBPS float64) {
	data, info, err := readBoundedFileInfo(filepath.Join(procPath, strconv.Itoa(pid), "net/dev"))
	if err != nil {
		delete(cc.prevNet, id) // no baseline across a failed read
		return
	}
	if cc.hostNS != nil && os.SameFile(cc.hostNS, info) {
		cc.debugf("[containers] id=%s is in the host's network namespace: no network I/O of its own", id)
		delete(cc.prevNet, id)
		return
	}

	var totalRx, totalTx uint64
	scanner := bufio.NewScanner(bytes.NewReader(data))
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		if lineNum <= 2 {
			continue
		}
		line := scanner.Text()
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		if name == "lo" {
			continue
		}
		fields := strings.Fields(parts[1])
		if len(fields) < 10 {
			continue
		}
		rx, _ := strconv.ParseUint(fields[0], 10, 64)
		tx, _ := strconv.ParseUint(fields[8], 10, 64)
		totalRx += rx
		totalTx += tx
	}

	cur := containerNetRaw{rxBytes: totalRx, txBytes: totalTx}
	if prev, ok := cc.prevNet[id]; ok && elapsed > 0 {
		if cur.rxBytes >= prev.rxBytes {
			rxBPS = round2(float64(cur.rxBytes-prev.rxBytes) / elapsed)
		}
		if cur.txBytes >= prev.txBytes {
			txBPS = round2(float64(cur.txBytes-prev.txBytes) / elapsed)
		}
	}
	cc.prevNet[id] = cur
	return
}

// readDiskIO reads io.stat from the container's cgroup.
func (cc *containerCollector) readDiskIO(cgroupDir, id string, elapsed float64) (rBPS, wBPS float64) {
	data, err := readBoundedFile(filepath.Join(cgroupDir, "io.stat"))
	if err != nil {
		delete(cc.prevDisk, id) // no baseline across a failed read
		return
	}

	var totalRead, totalWrite uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		for _, f := range fields {
			if strings.HasPrefix(f, "rbytes=") {
				v, _ := strconv.ParseUint(strings.TrimPrefix(f, "rbytes="), 10, 64)
				totalRead += v
			} else if strings.HasPrefix(f, "wbytes=") {
				v, _ := strconv.ParseUint(strings.TrimPrefix(f, "wbytes="), 10, 64)
				totalWrite += v
			}
		}
	}

	cur := containerDiskRaw{readBytes: totalRead, writeBytes: totalWrite}
	if prev, ok := cc.prevDisk[id]; ok && elapsed > 0 {
		if cur.readBytes >= prev.readBytes {
			rBPS = round2(float64(cur.readBytes-prev.readBytes) / elapsed)
		}
		if cur.writeBytes >= prev.writeBytes {
			wBPS = round2(float64(cur.writeBytes-prev.writeBytes) / elapsed)
		}
	}
	cc.prevDisk[id] = cur
	return
}

// readContainerMemory reads memory usage and limit from a cgroup v2 directory,
// matching the values reported by `docker stats`:
//   - usage is memory.current minus the inactive file cache (inactive_file),
//     since the page cache is reclaimable and not counted as container usage.
//   - when no limit is configured (memory.max is "max"), the host's total
//     memory, hostMem, is reported as the limit, as Docker does.
func readContainerMemory(cgroupDir string, hostMem uint64) (used, limit uint64) {
	current := readUint64File(filepath.Join(cgroupDir, "memory.current"))
	inactiveFile := readMemStatField(filepath.Join(cgroupDir, "memory.stat"), "inactive_file")
	if current > inactiveFile {
		used = current - inactiveFile
	}

	memMax := readUint64File(filepath.Join(cgroupDir, "memory.max"))
	if memMax > 0 && memMax < 1<<62 { // explicit limit set (excludes "max" sentinel)
		limit = memMax
	} else {
		// No limit configured — report host total memory like `docker stats`.
		limit = hostMem
	}
	return used, limit
}

// readMemStatField reads a single numeric field from a cgroup memory.stat file.
func readMemStatField(path, field string) uint64 {
	data, err := readBoundedFile(path)
	if err != nil {
		return 0
	}
	prefix := field + " "
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, prefix) {
			v, _ := strconv.ParseUint(strings.TrimPrefix(line, prefix), 10, 64)
			return v
		}
	}
	return 0
}

// readUint64File reads a file and parses its content as uint64.
func readUint64File(path string) uint64 {
	data, err := readBoundedFile(path)
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(data))
	if s == "max" {
		return 0 // cgroups "max" means no limit
	}
	v, _ := strconv.ParseUint(s, 10, 64)
	return v
}

// maxContainerFileBytes bounds one read of a container's cgroup or /proc file.
// The largest, io.stat, holds a line per block device.
const maxContainerFileBytes = 1 << 20

// readBoundedFile reads at most maxContainerFileBytes of the regular file at
// path, without following a final symbolic link or waiting on a FIFO. The
// paths come from what a runtime reports about its containers, and the TUI
// reads them as root: none may make Kula hang, follow a link out of cgroupfs
// or /proc, or read without end.
func readBoundedFile(path string) ([]byte, error) {
	data, _, err := readBoundedFileInfo(path)
	return data, err
}

// readBoundedFileInfo is readBoundedFile, also returning the description of
// the file that was opened and read.
func readBoundedFileInfo(path string) ([]byte, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxContainerFileBytes))
	return data, info, err
}
