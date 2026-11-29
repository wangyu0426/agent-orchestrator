package github

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestListSubIssuesFollowsPages(t *testing.T) {
	f := newFakeGH(t)
	f.on("GET", "/repos/acme/demo/issues/100/sub_issues", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			writeJSON(t, w, []map[string]any{{"number": 102, "repository_url": "https://api.github.com/repos/acme/demo"}})
			return
		}
		w.Header().Set("Link", "<"+f.server.URL+"/repos/acme/demo/issues/100/sub_issues?page=2>; rel=\"next\"")
		writeJSON(t, w, []map[string]any{{"number": 101, "repository_url": "https://api.github.com/repos/acme/demo"}})
	})

	tracker := newTrackerForTest(t, f)
	children, err := tracker.ListSubIssues(ctx(), domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: "acme/demo"}, 100)
	if err != nil {
		t.Fatalf("ListSubIssues: %v", err)
	}
	if len(children) != 2 || children[0].Number != 101 || children[1].Number != 102 {
		t.Fatalf("children = %+v, want both pages in stable order", children)
	}
}

func TestObserveDependencyIssueUsesNativeLinksAndFallbackOnlyWhenUnavailable(t *testing.T) {
	t.Run("native empty list is authoritative", func(t *testing.T) {
		f := newFakeGH(t)
		registerIssueObservation(f, 12, `Depends on #10`)
		f.on("GET", "/repos/acme/demo/issues/12/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, []any{}) })
		f.on("GET", "/repos/acme/demo/issues/12/timeline", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, []any{}) })

		got, err := newTrackerForTest(t, f).ObserveDependencyIssue(ctx(), testGitHubRepo(), 12, "main")
		if err != nil {
			t.Fatalf("ObserveDependencyIssue: %v", err)
		}
		if len(got.BlockedBy) != 0 {
			t.Fatalf("BlockedBy = %+v, want native empty list to override body", got.BlockedBy)
		}
	})

	t.Run("410 falls back to explicit body syntax", func(t *testing.T) {
		f := newFakeGH(t)
		registerIssueObservation(f, 12, "Depends on #10\n")
		f.on("GET", "/repos/acme/demo/issues/12/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "endpoint unavailable", http.StatusGone)
		})
		f.on("GET", "/repos/acme/demo/issues/12/timeline", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, []any{}) })

		got, err := newTrackerForTest(t, f).ObserveDependencyIssue(ctx(), testGitHubRepo(), 12, "main")
		if err != nil {
			t.Fatalf("ObserveDependencyIssue: %v", err)
		}
		if len(got.BlockedBy) != 1 || got.BlockedBy[0].Number != 10 {
			t.Fatalf("BlockedBy = %+v, want issue #10", got.BlockedBy)
		}
	})

	t.Run("malformed fallback fails closed", func(t *testing.T) {
		f := newFakeGH(t)
		registerIssueObservation(f, 12, "Depends on issue ten")
		f.on("GET", "/repos/acme/demo/issues/12/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "endpoint unavailable", http.StatusGone)
		})
		_, err := newTrackerForTest(t, f).ObserveDependencyIssue(ctx(), testGitHubRepo(), 12, "main")
		if err == nil || !strings.Contains(err.Error(), "malformed Depends on") {
			t.Fatalf("ObserveDependencyIssue error = %v, want malformed fallback failure", err)
		}
	})
}

func TestObserveDependencyIssueRequiresVerifiedMergedLinkedPR(t *testing.T) {
	f := newFakeGH(t)
	f.on("GET", "/repos/acme/demo/issues/12", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"number": 12, "repository_url": "https://api.github.com/repos/acme/demo", "state": "closed", "state_reason": "completed", "body": "implementation"})
	})
	f.on("GET", "/repos/acme/demo/issues/12/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, []any{}) })
	f.on("GET", "/repos/acme/demo/issues/12/timeline", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, []map[string]any{{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{
			"number": 99, "repository_url": "https://api.github.com/repos/acme/demo", "pull_request": map[string]any{},
		}}}})
	})
	f.on("GET", "/repos/acme/demo/pulls/99", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{
			"number": 99, "state": "closed", "body": "Fixes #12", "merged": true,
			"merge_commit_sha": strings.Repeat("a", 40),
			"base":             map[string]any{"ref": "main", "repo": map[string]any{"full_name": "acme/demo"}},
		})
	})

	got, err := newTrackerForTest(t, f).ObserveDependencyIssue(ctx(), testGitHubRepo(), 12, "main")
	if err != nil {
		t.Fatalf("ObserveDependencyIssue: %v", err)
	}
	if !got.Completion.Completed || got.Completion.MergeCommitSHA != strings.Repeat("a", 40) {
		t.Fatalf("completion = %+v, want verified merge evidence", got.Completion)
	}
}

func TestObserveDependencyIssueRejectsMergedPRAfterIssueReopened(t *testing.T) {
	f := newFakeGH(t)
	f.on("GET", "/repos/acme/demo/issues/12", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{
			"number": 12, "repository_url": "https://api.github.com/repos/acme/demo",
			"state": "open", "state_reason": "reopened", "body": "implementation",
		})
	})
	f.on("GET", "/repos/acme/demo/issues/12/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, []any{}) })
	f.on("GET", "/repos/acme/demo/issues/12/timeline", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, []map[string]any{{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{
			"number": 99, "repository_url": "https://api.github.com/repos/acme/demo", "pull_request": map[string]any{},
		}}}})
	})
	f.on("GET", "/repos/acme/demo/pulls/99", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{
			"number": 99, "state": "closed", "body": "Fixes #12", "merged": true,
			"merge_commit_sha": strings.Repeat("a", 40),
			"base":             map[string]any{"ref": "main", "repo": map[string]any{"full_name": "acme/demo"}},
		})
	})

	got, err := newTrackerForTest(t, f).ObserveDependencyIssue(ctx(), testGitHubRepo(), 12, "main")
	if err != nil {
		t.Fatalf("ObserveDependencyIssue: %v", err)
	}
	if got.Completion.Completed || !strings.Contains(got.Completion.Error, "currently open") {
		t.Fatalf("completion = %+v, want reopened issue to invalidate merged-PR completion", got.Completion)
	}
}

func TestParseBodyDependenciesRejectsMixedValidAndMalformedDeclarations(t *testing.T) {
	_, err := parseBodyDependencies("acme/demo", "Depends on #10\r\nDepends on issue eleven\r\n")
	if err == nil || !strings.Contains(err.Error(), "malformed Depends on") {
		t.Fatalf("parseBodyDependencies error = %v, want malformed declaration failure", err)
	}
}

func TestAddAssigneeIsAdditiveAndRequiresServerConfirmation(t *testing.T) {
	f := newFakeGH(t)
	f.on("POST", "/repos/acme/demo/issues/12/assignees", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Assignees []string `json:"assignees"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode assignment request: %v", err)
		}
		if len(body.Assignees) != 1 || body.Assignees[0] != "alice" {
			t.Errorf("assignees request = %v, want only additive alice", body.Assignees)
		}
		writeJSON(t, w, map[string]any{"number": 12, "repository_url": "https://api.github.com/repos/acme/demo", "state": "open", "assignees": []map[string]string{{"login": "bob"}, {"login": "alice"}}})
	})

	updated, err := newTrackerForTest(t, f).AddAssignee(ctx(), testGitHubRepo(), 12, "alice")
	if err != nil {
		t.Fatalf("AddAssignee: %v", err)
	}
	if len(updated.Assignees) != 2 || updated.Assignees[0] != "bob" || updated.Assignees[1] != "alice" {
		t.Fatalf("server-confirmed assignees = %v, want prior assignee preserved", updated.Assignees)
	}

	failing := newFakeGH(t)
	failing.on("POST", "/repos/acme/demo/issues/12/assignees", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"number": 12, "repository_url": "https://api.github.com/repos/acme/demo", "state": "open", "assignees": []any{}})
	})
	if _, err := newTrackerForTest(t, failing).AddAssignee(ctx(), testGitHubRepo(), 12, "alice"); err == nil {
		t.Fatalf("AddAssignee error = %v, want missing confirmation", err)
	}
}

func registerIssueObservation(f *fakeGH, issue int, body string) {
	f.on("GET", "/repos/acme/demo/issues/"+strconv.Itoa(issue), func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(f.t, w, map[string]any{"number": issue, "repository_url": "https://api.github.com/repos/acme/demo", "state": "open", "body": body})
	})
}

func testGitHubRepo() domain.TrackerRepo {
	return domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: "acme/demo"}
}

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encode response: %v", err)
	}
}
