package execevents

import (
	"sort"
	"sync"
)

// Counters are low-cardinality aggregates. Label values come from a closed
// allowlist per label; anything else folds into OtherLabel, and the total
// number of series is capped, so IDs can never become metric labels.
type Counters struct {
	mu        sync.Mutex
	names     map[string]bool
	allowed   map[string]map[string]bool
	maxSeries int
	series    map[string]uint64
	overflow  uint64
}

// OtherLabel is the folded value for anything outside the allowlist.
const OtherLabel = "other"

// OverflowKey counts increments refused by the series cap.
const OverflowKey = "_overflow"

// NewCounters builds counters. names is the closed set of metric names and
// allowed maps a label name to its permitted values.
func NewCounters(names []string, allowed map[string][]string, maxSeries int) *Counters {
	c := &Counters{names: map[string]bool{}, allowed: map[string]map[string]bool{}, maxSeries: maxSeries, series: map[string]uint64{}}
	for _, n := range names {
		c.names[n] = true
	}
	for l, vs := range allowed {
		m := map[string]bool{}
		for _, v := range vs {
			m[v] = true
		}
		c.allowed[l] = m
	}
	return c
}

// DefaultCounters labels by kind and disposition only.
func DefaultCounters() *Counters {
	ks := make([]string, 0, len(kinds))
	for k := range kinds {
		ks = append(ks, string(k))
	}
	sort.Strings(ks)
	return NewCounters([]string{"events_total"}, map[string][]string{
		"kind": ks,
		"disposition": {"applied", "held", "rejected", "deduped", "unknown_effect",
			"fenced", "replayed"},
	}, 256)
}

// Inc adds one to name{labels}. Label pairs are name, value, name, value.
func (c *Counters) Inc(name string, labels ...string) {
	// Names and label names are fixed allowlists so identifiers can never
	// enter series metadata; unknown label values fold to OtherLabel.
	if !c.names[name] {
		name = OtherLabel
	}
	key := name
	for i := 0; i+1 < len(labels); i += 2 {
		set, ok := c.allowed[labels[i]]
		if !ok {
			continue
		}
		v := labels[i+1]
		if !set[v] {
			v = OtherLabel
		}
		key += "|" + labels[i] + "=" + v
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.series[key]; !ok && len(c.series) >= c.maxSeries {
		c.overflow++
		return
	}
	c.series[key]++
}

// ObserveEvent counts an emitted event by kind and disposition.
func (c *Counters) ObserveEvent(e Event) {
	c.Inc("events_total", "kind", string(e.Kind), "disposition", e.Disposition)
}

// Snapshot returns a copy of every series plus the overflow count.
func (c *Counters) Snapshot() map[string]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]uint64, len(c.series)+1)
	for k, v := range c.series {
		out[k] = v
	}
	if c.overflow > 0 {
		out[OverflowKey] = c.overflow
	}
	return out
}
