package scmjobs

import "github.com/aoagents/agent-orchestrator/backend/internal/ports"

// Result is the typed envelope an executor returns for one Job. Only the field
// matching the job's operation is set.
type Result struct {
	// JobID, Operation and SourceGeneration echo the job. The daemon rejects a
	// result whose echo differs from what it asked.
	JobID            string
	Operation        Operation
	SourceGeneration string

	// Guard answers the two guard operations.
	Guard ports.SCMGuardResult
	// PRs answers list_prs_by_repo (one page) and NextPageToken continues it.
	PRs           []ports.SCMPRObservation
	NextPageToken string
	// Observations answers fetch_pull_requests, positionally aligned with the
	// job's PRs. A ref that was not fetched, or whose head was stale, is a
	// Fetched=false placeholder, never dropped.
	Observations []ports.SCMObservation
	// Review answers fetch_review_threads.
	Review ports.SCMReviewObservation
	// LogTail answers fetch_failed_check_log_tail.
	LogTail string

	// Err is the provider outcome of the whole operation (rate limit, not
	// found, transport failure). It keeps the provider error so structured
	// retry hints and sentinels survive in-process; a wire form would carry a
	// code and message instead. A set Err means no answer field is trusted.
	Err error
}
