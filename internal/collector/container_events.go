package collector

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	// containerListEvery is how long a listing stands while the runtime's
	// event stream is open and says nothing: a change it failed to report
	// shows by then.
	containerListEvery = time.Minute

	// eventsRetryMin and eventsRetryMax bound the wait before a stream that
	// ended, or could not be opened, is asked for again.
	eventsRetryMin = time.Second
	eventsRetryMax = time.Minute

	// eventsAnswerTimeout is how long the runtime has to begin its answer.
	eventsAnswerTimeout = 10 * time.Second
)

// containerEventFilter asks for the events that change what a listing says of
// a container Kula collects: whether it runs, and its name. The others stay
// with the runtime; a health check alone is three each time it runs.
const containerEventFilter = `{"type":["container"],"event":["start","restart","restore","die","pause","unpause","rename"]}`

// containerEvents follows the runtime's event stream, so that Kula lists the
// containers when they change instead of for every sample. A listing is work
// for the runtime: with Docker's containerd image store it looks up the image
// of each container in containerd, some 5 ms of CPU for each.
//
// What an event says is not read. Any byte on the stream means that something
// changed, and the listing says what: the stream decides only when to list,
// and one that sends too much costs a listing for each sample, as none does.
type containerEvents struct {
	client *http.Client

	mu   sync.Mutex
	open bool
	due  int // listings to make before the last one stands (see changed)

	failure string // the last failure logged; belongs to run
}

// changed asks for a listing at the next tick and one at the tick after. The
// second is for what the first can be too early for: Docker sends the stream's
// headers before it subscribes to the events, and the event of a pause before
// it saves the state that a listing reads.
func (e *containerEvents) changed(open bool) {
	e.mu.Lock()
	e.open, e.due = open, 2
	e.mu.Unlock()
}

// quiet reports whether the stream is open and no listing is due. A nil e, of
// a collector that follows no events, never is.
func (e *containerEvents) quiet() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.open && e.due == 0
}

// begin takes the listings due as one begins. done puts back those left once
// it ended, one fewer if it worked. An event that arrives in between is not
// taken for one the listing has seen.
func (e *containerEvents) begin() (due int) {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	due, e.due = e.due, 0
	return due
}

func (e *containerEvents) done(due int, worked bool) {
	if e == nil || due == 0 {
		return
	}
	if worked {
		due--
	}
	e.mu.Lock()
	e.due = max(e.due, due)
	e.mu.Unlock()
}

// errEventsEnded is of a stream that ended as soon as it began: Podman's with
// events_logger=none, a proxy that does not stream.
var errEventsEnded = errors.New("the stream ended at once")

// run keeps the stream open until ctx ends. While it is not, every tick lists.
func (e *containerEvents) run(ctx context.Context) {
	wait := eventsRetryMin
	for {
		began := time.Now()
		err := e.follow(ctx)
		if ctx.Err() != nil {
			return
		}
		e.changed(false)
		lasted := time.Since(began)
		if err == nil && lasted < eventsRetryMin {
			err = errEventsEnded
		}
		switch {
		case err != nil && err.Error() != e.failure:
			log.Printf("[containers] cannot follow the runtime's events, listing containers for every sample: %v", err)
			e.failure = err.Error()
		case lasted >= eventsRetryMax: // a restart, a proxy's idle timeout
			wait, e.failure = eventsRetryMin, ""
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
		wait = min(2*wait, eventsRetryMax)
	}
}

// follow opens the stream and reads it to its end. The error is why it could
// not be opened; one that was open and ended returns nil.
func (e *containerEvents) follow(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/events?filters="+url.QueryEscape(containerEventFilter), nil)
	if err != nil {
		return err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		var failed *url.Error
		if errors.As(err, &failed) {
			err = failed.Err // without the URL, most of it the filter
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if e.failure != "" && e.failure != errEventsEnded.Error() {
		log.Printf("[containers] following the runtime's events again")
		e.failure = ""
	}
	e.changed(true)
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			e.changed(true)
		}
		if err != nil {
			return nil
		}
	}
}
