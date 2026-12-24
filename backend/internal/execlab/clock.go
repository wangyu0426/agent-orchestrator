package execlab

import (
	"sync"
	"time"
)

// Clock is the fixture's virtual tracker clock. Real elapsed time never feeds
// results, so reports stay deterministic.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock starts at a fixed epoch.
func NewClock() *Clock {
	return &Clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// Now returns the virtual time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves virtual time forward.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}
