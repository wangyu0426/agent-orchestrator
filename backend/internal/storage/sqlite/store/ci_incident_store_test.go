package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cifailure"
)

func TestCIIncidentLedgerPersistsBudgetPerHead(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	spend := func(head, job string) cifailure.Action {
		var act cifailure.Action
		key := cifailure.Incident{PRURL: "https://github.com/o/r/pull/1", HeadSHA: head, CheckName: "go"}
		if _, err := s.UpdateCIIncident(ctx, key, func(prev *cifailure.Incident) (cifailure.Incident, error) {
			var next cifailure.Incident
			act, next = cifailure.Reserve(cifailure.DefaultPolicy, prev, key, job, "reason", true, now)
			return next, nil
		}); err != nil {
			t.Fatal(err)
		}
		return act
	}
	if spend("h1", "1") != cifailure.ActionRerun || spend("h1", "1") != cifailure.ActionWait {
		t.Fatal("same job must be retried once")
	}
	if spend("h2", "9") != cifailure.ActionRerun {
		t.Fatal("new head must get a fresh budget")
	}
	list, err := s.ListCIIncidents(ctx, "https://github.com/o/r/pull/1")
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %v, %v", list, err)
	}
	for _, inc := range list {
		if inc.Attempts != 1 || inc.State != cifailure.StateRetrying || inc.RerunJobID == "" || inc.NextRetryAt.IsZero() {
			t.Fatalf("incident not persisted faithfully: %+v", inc)
		}
	}
}
