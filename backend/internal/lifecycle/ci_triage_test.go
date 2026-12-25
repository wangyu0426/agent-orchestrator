package lifecycle

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Worker dispatch decision: only failures without an infrastructure triage
// verdict reach the CI nudge, and a mixed set keeps its actionable member.
func TestFailedPRChecksSkipsInfraTriagedFailures(t *testing.T) {
	checks := []ports.PRCheckObservation{
		{Name: "go / chat-provider-darwin", Status: domain.PRCheckFailed, TriageState: ports.CheckTriageRetrying},
		{Name: "go / blocked", Status: domain.PRCheckFailed, TriageState: ports.CheckTriageBlocked},
		{Name: "go / test", Status: domain.PRCheckFailed},
		{Name: "lint", Status: domain.PRCheckPassed},
	}
	got := failedPRChecks(checks)
	if len(got) != 1 || got[0].Name != "go / test" {
		t.Fatalf("failedPRChecks = %+v", got)
	}
	if only := failedPRChecks(checks[:2]); len(only) != 0 {
		t.Fatalf("infra-only failures must not wake the worker: %+v", only)
	}
}
