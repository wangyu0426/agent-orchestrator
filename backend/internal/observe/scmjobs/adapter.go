package scmjobs

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Adapter exposes an Executor through the SCM observer's read-provider
// contract, so the unchanged observer can run its reads as jobs. It adds no
// read of its own: every call is one job (or one page of a listing), and a
// rejected job surfaces as the call's error. The observer keeps subject
// selection, canonical attribution and every write.
//
// Credential minting and identity stay with the daemon: Adapter forwards
// SCMCredentialsAvailable to the reader when it has one, and offers no
// identity method, so identity is resolved by the daemon's own resolver.
type Adapter struct {
	exec       Executor
	reader     Reader // parsing and the credential check only
	generation string
	prefix     string
	seq        atomic.Uint64
}

// NewAdapter returns a provider that runs reads through exec as generation.
// reader supplies URL parsing, which is not a provider read.
func NewAdapter(exec Executor, reader Reader, generation, jobPrefix string) *Adapter {
	return &Adapter{exec: exec, reader: reader, generation: generation, prefix: jobPrefix}
}

func (a *Adapter) job(op Operation, repo ports.SCMRepo) Job {
	return Job{ID: fmt.Sprintf("%s-%d", a.prefix, a.seq.Add(1)), Operation: op, SourceGeneration: a.generation, Repo: repo}
}

func (a *Adapter) run(ctx context.Context, job Job) (Result, error) {
	res, err := a.exec.Execute(ctx, job)
	if err != nil {
		return Result{}, err
	}
	if res.JobID != job.ID || res.Operation != job.Operation || res.SourceGeneration != job.SourceGeneration {
		return Result{}, fmt.Errorf("%w: job %q answered as %q/%s/%q", ErrResultMismatch, job.ID, res.JobID, res.Operation, res.SourceGeneration)
	}
	return res, res.Err
}

// ParseRepository parses a remote with the reader; it is not a provider call.
func (a *Adapter) ParseRepository(remote string) (ports.SCMRepo, bool) {
	return a.reader.ParseRepository(remote)
}

// RepoPRListGuard runs the read as one job.
func (a *Adapter) RepoPRListGuard(ctx context.Context, repo ports.SCMRepo, etag string) (ports.SCMGuardResult, error) {
	j := a.job(OpRepoPRListGuard, repo)
	j.ETag = etag
	res, err := a.run(ctx, j)
	return res.Guard, err
}

// CommitChecksGuard runs the read as one job.
func (a *Adapter) CommitChecksGuard(ctx context.Context, repo ports.SCMRepo, headSHA, etag string) (ports.SCMGuardResult, error) {
	j := a.job(OpCommitChecksGuard, repo)
	j.HeadSHA, j.ETag = headSHA, etag
	res, err := a.run(ctx, j)
	return res.Guard, err
}

// maxPages bounds a listing walk so a misbehaving executor cannot loop it.
const maxPages = 1000

// ListPRsByRepo runs the read as one job.
func (a *Adapter) ListPRsByRepo(ctx context.Context, repo ports.SCMRepo, updatedAfter time.Time) ([]ports.SCMPRObservation, error) {
	var all []ports.SCMPRObservation
	token := ""
	seen := map[string]bool{}
	for page := 0; page < maxPages; page++ {
		j := a.job(OpListPRsByRepo, repo)
		j.UpdatedAfter, j.PageToken = updatedAfter, token
		res, err := a.run(ctx, j)
		if err != nil {
			return nil, err
		}
		all = append(all, res.PRs...)
		if res.NextPageToken == "" {
			return all, nil
		}
		if seen[res.NextPageToken] {
			return nil, fmt.Errorf("%w: stalled pagination", ErrResultMismatch)
		}
		seen[res.NextPageToken] = true
		token = res.NextPageToken
	}
	return nil, fmt.Errorf("%w: listing exceeded %d pages", ErrResultMismatch, maxPages)
}

// FetchPullRequests groups refs by repository (one job reads one repository)
// and returns observations positionally aligned with refs.
func (a *Adapter) FetchPullRequests(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	out := make([]ports.SCMObservation, len(refs))
	for start := 0; start < len(refs); {
		end := start + 1
		for end < len(refs) && end-start < MaxBatch && sameRepo(refs[end].Repo, refs[start].Repo) {
			end++
		}
		j := a.job(OpFetchPullRequests, refs[start].Repo)
		j.PRs = refs[start:end]
		res, err := a.run(ctx, j)
		if err != nil {
			return nil, err
		}
		copy(out[start:end], res.Observations)
		start = end
	}
	return out, nil
}

// FetchFailedCheckLogTail runs the read as one job.
func (a *Adapter) FetchFailedCheckLogTail(ctx context.Context, repo ports.SCMRepo, check ports.SCMCheckObservation) (string, error) {
	j := a.job(OpFetchFailedCheckLogTail, repo)
	j.Check = check
	res, err := a.run(ctx, j)
	return res.LogTail, err
}

// FetchReviewThreads runs the read as one job.
func (a *Adapter) FetchReviewThreads(ctx context.Context, ref ports.SCMPRRef) (ports.SCMReviewObservation, error) {
	j := a.job(OpFetchReviewThreads, ref.Repo)
	j.PRs = []ports.SCMPRRef{ref}
	res, err := a.run(ctx, j)
	return res.Review, err
}

// SCMCredentialsAvailable forwards the daemon-side credential check. A reader
// without one is treated as available, as the observer does for a provider
// without the capability.
func (a *Adapter) SCMCredentialsAvailable(ctx context.Context) (bool, error) {
	if c, ok := a.reader.(interface {
		SCMCredentialsAvailable(context.Context) (bool, error)
	}); ok {
		return c.SCMCredentialsAvailable(ctx)
	}
	return true, nil
}
