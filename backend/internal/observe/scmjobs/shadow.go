package scmjobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Comparison is the recorded outcome of running one job through both the
// authoritative executor and a shadow candidate. It holds digests and error
// classes only: the candidate's result is never retained or used.
type Comparison struct {
	JobID     string
	Operation Operation
	Match     bool
	// PrimaryDigest and CandidateDigest are over the normalized results.
	PrimaryDigest   string
	CandidateDigest string
	// CandidateErr is set when the candidate rejected the job or failed.
	CandidateErr string
}

// Shadow answers every job from Primary and runs the same job on Candidate,
// recording a Comparison and discarding the candidate's result. The candidate
// cannot change the answer, the order or the error the caller sees, and its
// failure, timeout or panic is only a mismatch.
type Shadow struct {
	Primary   Executor
	Candidate Executor
	// Record receives each comparison. It runs on the calling goroutine.
	Record func(Comparison)
	// Timeout bounds the candidate run; zero means 30 seconds.
	Timeout time.Duration
}

// Execute returns the primary's answer and records a comparison with the
// candidate's.
func (s Shadow) Execute(ctx context.Context, job Job) (Result, error) {
	res, err := s.Primary.Execute(ctx, job)
	if err != nil || s.Candidate == nil {
		return res, err
	}
	s.compare(ctx, job, res)
	return res, nil
}

func (s Shadow) compare(ctx context.Context, job Job, primary Result) {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c := Comparison{JobID: job.ID, Operation: job.Operation, PrimaryDigest: digestResult(primary)}
	cand, err := safeExecute(cctx, s.Candidate, job)
	switch {
	case err != nil:
		c.CandidateErr = err.Error()
	default:
		c.CandidateDigest = digestResult(cand)
		c.Match = c.CandidateDigest == c.PrimaryDigest
	}
	if s.Record != nil {
		s.Record(c)
	}
}

func safeExecute(ctx context.Context, e Executor, job Job) (res Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = Result{}, fmt.Errorf("candidate panicked: %v", r)
		}
	}()
	return e.Execute(ctx, job)
}

// digestResult hashes a normalized result. Provider errors compare by text,
// since two executors cannot share error values, and a per-observation
// ObservedAt is a read timestamp rather than provider state.
func digestResult(r Result) string {
	type norm struct {
		Result
		Err          string
		ObsErrs      []string
		ObservedAt   []time.Time
		Observations []any
	}
	n := norm{Result: r}
	n.Result.Err = nil
	if r.Err != nil {
		n.Err = errText(r.Err)
	}
	obs := make([]any, len(r.Observations))
	for i, o := range r.Observations {
		if o.Error != nil {
			n.ObsErrs = append(n.ObsErrs, fmt.Sprintf("%d:%s", i, errText(o.Error)))
		}
		o.Error, o.ObservedAt = nil, time.Time{}
		obs[i] = o
	}
	n.Result.Observations = nil
	n.Observations = obs
	b, err := json.Marshal(n)
	if err != nil {
		b = []byte(fmt.Sprintf("%#v", n))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func errText(err error) string { return err.Error() }
