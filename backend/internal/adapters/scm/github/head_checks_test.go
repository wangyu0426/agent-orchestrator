package github

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestHeadChecks_ReadsSuitesStatusesAndWhenChecksCouldStart(t *testing.T) {
	f := newFakeGH(t)
	pushed := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
	f.on(http.MethodGet, "/repos/octocat/hello/commits/"+stackHead+"/check-suites", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 4, "check_suites": []map[string]any{
			// Apps installed on the repository that never run here.
			{"status": "queued", "conclusion": nil, "latest_check_runs_count": 0, "created_at": pushed.Add(time.Second)},
			{"status": "queued", "conclusion": nil, "latest_check_runs_count": 0, "created_at": pushed},
			// A workflow that matched nothing.
			{"status": "completed", "conclusion": "skipped", "latest_check_runs_count": 0, "created_at": pushed.Add(2 * time.Second)},
			// A run waiting for a maintainer's approval checks nothing yet, but will.
			{"status": "completed", "conclusion": "action_required", "latest_check_runs_count": 0, "created_at": pushed.Add(3 * time.Second)},
		}})
	})
	f.on(http.MethodGet, "/repos/octocat/hello/commits/"+stackHead+"/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"state": "pending", "total_count": 0, "statuses": []any{}})
	})
	got, err := newProviderForTest(t, f).HeadChecks(ctx(), stackRepo, stackHead)
	if err != nil {
		t.Fatal(err)
	}
	if got.Suites != 4 || got.Started != 1 || got.Statuses != 0 || !got.Since.Equal(pushed) {
		t.Fatalf("got = %#v", got)
	}
}

// With no suites at all, the commit's own date is the earliest checks could start.
func TestHeadChecks_UsesTheCommitDateWithoutSuites(t *testing.T) {
	f := newFakeGH(t)
	committed := time.Date(2026, 11, 12, 8, 0, 0, 0, time.UTC)
	f.on(http.MethodGet, "/repos/octocat/hello/commits/"+stackHead+"/check-suites", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "check_suites": []any{}})
	})
	f.on(http.MethodGet, "/repos/octocat/hello/commits/"+stackHead+"/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"state": "success", "total_count": 1})
	})
	f.on(http.MethodGet, "/repos/octocat/hello/commits/"+stackHead, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]any{"committer": map[string]any{"date": committed}}})
	})
	got, err := newProviderForTest(t, f).HeadChecks(ctx(), stackRepo, stackHead)
	if err != nil {
		t.Fatal(err)
	}
	if got.Suites != 0 || got.Started != 0 || got.Statuses != 1 || !got.Since.Equal(committed) {
		t.Fatalf("got = %#v", got)
	}
}

func TestActionsJobIDComesFromDetailsURL(t *testing.T) {
	cases := []struct {
		url, want string
		ok        bool
	}{
		{"https://github.com/o/r/actions/runs/46491669977/job/9001", "9001", true},
		{"https://github.com/o/r/runs/123", "", false},
		{"https://ci.example.com/build/1", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := actionsJobID(ports.SCMCheckObservation{ProviderID: "777", URL: c.url})
		if got != c.want || ok != c.ok {
			t.Errorf("actionsJobID(%q) = %q,%v want %q,%v", c.url, got, ok, c.want, c.ok)
		}
	}
}

// The job route takes the Actions job id from the details URL; annotations take
// the check-run id. They differ, and each must reach its own endpoint.
func TestFetchCheckEvidenceUsesJobIDForJobAndCheckRunIDForAnnotations(t *testing.T) {
	f := newFakeGH(t)
	f.on(http.MethodGet, "/repos/octocat/hello/actions/jobs/9001", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "completed", "conclusion": "failure", "steps": []map[string]any{
			{"name": "Build", "status": "completed", "conclusion": "cancelled", "started_at": "2026-01-01T00:00:00Z"},
		}})
	})
	f.on(http.MethodGet, "/repos/octocat/hello/check-runs/777/annotations", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"title": "", "message": "The runner has received a shutdown signal."}})
	})
	check := ports.SCMCheckObservation{Name: "go", ProviderID: "777", URL: "https://github.com/octocat/hello/actions/runs/5/job/9001"}
	ev, err := newProviderForTest(t, f).FetchCheckEvidence(ctx(), stackRepo, check)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Annotations) != 1 || ev.Annotations[0] != "The runner has received a shutdown signal." {
		t.Fatalf("annotations = %q", ev.Annotations)
	}
	if f.callsTo(http.MethodGet, "/repos/octocat/hello/check-runs/9001/annotations") != 0 {
		t.Fatal("annotations requested with the job id")
	}
}
