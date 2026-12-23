package web

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"kula/internal/storage"
)

// maxConcurrentHistory bounds the /api/history queries answered at once. Each
// holds its whole result in memory while it is read, reduced and sent: up to
// 5000 buckets of full Data, Min and Max samples, around 100 MB for a long
// window on a large host. Further requests wait for a slot.
//
// maxHistoryPerClient is how many of the slots one client has. A client that
// takes no byte of an answer keeps its slot until WriteTimeout: with every slot
// its own, everybody else would be answered 503 for as long as it asks again.
const (
	maxConcurrentHistory = 2
	maxHistoryPerClient  = 1
)

// historySlotWait is how long a history request waits for a slot before it is
// answered 503. A dashboard has one history request in flight at a time. A
// variable for the tests.
var historySlotWait = 10 * time.Second

// historyStreamChunk is how much encoded JSON writeSamplesJSON gathers before
// sending it. A variable for the tests.
var historyStreamChunk = 1 << 20

// historyLimiter hands out the slots of /api/history.
type historyLimiter struct {
	slots chan struct{} // a token for each query in progress

	mu      sync.Mutex
	clients map[string]*historyClient // those with a query in progress or waiting
}

// historyClient is one client's share of the slots.
type historyClient struct {
	slots    chan struct{}
	requests int // in progress or waiting; guarded by historyLimiter.mu
}

func newHistoryLimiter() *historyLimiter {
	return &historyLimiter{slots: make(chan struct{}, maxConcurrentHistory), clients: make(map[string]*historyClient)}
}

// historyClientOf names the client of r, by the address its proxy gives with
// trustProxy, or returns "" for one that cannot be told from others: behind a
// proxy that gives none, or on a Unix socket.
func historyClientOf(r *http.Request, trustProxy bool) string {
	if !trustProxy {
		return connClient(r.RemoteAddr)
	}
	if client := getClientIP(r, true); client != getClientIP(r, false) {
		return connClient(net.JoinHostPort(client, "0"))
	}
	return ""
}

// acquire waits for one of client's slots and then for one of all, until
// historySlotWait passes or the client goes away. It returns what gives them
// back, or nil when there was none. Clients of the name "" are not limited one
// by one. A Server not made by NewServer has no limiter and no limit.
func (l *historyLimiter) acquire(ctx context.Context, client string) (release func()) {
	if l == nil {
		return func() {}
	}
	ctx, cancel := context.WithTimeout(ctx, historySlotWait)
	defer cancel()

	// In this order: a request that waits for its own client's slot keeps
	// none that another client could have.
	leave, places := func() {}, []chan struct{}{l.slots}
	if client != "" {
		var own chan struct{}
		own, leave = l.enter(client)
		places = []chan struct{}{own, l.slots}
	}
	for i, place := range places {
		if !take(ctx, place) {
			if i > 0 {
				<-places[0]
			}
			leave()
			return nil
		}
	}
	return func() {
		for _, place := range places {
			<-place
		}
		leave()
	}
}

// take puts a token into place, or reports that ctx ended first. A place that
// is free is taken in any case.
func take(ctx context.Context, place chan struct{}) bool {
	select {
	case place <- struct{}{}:
		return true
	default:
	}
	select {
	case place <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// enter returns the slots of client, which are kept until each request that
// entered has called leave.
func (l *historyLimiter) enter(client string) (slots chan struct{}, leave func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.clients[client]
	if c == nil {
		c = &historyClient{slots: make(chan struct{}, maxHistoryPerClient)}
		l.clients[client] = c
	}
	c.requests++
	return c.slots, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if c.requests--; c.requests == 0 {
			delete(l.clients, client)
		}
	}
}

// writeHistoryJSON answers with a history payload, either a whole
// storage.HistoryResult or a sectionedHistoryResult, as writeJSON would, but
// without building the whole body in memory first (see writeSamplesJSON).
func writeHistoryJSON(w http.ResponseWriter, payload any) {
	switch p := payload.(type) {
	case *storage.HistoryResult:
		// The store answers an empty window with an empty list; a nil one
		// encodes as writeJSON would encode it, as null.
		if p.Samples == nil {
			writeJSON(w, payload)
			return
		}
		envelope := *p
		envelope.Samples = []*storage.AggregatedSample{}
		writeSamplesJSON(w, &envelope, p.Samples)
	case *sectionedHistoryResult:
		envelope := *p
		envelope.Samples = []sectionedHistorySample{}
		writeSamplesJSON(w, &envelope, p.Samples)
	default:
		writeJSON(w, payload)
	}
}

// writeSamplesJSON writes envelope, whose first JSON field is "samples" and
// holds an empty list, with samples streamed into that list one at a time and
// sent historyStreamChunk bytes at a time: a long window at full width is
// tens of megabytes of JSON, more than its samples take decoded. The bytes are
// the ones writeJSON writes for the whole payload. A value encoding/json
// refuses is answered with a JSON 500 while nothing has been sent yet; after
// that the response can only be cut short, and the failure is logged.
func writeSamplesJSON[S any](w http.ResponseWriter, envelope any, samples []S) {
	const open = `{"samples":[]`
	tail, err := json.Marshal(envelope)
	if err != nil || !bytes.HasPrefix(tail, []byte(open)) {
		if err != nil {
			log.Printf("JSON encode error: %v", err)
		} else {
			log.Printf("JSON encode error: history envelope does not start with its samples")
		}
		jsonError(w, "internal server error", http.StatusInternalServerError)
		return
	}
	tail = tail[len(open):]

	w.Header().Set("Content-Type", "application/json")
	var buf bytes.Buffer
	sent := false
	flush := func() bool {
		sent = true
		// Writes encoding/json output as application/json (not text/html); the XSS rule doesn't apply.
		// nosemgrep: no-direct-write-to-responsewriter
		_, err := w.Write(buf.Bytes())
		buf.Reset()
		return err == nil
	}
	buf.WriteString(`{"samples":[`)
	for i := range samples {
		encoded, err := json.Marshal(samples[i])
		if err != nil {
			log.Printf("JSON encode error: %v", err)
			if !sent {
				jsonError(w, "internal server error", http.StatusInternalServerError)
			}
			return
		}
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(encoded)
		if buf.Len() >= historyStreamChunk && !flush() {
			return
		}
	}
	buf.WriteByte(']')
	buf.Write(tail)
	buf.WriteByte('\n')
	flush()
}
