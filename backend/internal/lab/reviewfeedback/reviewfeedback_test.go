package reviewfeedback

import (
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/cmdoutbox"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func verdict() Verdict {
	return Verdict{PRURL: "https://x/pr/1", RunID: "run-1", TargetSHA: "abc", Verdict: domain.VerdictChangesRequested, BodyDigest: cmdoutbox.Digest([]byte("body"))}
}

func TestPlanOrderedAndDeterministic(t *testing.T) {
	a, err := Plan(verdict())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Plan(verdict())
	want := []string{KindDebit, KindPublish, KindHandoff}
	for i := range a {
		if a[i].Kind != want[i] || a[i].ID() != b[i].ID() || a[i].Digest != b[i].Digest {
			t.Fatalf("step %d not deterministic/ordered: %+v", i, a[i])
		}
		if err := a[i].Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlanRejectsNonAuthoritative(t *testing.T) {
	for _, vd := range []domain.ReviewVerdict{"", "failed", "cancelled"} {
		v := verdict()
		v.Verdict = vd
		if _, err := Plan(v); !errors.Is(err, ErrNotAuthoritative) {
			t.Fatalf("verdict %q err = %v", vd, err)
		}
	}
	v := verdict()
	v.RunID = ""
	if _, err := Plan(v); !errors.Is(err, cmdoutbox.ErrInvalidIntent) {
		t.Fatalf("err = %v", err)
	}
}

func TestGate(t *testing.T) {
	ok := Evidence{TargetSHA: "a", CurrentHead: "a", WorkerLive: true}
	cases := []struct {
		name string
		mut  func(*Evidence)
		want Decision
	}{
		{"deliver", func(*Evidence) {}, Deliver},
		{"duplicate", func(e *Evidence) { e.Delivered = true }, Skip},
		{"head changed", func(e *Evidence) { e.CurrentHead = "b" }, Skip},
		{"head unknown", func(e *Evidence) { e.CurrentHead = "" }, Hold},
		{"blocked tui", func(e *Evidence) { e.InputBlocked = true }, Hold},
		{"operator request", func(e *Evidence) { e.OperatorRequestPending = true }, Hold},
		{"pending report", func(e *Evidence) { e.ReportPending = true }, Hold},
		{"worker gone", func(e *Evidence) { e.WorkerLive = false }, Hold},
	}
	for _, c := range cases {
		e := ok
		c.mut(&e)
		if got, _ := Gate(e); got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}
