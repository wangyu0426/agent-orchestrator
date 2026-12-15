// Package reviewadmission defines the daemon-owned full-review planning seam.
// Implementations select policy sources and pin authority; callers never
// accept a plan or strict-mode selection from reviewer input.
package reviewadmission

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

// Provider selects a complete, server-owned full review plan before an
// automatic reviewer launches, pins the corresponding owner policy snapshot,
// and revalidates it before a recovered run can relaunch.
//
// Returning selected=false leaves the existing legacy review path untouched.
// Implementations must not produce incremental or reviewer-selected plans.
type Provider interface {
	Prepare(context.Context, string, domain.ReviewRun, reviewledger.Ledger) (reviewcontract.RunAuthority, bool, error)
	Pin(context.Context, string, domain.ReviewRun) error
	Revalidate(context.Context, string, domain.ReviewRun) error
}
