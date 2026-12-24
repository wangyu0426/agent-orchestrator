package scm

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cifailure"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ciIncidentStore is the optional persistence the CI triage needs. A store
// without it (and a provider without evidence reads) leaves every failure to
// the worker, exactly as before triage existed.
type ciIncidentStore interface {
	UpdateCIIncident(ctx context.Context, key cifailure.Incident, fn func(prev *cifailure.Incident) (cifailure.Incident, error)) (cifailure.Incident, error)
	ListCIIncidents(ctx context.Context, prURL string) ([]cifailure.Incident, error)
}

// triageFailures classifies each failed check from job evidence, reruns probable
// infrastructure failures within a persisted budget, and marks the checks the
// worker must not be woken for. Actionable and mixed failures are left
// untouched so the worker still gets them; evidence-less checks (commit
// statuses, providers without evidence reads) keep their legacy behavior.
func (o *Observer) triageFailures(ctx context.Context, obs *ports.SCMObservation, local domain.PullRequest) {
	if obs.CI.Summary != string(domain.CIFailing) || len(obs.CI.FailedChecks) == 0 {
		return
	}
	reader, ok := o.provider.(ports.SCMCheckEvidenceReader)
	st, ok2 := o.store.(ciIncidentStore)
	if !ok || !ok2 {
		return
	}
	prURL := firstNonEmptyStr(obs.PR.URL, local.URL)
	head := firstNonEmptyStr(obs.CI.HeadSHA, obs.PR.HeadSHA)
	if prURL == "" || head == "" {
		return
	}
	known, err := st.ListCIIncidents(ctx, prURL)
	if err != nil {
		o.logger.Warn("scm observer: list ci incidents failed; leaving failures to the worker", "pr", prURL, "err", err)
		return
	}
	cached := map[string]cifailure.Incident{}
	for _, inc := range known {
		if inc.HeadSHA == head {
			cached[inc.CheckName] = inc
		}
	}
	repo := ports.SCMRepo{Provider: obs.Provider, Host: obs.Host, Repo: obs.Repo, Owner: ownerOf(obs.Repo), Name: nameOf(obs.Repo)}
	rerunner, canRerun := o.provider.(ports.SCMCheckRerunner)
	now := o.clock()
	for i := range obs.CI.FailedChecks {
		ch := &obs.CI.FailedChecks[i]
		if ch.ProviderID == "" {
			continue
		}
		key := cifailure.Incident{PRURL: prURL, HeadSHA: head, CheckName: ch.Name, RunURL: ch.URL}
		state, reason := o.triageOne(ctx, st, reader, rerunner, canRerun, repo, *ch, key, cached[ch.Name], now)
		if state == "" {
			continue
		}
		ch.TriageState, ch.TriageReason = state, reason
		for j := range obs.CI.Checks {
			if checkProviderKey(obs.CI.Checks[j]) == checkProviderKey(*ch) {
				obs.CI.Checks[j].TriageState, obs.CI.Checks[j].TriageReason = state, reason
			}
		}
	}
}

// triageOne returns the TriageState and reason for one failed check; an empty
// state leaves the check for the worker.
func (o *Observer) triageOne(ctx context.Context, st ciIncidentStore, reader ports.SCMCheckEvidenceReader, rerunner ports.SCMCheckRerunner, canRerun bool, repo ports.SCMRepo, ch ports.SCMCheckObservation, key cifailure.Incident, cached cifailure.Incident, now time.Time) (string, string) {
	var verdict cifailure.Verdict
	if cached.JobID == ch.ProviderID && cached.Class != "" {
		// Same job already classified (a repeat poll, or a restart): no refetch.
		verdict = cifailure.Verdict{Class: cached.Class, Reason: cached.Reason}
		if cached.State == cifailure.StateBlocked && cached.Class != cifailure.ClassInfra {
			return ports.CheckTriageBlocked, cached.Reason
		}
	} else {
		started := time.Now()
		ev, err := reader.FetchCheckEvidence(ctx, repo, ch)
		o.logProviderRequest("fetch_check_evidence", repoFullName(repo), started, err)
		switch {
		case err == nil:
		case errors.Is(err, ports.ErrSCMUnsupported):
			return "", ""
		case isRateLimited(err) || ctx.Err() != nil:
			return ports.CheckTriagePending, "CI evidence temporarily unavailable; will re-check"
		case errors.Is(err, ports.ErrSCMForbidden) || errors.Is(err, ports.ErrSCMNotFound):
			// Permission or missing job/logs will not fix itself for this job:
			// classify as unknown (needs a human) and cache it per job.
			ev = cifailure.Evidence{Fetched: false, Denied: errors.Is(err, ports.ErrSCMForbidden), FetchError: scrubLine(err.Error())}
		default:
			// Any other read failure may be transient: hold the worker without
			// persisting, and read again next poll.
			return ports.CheckTriagePending, "CI evidence temporarily unavailable; will re-check"
		}
		verdict = cifailure.Classify(ev)
	}
	persist := func(next cifailure.Incident) (cifailure.Incident, bool) {
		out, err := st.UpdateCIIncident(ctx, key, func(*cifailure.Incident) (cifailure.Incident, error) { return next, nil })
		if err != nil {
			o.logger.Warn("scm observer: persist ci incident failed", "pr", key.PRURL, "check", key.CheckName, "err", err)
			return next, false
		}
		return out, true
	}
	switch verdict.Class {
	case cifailure.ClassCode:
		persist(cifailure.Incident{PRURL: key.PRURL, HeadSHA: key.HeadSHA, CheckName: key.CheckName, State: cifailure.StateActionable, Class: verdict.Class, Reason: verdict.Reason, JobID: ch.ProviderID, RunURL: key.RunURL, UpdatedAt: now})
		return "", ""
	case cifailure.ClassSuperseded:
		persist(cifailure.Incident{PRURL: key.PRURL, HeadSHA: key.HeadSHA, CheckName: key.CheckName, State: cifailure.StateSuperseded, Class: verdict.Class, Reason: verdict.Reason, JobID: ch.ProviderID, RunURL: key.RunURL, UpdatedAt: now})
		return ports.CheckTriageSuperseded, verdict.Reason
	case cifailure.ClassUnknown:
		inc := cifailure.Blocked(nil, key, verdict.Class, ch.ProviderID, "needs a human: "+verdict.Reason, now)
		persist(inc)
		return ports.CheckTriageBlocked, inc.Reason
	}

	// Probable infrastructure failure: spend the budget atomically, then act.
	var action cifailure.Action
	inc, ok := func() (cifailure.Incident, bool) {
		out, err := st.UpdateCIIncident(ctx, key, func(prev *cifailure.Incident) (cifailure.Incident, error) {
			var next cifailure.Incident
			action, next = cifailure.Reserve(cifailure.DefaultPolicy, prev, key, ch.ProviderID, verdict.Reason, canRerun, now)
			return next, nil
		})
		return out, err == nil
	}()
	if !ok {
		// Could not record the budget: never rerun unrecorded. Hold the worker.
		return ports.CheckTriageBlocked, "needs a human: could not record CI retry state"
	}
	if action == cifailure.ActionRerun {
		started := time.Now()
		err := rerunner.RerunCheck(ctx, repo, ch)
		o.logProviderRequest("rerun_check", repoFullName(repo), started, err)
		if err != nil {
			next := inc
			next.Reason = "rerun request failed: " + scrubLine(err.Error())
			next.State = cifailure.StateRetrying
			if errors.Is(err, ports.ErrSCMForbidden) || errors.Is(err, ports.ErrSCMUnsupported) {
				next.State = cifailure.StateBlocked
				next.Reason = "needs a human: rerun not permitted (" + scrubLine(err.Error()) + "); " + verdict.Reason
			}
			persist(next)
			inc = next
		}
	}
	if inc.State == cifailure.StateBlocked {
		return ports.CheckTriageBlocked, inc.Reason
	}
	return ports.CheckTriageRetrying, inc.Reason
}

func firstNonEmptyStr(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func isRateLimited(err error) bool {
	var rl rateLimitedError
	return errors.As(err, &rl)
}
