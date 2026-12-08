package ports

import (
	"context"
	"sync/atomic"
)

// TrackerRequestCounter counts provider HTTP requests made under a context.
// The dependency scheduler uses it to report per-phase request cost.
type TrackerRequestCounter struct{ n atomic.Int64 }

// Load returns the number of requests counted so far.
func (c *TrackerRequestCounter) Load() int64 {
	if c == nil {
		return 0
	}
	return c.n.Load()
}

type trackerRequestCounterKey struct{}

// WithTrackerRequestCounter returns a context whose tracker requests are
// counted by the returned counter. A nested call replaces the outer counter
// for the derived context only.
func WithTrackerRequestCounter(ctx context.Context) (context.Context, *TrackerRequestCounter) {
	counter := &TrackerRequestCounter{}
	return context.WithValue(ctx, trackerRequestCounterKey{}, counter), counter
}

// CountTrackerRequest records one provider HTTP request against the counter
// carried by ctx, if any. Tracker adapters call it once per request sent.
func CountTrackerRequest(ctx context.Context) {
	if counter, ok := ctx.Value(trackerRequestCounterKey{}).(*TrackerRequestCounter); ok {
		counter.n.Add(1)
	}
}
