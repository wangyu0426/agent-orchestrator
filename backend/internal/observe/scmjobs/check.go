package scmjobs

import (
	"fmt"
	"reflect"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// CheckResult validates a result received from an executor the caller does not
// trust to be correct, such as one across a process boundary. It enforces that
// the echo matches the job and that only the answer field for the job's
// operation is populated and well-formed. A provider failure (res.Err set)
// carries no answer, so nothing else is inspected. It returns the result with
// stale heads replaced by placeholders, exactly as Embedded does.
func CheckResult(job Job, res Result) (Result, error) {
	if res.JobID != job.ID || res.Operation != job.Operation || res.SourceGeneration != job.SourceGeneration {
		return Result{}, fmt.Errorf("%w: job %q answered as %q/%s/%q", ErrResultMismatch, job.ID, res.JobID, res.Operation, res.SourceGeneration)
	}
	if res.Err != nil {
		// A provider failure carries no answer: whatever the peer attached is
		// untrusted and dropped.
		return Result{JobID: res.JobID, Operation: res.Operation, SourceGeneration: res.SourceGeneration, Err: res.Err}, nil //nolint:nilerr // res.Err is a provider outcome carried in the envelope, not a rejection
	}
	if foreign := foreignAnswer(job.Operation, res); foreign != "" {
		return Result{}, fmt.Errorf("%w: %s carried %s", ErrResultMismatch, job.Operation, foreign)
	}
	switch job.Operation {
	case OpFetchPullRequests:
		obs, err := checkObservations(job, res.Observations)
		if err != nil {
			return Result{}, err
		}
		res.Observations = obs
	case OpListPRsByRepo:
		if len(res.PRs) > effectivePageSize(job) {
			return Result{}, fmt.Errorf("%w: %d PRs exceed page size %d", ErrResultMismatch, len(res.PRs), effectivePageSize(job))
		}
		if res.NextPageToken != "" {
			// A continuation must make progress: an empty page, or the token
			// the job already presented, would loop the walk forever.
			if len(res.PRs) == 0 || res.NextPageToken == job.PageToken {
				return Result{}, fmt.Errorf("%w: stalled pagination", ErrResultMismatch)
			}
			if _, err := decodePageToken(job, res.NextPageToken); err != nil {
				return Result{}, fmt.Errorf("%w: continuation token: %w", ErrResultMismatch, err)
			}
		}
	}
	return res, nil
}

// foreignAnswer names an answer field set on res that does not belong to op.
func foreignAnswer(op Operation, res Result) string {
	guard := op == OpRepoPRListGuard || op == OpCommitChecksGuard
	switch {
	case !guard && res.Guard != (ports.SCMGuardResult{}):
		return "a guard answer"
	case op != OpFetchReviewThreads && !reflect.ValueOf(res.Review).IsZero():
		return "a review answer"
	case op != OpFetchFailedCheckLogTail && res.LogTail != "":
		return "a log tail"
	case op != OpFetchPullRequests && len(res.Observations) != 0:
		return "observations"
	case op != OpListPRsByRepo && (len(res.PRs) != 0 || res.NextPageToken != ""):
		return "a listing"
	}
	return ""
}
