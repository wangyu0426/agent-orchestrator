package reviewauthority

import (
	"context"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

func TestFullReviewProviderWithoutSelectorKeepsLegacyAdmission(t *testing.T) {
	provider := NewFullReviewPlanProvider(nil, nil)
	authority, selected, err := provider.Prepare(context.Background(), "project-1", domain.ReviewRun{
		ID: "run-1", TriggerSource: domain.ReviewTriggerAuto,
	}, reviewledger.Ledger{})
	if err != nil {
		t.Fatalf("Prepare returned error: %v", err)
	}
	if selected {
		t.Fatal("strict plan selected without a server-controlled selector")
	}
	if authority.RunID != "" || authority.PlanDigest != "" {
		t.Fatalf("unselected plan returned authority: %+v", authority)
	}
}
