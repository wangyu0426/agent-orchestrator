package scmjobs

import (
	"context"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Reader is the fixed set of authenticated provider reads. It is the read half
// of the observer's provider contract; the existing GitHub, GitLab and
// multi-provider adapters satisfy it unchanged. It has no write method.
type Reader interface {
	ParseRepository(remote string) (ports.SCMRepo, bool)
	RepoPRListGuard(ctx context.Context, repo ports.SCMRepo, etag string) (ports.SCMGuardResult, error)
	ListPRsByRepo(ctx context.Context, repo ports.SCMRepo, updatedAfter time.Time) ([]ports.SCMPRObservation, error)
	CommitChecksGuard(ctx context.Context, repo ports.SCMRepo, headSHA, etag string) (ports.SCMGuardResult, error)
	FetchPullRequests(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error)
	FetchFailedCheckLogTail(ctx context.Context, repo ports.SCMRepo, check ports.SCMCheckObservation) (string, error)
	FetchReviewThreads(ctx context.Context, ref ports.SCMPRRef) (ports.SCMReviewObservation, error)
}

// Executor runs one Job. A non-nil error means the job was rejected or the
// result failed validation; provider failures are in Result.Err.
type Executor interface {
	Execute(ctx context.Context, job Job) (Result, error)
}

// Embedded runs jobs in-process against the existing provider. It holds exactly
// one source generation and answers only jobs naming it.
type Embedded struct {
	reader     Reader
	generation string
}

// NewEmbedded returns an executor that reads through reader as the given
// source generation. An empty generation is a programming error.
func NewEmbedded(reader Reader, generation string) (*Embedded, error) {
	if reader == nil || generation == "" {
		return nil, fmt.Errorf("%w: reader and generation are required", ErrInvalidJob)
	}
	return &Embedded{reader: reader, generation: generation}, nil
}

// Execute validates the job, runs its read and validates the answer before
// returning it.
func (e *Embedded) Execute(ctx context.Context, job Job) (Result, error) {
	if err := job.Validate(); err != nil {
		return Result{}, err
	}
	if job.SourceGeneration != e.generation {
		return Result{}, fmt.Errorf("%w: %q", ErrUnknownSource, job.SourceGeneration)
	}
	res := Result{JobID: job.ID, Operation: job.Operation, SourceGeneration: e.generation}
	var err error
	switch job.Operation {
	case OpRepoPRListGuard:
		res.Guard, err = e.reader.RepoPRListGuard(ctx, job.Repo, job.ETag)
	case OpCommitChecksGuard:
		res.Guard, err = e.reader.CommitChecksGuard(ctx, job.Repo, job.HeadSHA, job.ETag)
	case OpListPRsByRepo:
		return e.list(ctx, job, res)
	case OpFetchPullRequests:
		var obs []ports.SCMObservation
		obs, err = e.reader.FetchPullRequests(ctx, job.PRs)
		if err == nil {
			res.Observations, err = checkObservations(job, obs)
			if err != nil {
				return Result{}, err
			}
		}
	case OpFetchReviewThreads:
		res.Review, err = e.reader.FetchReviewThreads(ctx, job.PRs[0])
	case OpFetchFailedCheckLogTail:
		res.LogTail, err = e.reader.FetchFailedCheckLogTail(ctx, job.Repo, job.Check)
	}
	// A provider failure is an outcome in the envelope, not a rejection; no
	// answer field is trusted when Err is set.
	res.Err = err
	return res, nil
}

// list reads the repository's PRs and returns one bounded page. Pages are
// stateless: the token carries an offset bound to the job, and a continuation
// re-reads the listing. A listing that shrank below the offset ends the walk.
func (e *Embedded) list(ctx context.Context, job Job, res Result) (Result, error) {
	offset, err := decodePageToken(job, job.PageToken)
	if err != nil {
		return Result{}, err
	}
	prs, listErr := e.reader.ListPRsByRepo(ctx, job.Repo, job.UpdatedAfter)
	res.Err = listErr
	if res.Err != nil {
		prs = nil
	}
	if offset > len(prs) {
		offset = len(prs)
	}
	end := offset + effectivePageSize(job)
	if end < len(prs) {
		res.NextPageToken = encodePageToken(job, end)
	} else {
		end = len(prs)
	}
	res.PRs = append([]ports.SCMPRObservation(nil), prs[offset:end]...)
	return res, nil
}

// checkObservations enforces that out[i] answers job.PRs[i] and that the
// answer is for the same repository and the head the daemon expects. A stale
// head is replaced by a Fetched=false placeholder carrying ErrStaleHead, which
// the observer already treats as a failed (retried) read. Observations that
// were not fetched pass through untouched.
func checkObservations(job Job, obs []ports.SCMObservation) ([]ports.SCMObservation, error) {
	if len(obs) != len(job.PRs) {
		return nil, fmt.Errorf("%w: %d observations for %d PRs", ErrResultMismatch, len(obs), len(job.PRs))
	}
	out := make([]ports.SCMObservation, len(obs))
	for i, o := range obs {
		out[i] = o
		if !o.Fetched {
			continue
		}
		ref := job.PRs[i]
		// A renamed repository answers under its new name, so the name is not
		// compared. Provider, host and PR number must still match the ref.
		if o.Provider != ref.Repo.Provider || o.Host != ref.Repo.Host || o.PR.Number != ref.Number {
			return nil, fmt.Errorf("%w: observation %d is %s/%s#%d, asked %s/%s#%d", ErrCrossRepo, i, o.Provider, o.Repo, o.PR.Number, ref.Repo.Provider, ref.Repo.Repo, ref.Number)
		}
		if want := job.expectedHead(i); want != "" && o.PR.HeadSHA != want {
			out[i] = ports.SCMObservation{
				Provider: ref.Repo.Provider, Host: ref.Repo.Host, Repo: ref.Repo.Repo,
				PR:    ports.SCMPRObservation{Number: ref.Number, URL: ref.URL},
				Error: fmt.Errorf("%w: expected %s, provider has %s", ErrStaleHead, want, o.PR.HeadSHA),
			}
		}
	}
	return out, nil
}
