package workerquota

import (
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

var (
	lrAgy   = Target{Harness: domain.HarnessAgy, Model: "a"}
	lrCodex = Target{Harness: domain.HarnessCodex, Model: "c"}
	lrFree  = Target{Harness: domain.HarnessOpenCode, Model: "opencode/x-flash-free"}
)

func TestLastResortGateRequiresBothPoolsConfirmedExhausted(t *testing.T) {
	lr, err := NewLastResort([]Target{lrFree}, []string{"p"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name      string
		targets   []Target
		exhausted map[Target]bool
		want      bool
	}{
		{"both exhausted", []Target{lrCodex, lrAgy}, map[Target]bool{lrCodex: true, lrAgy: true}, true},
		{"codex eligible", []Target{lrCodex, lrAgy}, map[Target]bool{lrAgy: true}, false},
		{"agy eligible", []Target{lrCodex, lrAgy}, map[Target]bool{lrCodex: true}, false},
		{"unknown evidence", []Target{lrCodex, lrAgy}, map[Target]bool{}, false},
		{"agy pool not configured", []Target{lrCodex}, map[Target]bool{lrCodex: true}, false},
		{"codex pool not configured", []Target{lrAgy}, map[Target]bool{lrAgy: true}, false},
	}
	for _, tc := range cases {
		if got := lr.Eligible(tc.targets, tc.exhausted); got != tc.want {
			t.Errorf("%s: Eligible = %v, want %v", tc.name, got, tc.want)
		}
	}
	if (*LastResort)(nil).Eligible([]Target{lrCodex, lrAgy}, map[Target]bool{lrCodex: true, lrAgy: true}) {
		t.Error("nil pool must never be eligible")
	}
}

func TestLastResortValidationFailsClosed(t *testing.T) {
	bad := []Target{
		{Harness: domain.HarnessCodex, Model: "x-free"},
		{Harness: domain.HarnessOpenCode, Model: ""},
		{Harness: domain.HarnessOpenCode, Model: "opencode/paid-model"},
		{Harness: domain.HarnessOpenCode, Model: "x-free", Account: "acct"},
	}
	for _, r := range bad {
		if _, err := NewLastResort([]Target{r}, []string{"p"}); err == nil {
			t.Errorf("route %+v accepted", r)
		}
	}
	for _, p := range [][]string{nil, {"*"}, {" "}} {
		if _, err := NewLastResort([]Target{lrFree}, p); err == nil {
			t.Errorf("projects %v accepted", p)
		}
	}
}

func TestRouteCooldownsAreBounded(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c := NewRouteCooldowns()
	c.Block(lrFree, time.Time{}, now)
	if !c.Blocked(lrFree, now.Add(DefaultLastResortCooldown-time.Second)) || c.Blocked(lrFree, now.Add(DefaultLastResortCooldown)) {
		t.Fatal("default cooldown not applied")
	}
	c.Block(lrFree, now.Add(100*24*time.Hour), now)
	if c.Blocked(lrFree, now.Add(MaxLastResortCooldown)) {
		t.Fatal("cooldown exceeded cap")
	}
}
