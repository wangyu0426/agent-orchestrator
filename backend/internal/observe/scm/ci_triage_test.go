package scm

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cifailure"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type triageStore struct {
	Store // nil: only the CI incident methods are used
	mu    sync.Mutex
	rows  map[string]cifailure.Incident
}

func (s *triageStore) k(i cifailure.Incident) string {
	return i.PRURL + "|" + i.HeadSHA + "|" + i.CheckName
}

func (s *triageStore) UpdateCIIncident(_ context.Context, key cifailure.Incident, fn func(*cifailure.Incident) (cifailure.Incident, error)) (cifailure.Incident, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = map[string]cifailure.Incident{}
	}
	var prev *cifailure.Incident
	if r, ok := s.rows[s.k(key)]; ok {
		prev = &r
	}
	next, err := fn(prev)
	next.PRURL, next.HeadSHA, next.CheckName = key.PRURL, key.HeadSHA, key.CheckName
	s.rows[s.k(key)] = next
	return next, err
}

func (s *triageStore) ListCIIncidents(_ context.Context, prURL string) ([]cifailure.Incident, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []cifailure.Incident
	for _, r := range s.rows {
		if r.PRURL == prURL {
			out = append(out, r)
		}
	}
	return out, nil
}

type triageProvider struct {
	Provider
	evidence  map[string]cifailure.Evidence // by ProviderID
	evErr     error
	rerunErr  error
	reruns    []string
	evFetches int
}

func (p *triageProvider) FetchCheckEvidence(_ context.Context, _ ports.SCMRepo, ch ports.SCMCheckObservation) (cifailure.Evidence, error) {
	p.evFetches++
	return p.evidence[ch.ProviderID], p.evErr
}

func (p *triageProvider) RerunCheck(_ context.Context, _ ports.SCMRepo, ch ports.SCMCheckObservation) error {
	p.reruns = append(p.reruns, ch.ProviderID)
	return p.rerunErr
}

func triageObserver(p *triageProvider, st *triageStore, now *time.Time) *Observer {
	return &Observer{provider: p, store: st, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), clock: func() time.Time { return *now }}
}

func failedObs(head string, checks ...ports.SCMCheckObservation) ports.SCMObservation {
	obs := ports.SCMObservation{Provider: "github", Host: "github.com", Repo: "o/r"}
	obs.PR.URL, obs.PR.HeadSHA = "https://github.com/o/r/pull/1", head
	obs.CI.Summary, obs.CI.HeadSHA = string(domain.CIFailing), head
	obs.CI.Checks = append([]ports.SCMCheckObservation(nil), checks...)
	obs.CI.FailedChecks = append([]ports.SCMCheckObservation(nil), checks...)
	return obs
}

func chk(name, id string) ports.SCMCheckObservation {
	return ports.SCMCheckObservation{Name: name, Status: string(domain.PRCheckCancelled), ProviderID: id, URL: "https://github.com/o/r/actions/runs/1/job/" + id}
}

var (
	infraEv = cifailure.Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "cancelled", Steps: []cifailure.Step{{Name: "Set up job", Status: "completed", Conclusion: "cancelled", Started: true}}, Annotations: []string{"The hosted runner encountered an error"}}
	codeEv  = cifailure.Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "failure", Steps: []cifailure.Step{{Name: "go test", Status: "completed", Conclusion: "failure", Started: true}}}
)

func TestTriageInfraRetriesOnceThenWaitsAcrossDuplicatesAndRestart(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &triageProvider{evidence: map[string]cifailure.Evidence{"10": infraEv}}
	st := &triageStore{}
	o := triageObserver(p, st, &now)

	obs := failedObs("h1", chk("go / chat-provider-darwin", "10"))
	o.triageFailures(context.Background(), &obs, domain.PullRequest{})
	if got := obs.CI.FailedChecks[0].TriageState; got != ports.CheckTriageRetrying {
		t.Fatalf("state = %q", got)
	}
	if obs.CI.Checks[0].TriageState != ports.CheckTriageRetrying {
		t.Fatal("Checks entry not annotated")
	}
	// Duplicate event, then a fresh observer on the same store (restart).
	for _, ob := range []*Observer{o, triageObserver(p, st, &now)} {
		dup := failedObs("h1", chk("go / chat-provider-darwin", "10"))
		ob.triageFailures(context.Background(), &dup, domain.PullRequest{})
		if dup.CI.FailedChecks[0].TriageState != ports.CheckTriageRetrying {
			t.Fatalf("duplicate not held: %q", dup.CI.FailedChecks[0].TriageState)
		}
	}
	if len(p.reruns) != 1 || p.evFetches != 1 {
		t.Fatalf("reruns=%d evidence fetches=%d, want 1 and 1", len(p.reruns), p.evFetches)
	}
}

func TestTriageBudgetExhaustionBlocksAndNewHeadGetsFreshBudget(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &triageProvider{evidence: map[string]cifailure.Evidence{"10": infraEv, "11": infraEv, "12": infraEv, "20": infraEv}}
	st := &triageStore{}
	o := triageObserver(p, st, &now)
	run := func(head, id string) ports.SCMCheckObservation {
		obs := failedObs(head, chk("go", id))
		o.triageFailures(context.Background(), &obs, domain.PullRequest{})
		return obs.CI.FailedChecks[0]
	}
	run("h1", "10")
	now = now.Add(10 * time.Minute)
	run("h1", "11")
	now = now.Add(time.Hour)
	got := run("h1", "12")
	if got.TriageState != ports.CheckTriageBlocked || len(p.reruns) != 2 {
		t.Fatalf("state=%q reruns=%v", got.TriageState, p.reruns)
	}
	if got := run("h2", "20"); got.TriageState != ports.CheckTriageRetrying || len(p.reruns) != 3 {
		t.Fatalf("new head: state=%q reruns=%v", got.TriageState, p.reruns)
	}
}

func TestTriageActionableAndMixedFailuresStayWithWorker(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &triageProvider{evidence: map[string]cifailure.Evidence{"1": codeEv, "2": infraEv}}
	o := triageObserver(p, &triageStore{}, &now)
	obs := failedObs("h", chk("go / test", "1"), chk("go / darwin", "2"))
	obs.CI.FailedChecks[0].Status = string(domain.PRCheckFailed)
	o.triageFailures(context.Background(), &obs, domain.PullRequest{})
	if obs.CI.FailedChecks[0].TriageState != "" {
		t.Fatalf("code failure must not be triaged: %q", obs.CI.FailedChecks[0].TriageState)
	}
	if obs.CI.FailedChecks[1].TriageState != ports.CheckTriageRetrying {
		t.Fatalf("infra sibling: %q", obs.CI.FailedChecks[1].TriageState)
	}
}

func TestTriageDeniedEvidenceAndRerunFailClosed(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Evidence read denied: blocked, explicit, never silently passing.
	p := &triageProvider{evErr: ports.ErrSCMForbidden}
	o := triageObserver(p, &triageStore{}, &now)
	obs := failedObs("h", chk("go", "1"))
	o.triageFailures(context.Background(), &obs, domain.PullRequest{})
	if got := obs.CI.FailedChecks[0]; got.TriageState != ports.CheckTriageBlocked || got.TriageReason == "" {
		t.Fatalf("denied evidence: %+v", got)
	}
	// Rerun denied: blocked with the attempt recorded.
	p = &triageProvider{evidence: map[string]cifailure.Evidence{"1": infraEv}, rerunErr: ports.ErrSCMForbidden}
	o = triageObserver(p, &triageStore{}, &now)
	obs = failedObs("h", chk("go", "1"))
	o.triageFailures(context.Background(), &obs, domain.PullRequest{})
	if got := obs.CI.FailedChecks[0]; got.TriageState != ports.CheckTriageBlocked {
		t.Fatalf("denied rerun: %+v", got)
	}
}

func TestTriageUnsupportedAndTransientLeaveLegacyOrPending(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := &triageProvider{evErr: ports.ErrSCMUnsupported}
	obs := failedObs("h", chk("go", "1"))
	triageObserver(p, &triageStore{}, &now).triageFailures(context.Background(), &obs, domain.PullRequest{})
	if obs.CI.FailedChecks[0].TriageState != "" {
		t.Fatal("unsupported evidence must keep the legacy worker nudge")
	}
	p = &triageProvider{evErr: errors.New("boom")}
	obs = failedObs("h", chk("go", "1"))
	triageObserver(p, &triageStore{}, &now).triageFailures(context.Background(), &obs, domain.PullRequest{})
	if obs.CI.FailedChecks[0].TriageState != ports.CheckTriagePending {
		t.Fatalf("transient evidence failure must hold the worker without caching: %q", obs.CI.FailedChecks[0].TriageState)
	}
}

func TestTriageSupersededNeverWakesWorker(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ev := cifailure.Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "cancelled", Annotations: []string{"Canceling since a higher priority waiting request for x exists"}}
	p := &triageProvider{evidence: map[string]cifailure.Evidence{"1": ev}}
	obs := failedObs("h", chk("go", "1"))
	triageObserver(p, &triageStore{}, &now).triageFailures(context.Background(), &obs, domain.PullRequest{})
	if obs.CI.FailedChecks[0].TriageState != ports.CheckTriageSuperseded || len(p.reruns) != 0 {
		t.Fatalf("%+v reruns=%v", obs.CI.FailedChecks[0], p.reruns)
	}
}
