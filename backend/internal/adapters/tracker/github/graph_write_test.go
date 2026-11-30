package github

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestDependencyGraphWriterUsesNarrowAdditiveGitHubEndpoints(t *testing.T) {
	f := newFakeGH(t)
	f.on("GET", "/user", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, map[string]any{"login": "alice"}) })
	f.on("GET", "/repos/acme/demo/collaborators/alice/permission", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, map[string]any{"permission": "write"}) })
	f.on("GET", "/repos/acme/demo/assignees/alice", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, map[string]any{"login": "alice"}) })
	f.on("POST", "/repos/acme/demo/issues", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body) != 2 || body["title"] != "New issue" || body["body"] != "body" {
			t.Fatalf("issue create body = %#v; want only title/body", body)
		}
		writeJSON(t, w, map[string]any{
			"id": 2000, "number": 200, "title": "New issue", "body": "body", "state": "open",
			"repository_url": "https://api.github.com/repos/acme/demo", "assignees": []any{},
		})
	})
	f.on("GET", "/repos/acme/demo/issues/200/parent", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"number": 100, "repository_url": "https://api.github.com/repos/acme/demo"})
	})
	f.on("GET", "/repos/acme/demo/issues/200/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, []map[string]any{{"number": 99, "repository_url": "https://api.github.com/repos/acme/demo"}})
	})
	f.on("POST", "/repos/acme/demo/issues/100/sub_issues", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body) != 1 || body["sub_issue_id"] != float64(2000) {
			t.Fatalf("sub-issue request body = %#v; replace_parent must be omitted", body)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	f.on("POST", "/repos/acme/demo/issues/200/dependencies/blocked_by", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body) != 1 || body["issue_id"] != float64(990) {
			t.Fatalf("blocked-by request body = %#v", body)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	tracker := newTrackerForTest(t, f)
	repo := testGitHubRepo()
	if login, err := tracker.AuthenticatedLogin(ctx()); err != nil || login != "alice" {
		t.Fatalf("AuthenticatedLogin = %q, %v", login, err)
	}
	if allowed, err := tracker.HasRepositoryWriteAccess(ctx(), repo, "alice"); err != nil || !allowed {
		t.Fatalf("HasRepositoryWriteAccess = %v, %v", allowed, err)
	}
	if err := tracker.ValidateAssignee(ctx(), repo, "alice"); err != nil {
		t.Fatalf("ValidateAssignee: %v", err)
	}
	created, err := tracker.CreateDependencyIssue(ctx(), repo, "New issue", "body")
	if err != nil || created.Number != 200 || created.DatabaseID != 2000 || len(created.Assignees) != 0 {
		t.Fatalf("CreateDependencyIssue = %#v, %v", created, err)
	}
	parent, err := tracker.GetParentIssue(ctx(), repo, 200)
	if err != nil || parent == nil || parent.Number != 100 {
		t.Fatalf("GetParentIssue = %#v, %v", parent, err)
	}
	blocked, err := tracker.ListNativeBlockedBy(ctx(), repo, 200)
	if err != nil || len(blocked) != 1 || blocked[0].Number != 99 {
		t.Fatalf("ListNativeBlockedBy = %#v, %v", blocked, err)
	}
	if err := tracker.AddSubIssue(ctx(), repo, 100, created.DatabaseID); err != nil {
		t.Fatalf("AddSubIssue: %v", err)
	}
	if err := tracker.AddBlockedBy(ctx(), repo, 200, 990); err != nil {
		t.Fatalf("AddBlockedBy: %v", err)
	}
}

func TestDependencyGraphWriterRejectsReadOnlyRepositoryPermission(t *testing.T) {
	f := newFakeGH(t)
	f.on("GET", "/repos/acme/demo/collaborators/alice/permission", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, map[string]any{"permission": "triage"}) })
	allowed, err := newTrackerForTest(t, f).HasRepositoryWriteAccess(ctx(), domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: "acme/demo"}, "alice")
	if err != nil || allowed {
		t.Fatalf("HasRepositoryWriteAccess = %v, %v, want read-only denied", allowed, err)
	}
}
