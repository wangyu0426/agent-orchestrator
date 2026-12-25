package ports

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/cifailure"
)

// Check triage states carried on SCMCheckObservation.TriageState. A non-empty
// state means the failure is not for the worker: infrastructure evidence is
// being retried, needs a human, or a newer run superseded it.
const (
	CheckTriageRetrying   = "retrying"
	CheckTriageBlocked    = "blocked"
	CheckTriageSuperseded = "superseded"
	// CheckTriagePending means evidence could not be read this poll (transient
	// provider error); the next poll retries, and the worker is not woken.
	CheckTriagePending = "pending"
)

// SCMCheckEvidenceReader is the optional provider capability that reads the
// job/step/annotation evidence cifailure.Classify needs.
type SCMCheckEvidenceReader interface {
	FetchCheckEvidence(ctx context.Context, repo SCMRepo, check SCMCheckObservation) (cifailure.Evidence, error)
}

// SCMCheckRerunner is the optional provider capability that reruns one failed
// CI job (and the jobs that depend on it). It returns an error wrapping
// ErrSCMForbidden when the credential may not rerun, ErrSCMUnsupported when the
// provider cannot.
type SCMCheckRerunner interface {
	RerunCheck(ctx context.Context, repo SCMRepo, check SCMCheckObservation) error
}
