package crashcampaign

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// Ops are the crash boundaries of the matrix. Each is crashed before and after.
var Ops = []string{"tx", "send", "ack", "release", "sync", "switch", "resume"}

// Phases of a boundary.
const (
	Before = "before"
	After  = "after"
)

// Exit codes of a child process.
const (
	ExitOK     = 0
	ExitFenced = 3
	ExitFail   = 4
	ExitCrash  = 137
)

// ChildEnv carries a JSON-encoded Spec into a child process.
const ChildEnv = "AO_CRASHCAMPAIGN_CHILD"

// Spec tells one child process what to do.
type Spec struct {
	Dir     string   `json:"dir"`
	Role    string   `json:"role"` // "worker" or "stale"
	Effects []string `json:"effects"`
	// Crash kills the process at the Hit-th occurrence of Op in Phase.
	CrashOp    string `json:"crashOp,omitempty"`
	CrashPhase string `json:"crashPhase,omitempty"`
	CrashHit   int    `json:"crashHit,omitempty"`
	// SyncFailHit makes the Nth journal sync fail instead of crashing.
	SyncFailHit int `json:"syncFailHit,omitempty"`
	// Deny makes the provider refuse every send: "quota" or "credential".
	Deny     string  `json:"deny,omitempty"`
	StaleGen int     `json:"staleGen,omitempty"`
	Defects  Defects `json:"defects,omitempty"`
}

// MaybeRunChild runs a child role and exits when ChildEnv is set. Call it first
// in TestMain or a helper binary's main.
func MaybeRunChild() {
	raw := os.Getenv(ChildEnv)
	if raw == "" {
		return
	}
	var s Spec
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(ExitFail)
	}
	err := RunChild(s)
	switch {
	case err == nil:
		os.Exit(ExitOK)
	case errors.Is(err, ErrFenced):
		os.Exit(ExitFenced)
	default:
		fmt.Fprintln(os.Stderr, err)
		os.Exit(ExitFail)
	}
}

type runner struct {
	s     Spec
	img   Image
	hits  map[string]int
	syncs int
}

func (r *runner) crashPoint(op, phase string) {
	if r.s.CrashOp != op || r.s.CrashPhase != phase {
		return
	}
	r.hits[op+phase]++
	if r.hits[op+phase] == r.s.CrashHit {
		os.Exit(ExitCrash) // abrupt: no defers, no flush beyond what was synced
	}
}

func (r *runner) step(op string, f func() error) error {
	r.crashPoint(op, Before)
	if err := f(); err != nil {
		return err
	}
	r.crashPoint(op, After)
	return nil
}

func (r *runner) syncHook(phase string) error {
	if phase == Before {
		r.syncs++
		if r.s.SyncFailHit > 0 && r.syncs == r.s.SyncFailHit {
			return ErrSyncFailed
		}
	}
	r.crashPoint("sync", phase)
	return nil
}

func (r *runner) tx(rec Record) error {
	return r.step("tx", func() error { return r.img.Append(rec, r.s.Defects, r.syncHook) })
}

// RunChild is the worker or stale-owner body. It may exit the process.
func RunChild(s Spec) error {
	r := &runner{s: s, img: Image{Dir: s.Dir}, hits: map[string]int{}}
	if s.Role == "stale" {
		return r.stale()
	}
	var gen int
	if err := r.step("tx", func() (err error) {
		gen, err = r.img.Take("worker", r.syncHook)
		return err
	}); err != nil {
		return err
	}
	if err := r.tx(Record{Kind: KBarrierSet, Gen: gen}); err != nil {
		return err
	}
	for _, e := range s.Effects {
		if err := r.effect(gen, e); err != nil {
			return err
		}
	}
	if err := r.step("release", func() error {
		return r.img.Append(Record{Kind: KRelease, Gen: gen, Owner: "worker"}, s.Defects, r.syncHook)
	}); err != nil {
		return err
	}
	if err := r.step("switch", func() error { return r.img.SetSelector("B") }); err != nil {
		return err
	}
	return r.step("resume", func() error {
		recs, err := r.img.Read()
		if err != nil {
			return err
		}
		if !allTraced(recs) || hasHold(recs) {
			return nil // unknown or held means hold: the barrier stays
		}
		return r.img.Append(Record{Kind: KBarrierClear, Gen: gen}, s.Defects, r.syncHook)
	})
}

func (r *runner) effect(gen int, e string) error {
	if err := r.tx(Record{Kind: KIntent, Gen: gen, Effect: e}); err != nil {
		return err
	}
	if r.s.Deny != "" {
		return r.tx(Record{Kind: KHold, Gen: gen, Effect: e, Reason: r.s.Deny})
	}
	if err := r.tx(Record{Kind: KSendBegin, Gen: gen, Effect: e}); err != nil {
		return err
	}
	if err := r.step("send", func() error { return r.img.Deliver(e, gen) }); err != nil {
		return err
	}
	return r.step("ack", func() error {
		return r.img.Append(Record{Kind: KReceipt, Gen: gen, Effect: e}, r.s.Defects, r.syncHook)
	})
}

// stale replays an old generation's send path after a newer owner exists.
func (r *runner) stale() error {
	for _, e := range r.s.Effects {
		if err := r.img.Append(Record{Kind: KSendBegin, Gen: r.s.StaleGen, Effect: e}, r.s.Defects, nil); err != nil {
			return err
		}
		if err := r.img.Deliver(e, r.s.StaleGen); err != nil {
			return err
		}
		if err := r.img.Append(Record{Kind: KReceipt, Gen: r.s.StaleGen, Effect: e}, r.s.Defects, nil); err != nil {
			return err
		}
	}
	return nil
}

// allTraced reports whether every accepted intent has a receipt or a hold.
func allTraced(recs []Record) bool {
	state := map[string]bool{}
	for _, r := range recs {
		switch r.Kind {
		case KIntent:
			if _, ok := state[r.Effect]; !ok {
				state[r.Effect] = false
			}
		case KReceipt, KHold:
			state[r.Effect] = true
		}
	}
	for _, ok := range state {
		if !ok {
			return false
		}
	}
	return true
}

// hasHold reports whether any effect is held.
func hasHold(recs []Record) bool {
	for _, r := range recs {
		if r.Kind == KHold {
			return true
		}
	}
	return false
}
