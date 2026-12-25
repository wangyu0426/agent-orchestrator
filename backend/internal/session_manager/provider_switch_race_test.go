package sessionmanager

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// failingTargetRuntime runs onTarget while the target starts and then fails
// it, so the switch has to bring the source back.
type failingTargetRuntime struct {
	*fakeRuntime
	calls    int
	onTarget func()
}

func (r *failingTargetRuntime) Create(ctx context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	if r.calls++; r.calls == 1 {
		r.onTarget()
		return ports.RuntimeHandle{}, errors.New("target cannot start")
	}
	return r.fakeRuntime.Create(ctx, cfg)
}

func newSwitchRace(t *testing.T) (*Manager, *raceStore, *failingTargetRuntime, domain.SessionID) {
	t.Helper()
	_, st, id := newRaceManager(t, func(rec *domain.SessionRecord) {
		rec.Activity.State = domain.ActivityExited
		rec.Metadata = domain.SessionMetadata{Branch: "b", WorkspacePath: t.TempDir(), Prompt: "TASK", RuntimeHandleID: "source-handle",
			RuntimeLaunchID: "source-launch", AgentSessionID: "source-native", LatestUserPrompt: "asked the source"}
	})
	runtime := &failingTargetRuntime{fakeRuntime: &fakeRuntime{}, onTarget: func() {}}
	m := New(Deps{Runtime: runtime, Agents: singleAgent{agent: &recordingAgent{}}, Workspace: &fakeWorkspace{}, Store: st,
		Messenger: &fakeMessenger{}, Lifecycle: lifecycle.New(st.Store, nil), LookPath: func(string) (string, error) { return "/bin/true", nil }})
	return m, st, runtime, id
}

func (s *raceStore) must(t *testing.T, changed bool, err error) {
	t.Helper()
	if err != nil || !changed {
		t.Fatalf("concurrent write: changed=%v err=%v", changed, err)
	}
}

// The restore puts the source back from what was read before the switch. That
// must return only the provider's own facts, and a writer landing between the
// restore's read and its write must not leave the session without an agent.
func TestProviderSwitchRestoreKeepsFactsWrittenMeanwhile(t *testing.T) {
	ctx := context.Background()
	m, st, runtime, id := newSwitchRace(t)
	runtime.onTarget = func() {
		changed, err := st.SetSessionTerminateOnPRMerge(ctx, id, true, time.Now())
		st.must(t, changed, err)
		st.between = func() {
			changed, err := st.SetSessionAutoInjectReview(ctx, id, true, time.Now())
			st.must(t, changed, err)
		}
	}
	err := m.SwitchTUIProvider(ctx, id, domain.ProviderSwitchRequest{TargetHarness: domain.HarnessCodex, Model: "target-model", HandoffNote: "handoff"})
	var refusal *domain.ProviderSwitchError
	if !errors.As(err, &refusal) || refusal.Kind != domain.ProviderSwitchRefusalUnavailable {
		t.Fatalf("error = %v, want the target's failure with the source restored", err)
	}
	got, _, err := st.Store.GetSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !got.TerminateOnPRMerge || !got.AutoInjectReview {
		t.Fatalf("restore undid the user's settings: terminate on merge=%v auto inject=%v", got.TerminateOnPRMerge, got.AutoInjectReview)
	}
	if got.Harness != domain.HarnessClaudeCode || got.Metadata.AgentSessionID != "source-native" || got.Metadata.Model != "" ||
		got.Metadata.LatestUserPrompt != "asked the source" || got.Metadata.RuntimeHandleID == "" || runtime.calls != 2 {
		t.Fatalf("source not running again after %d starts: %s %+v", runtime.calls, got.Harness, got.Metadata)
	}
}

func (s *raceStore) SessionLaunchOptions(ctx context.Context, id domain.SessionID) (domain.AgentLaunchOptions, error) {
	if err := s.failOptions; err != nil {
		s.failOptions = nil
		return domain.AgentLaunchOptions{}, err
	}
	return s.Store.SessionLaunchOptions(ctx, id)
}

// What the source recorded while it stopped must survive a failed read: the
// restore may not fall back to the row, or to empty launch choices, from before.
func TestProviderSwitchRestoreNeverUsesAFailedRead(t *testing.T) {
	busy := errors.New("database is busy")
	for name, fail := range map[string]func(*raceStore){
		"session":        func(st *raceStore) { st.failRead = busy },
		"launch choices": func(st *raceStore) { st.failOptions = busy },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			m, st, runtime, id := newSwitchRace(t)
			choices := domain.AgentLaunchOptions{Ultracode: true}
			if err := st.SetSessionLaunchOptions(ctx, id, choices); err != nil {
				t.Fatal(err)
			}
			runtime.onDestroy = func(int, ports.RuntimeHandle) {
				rec, _, err := st.Store.GetSession(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				rec.Metadata.LatestAssistantUpdate = "the source's last words"
				if applied, err := st.UpdateSessionFromActivitySignal(ctx, rec, rec.Revision); err != nil || !applied {
					t.Fatalf("activity signal: applied=%v err=%v", applied, err)
				}
				fail(st)
			}
			if err := m.SwitchTUIProvider(ctx, id, domain.ProviderSwitchRequest{TargetHarness: domain.HarnessCodex, HandoffNote: "handoff"}); err == nil {
				t.Fatal("the switch succeeded")
			}
			got, _, err := st.Store.GetSession(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			options, err := st.Store.SessionLaunchOptions(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.Harness != domain.HarnessClaudeCode || got.Metadata.AgentSessionID != "source-native" ||
				got.Metadata.LatestAssistantUpdate != "the source's last words" || options != choices {
				t.Fatalf("restored source: %s last=%q options=%+v", got.Harness, got.Metadata.LatestAssistantUpdate, options)
			}
		})
	}
}

// Publishing the target is a read and a write too.
func TestProviderSwitchPublishKeepsFactsWrittenMeanwhile(t *testing.T) {
	ctx := context.Background()
	m, st, runtime, id := newSwitchRace(t)
	// One writer after each of the two reads that follow the source's stop.
	runtime.onDestroy = func(int, ports.RuntimeHandle) {
		st.between = func() {
			changed, err := st.SetSessionTerminateOnPRMerge(ctx, id, true, time.Now())
			st.must(t, changed, err)
			st.between = func() {
				changed, err := st.SetSessionAutoInjectReview(ctx, id, true, time.Now())
				st.must(t, changed, err)
			}
		}
	}
	var published domain.SessionRecord
	runtime.onTarget = func() { published, _, _ = st.Store.GetSession(ctx, id) }
	_ = m.SwitchTUIProvider(ctx, id, domain.ProviderSwitchRequest{TargetHarness: domain.HarnessCodex, HandoffNote: "handoff"})
	if published.Harness != domain.HarnessCodex || !published.TerminateOnPRMerge || !published.AutoInjectReview {
		t.Fatalf("published target: harness=%s terminate on merge=%v auto inject=%v",
			published.Harness, published.TerminateOnPRMerge, published.AutoInjectReview)
	}
}

// A session that ended while the target was starting stays ended.
func TestProviderSwitchRestoreDoesNotReviveAnEndedSession(t *testing.T) {
	ctx := context.Background()
	m, st, runtime, id := newSwitchRace(t)
	runtime.onTarget = func() {
		rec, _, err := st.Store.GetSession(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		rec.IsTerminated = true
		if err := st.UpdateSession(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	err := m.SwitchTUIProvider(ctx, id, domain.ProviderSwitchRequest{TargetHarness: domain.HarnessCodex, HandoffNote: "handoff"})
	var refusal *domain.ProviderSwitchError
	if !errors.As(err, &refusal) || refusal.Kind != domain.ProviderSwitchRefusalRecoveryRequired {
		t.Fatalf("error = %v, want recovery required", err)
	}
	got, _, err := st.Store.GetSession(ctx, id)
	if err != nil || !got.IsTerminated || runtime.calls != 1 {
		t.Fatalf("terminated=%v starts=%d err=%v", got.IsTerminated, runtime.calls, err)
	}
}
