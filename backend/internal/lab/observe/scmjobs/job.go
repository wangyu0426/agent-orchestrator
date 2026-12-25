package scmjobs

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Operation is one of the fixed read operations an executor may run. There is
// no generic request or proxy operation, and none that mutates the provider.
type Operation string

// The fixed read operations.
const (
	OpRepoPRListGuard         Operation = "repo_pr_list_guard"
	OpListPRsByRepo           Operation = "list_prs_by_repo"
	OpCommitChecksGuard       Operation = "commit_checks_guard"
	OpFetchPullRequests       Operation = "fetch_pull_requests"
	OpFetchReviewThreads      Operation = "fetch_review_threads"
	OpFetchFailedCheckLogTail Operation = "fetch_failed_check_log_tail"
)

// Bounds on one job. They keep a single job's provider cost and result size
// predictable, so a caller cannot widen a read through the envelope.
const (
	MaxBatch        = 25  // same as the observer's provider batch size
	DefaultPageSize = 100 // PRs per page of list_prs_by_repo
	MaxPageSize     = 100
	maxFieldLen     = 512
)

// Job is one bounded read. The zero value is invalid.
type Job struct {
	// ID is chosen by the daemon and echoed in the result; retries reuse it.
	ID string
	// Operation selects the read.
	Operation Operation
	// SourceGeneration is the executor generation the daemon expects. A
	// generation the executor does not hold is rejected, so a revoked or
	// superseded source cannot answer.
	SourceGeneration string
	// Repo is the single repository the job reads. For pull-request operations
	// every PR ref must belong to it.
	Repo ports.SCMRepo
	// PRs are the subjects of fetch_pull_requests (1..MaxBatch) and
	// fetch_review_threads (exactly one).
	PRs []ports.SCMPRRef
	// ExpectedHeads optionally pins the head SHA the daemon last saw for
	// PRs[i]. A fetched PR whose head differs is withheld as stale. Empty or
	// absent means no expectation.
	ExpectedHeads []string
	// HeadSHA is the commit read by commit_checks_guard.
	HeadSHA string
	// ETag is the conditional-request validator for the two guards.
	ETag string
	// UpdatedAfter bounds list_prs_by_repo to PRs updated since then.
	UpdatedAfter time.Time
	// Check names the failed check for fetch_failed_check_log_tail.
	Check ports.SCMCheckObservation
	// PageToken continues a list_prs_by_repo read. It is opaque, bound to this
	// job's operation, repository, generation and bound, and must come from a
	// previous Result.
	PageToken string
	// PageSize caps PRs per list_prs_by_repo page; zero means DefaultPageSize.
	PageSize int
}

// Errors returned by Validate and the executors. Rejections are about the job
// or result, never about provider outcomes, which travel in the envelope.
var (
	ErrInvalidJob       = errors.New("scmjobs: invalid job")
	ErrUnknownOperation = errors.New("scmjobs: unknown operation")
	ErrUnknownSource    = errors.New("scmjobs: unknown source generation")
	ErrCrossRepo        = errors.New("scmjobs: subject outside job repository")
	ErrInvalidPageToken = errors.New("scmjobs: invalid page token")
	ErrStaleHead        = errors.New("scmjobs: stale head")
	ErrResultMismatch   = errors.New("scmjobs: result does not answer job")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidJob, fmt.Sprintf(format, args...))
}

func sameRepo(a, b ports.SCMRepo) bool {
	return a.Provider == b.Provider && a.Host == b.Host && a.Owner == b.Owner && a.Name == b.Name && a.Repo == b.Repo
}

// Validate checks the job against the fixed contract: a known operation, the
// operation's required subject and nothing outside the job's repository.
func (j Job) Validate() error {
	if j.ID == "" || len(j.ID) > maxFieldLen {
		return invalid("id must be 1..%d bytes", maxFieldLen)
	}
	if j.SourceGeneration == "" {
		return invalid("source generation is required")
	}
	if j.Repo.Provider == "" || j.Repo.Repo == "" {
		return invalid("repository is required")
	}
	if len(j.ETag) > maxFieldLen || len(j.HeadSHA) > maxFieldLen || len(j.PageToken) > maxFieldLen {
		return invalid("field exceeds %d bytes", maxFieldLen)
	}
	if j.PageSize < 0 || j.PageSize > MaxPageSize {
		return invalid("page size must be 0..%d", MaxPageSize)
	}
	if j.PageToken != "" && j.Operation != OpListPRsByRepo {
		return invalid("page token is only valid for %s", OpListPRsByRepo)
	}
	switch j.Operation {
	case OpRepoPRListGuard, OpListPRsByRepo:
		if len(j.PRs) != 0 || j.HeadSHA != "" {
			return invalid("%s takes no PR or head subject", j.Operation)
		}
	case OpCommitChecksGuard:
		if strings.TrimSpace(j.HeadSHA) == "" {
			return invalid("%s requires a head SHA", j.Operation)
		}
		if len(j.PRs) != 0 {
			return invalid("%s takes no PR subject", j.Operation)
		}
	case OpFetchPullRequests:
		if len(j.PRs) == 0 || len(j.PRs) > MaxBatch {
			return invalid("%s requires 1..%d PRs", j.Operation, MaxBatch)
		}
	case OpFetchReviewThreads:
		if len(j.PRs) != 1 {
			return invalid("%s requires exactly one PR", j.Operation)
		}
	case OpFetchFailedCheckLogTail:
		if strings.TrimSpace(j.Check.Name) == "" && j.Check.ProviderID == "" {
			return invalid("%s requires a check", j.Operation)
		}
		if len(j.PRs) != 0 {
			return invalid("%s takes no PR subject", j.Operation)
		}
	default:
		return fmt.Errorf("%w: %q", ErrUnknownOperation, j.Operation)
	}
	for i, ref := range j.PRs {
		if ref.Number <= 0 {
			return invalid("PR %d has no number", i)
		}
		if !sameRepo(ref.Repo, j.Repo) {
			return fmt.Errorf("%w: PR %d is in %q, job reads %q", ErrCrossRepo, i, ref.Repo.Repo, j.Repo.Repo)
		}
	}
	if len(j.ExpectedHeads) != 0 {
		if j.Operation != OpFetchPullRequests {
			return invalid("expected heads are only valid for %s", OpFetchPullRequests)
		}
		if len(j.ExpectedHeads) != len(j.PRs) {
			return invalid("expected heads must align with PRs")
		}
	}
	return nil
}

// expectedHead returns the head pinned for PRs[i], or "".
func (j Job) expectedHead(i int) string {
	if i < len(j.ExpectedHeads) {
		return j.ExpectedHeads[i]
	}
	return ""
}
