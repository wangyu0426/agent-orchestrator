package httpd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type efficiencyTestService struct {
	project domain.ProjectID
}

func (s *efficiencyTestService) Efficiency(_ context.Context, since, until time.Time, project domain.ProjectID) (domain.CodexEfficiencyReport, error) {
	s.project = project
	return domain.CodexEfficiencyReport{Since: since, Until: until, Harness: "codex"}, nil
}

func (*efficiencyTestService) Snapshots(context.Context, time.Time, time.Time) ([]domain.CodexQuotaSnapshot, error) {
	return []domain.CodexQuotaSnapshot{{LimitID: "codex", Slot: "primary", UsedPercent: 25}}, nil
}

func TestCodexEfficiencyRoutesKeepQuotaAccountScoped(t *testing.T) {
	service := &efficiencyTestService{}
	router := NewRouterWithControl(config.Config{}, discardLogger(), nil,
		APIDeps{CodexEfficiency: service}, ControlDeps{})
	const path = "/api/v1/usage/codex-efficiency"
	request := func(handler http.Handler, url string, status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+url, nil))
		if w.Code != status {
			t.Fatalf("%s got %d want %d: %s", url, w.Code, status, w.Body.String())
		}
		return w.Body.String()
	}
	body := request(router, path+"?projectId=demo&since=2026-12-01T00:00:00Z&until=2026-12-02T00:00:00Z", http.StatusOK)
	if service.project != "demo" || strings.Contains(body, "usedPercent") {
		t.Fatalf("efficiency report returned a quota reading or dropped the project filter: %s", body)
	}
	request(router, path+"?since=2026-11-01T00:00:00Z&until=2026-12-03T00:00:00Z", http.StatusBadRequest)
	body = request(router, path+"/quota-snapshots", http.StatusOK)
	var snapshots map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &snapshots); err != nil {
		t.Fatal(err)
	}
	if string(snapshots["scope"]) != `"account"` || string(snapshots["accountAttribution"]) != `"unknown"` ||
		len(snapshots["snapshots"]) == 0 || strings.Contains(body, "sessionId") {
		t.Fatalf("snapshot envelope = %s", body)
	}
	request(lanControlBlock(router), path, http.StatusNotFound)
	request(lanControlBlock(router), path+"/quota-snapshots", http.StatusNotFound)
	disabled := NewRouterWithControl(config.Config{}, discardLogger(), nil, APIDeps{}, ControlDeps{})
	request(disabled, path, http.StatusNotImplemented)
}
