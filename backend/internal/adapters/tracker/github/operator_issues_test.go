package github

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestCreateIssueSendsOneRequestAndClassifiesFailures(t *testing.T) {
	status, reply := http.StatusCreated, `{"number":9,"html_url":"https://github.com/acme/demo/issues/9"}`
	var calls int
	var sent map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &sent); err != nil || r.Method != http.MethodPost || r.URL.Path != "/repos/acme/demo/issues" {
			t.Errorf("request = %s %s %s", r.Method, r.URL.Path, body)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()
	tracker, err := New(Options{BaseURL: server.URL, Token: StaticTokenSource("token")})
	if err != nil {
		t.Fatal(err)
	}
	repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: "acme/demo"}

	created, err := tracker.CreateIssue(context.Background(), repo, "Title", "Body", []string{"bug"})
	if err != nil || created.Number != 9 || created.URL != "https://github.com/acme/demo/issues/9" {
		t.Fatalf("created = %#v, %v", created, err)
	}
	if labels, _ := sent["labels"].([]any); len(labels) != 1 || labels[0] != "bug" {
		t.Errorf("labels sent = %v", sent["labels"])
	}

	for code, refused := range map[int]bool{401: true, 403: true, 404: true, 410: true, 422: true, 429: true, 500: false, 502: false} {
		status, reply, calls = code, `{"message":"no"}`, 0
		_, err := tracker.CreateIssue(context.Background(), repo, "Title", "Body", nil)
		if err == nil || errors.Is(err, ports.ErrTrackerIssueNotCreated) != refused || calls != 1 {
			t.Errorf("status %d: err=%v calls=%d, want refused=%v and one call", code, err, calls, refused)
		}
	}
	status, reply = http.StatusCreated, `not json`
	if _, err := tracker.CreateIssue(context.Background(), repo, "Title", "Body", nil); err == nil || errors.Is(err, ports.ErrTrackerIssueNotCreated) {
		t.Errorf("unreadable success = %v, want unknown outcome", err)
	}
}
