package session

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/cifailure"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

func TestAttachCITriageShowsOnlyCurrentHeadAndFailingChecks(t *testing.T) {
	summary := PRSummary{CI: PRCISummary{FailingChecks: []PRFailingCheck{{Name: "go", URL: "https://run/1"}, {Name: "lint"}}}}
	attachCITriage(&summary, "H1", []cifailure.Incident{
		{HeadSHA: "h1", CheckName: "go", State: cifailure.StateBlocked, Reason: "retry budget exhausted", Attempts: 2, RunURL: "https://run/job/5"},
		{HeadSHA: "OLD", CheckName: "lint", State: cifailure.StateBlocked, Reason: "stale head"},
		{HeadSHA: "H1", CheckName: "lint", State: cifailure.StateActionable},
	})
	tr := summary.CI.FailingChecks[0].Triage
	want := contract.PullRequestCheckTriage{State: "blocked", Reason: "retry budget exhausted", Attempts: 2, RunURL: "https://run/job/5"}
	if tr == nil || *tr != want {
		t.Fatalf("triage = %+v, want %+v", tr, want)
	}
	if summary.CI.FailingChecks[1].Triage != nil {
		t.Fatal("other-head and actionable incidents must not be shown")
	}
}
