package collector

import (
	"context"
	"time"
)

// tickedCollector drives a container collector as Collector.Collect does, one
// tick for each collect, with a runtime that answers before the counters are
// read.
type tickedCollector struct {
	*containerCollector
	now   func() time.Time
	last  time.Time
	stats []ContainerStats
}

func ticked(cc *containerCollector) *tickedCollector {
	return &tickedCollector{containerCollector: cc, now: time.Now}
}

// Latest returns what the last tick read.
func (cc *tickedCollector) Latest() []ContainerStats { return cc.stats }

func (cc *tickedCollector) collect() {
	now, elapsed := cc.now(), 1.0
	if e := now.Sub(cc.last).Seconds(); !cc.last.IsZero() && e > 0 {
		elapsed = e
	}
	cc.last = now
	defer cc.discover()()
	cc.Prepare(now)
	cc.idle()
	cc.stats = cc.Collect(now, elapsed)
}

// discover runs the discovery until the function it returns is called, which
// waits for a listing that runs.
func (cc *tickedCollector) discover() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		cc.disc.run(ctx)
	}()
	return func() {
		cc.idle()
		cancel()
		<-stopped
	}
}

// idle waits until no listing runs.
func (cc *tickedCollector) idle() {
	cc.disc.mu.Lock()
	running := cc.disc.running
	cc.disc.mu.Unlock()
	if running != nil {
		<-running
	}
}
