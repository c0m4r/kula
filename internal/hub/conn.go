package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math/rand/v2" // nosemgrep: go.lang.security.audit.crypto.math_random.math-random-used -- spreads the reconnects; no secret depends on it
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"kula/internal/web"
)

// Times of a connection; variables so that tests need not wait for them.
var (
	// summaryInterval is how often a sample is read for the overview. The
	// dashboards get every one, unread.
	summaryInterval = 2 * time.Second

	retryFirst = 1 * time.Second
	retryMost  = 30 * time.Second
	// retrySignIn is the wait after a refused login: Kula counts five in five
	// minutes, for a user at the hub's address who may sign in there too.
	retrySignIn = 10 * time.Minute
	retryLimit  = time.Minute

	// silence is how long a stream may stay without a sample. Kula sends one
	// every collection.interval, 30 s at most, and a ping every 50 s.
	silence = 75 * time.Second
)

// conn holds the hub's one connection to an instance: it signs in, follows the
// live stream and passes it on to the dashboards open on it. However many
// there are, the instance has a single client, which its limit on WebSocket
// connections per address would otherwise soon refuse.
type conn struct {
	up      *upstream
	changed func() // called when the state did
	cancel  context.CancelFunc
	done    chan struct{}
	kick    chan struct{} // ends the wait for the next try

	mu      sync.Mutex
	name    string // these two change without a new connection
	group   string
	state   string
	problem *problem
	since   time.Time
	info    instanceInfo
	summary *Summary
	cpu     trend
	stream  *web.Stream // while online
}

// instanceInfo is what an instance says of itself in /api/config.
type instanceInfo struct {
	Hostname string `json:"hostname"`
	Version  string `json:"version"`
	OS       string `json:"os"`
	Kernel   string `json:"kernel"`
	Arch     string `json:"arch"`
	AI       bool   `json:"ollama_enabled"`
}

// connect starts the connection of up, which close ends.
func connect(up *upstream, changed func()) *conn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &conn{
		up: up, changed: changed, cancel: cancel,
		done: make(chan struct{}), kick: make(chan struct{}, 1),
		name: up.in.Name, group: up.in.Group,
		state: stateConnecting, since: time.Now(),
	}
	go c.run(ctx)
	return c
}

// close ends the connection, and the session at the instance with it.
func (c *conn) close() {
	c.cancel()
	<-c.done
	c.up.signOut()
}

// retry has a connection that waits for its next try make it now.
func (c *conn) retry() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

func (c *conn) rename(name, group string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.name, c.group = name, group
}

func (c *conn) run(ctx context.Context) {
	defer close(c.done)
	wait := retryFirst
	for {
		started := time.Now()
		err := c.follow(ctx)
		if ctx.Err() != nil {
			return
		}
		p := asProblem(err)
		hadSession := c.up.session() != ""
		if p.State == stateSignIn {
			c.up.setSession("")
		}
		c.setProblem(p)

		// A stream that lasted starts the waits over.
		if time.Since(started) > retryMost {
			wait = retryFirst
		}
		pause := wait/2 + rand.N(wait/2+1) //nolint:gosec // spreads the tries, no secret
		switch {
		case p.State == stateSignIn && hadSession:
			pause = retryFirst // the session ended: sign in again
		case p.State == stateSignIn:
			pause = retrySignIn
		case p.State == stateLimited:
			pause = retryLimit
		default:
			wait = min(wait*2, retryMost)
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-c.kick:
			timer.Stop()
			wait = retryFirst
		case <-timer.C:
		}
	}
}

// follow signs in and follows the live stream until it ends, which is always
// for a reason.
func (c *conn) follow(ctx context.Context) error {
	info, err := c.introduce(ctx)
	if err != nil {
		return err
	}
	ws, err := c.up.stream(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() { _ = ws.Close() }()
	context.AfterFunc(ctx, func() { _ = ws.Close() }) // ends the read below

	var latest atomic.Pointer[[]byte]
	stream := web.NewStream(func() []byte {
		if data := latest.Load(); data != nil {
			return *data
		}
		return nil
	})
	defer stream.Close()
	defer c.setOffline() // before the stream closes

	extend := func() { _ = ws.SetReadDeadline(time.Now().Add(silence)) }
	extend()
	var read time.Time
	online := false
	for {
		kind, data, err := readMessage(ws)
		if err != nil {
			if websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
				return newProblem(stateSignIn, "the session at the instance has ended")
			}
			return newProblem(stateUnreachable, "the live stream ended: %v", err)
		}
		if kind != websocket.TextMessage {
			continue
		}
		extend()
		latest.Store(&data)
		stream.Send(data)
		if time.Since(read) < summaryInterval {
			continue
		}
		var s sample
		if err := json.Unmarshal(data, &s); err != nil || s.Time.IsZero() {
			return newProblem(stateNotKula, "its live stream carries something that is not a sample of Kula's")
		}
		c.observe(&s, time.Since(read))
		read = time.Now()
		if !online {
			// Only now: the overview and a dashboard opened on it have a sample to show.
			online = true
			c.setOnline(info, stream)
			go c.loadTrend(ctx, s.Time)
		}
	}
}

// readMessage is ws.ReadMessage for at most maxSample bytes: the limit of the
// connection is on what crosses the network, and a message is compressed.
func readMessage(ws *websocket.Conn) (int, []byte, error) {
	kind, r, err := ws.NextReader()
	if err != nil {
		return 0, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(r, maxSample+1))
	if err == nil && len(data) > maxSample {
		err = errors.New("a message is too large")
	}
	return kind, data, err
}

// introduce signs in and asks the instance what it is.
func (c *conn) introduce(ctx context.Context) (instanceInfo, error) {
	var info instanceInfo
	ctx, cancel := context.WithTimeout(ctx, 2*answerTimeout)
	defer cancel()
	if err := c.up.signIn(ctx); err != nil {
		return info, err
	}
	_, err := c.up.call(ctx, http.MethodGet, "/api/config", nil, &info)
	return info, err
}

// loadTrend asks the instance for its last hour up to now, by its own clock.
// Without it the trend line starts empty.
func (c *conn) loadTrend(ctx context.Context, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, answerTimeout)
	defer cancel()
	query := url.Values{
		"from":     {now.Add(-trendMinutes * time.Minute).UTC().Format(time.RFC3339)},
		"to":       {now.UTC().Format(time.RFC3339)},
		"points":   {"60"},
		"sections": {"cpu"},
	}
	var body []byte
	if _, err := c.up.call(ctx, http.MethodGet, "/api/history?"+query.Encode(), nil, &body); err != nil {
		return
	}
	var cpu trend
	if addHistory(&cpu, body) != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cpu = cpu
}

func (c *conn) observe(s *sample, covers time.Duration) {
	weight := min(covers, 30*time.Second).Seconds()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.summary = s.summary()
	c.cpu.add(s.Time, s.CPU.Total.Usage, weight)
}

func (c *conn) setOnline(info instanceInfo, stream *web.Stream) {
	c.mu.Lock()
	c.state, c.problem, c.since, c.info, c.stream = stateOnline, nil, time.Now(), info, stream
	c.mu.Unlock()
	log.Printf("Instance %s is online: %q, Kula %q", c.up.in.URL, info.Hostname, info.Version)
	c.changed()
}

// setOffline withdraws the stream; setProblem then says why.
func (c *conn) setOffline() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stream = nil
}

func (c *conn) setProblem(p *problem) {
	c.mu.Lock()
	changed := c.state != p.State
	if changed {
		c.state, c.since = p.State, time.Now()
	}
	c.problem = p
	c.mu.Unlock()
	if changed { // not at every try
		log.Printf("Instance %s is not online (%s): %s", c.up.in.URL, p.State, p.Detail)
	}
	c.changed()
}

// live returns the stream of an instance that is online, or nil.
func (c *conn) live() *web.Stream {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stream
}

// view is an instance as the page gets it. The password stays here.
type view struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Group       string `json:"group"`
	URL         string `json:"url"`
	Username    string `json:"username"`
	HasPassword bool   `json:"has_password"`
	Fingerprint string `json:"fingerprint"`

	State   string    `json:"state"`
	Problem *problem  `json:"problem,omitempty"`
	Since   time.Time `json:"since"` // when it came into this state

	Hostname string   `json:"hostname"`
	Version  string   `json:"version"`
	OS       string   `json:"os"`
	Arch     string   `json:"arch"`
	Summary  *Summary `json:"summary,omitempty"`
	Trend    []int    `json:"trend,omitempty"` // CPU of the last hour: whole percent per minute, -1 without a reading
}

func (c *conn) view() view {
	in := c.up.in
	c.mu.Lock()
	defer c.mu.Unlock()
	v := view{
		ID: in.ID, Name: c.name, Group: c.group, URL: in.URL,
		Username: in.Username, HasPassword: in.Password != "", Fingerprint: in.Fingerprint,
		State: c.state, Problem: c.problem, Since: c.since,
		Hostname: c.info.Hostname, Version: c.info.Version, OS: c.info.OS, Arch: c.info.Arch,
		Summary: c.summary,
	}
	if c.summary != nil {
		v.Trend = c.cpu.values(c.summary.Time)
	}
	return v
}
