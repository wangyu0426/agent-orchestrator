package github

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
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

func TestObserveDependencyIssueIgnoresInformationalPullRequestReferences(t *testing.T) {
	tests := []struct {
		name        string
		issueState  string
		stateReason string
		prState     string
		merged      bool
		body        string
		repository  string
	}{
		{name: "open PR mention", issueState: "open", prState: "open", body: "Handoff: #12"},
		{name: "merged PR mention", issueState: "open", prState: "closed", merged: true, body: "Implemented the prerequisite; handoff to #12"},
		{name: "closed unmerged PR mention", issueState: "open", prState: "closed", body: "This PR is related to #12"},
		{name: "closed issue with merged informational PR", issueState: "closed", stateReason: "completed", prState: "closed", merged: true, body: "Handoff: acme/demo#12"},
		{name: "cross-repository PR mention", issueState: "open", prState: "open", body: "See acme/demo#12 for the next step", repository: "acme/other"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFakeGH(t)
			f.on("GET", "/repos/acme/demo/issues/12", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, map[string]any{
					"number": 12, "repository_url": "https://api.github.com/repos/acme/demo",
					"state": test.issueState, "state_reason": test.stateReason,
				})
			})
			f.on("GET", "/repos/acme/demo/issues/12/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, []any{}) })
			refRepo := test.repository
			if refRepo == "" {
				refRepo = "acme/demo"
			}
			f.on("GET", "/repos/acme/demo/issues/12/timeline", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, []map[string]any{{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{
					"number": 99, "repository_url": "https://api.github.com/repos/" + refRepo, "pull_request": map[string]any{},
				}}}})
			})
			f.on("GET", "/repos/"+refRepo+"/pulls/99", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, map[string]any{
					"number": 99, "state": test.prState, "body": test.body, "merged": test.merged,
					"merge_commit_sha": strings.Repeat("a", 40),
					"base":             map[string]any{"ref": "main", "repo": map[string]any{"full_name": refRepo}},
				})
			})

			got, err := newTrackerForTest(t, f).ObserveDependencyIssue(ctx(), testGitHubRepo(), 12, "main")
			if err != nil {
				t.Fatalf("ObserveDependencyIssue: %v", err)
			}
			if got.Completion.Running || got.Completion.Error != "" {
				t.Fatalf("completion = %+v, want informational PR to contribute no active or invalid evidence", got.Completion)
			}
			if test.issueState == "open" {
				if got.Completion.Completed {
					t.Fatalf("completion = %+v, open issue must not be completed", got.Completion)
				}
			} else if !got.Completion.Completed || got.Completion.PRNumber != 0 {
				t.Fatalf("completion = %+v, want normal no-PR completion evidence", got.Completion)
			}
		})
	}
}

func TestObserveDependencyIssueUsesClosingPRAlongsideInformationalPR(t *testing.T) {
	f := newFakeGH(t)
	f.on("GET", "/repos/acme/demo/issues/12", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{
			"number": 12, "repository_url": "https://api.github.com/repos/acme/demo",
			"state": "closed", "state_reason": "completed",
		})
	})
	f.on("GET", "/repos/acme/demo/issues/12/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, []any{}) })
	f.on("GET", "/repos/acme/demo/issues/12/timeline", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, []map[string]any{
			{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{"number": 99, "repository_url": "https://api.github.com/repos/acme/demo", "pull_request": map[string]any{}}}},
			{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{"number": 100, "repository_url": "https://api.github.com/repos/acme/demo", "pull_request": map[string]any{}}}},
		})
	})
	f.on("GET", "/repos/acme/demo/pulls/99", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"number": 99, "state": "closed", "body": "Handoff: #12", "merged": true, "merge_commit_sha": strings.Repeat("b", 40), "base": map[string]any{"ref": "main", "repo": map[string]any{"full_name": "acme/demo"}}})
	})
	f.on("GET", "/repos/acme/demo/pulls/100", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"number": 100, "state": "closed", "body": "Closes #12", "merged": true, "merge_commit_sha": strings.Repeat("a", 40), "base": map[string]any{"ref": "main", "repo": map[string]any{"full_name": "acme/demo"}}})
	})

	got, err := newTrackerForTest(t, f).ObserveDependencyIssue(ctx(), testGitHubRepo(), 12, "main")
	if err != nil {
		t.Fatalf("ObserveDependencyIssue: %v", err)
	}
	if !got.Completion.Completed || got.Completion.PRNumber != 100 || got.Completion.MergeCommitSHA != strings.Repeat("a", 40) {
		t.Fatalf("completion = %+v, want verified closing PR #100 despite informational PR #99", got.Completion)
	}
}

func TestObserveDependencyIssueKeepsDisconnectedClosingPRHistoryFailClosed(t *testing.T) {
	f := newFakeGH(t)
	f.on("GET", "/repos/acme/demo/issues/12", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"number": 12, "repository_url": "https://api.github.com/repos/acme/demo", "state": "open"})
	})
	f.on("GET", "/repos/acme/demo/issues/12/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, []any{}) })
	f.on("GET", "/repos/acme/demo/issues/12/timeline", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, []map[string]any{{"event": "disconnected", "source": map[string]any{"issue": map[string]any{"number": 99, "repository_url": "https://api.github.com/repos/acme/demo", "pull_request": map[string]any{}}}}})
	})
	f.on("GET", "/repos/acme/demo/pulls/99", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"number": 99, "state": "closed", "body": "Closes #12", "merged": true, "merge_commit_sha": strings.Repeat("a", 40), "base": map[string]any{"ref": "main", "repo": map[string]any{"full_name": "acme/demo"}}})
	})

	got, err := newTrackerForTest(t, f).ObserveDependencyIssue(ctx(), testGitHubRepo(), 12, "main")
	if err != nil {
		t.Fatalf("ObserveDependencyIssue: %v", err)
	}
	if got.Completion.Error == "" || !strings.Contains(got.Completion.Error, "reference history") {
		t.Fatalf("completion = %+v, want disconnected genuine closer history to remain an error", got.Completion)
	}
}

func TestObserveDependencyIssueRejectsClosingPRForWrongRepository(t *testing.T) {
	f := newFakeGH(t)
	f.on("GET", "/repos/acme/demo/issues/12", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"number": 12, "repository_url": "https://api.github.com/repos/acme/demo", "state": "open"})
	})
	f.on("GET", "/repos/acme/demo/issues/12/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, []any{}) })
	f.on("GET", "/repos/acme/demo/issues/12/timeline", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, []map[string]any{{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{"number": 99, "repository_url": "https://api.github.com/repos/acme/other", "pull_request": map[string]any{}}}}})
	})
	f.on("GET", "/repos/acme/other/pulls/99", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"number": 99, "state": "open", "body": "Closes acme/demo#12", "merged": false, "base": map[string]any{"ref": "main", "repo": map[string]any{"full_name": "acme/other"}}})
	})

	got, err := newTrackerForTest(t, f).ObserveDependencyIssue(ctx(), testGitHubRepo(), 12, "main")
	if err != nil {
		t.Fatalf("ObserveDependencyIssue: %v", err)
	}
	if got.Completion.Error == "" || !strings.Contains(got.Completion.Error, "different repository") {
		t.Fatalf("completion = %+v, want genuine closing reference with wrong base repository rejected", got.Completion)
	}
}

func TestObserveDependencyIssueFailsClosedForInvalidClosingPRs(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		prState   string
		merged    bool
		mergeSHA  string
		baseRepo  string
		baseRef   string
		wantError string
	}{
		{name: "closed without merging", status: http.StatusOK, prState: "closed", baseRepo: "acme/demo", baseRef: "main", wantError: "closed without merging"},
		{name: "wrong target branch", status: http.StatusOK, prState: "open", baseRepo: "acme/demo", baseRef: "release", wantError: `targets "release", expected "main"`},
		{name: "merged without commit", status: http.StatusOK, prState: "closed", merged: true, baseRepo: "acme/demo", baseRef: "main", wantError: "no valid merge commit SHA"},
		{name: "inaccessible referenced PR", status: http.StatusNotFound, wantError: "read referenced pull request"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFakeGH(t)
			f.on("GET", "/repos/acme/demo/issues/12", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, map[string]any{"number": 12, "repository_url": "https://api.github.com/repos/acme/demo", "state": "open"})
			})
			f.on("GET", "/repos/acme/demo/issues/12/dependencies/blocked_by", func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, []any{}) })
			f.on("GET", "/repos/acme/demo/issues/12/timeline", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, []map[string]any{{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{"number": 99, "repository_url": "https://api.github.com/repos/acme/demo", "pull_request": map[string]any{}}}}})
			})
			f.on("GET", "/repos/acme/demo/pulls/99", func(w http.ResponseWriter, _ *http.Request) {
				if test.status != http.StatusOK {
					http.Error(w, "pull request unavailable", test.status)
					return
				}
				writeJSON(t, w, map[string]any{
					"number": 99, "state": test.prState, "body": "Fixes #12", "merged": test.merged,
					"merge_commit_sha": test.mergeSHA,
					"base":             map[string]any{"ref": test.baseRef, "repo": map[string]any{"full_name": test.baseRepo}},
				})
			})

			got, err := newTrackerForTest(t, f).ObserveDependencyIssue(ctx(), testGitHubRepo(), 12, "main")
			if err != nil {
				if !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("ObserveDependencyIssue error = %v, want %q", err, test.wantError)
				}
				return
			}
			if !strings.Contains(got.Completion.Error, test.wantError) {
				t.Fatalf("completion = %+v, want error containing %q", got.Completion, test.wantError)
			}
		})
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

func TestDependencyReadsRetryTransientGatewayFailureOnce(t *testing.T) {
	tests := []struct {
		name         string
		statuses     []int
		wantRequests int
		wantErr      bool
	}{
		{name: "503 then success", statuses: []int{http.StatusServiceUnavailable, http.StatusOK}, wantRequests: 2},
		{name: "502 twice fails after one retry", statuses: []int{http.StatusBadGateway, http.StatusBadGateway}, wantRequests: 2, wantErr: true},
		{name: "500 is not retried", statuses: []int{http.StatusInternalServerError}, wantRequests: 1, wantErr: true},
		{name: "404 is not retried", statuses: []int{http.StatusNotFound}, wantRequests: 1, wantErr: true},
		{name: "rate limit is not retried", statuses: []int{http.StatusTooManyRequests}, wantRequests: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeGH(t)
			calls := 0
			f.on("GET", "/repos/acme/demo/issues/100/sub_issues", func(w http.ResponseWriter, _ *http.Request) {
				status := tt.statuses[min(calls, len(tt.statuses)-1)]
				calls++
				if status != http.StatusOK {
					http.Error(w, `{"message":"upstream"}`, status)
					return
				}
				writeJSON(t, w, []any{})
			})
			tracker := newTrackerForTest(t, f)
			tracker.transientRetryDelay = 0
			counted, counter := ports.WithTrackerRequestCounter(ctx())
			_, err := tracker.ListSubIssues(counted, testGitHubRepo(), 100)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if calls != tt.wantRequests {
				t.Fatalf("requests = %d, want %d", calls, tt.wantRequests)
			}
			if got := counter.Load(); got != int64(calls) {
				t.Fatalf("counted requests = %d, want every sent request (%d) counted", got, calls)
			}
		})
	}
}

func TestAddAssigneeIsNeverRetried(t *testing.T) {
	f := newFakeGH(t)
	calls := 0
	f.on("POST", "/repos/acme/demo/issues/7/assignees", func(w http.ResponseWriter, _ *http.Request) {
		calls++
		http.Error(w, `{"message":"upstream"}`, http.StatusServiceUnavailable)
	})
	tracker := newTrackerForTest(t, f)
	tracker.transientRetryDelay = 0
	if _, err := tracker.AddAssignee(ctx(), testGitHubRepo(), 7, "alice"); err == nil {
		t.Fatal("AddAssignee succeeded, want the 503 surfaced")
	}
	if calls != 1 {
		t.Fatalf("assignment writes = %d, want exactly one", calls)
	}
}

func TestRateLimitErrorReportsResume(t *testing.T) {
	f := newFakeGH(t)
	reset := time.Now().Add(20 * time.Minute).Truncate(time.Second)
	f.on("GET", "/repos/acme/demo/issues/100/sub_issues", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
	})
	_, err := newTrackerForTest(t, f).ListSubIssues(ctx(), testGitHubRepo(), 100)
	var hint interface{ RateLimitResume(time.Time) time.Time }
	if !errors.As(err, &hint) {
		t.Fatalf("err = %v, want a rate-limit resume hint", err)
	}
	if got := hint.RateLimitResume(time.Now()); !got.Equal(reset) {
		t.Fatalf("resume = %s, want X-RateLimit-Reset %s", got, reset)
	}
}
