package verifyexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Rollback reverts the typed units and the selector pointer to the retained
// previous release, and nothing else. It never restores, rewinds or migrates
// the store, so every newer write survives, and it never touches the barrier:
// admission stays held until a later verified resume. It is refused, changing
// nothing, unless the previous release can honor the current schema, every
// pending effect and the active plan. It never resumes after a crash: Status
// reports the actual state and a new owner decision is required.
func (v *Verifier) Rollback(ctx context.Context, in Input, a Authorization) (Status, error) {
	if err := v.check(in); err != nil {
		return Status{}, err
	}
	if err := os.MkdirAll(v.dir(), 0o700); err != nil {
		return Status{}, err
	}
	unlock, err := acquire(filepath.Join(v.dir(), "lock"))
	if err != nil {
		return Status{}, err
	}
	defer unlock()
	p := in.Plan
	if err := a.check(v.c.Approver, p, ActionRollback, v.c.Identity, v.c.Now()); err != nil {
		return Status{}, err
	}
	if a.Approver == p.Executor {
		return Status{}, ErrNotAuthorized
	}
	j, jerr := openJournal(v.journalPath(p.ID))
	if jerr != nil {
		return v.status(ctx, in, &journal{}, jerr), fmt.Errorf("%w: %w", ErrRollbackBlocked, jerr)
	}
	if j.usedNonce(string(ActionRollback), a.Nonce) {
		return Status{}, ErrNonceUsed
	}
	// Pin the barrier before judging it, so no other actor can release admission
	// between this check and the unit stops. It is held until rollback ends.
	unpin, err := v.c.Barriers.Pin(ctx, p.Barrier.PlanID, p.Barrier.Epoch)
	if err != nil {
		return Status{}, fmt.Errorf("%w: barrier cannot be pinned: %w", ErrRollbackBlocked, err)
	}
	defer unpin()
	st := v.status(ctx, in, j, nil)
	if st.Phase != phaseSwitched {
		return st, fmt.Errorf("%w: phase is %s", ErrRollbackUsed, st.Phase)
	}
	// The barrier, selector and host inventory must be exactly as the switch left
	// them; a rollback is not a repair for an unknown state.
	for _, h := range st.Holds {
		switch h.Code {
		case HoldBarrier, HoldBarrierReleased, HoldSelector, HoldHosts, HoldReleaseEvidence:
			return st, fmt.Errorf("%w: %s: %s", ErrRollbackBlocked, h.Code, h.Detail)
		}
	}
	if !st.Rollback.Compatible {
		_ = v.record(j, evHeld, map[string]string{"holds": holdCodes(st.Holds), "rollback": "refused",
			"reason": strings.Join(st.Rollback.Reasons, "; ")})
		return st, fmt.Errorf("%w: %s", ErrRollbackBlocked, strings.Join(st.Rollback.Reasons, "; "))
	}
	hs, err := v.c.Units.Hosts(ctx)
	if err != nil {
		return st, fmt.Errorf("%w: host inventory: %w", ErrRollbackBlocked, err)
	}
	stop := map[string]bool{}
	for _, u := range p.Units {
		stop[u.Name] = true
	}
	for _, h := range hs {
		if h.Scope == "" || h.BirthID == "" || stop[h.Scope] {
			return st, fmt.Errorf("%w: host %q shares or lacks a scope", ErrRollbackBlocked, h.BirthID)
		}
	}
	if err := v.record(j, evRollbackBeg, map[string]string{"action": string(ActionRollback), "nonce": a.Nonce,
		"approver": a.Approver, "plan": p.Digest(), "from": p.Selector.ToRelease, "to": p.Selector.FromRelease}); err != nil {
		return st, err
	}
	if err := v.revert(ctx, in); err != nil {
		if !errors.Is(err, ErrCrashed) {
			_ = j.append(evRollbackFail, map[string]string{"error": err.Error(), "admission": "held"})
		}
		return v.status(ctx, in, j, nil), err
	}
	if err := v.record(j, evRollbackDone, map[string]string{"release": p.Selector.FromRelease, "admission": "held"}); err != nil {
		return st, err
	}
	return v.status(ctx, in, j, nil), nil
}

func (v *Verifier) revert(ctx context.Context, in Input) error {
	p := in.Plan
	for _, u := range p.Units {
		if err := v.c.Units.Stop(ctx, u.Name); err != nil {
			return fmt.Errorf("stop %s: %w", u.Name, err)
		}
	}
	if err := v.crash("stopped"); err != nil {
		return err
	}
	next := v.link() + ".next"
	if err := os.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Symlink(filepath.Join("releases", p.Selector.FromRelease), next); err != nil {
		return err
	}
	if err := os.Rename(next, v.link()); err != nil {
		return err
	}
	if err := v.crash("swapped"); err != nil {
		return err
	}
	for _, u := range p.Units {
		if err := v.c.Units.Start(ctx, u.Name, p.Selector.FromRelease); err != nil {
			return fmt.Errorf("start %s: %w", u.Name, err)
		}
	}
	for _, u := range p.Units {
		r, err := v.c.Units.Running(ctx, u.Name)
		if err != nil || r.Digest != u.FromDigest {
			return fmt.Errorf("unit %s is not running the previous digest after rollback", u.Name)
		}
	}
	return nil
}

// ResumeResult is the outcome of a resume.
type ResumeResult struct {
	// Cleared is true when this call performed the clear.
	Cleared bool
	// Already is true when the plan had been resumed before; nothing was done.
	Already bool
}

// Resume compare-and-clears the plan's own drain barrier once. It requires a
// fresh healthy receipt for this plan, epoch and release, a status that is
// still healthy now, and a valid unexpired single-use authorization. Any open
// hold keeps the barrier. Repeating it, with any nonce, converges without a
// second clear. A crash between the clear and its record is completed by
// repeating the same authorization.
func (v *Verifier) Resume(ctx context.Context, in Input, a Authorization) (ResumeResult, error) {
	if err := v.check(in); err != nil {
		return ResumeResult{}, err
	}
	if err := os.MkdirAll(v.dir(), 0o700); err != nil {
		return ResumeResult{}, err
	}
	unlock, err := acquire(filepath.Join(v.dir(), "lock"))
	if err != nil {
		return ResumeResult{}, err
	}
	defer unlock()
	p := in.Plan
	j, jerr := openJournal(v.journalPath(p.ID))
	if jerr != nil {
		return ResumeResult{}, fmt.Errorf("%w: %w", ErrHeld, jerr)
	}
	if j.has(evResumed) {
		return ResumeResult{Already: true}, nil
	}
	if err := a.check(v.c.Approver, p, ActionResume, v.c.Identity, v.c.Now()); err != nil || a.Approver == p.Executor {
		if err == nil {
			err = ErrNotAuthorized
		}
		return ResumeResult{}, err
	}
	begun, retry := j.last(evResumeBegin)
	if retry && begun.Fields["nonce"] != a.Nonce {
		return ResumeResult{}, ErrNonceUsed
	}
	if !retry && j.usedNonce(string(ActionResume), a.Nonce) {
		return ResumeResult{}, ErrNonceUsed
	}
	st := v.status(ctx, in, j, nil)
	if !st.Healthy {
		return ResumeResult{}, fmt.Errorf("%w: %s", ErrHeld, holdCodes(st.Holds))
	}
	if !retry {
		if err := v.freshReceipt(j, in, st.Target); err != nil {
			return ResumeResult{}, err
		}
		if err := v.record(j, evResumeBegin, map[string]string{"action": string(ActionResume), "nonce": a.Nonce,
			"approver": a.Approver, "plan": p.Digest(), "epoch": fmt.Sprint(p.Barrier.Epoch)}); err != nil {
			return ResumeResult{}, err
		}
	}
	if err := v.crash("before:clear"); err != nil {
		return ResumeResult{}, err
	}
	if err := v.c.Barriers.CompareAndClear(ctx, p.Barrier.PlanID, p.Barrier.Epoch); err != nil {
		// The barrier is not cleared by us on error: remain held, recoverable by
		// repeating the same authorization.
		return ResumeResult{}, fmt.Errorf("%w: clear: %w", ErrHeld, err)
	}
	if err := v.record(j, evResumed, map[string]string{"plan": p.Digest(), "target": st.Target}); err != nil {
		return ResumeResult{}, err
	}
	return ResumeResult{Cleared: true}, nil
}
