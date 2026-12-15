package museremote

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func lookupFrom(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
}

func enabledConfig() Config {
	return Config{
		Enabled:        true,
		AdapterCommand: "/opt/muse-acp-adapter/muse-acp",
		WorkerLogin:    "lichewangfreelancer-worker",
		Repositories:   []string{"wangyu0426/agent-orchestrator"},
	}
}

func validEnvelope() Envelope {
	return Envelope{
		TaskID:         "task-1",
		IdempotencyKey: "task-1-attempt-1",
		Repository:     "wangyu0426/agent-orchestrator",
		BaseRef:        "main",
		BaseSHA:        "cf308e6e2d7f097a04f289b01eca69c60926d97c",
		Branch:         "ao/task-1-muse-remote",
		Instructions:   "Implement the task and open a draft PR.",
	}
}

func validEvidence() Evidence {
	return Evidence{
		Repository:  "wangyu0426/agent-orchestrator",
		Branch:      "ao/task-1-muse-remote",
		PRURL:       "https://github.com/wangyu0426/agent-orchestrator/pull/999",
		HeadSHA:     "69af5cccacec86c79ebf6bcb314f78ca84771b10",
		AuthorLogin: "lichewangfreelancer-worker",
	}
}

func TestLoadConfigDefaultsOff(t *testing.T) {
	cfg, err := LoadConfig(lookupFrom(nil))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Enabled {
		t.Fatal("Enabled = true, want default off")
	}
}

func TestLoadConfigEnabledRequiresAllSettings(t *testing.T) {
	_, err := LoadConfig(lookupFrom(map[string]string{EnabledEnv: "on"}))
	if err == nil || !strings.Contains(err.Error(), AdapterCommandEnv) {
		t.Fatalf("err = %v, want missing adapter command", err)
	}

	_, err = LoadConfig(lookupFrom(map[string]string{
		EnabledEnv:        "on",
		AdapterCommandEnv: "relative/muse-acp",
		WorkerLoginEnv:    "worker",
		RepositoriesEnv:   "owner/repo",
	}))
	if err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("err = %v, want absolute path rejection", err)
	}

	cfg, err := LoadConfig(lookupFrom(map[string]string{
		EnabledEnv:        "on",
		AdapterCommandEnv: "/opt/muse-acp",
		WorkerLoginEnv:    "worker",
		RepositoriesEnv:   "Owner/Repo, owner/repo, other/project",
	}))
	if err != nil {
		t.Fatalf("LoadConfig enabled: %v", err)
	}
	if !cfg.Enabled || len(cfg.Repositories) != 2 {
		t.Fatalf("cfg = %+v, want enabled with deduped repositories", cfg)
	}
	if !cfg.AllowsRepository("owner/repo") || cfg.AllowsRepository("owner/other") {
		t.Fatalf("AllowsRepository mismatch for %+v", cfg.Repositories)
	}
}

func TestEnvelopeValidation(t *testing.T) {
	cfg := enabledConfig()
	if err := validEnvelope().Validate(cfg); err != nil {
		t.Fatalf("valid envelope rejected: %v", err)
	}
	if err := validEnvelope().Validate(Config{}); err == nil {
		t.Fatal("disabled gate accepted an envelope")
	}

	cases := map[string]func(*Envelope){
		"repository not allowlisted": func(e *Envelope) { e.Repository = "someone/else" },
		"short base SHA":             func(e *Envelope) { e.BaseSHA = "cf308e6" },
		"branch equals base":         func(e *Envelope) { e.Branch = "main" },
		"branch option injection":    func(e *Envelope) { e.Branch = "-evil" },
		"local path branch":          func(e *Envelope) { e.Branch = "/home/user/worktree" },
		"local path issue URL":       func(e *Envelope) { e.IssueURL = "file:///home/user/issue" },
		"empty instructions":         func(e *Envelope) { e.Instructions = " " },
		"missing idempotency key":    func(e *Envelope) { e.IdempotencyKey = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			env := validEnvelope()
			mutate(&env)
			if err := env.Validate(cfg); err == nil {
				t.Fatalf("envelope accepted, want rejection")
			}
		})
	}
}

func TestSubmitCompletedWithEvidenceReleasesSlot(t *testing.T) {
	cfg := enabledConfig()
	gate := &Gate{}
	evidence := validEvidence()
	transport := &FakeTransport{Outcome: Outcome{Kind: OutcomeCompleted, Evidence: &evidence}}
	sub := NewSubmission(validEnvelope())
	if err := Submit(context.Background(), cfg, gate, transport, sub); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if sub.State != StateCompleted {
		t.Fatalf("state = %s, want completed", sub.State)
	}
	if gate.Active() != nil {
		t.Fatal("slot not released after verified completion")
	}
}

func TestSubmitCompletionClaimWithoutEvidenceIsHeld(t *testing.T) {
	cfg := enabledConfig()
	gate := &Gate{}
	transport := &FakeTransport{Outcome: Outcome{Kind: OutcomeCompleted}}
	sub := NewSubmission(validEnvelope())
	if err := Submit(context.Background(), cfg, gate, transport, sub); err == nil {
		t.Fatal("Submit succeeded on an unverified completion claim")
	}
	if sub.State != StateUnknownHeld {
		t.Fatalf("state = %s, want unknown_held", sub.State)
	}
	// Concurrency one: the held submission keeps the slot, so a second
	// dispatch is refused rather than risking duplicate remote work.
	second := NewSubmission(validEnvelope())
	second.Envelope.TaskID = "task-2"
	if err := Submit(context.Background(), cfg, gate, transport, second); err == nil {
		t.Fatal("second submission dispatched while first is held")
	}
	if transport.Calls != 1 {
		t.Fatalf("transport calls = %d, want 1 (no retry, no second dispatch)", transport.Calls)
	}
}

func TestSubmitTransportErrorIsHeldNotRetried(t *testing.T) {
	cfg := enabledConfig()
	gate := &Gate{}
	transport := &FakeTransport{Err: errors.New("connection reset")}
	sub := NewSubmission(validEnvelope())
	if err := Submit(context.Background(), cfg, gate, transport, sub); err == nil {
		t.Fatal("Submit succeeded despite transport error")
	}
	if sub.State != StateUnknownHeld || gate.Active() != sub {
		t.Fatalf("state = %s active = %v, want held with slot retained", sub.State, gate.Active())
	}
	// Unknown-held has no path back to submitted.
	if err := sub.MarkSubmitted(); err == nil {
		t.Fatal("unknown-held transitioned back to submitted")
	}
	// Reconciliation with verified evidence can still complete it.
	if err := sub.MarkCompleted(cfg, validEvidence()); err != nil {
		t.Fatalf("reconciled completion: %v", err)
	}
	if err := gate.Release(sub); err != nil {
		t.Fatalf("release after reconciliation: %v", err)
	}
}

func TestSubmitAwaitingApprovalKeepsSlot(t *testing.T) {
	cfg := enabledConfig()
	gate := &Gate{}
	transport := &FakeTransport{Outcome: Outcome{Kind: OutcomeAwaitingApproval}}
	sub := NewSubmission(validEnvelope())
	if err := Submit(context.Background(), cfg, gate, transport, sub); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if sub.State != StateAwaitingApproval || gate.Active() != sub {
		t.Fatalf("state = %s, want awaiting_approval with slot retained", sub.State)
	}
	if err := gate.Release(sub); err == nil {
		t.Fatal("released a non-terminal submission")
	}
}

func TestSubmitNotSubmittedReleasesSlot(t *testing.T) {
	cfg := enabledConfig()
	gate := &Gate{}
	transport := &FakeTransport{Outcome: Outcome{Kind: OutcomeNotSubmitted}}
	sub := NewSubmission(validEnvelope())
	if err := Submit(context.Background(), cfg, gate, transport, sub); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if sub.State != StateFailedNotSubmitted || gate.Active() != nil {
		t.Fatalf("state = %s, want failed_not_submitted with slot released", sub.State)
	}
}

func TestEvidenceAttributionMustBeWorkerIdentity(t *testing.T) {
	cfg := enabledConfig()
	evidence := validEvidence()
	evidence.AuthorLogin = "wangyu0426"
	if err := ValidateEvidence(cfg, validEnvelope(), evidence); err == nil {
		t.Fatal("evidence authored by the operator completed a remote submission")
	}
}
