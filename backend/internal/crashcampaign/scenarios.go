package crashcampaign

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Refusals. Each means nothing was changed.
var (
	ErrRollbackRefused    = errors.New("crashcampaign: rollback refused")
	ErrAuthorityStale     = errors.New("crashcampaign: authority is stale, expired or used")
	ErrUnsupportedTuple   = errors.New("crashcampaign: unsupported version tuple")
	ErrBrokerNotPermitted = errors.New("crashcampaign: broker permission refused")
	ErrUnsafeResume       = errors.New("crashcampaign: resume refused, effects untraced or held")
)

// Rollback repoints the selector at the previous release. It never rewinds the
// ledger, and refuses when the previous release cannot read a record kind that
// a newer writer already stored.
func Rollback(img Image, previous string, readable map[string]bool) error {
	// One lock spans the scan and the pointer swap, so no writer can store an
	// unreadable kind in between.
	unlock, err := lockFile(img.lock())
	if err != nil {
		return err
	}
	defer unlock()
	recs, err := img.Read()
	if err != nil {
		return err
	}
	for _, r := range recs {
		if !readable[r.Kind] {
			return fmt.Errorf("%w: previous release cannot read %q records", ErrRollbackRefused, r.Kind)
		}
	}
	return img.SetSelector(previous)
}

// Authority is a single-use, expiring, generation-bound approval to resume.
type Authority struct {
	Nonce   string
	Gen     int // lease generation it was issued against
	Expires time.Time
}

// Resume clears the barrier once, for a current and unused authority, and only
// when every effect is traced and none is held.
func Resume(img Image, a Authority, now time.Time) error {
	unlock, err := lockFile(img.lock())
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := img.currentGen()
	if err != nil {
		return err
	}
	if a.Gen != cur || !now.Before(a.Expires) || a.Nonce == "" {
		return ErrAuthorityStale
	}
	recs, err := img.Read()
	if err != nil {
		return err
	}
	if !allTraced(recs) || hasHold(recs) {
		return ErrUnsafeResume
	}
	f, err := os.OpenFile(filepath.Join(img.Dir, "auth-"+a.Nonce), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return ErrAuthorityStale // already used
	}
	_ = f.Close()
	return appendLine(img.ledger(), Record{Kind: KBarrierClear, Gen: cur}, nil)
}

// Tuple is one controller/host/client combination of released generations.
type Tuple struct {
	Controller string
	Host       string
	Client     string
}

// Matrix is the pinned capability matrix: only listed tuples, with only the
// listed operations granted through the broker, are admitted.
type Matrix struct {
	Supported map[Tuple]map[string]bool
}

// Admit refuses unknown tuples (including N-2) and operations the broker was
// not pinned to permit for that tuple. Unknown means refuse.
func (m Matrix) Admit(t Tuple, op string) error {
	ops, ok := m.Supported[t]
	if !ok {
		return fmt.Errorf("%w: %v", ErrUnsupportedTuple, t)
	}
	if !ops[op] {
		return fmt.Errorf("%w: %q for %v", ErrBrokerNotPermitted, op, t)
	}
	return nil
}
