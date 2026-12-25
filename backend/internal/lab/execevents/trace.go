package execevents

import (
	"sort"
	"time"
)

// Chain is the ordered evidence for one trace, possibly written by several
// process versions.
type Chain struct {
	TraceID  string
	Events   []Event
	Versions []string
	// Complete is true when a decision is followed by a receipt.
	Complete bool
	// Gaps list problems found: "missing_receipt", "missing_decision",
	// "receipt_before_decision", "multiple_receipts".
	Gaps []string
}

// Follow joins every event with traceID and reports whether the effect reached a receipt. pendingAfter is
// how long a decision may wait for its receipt before being a gap; zero never
// flags it. now supplies the reference time.
func Follow(events []Event, traceID string, now time.Time, pendingAfter time.Duration) Chain {
	ch := Chain{TraceID: traceID}
	for _, e := range events {
		if e.TraceID == traceID {
			ch.Events = append(ch.Events, e)
		}
	}
	sort.SliceStable(ch.Events, func(i, j int) bool { return ch.Events[i].Time.Before(ch.Events[j].Time) })
	seen := map[string]bool{}
	var dec, rec []Event
	for _, e := range ch.Events {
		if e.Version != "" && !seen[e.Version] {
			seen[e.Version] = true
			ch.Versions = append(ch.Versions, e.Version)
		}
		switch e.Kind {
		case KindDecision:
			dec = append(dec, e)
		case KindReceipt:
			rec = append(rec, e)
		}
	}
	if len(rec) > 1 {
		ch.Gaps = append(ch.Gaps, "multiple_receipts")
	}
	if len(ch.Events) > 0 && len(dec) == 0 {
		ch.Gaps = append(ch.Gaps, "missing_decision")
	}
	if len(dec) > 0 && len(rec) == 0 {
		if pendingAfter > 0 && now.Sub(dec[0].Time) > pendingAfter {
			ch.Gaps = append(ch.Gaps, "missing_receipt")
		}
	}
	if len(dec) > 0 && len(rec) > 0 {
		if rec[0].Time.Before(dec[0].Time) {
			ch.Gaps = append(ch.Gaps, "receipt_before_decision")
		} else {
			ch.Complete = len(rec) == 1
		}
	}
	return ch
}

// Traces lists distinct trace IDs in first-seen order.
func Traces(events []Event) []string {
	var out []string
	seen := map[string]bool{}
	for _, e := range events {
		if e.TraceID != "" && !seen[e.TraceID] {
			seen[e.TraceID] = true
			out = append(out, e.TraceID)
		}
	}
	return out
}
