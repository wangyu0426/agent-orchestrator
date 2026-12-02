package workerquota

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestQuotumUsesAuthenticatedOverviewAndSharedWindows(t *testing.T) {
	now := time.Now()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		cookie, err := r.Cookie("quotum_session")
		if r.Method != http.MethodGet || r.URL.Path != "/api/overview" || r.URL.Query().Get("board") != "board-id" ||
			err != nil || cookie.Value != "test-cookie" {
			t.Errorf("unexpected Quotum request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"sources":[
			{"id":"other-account","provider":"antigravity","stale":false,"successAt":%d,"staleAfterMs":60000,
				"windows":[{"id":"weekly","label":null,"used":100,"resetAt":%d}]},
			{"id":"codex-source","provider":"codex","stale":false,"error":null,"successAt":%d,"staleAfterMs":60000,
				"windows":[{"id":"weekly","label":null,"used":100,"resetAt":%d}]},
			{"id":"agy-source","provider":"antigravity","stale":false,"successAt":%d,"staleAfterMs":60000,
				"windows":[{"id":"gemini:weekly","label":"Gemini","used":100,"resetAt":%d},
				           {"id":"3p:weekly","label":"Third Party","used":30,"resetAt":null}]}]}`,
			now.UnixMilli(), now.Add(time.Hour).UnixMilli(), now.UnixMilli(), now.Add(time.Hour).UnixMilli(),
			now.UnixMilli(), now.Add(time.Hour).UnixMilli())
	}))
	t.Cleanup(server.Close)
	q, err := NewQuotum(server.URL, "board-id", "test-cookie", map[domain.AgentHarness]Binding{
		domain.HarnessCodex: {SourceID: "codex-source"},
		domain.HarnessAgy: {SourceID: "agy-source", ModelGroups: map[string][]string{
			"gemini-pro": {"gemini:weekly"}, "claude": {"3p:weekly"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	targets := []Target{{Harness: domain.HarnessCodex, Model: "a"}, {Harness: domain.HarnessCodex, Model: "b"},
		{Harness: domain.HarnessAgy, Model: "gemini-pro"}, {Harness: domain.HarnessAgy, Model: "claude"}}
	var readers sync.WaitGroup
	for range 8 {
		readers.Go(func() {
			windows, err := q.Read(context.Background(), targets)
			target, ok := Select(targets, windows, now)
			if err != nil || !ok || target != targets[3] {
				t.Errorf("selected %+v, %v, %v", target, ok, err)
			}
		})
	}
	readers.Wait()
	if requests.Load() != 1 {
		t.Fatalf("snapshot requested %d times", requests.Load())
	}
}

func TestQuotumRejectsRedirectAndKeepsAuthFailuresUnknown(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/sign-in", http.StatusFound)
	}))
	t.Cleanup(server.Close)
	q, err := NewQuotum(server.URL, "", "test-cookie", nil)
	if err != nil {
		t.Fatal(err)
	}
	if windows, err := q.Read(context.Background(), nil); err == nil || windows != nil || requests.Load() != 1 {
		t.Fatalf("redirect read = %v, %v, requests=%v", windows, err, requests.Load())
	}
}

func TestQuotumMarksMissingScheduledQuotaCoverageUnknown(t *testing.T) {
	now := time.Now()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"sources":[
			{"id":"codex-source","provider":"codex","stale":false,"successAt":%d,"staleAfterMs":60000,
			 "windows":[{"id":"session","label":null,"used":30,"resetAt":%d}]}
		]}`, now.UnixMilli(), now.Add(time.Hour).UnixMilli())
	}))
	t.Cleanup(server.Close)
	q, err := NewQuotum(server.URL, "", "test-cookie", map[domain.AgentHarness]Binding{
		domain.HarnessCodex: {SourceID: "codex-source"},
	})
	if err != nil {
		t.Fatal(err)
	}
	target := Target{Harness: domain.HarnessCodex}
	windows, err := q.Read(context.Background(), []Target{target})
	if err != nil || len(windows[target]) != 2 || !windows[target][1].ObservedAt.IsZero() {
		t.Fatalf("missing weekly window must be represented as unknown: %+v, %v", windows, err)
	}
	if _, ok := Select([]Target{target}, windows, now); !ok {
		t.Fatal("ordinary selection must keep its existing unknown-quota behavior")
	}
}

func TestQuotumAppliesIndependentAccountBucketReserveFloors(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "{\"sources\":[{\"id\":\"account-a\",\"provider\":\"codex\",\"stale\":false,\"successAt\":%d,\"staleAfterMs\":60000,\"windows\":[{\"id\":\"session\",\"label\":null,\"used\":80,\"resetAt\":%d},{\"id\":\"weekly\",\"label\":null,\"used\":50,\"resetAt\":%d}]}]}", now.UnixMilli(), now.Add(time.Hour).UnixMilli(), now.Add(7*24*time.Hour).UnixMilli())
	}))
	t.Cleanup(server.Close)
	q, err := NewQuotum(server.URL, "", "test-cookie", map[domain.AgentHarness]Binding{
		domain.HarnessCodex: {SourceID: "account-a", ReserveFloors: map[string]float64{"session": 20, "weekly": 30}},
	})
	if err != nil {
		t.Fatal(err)
	}
	targetA := Target{Harness: domain.HarnessCodex, Model: "model-a"}
	targetB := Target{Harness: domain.HarnessCodex, Model: "model-b"}
	windows, err := q.Read(context.Background(), []Target{targetA, targetB})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []Target{targetA, targetB} {
		got := windows[target]
		if len(got) != 2 || got[0].BucketID != "session" || got[1].BucketID != "weekly" ||
			!got[0].RemainingKnown || got[0].Remaining != 20 || !got[0].HasReserveFloor || got[0].ReserveFloor != 20 ||
			got[1].Remaining != 50 || !got[1].HasReserveFloor || got[1].ReserveFloor != 30 {
			t.Fatalf("windows for shared account route %s = %+v", target.Model, got)
		}
		assessment := Assess(got, now, false)
		if assessment.Decision != DecisionQuotaReserved || assessment.Windows[0].Decision != DecisionQuotaReserved ||
			assessment.Windows[1].Decision != DecisionAllowed {
			t.Fatalf("assessment for %s = %+v, want only session bucket reserved", target.Model, assessment)
		}
	}
}

func TestQuotumUsesOnlyTheMatchingSavedAccountBinding(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "{\"sources\":[{\"id\":\"computer-source\",\"provider\":\"codex\",\"stale\":false,\"successAt\":%d,\"staleAfterMs\":60000,\"windows\":[{\"id\":\"session\",\"label\":null,\"used\":80,\"resetAt\":%d}]},{\"id\":\"saved-source\",\"provider\":\"codex\",\"stale\":false,\"successAt\":%d,\"staleAfterMs\":60000,\"windows\":[{\"id\":\"session\",\"label\":null,\"used\":40,\"resetAt\":%d}]}]}", now.UnixMilli(), now.Add(time.Hour).UnixMilli(), now.UnixMilli(), now.Add(time.Hour).UnixMilli())
	}))
	t.Cleanup(server.Close)
	computerFloor, savedFloor := 10.0, 60.0
	q, err := NewQuotum(server.URL, "", "test-cookie", map[domain.AgentHarness]Binding{
		domain.HarnessCodex: {
			SourceID: "computer-source", ReserveFloors: map[string]float64{"session": computerFloor},
			Accounts: map[string]AccountBinding{
				"saved-account": {SourceID: "saved-source", ReserveFloors: map[string]float64{"session": savedFloor}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	computer := Target{Harness: domain.HarnessCodex, Model: "model"}
	saved := Target{Harness: domain.HarnessCodex, Model: "model", Account: "saved-account"}
	unbound := Target{Harness: domain.HarnessCodex, Model: "model", Account: "other-account"}
	policy := &Policy{Source: q}
	windows, err := policy.Windows(context.Background(), []Target{computer, saved, unbound}, nil, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := Assess(windows[computer], now, false); got.Decision != DecisionAllowed ||
		len(got.Windows) < 1 || got.Windows[0].Remaining != 20 || !got.Windows[0].HasReserveFloor || got.Windows[0].ReserveFloor != computerFloor {
		t.Fatalf("computer binding = %+v, want computer source and floor", got)
	}
	if got := Assess(windows[saved], now, false); got.Decision != DecisionQuotaReserved ||
		len(got.Windows) < 1 || got.Windows[0].Remaining != 60 || !got.Windows[0].HasReserveFloor || got.Windows[0].ReserveFloor != savedFloor {
		t.Fatalf("saved account binding = %+v, want matching saved source and floor", got)
	}
	if len(windows[unbound]) != 0 || Assess(windows[unbound], now, false).Decision != DecisionAllowed {
		t.Fatalf("unbound account inherited another account's quota: %+v", windows[unbound])
	}
}

func TestQuotumRetainsConfiguredReserveWhenBucketIsMissingOrSourceIsUnavailable(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	target := Target{Harness: domain.HarnessCodex, Model: "model"}
	floors := map[string]float64{"session": 20, "weekly": 30}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "{\"sources\":[{\"id\":\"account-a\",\"provider\":\"codex\",\"stale\":false,\"successAt\":%d,\"staleAfterMs\":60000,\"windows\":[{\"id\":\"session\",\"label\":null,\"used\":20,\"resetAt\":%d}]}]}", now.UnixMilli(), now.Add(time.Hour).UnixMilli())
	}))
	q, err := NewQuotum(server.URL, "", "test-cookie", map[domain.AgentHarness]Binding{
		domain.HarnessCodex: {SourceID: "account-a", ReserveFloors: floors},
	})
	if err != nil {
		t.Fatal(err)
	}
	windows, err := q.Read(context.Background(), []Target{target})
	if err != nil {
		t.Fatal(err)
	}
	assessment := Assess(windows[target], now, false)
	if assessment.Decision != DecisionEvidenceUnknown {
		t.Fatalf("missing weekly bucket assessment = %+v, want unavailable", assessment)
	}
	weeklyFound := false
	for _, window := range assessment.Windows {
		if window.BucketID == "weekly" {
			weeklyFound = window.HasReserveFloor && window.ReserveFloor == 30 && !window.Fresh && window.Decision == DecisionEvidenceUnknown
		}
	}
	if !weeklyFound {
		t.Fatalf("missing bucket lost its configured floor: %+v", assessment.Windows)
	}
	server.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	t.Cleanup(failing.Close)
	q, err = NewQuotum(failing.URL, "", "test-cookie", map[domain.AgentHarness]Binding{
		domain.HarnessCodex: {SourceID: "account-a", ReserveFloors: floors},
	})
	if err != nil {
		t.Fatal(err)
	}
	outage, err := q.Read(context.Background(), []Target{target})
	if err == nil {
		t.Fatal("expected source outage")
	}
	if got := Assess(outage[target], now, false); got.Decision != DecisionEvidenceUnknown || len(got.Windows) != 2 {
		t.Fatalf("outage assessment = %+v, want configured windows unavailable", got)
	}
}

func TestQuotumRejectsInvalidReserveFloorConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		floors map[string]float64
	}{
		{name: "empty bucket", floors: map[string]float64{"": 10}},
		{name: "negative", floors: map[string]float64{"weekly": -1}},
		{name: "above percentage", floors: map[string]float64{"weekly": 101}},
		{name: "not a number", floors: map[string]float64{"weekly": math.NaN()}},
		{name: "unmapped bucket", floors: map[string]float64{"custom:weekly": 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewQuotum("https://quotum.example", "", "test-cookie", map[domain.AgentHarness]Binding{
				domain.HarnessCodex: {SourceID: "account-a", ReserveFloors: tc.floors},
			}); err == nil {
				t.Fatal("accepted invalid reserve floor configuration")
			}
		})
	}
}

func TestQuotumAllowsModelScopedReserveBuckets(t *testing.T) {
	model := "model-from-configured-pool"
	_, err := NewQuotum("https://quotum.example", "", "test-cookie", map[domain.AgentHarness]Binding{
		domain.HarnessAgy: {
			SourceID: "account-source",
			ModelGroups: map[string][]string{
				model: {"pool:session", "pool:weekly"},
			},
			ReserveFloors: map[string]float64{"pool:session": 20, "pool:weekly": 10},
		},
	})
	if err != nil {
		t.Fatalf("valid model-scoped reserve config: %v", err)
	}
}
