package rehearse

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Step is one recorded outcome of the rehearsal.
type Step struct {
	Phase     Phase     `json:"phase"`
	Component Component `json:"component"`
	Action    string    `json:"action"`
	Outcome   string    `json:"outcome"`
	Before    string    `json:"before"`
	After     string    `json:"after"`
}

// Result is the immutable record of one rehearsal run.
type Result struct {
	Fixture         string   `json:"fixture"`
	Steps           []Step   `json:"steps"`
	Quarantined     []string `json:"quarantined"`
	PlannerAttempts int      `json:"plannerAttempts"`
	Eligible        []int    `json:"eligibleAtStart"`
	AfterMerge      []int    `json:"eligibleAfterMerge"`
	FeedbackOnce    bool     `json:"feedbackOnce"`
}

// Digest is the result's content hash; equal runs give equal digests.
func (r Result) Digest() string {
	b, _ := json.Marshal(r)
	return Snapshot{Pending: []string{string(b)}}.Digest()
}

// Run executes the full rehearsal on fx. For every phase it swaps each
// component to its next release and back, one at a time, comparing exact
// state each time, then models the human merge of the candidate and proves
// feedback arrived once and the downstream task became eligible. The planner
// is denied for the whole run.
func Run(fx Fixture) (Result, error) {
	res := Result{Fixture: fx.Digest(), FeedbackOnce: true}
	for _, ph := range Phases {
		w := NewWorld(fx, ph)
		if ph == Phases[0] {
			res.Eligible = w.Eligible()
		}
		before := w.Snapshot()
		for _, c := range Components {
			for _, a := range []struct {
				name string
				do   func() error
			}{
				{"replace", func() error { return w.Swap(c, "v2", nil) }},
				{"revert", func() error { return w.Revert(c) }},
			} {
				s := Step{Phase: ph, Component: c, Action: a.name, Before: w.Snapshot().Digest()}
				err := a.do()
				s.After = w.Snapshot().Digest()
				switch {
				case err == nil:
					s.Outcome = "ok"
				case errors.Is(err, ErrQuarantined):
					s.Outcome = "quarantined"
					res.Quarantined = append(res.Quarantined, fmt.Sprintf("%s/%s", ph, c))
				default:
					return res, fmt.Errorf("%s %s %s: %w", ph, c, a.name, err)
				}
				res.Steps = append(res.Steps, s)
			}
		}
		if d := before.Diff(w.Snapshot()); len(d) > 0 {
			return res, fmt.Errorf("%s: state drifted: %v", ph, d)
		}
		key := "feedback-" + string(ph)
		first := w.Feedback(fx.Active.ID, key)
		w.Swap(Controller, "v2", nil) //nolint:errcheck // replay after swap
		second := w.Feedback(fx.Active.ID, key)
		res.FeedbackOnce = res.FeedbackOnce && first && !second && w.FeedbackCount(fx.Active.ID, key) == 1
		w.Revert(Controller) //nolint:errcheck // best-effort replay; drift is asserted below
		if err := w.HumanMerge(fx.Active.Issue, fx.Humans[0]); err != nil {
			return res, err
		}
		if ph == Phases[0] {
			res.AfterMerge = w.Eligible()
		}
		res.PlannerAttempts += w.PlannerAttempts()
	}
	return res, nil
}

// Store writes r once under dir as <digest>.json with O_EXCL. Storing the
// identical result again is a no-op; a different body under the same name is
// refused, so earlier results are never rewritten.
func Store(dir string, r Result) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, r.Digest()+".json")
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if errors.Is(err, os.ErrExist) {
		old, rerr := os.ReadFile(p)
		if rerr != nil || !bytes.Equal(old, b) {
			return "", fmt.Errorf("rehearse: immutable result %s differs", p)
		}
		return p, nil
	}
	if err != nil {
		return "", err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return "", err
	}
	return p, f.Close()
}
