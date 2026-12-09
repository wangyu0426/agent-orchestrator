package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/daemonmeta"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
)

func fullSchedulerStatus(now time.Time) domain.TrackerDependencySchedulerStatus {
	next := now.Add(2 * time.Minute)
	last := now.Add(-time.Minute)
	return domain.TrackerDependencySchedulerStatus{
		Health:               domain.TrackerDependencySchedulerFailing,
		Reasons:              []domain.TrackerDependencySchedulerReason{{Code: domain.TrackerDependencySchedulerReleaseStalled, Message: "READY issues exist but every release attempt failed for 2 consecutive cycles", Issue: 7}},
		Running:              true,
		StartedAt:            now.Add(-time.Hour),
		ProviderBackoffUntil: &next,
		LastCycle: &domain.TrackerDependencySchedulerCycle{
			StartedAt: now.Add(-3 * time.Minute), FinishedAt: now.Add(-time.Minute), Outcome: domain.TrackerDependencySchedulerCycleReleaseFailed,
			Error: "boom", ObserveMillis: 85400, ReleaseMillis: 12000, ObserveRequests: 122, ReleaseRequests: 9,
			Ready: 3, Attempted: 3, Released: 0, Failed: 3, Deferred: 1, StalledCycles: 2,
			ObservationCache: domain.TrackerDependencySchedulerCacheStats{Entries: 54, Hits: 50, Misses: 4, RollingRechecked: 5, FeedEvicted: 1, ReleaseEvicted: 2, FeedStatus: "ok", StructureRetry: true, Flushed: true},
			Manifests: []domain.TrackerDependencySchedulerManifest{
				{Root: 394, Hash: "abc123", Nodes: 40, Edges: 52},
				{Root: 213, Nodes: 0, Edges: 0, Error: "no ao-dag manifest block"},
			},
		},
		Candidates: []domain.TrackerDependencySchedulerCandidate{{
			Issue: 410, Root: 394, ReadySince: now.Add(-20 * time.Minute), Failures: 2,
			LastAttemptAt: &last, NextAttemptAt: &next, LastOutcome: "failed", LastError: "503",
		}},
		SuppressedRoots: []domain.TrackerDependencySchedulerRootBackoff{{Root: 213, Until: next}},
		Budgets: domain.TrackerDependencySchedulerBudgets{
			TickIntervalMillis: 300000, ObservationTimeoutMillis: 240000, CandidateTimeoutMillis: 60000, MaxReleasesPerCycle: 3,
			CandidateBackoffMinMillis: 60000, CandidateBackoffMaxMillis: 900000, RollingRechecks: 5, RootRetireAfterMillis: 900000, RootAuditIntervalMillis: 1800000,
		},
	}
}

// The CLI mirrors the daemon's scheduler DTO; every field must round-trip.
func TestSchedulerStatusMirrorMatchesDomainJSON(t *testing.T) {
	want, err := json.Marshal(fullSchedulerStatus(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(want))
	decoder.DisallowUnknownFields()
	var mirror schedulerStatusResponse
	if err := decoder.Decode(&mirror); err != nil {
		t.Fatalf("decode domain status into CLI mirror: %v", err)
	}
	got, err := json.Marshal(mirror)
	if err != nil {
		t.Fatal(err)
	}
	var wantMap, gotMap map[string]any
	_ = json.Unmarshal(want, &wantMap)
	_ = json.Unmarshal(got, &gotMap)
	if !reflect.DeepEqual(wantMap, gotMap) {
		t.Fatalf("CLI mirror drifted from the domain DTO:\nwant %s\ngot  %s", want, got)
	}
}

func schedulerDaemon(t *testing.T, graphs map[string]any) {
	t.Helper()
	cfg := setConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			_, _ = fmt.Fprintf(w, `{"status":"ok","service":%q,"pid":%d}`, daemonmeta.ServiceName, os.Getpid())
		case r.URL.Path == "/readyz":
			_, _ = fmt.Fprintf(w, `{"status":"ready","service":%q,"pid":%d}`, daemonmeta.ServiceName, os.Getpid())
		case r.URL.Path == "/api/v1/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":"por","name":"por"},{"id":"plain","name":"plain"},{"id":"broken","name":"broken"}]}`))
		case strings.HasSuffix(r.URL.Path, "/dependency-graph"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/projects/"), "/dependency-graph")
			graph, ok := graphs[id]
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"INTERNAL","message":"graph store unavailable"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(graph)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	if err := runfile.Write(cfg.runFile, runfile.Info{PID: os.Getpid(), Port: serverPort(t, srv.URL), StartedAt: time.Unix(100, 0).UTC()}); err != nil {
		t.Fatal(err)
	}
}

func TestStatusSummarizesSchedulerWithoutChangingDaemonState(t *testing.T) {
	now := time.Now().UTC()
	schedulerDaemon(t, map[string]any{
		"por":   map[string]any{"projectId": "por", "freshness": "fresh", "scheduler": fullSchedulerStatus(now)},
		"plain": map[string]any{"projectId": "plain", "freshness": "unavailable"},
	})
	deps := Deps{ProcessAlive: func(pid int) bool { return pid == os.Getpid() }}

	out, _, err := executeCLI(t, deps, "status")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Orchestrator daemon: ready",
		"  tracker scheduler:",
		"    por: failing, last cycle",
		"observe 1m25.4s/122 req, release 12s/9 req; ready 3, released 0, failed 3",
		"      release_stalled: READY issues exist",
		"    broken: unavailable",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "plain:") {
		t.Fatalf("project without scheduler status was listed:\n%s", out)
	}

	out, _, err = executeCLI(t, deps, "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		State            string                    `json:"state"`
		TrackerScheduler []projectSchedulerSummary `json:"trackerScheduler"`
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("decode status JSON: %v\n%s", err, out)
	}
	if st.State != "ready" || len(st.TrackerScheduler) != 2 || st.TrackerScheduler[1].Health != "failing" {
		t.Fatalf("status JSON = %+v, want state ready with scheduler summaries for broken and por", st)
	}
	out, _, err = executeCLI(t, deps, "project", "dependency-graph", "por")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Scheduler: failing, last cycle", "  release_stalled: READY issues", "  pending #410 (root #394)", "failures 2, next attempt", "  budgets: tick 5m0s, observation 4m0s, 3 releases/cycle at 1m0s each, backoff 1m0s-15m0s, 5 rechecks/cycle"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dependency-graph output missing %q:\n%s", want, out)
		}
	}
}

func TestDoctorReportsSchedulerHealthWithHints(t *testing.T) {
	checks := schedulerDoctorChecks([]projectSchedulerSummary{
		{Project: "ok", Health: "healthy", Summary: "last cycle 1m ago (ok)"},
		{Project: "lagging", Health: "degraded", Summary: "s", Reasons: []schedulerReason{{Code: "candidate_backoff", Message: "#410 failed", Issue: 410}}},
		{Project: "stuck", Health: "failing", Summary: "s", Reasons: []schedulerReason{{Code: "release_stalled", Message: "stalled"}}},
		{Project: "unknown", Error: "HTTP 500"},
	}, nil)
	want := []doctorLevel{doctorPass, doctorWarn, doctorFail, doctorWarn}
	for i, check := range checks {
		if check.Level != want[i] || check.Section != doctorSectionTrackerScheduler {
			t.Fatalf("check %d = %+v, want %s in %q", i, check, want[i], doctorSectionTrackerScheduler)
		}
	}
	if !strings.Contains(checks[2].Message, "release_stalled: stalled -> READY issues are not being released") {
		t.Fatalf("failing check = %q, want the reason with its actionable hint", checks[2].Message)
	}
	for _, code := range []domain.TrackerDependencySchedulerReasonCode{
		domain.TrackerDependencySchedulerObservationFailed, domain.TrackerDependencySchedulerCycleOverdue,
		domain.TrackerDependencySchedulerReleaseStalled, domain.TrackerDependencySchedulerReleaseFailures,
		domain.TrackerDependencySchedulerCandidateBackoff, domain.TrackerDependencySchedulerRootSuppressed,
		domain.TrackerDependencySchedulerRateLimited, domain.TrackerDependencySchedulerReadyWaiting,
		domain.TrackerDependencySchedulerObservationNearBudget, domain.TrackerDependencySchedulerSnapshotIncomplete,
		domain.TrackerDependencySchedulerChangeFeedFailed,
	} {
		if schedulerHints[string(code)] == "" {
			t.Errorf("no doctor hint for reason %s", code)
		}
	}
	if got := schedulerDoctorChecks(nil, fmt.Errorf("daemon busy")); len(got) != 1 || got[0].Level != doctorWarn {
		t.Fatalf("read failure checks = %+v, want one warning", got)
	}
}
