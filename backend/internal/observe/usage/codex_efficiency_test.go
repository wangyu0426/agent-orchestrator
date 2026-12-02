package usage

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	usagesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/usage"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

const codexEfficiencyWorkerID = "11111111-1111-4111-8111-111111111111"
const codexEfficiencyReviewerID = "22222222-2222-4222-8222-222222222222"

func TestCodexEfficiencyRolloutReplayAndAttribution(t *testing.T) {
	ctx := t.Context()
	data := t.TempDir()
	store, worker := seedUsageTestSession(t, data, "comparison", domain.HarnessCodex, domain.ActivityIdle, "", time.Now())
	native := codexEfficiencyWorkerID
	addBinding := func(store *sqlite.Store, session domain.SessionID, id string) {
		t.Helper()
		_, err := store.UpsertUsageBinding(ctx, domain.UsageBindingRecord{
			SessionID: session, Harness: domain.HarnessCodex, NativeRootID: id,
			State: domain.UsageBindingActive, UpdatedAt: time.Now(),
		})
		mustNoError(t, err)
	}
	addBinding(store, worker.ID, native)
	now := time.Now().UTC()
	const prURL = "https://github.com/example/comparison/pull/1"
	mustNoError(t, store.WriteSCMObservation(ctx, domain.PullRequest{
		URL: prURL, SessionID: worker.ID, HeadSHA: "head-b", Merged: true, CI: domain.CIPassing,
		ObservedAt: now,
	}, nil, nil, nil, nil, ports.ReviewWritePreserve))
	mustNoError(t, store.UpsertReview(ctx, domain.Review{
		ID: "review", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerCodex,
		PRURL: prURL, ProviderConversationID: codexEfficiencyReviewerID, InterfaceMode: domain.ReviewerInterfaceChat,
		CreatedAt: now, UpdatedAt: now,
	}))
	conversation, err := store.CreateReviewConversation(ctx, "review-conversation", "review", worker.ProjectID, worker.ID, now)
	mustNoError(t, err)
	claimed, err := store.ClaimReviewChatController(ctx, "review", codexEfficiencyReviewerID, "review-generation", now)
	mustNoError(t, err)
	if !claimed {
		t.Fatal("review Chat controller was not claimed")
	}
	mustNoError(t, store.InsertReviewRun(ctx, domain.ReviewRun{
		ID: "first-pass", ReviewID: "review", SessionID: worker.ID, Harness: domain.ReviewerCodex,
		PRURL: prURL, TargetSHA: "head-a", BatchID: "original", Status: domain.ReviewRunComplete,
		Verdict: domain.VerdictChangesRequested, CreatedAt: now,
	}))
	mustNoError(t, store.InsertReviewRun(ctx, domain.ReviewRun{
		ID: "retry-pass", ReviewID: "review", SessionID: worker.ID, Harness: domain.ReviewerCodex,
		PRURL: prURL, TargetSHA: "head-b", BatchID: "retry", Status: domain.ReviewRunComplete,
		Verdict: domain.VerdictApproved, CreatedAt: now.Add(time.Second),
	}))
	created, err := store.AppendReviewUserMessage(ctx, conversation.ID, worker.ID, "review", "review-generation",
		domain.ConversationMessage{ID: "review-message", ClientMessageID: "review-batch:original", Origin: domain.MessageOriginDaemon},
		"review-turn", now)
	mustNoError(t, err)
	if !created {
		t.Fatal("review prompt was not recorded")
	}
	mustNoError(t, store.BindTurnToProvider(ctx, "review-turn", "turn-a", now))
	homes := []string{t.TempDir(), t.TempDir()}
	for _, home := range homes {
		mustNoError(t, os.Mkdir(filepath.Join(home, "sessions"), 0o700))
		mustNoError(t, os.Mkdir(filepath.Join(home, "archived_sessions"), 0o700))
	}
	workerLog := filepath.Join(homes[0], "sessions", "rollout-"+native+".jsonl")
	reviewLog := filepath.Join(homes[1], "sessions", "rollout-"+codexEfficiencyReviewerID+".jsonl")
	fixture, err := os.ReadFile(filepath.Join("testdata", "codex-efficiency.jsonl"))
	mustNoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(fixture)), "\n")
	first := strings.Join(lines[:4], "\n")
	mustNoError(t, os.WriteFile(workerLog, []byte(first), 0o600))
	mustNoError(t, os.WriteFile(reviewLog, []byte(strings.Replace(first, native, codexEfficiencyReviewerID, 1)+"\n"), 0o600))
	collector := NewCodexEfficiencyCollector(store, homes)
	mustNoError(t, collector.Poll(ctx))
	since := parseUsageTimestamp("2026-12-01T00:00:00Z")
	until := since.Add(24 * time.Hour)
	fetch := func(store *sqlite.Store) domain.CodexEfficiencyReport {
		t.Helper()
		report, err := usagesvc.NewCodexEfficiencyReader(store).Efficiency(ctx, since, until, "")
		mustNoError(t, err)
		return report
	}
	report := fetch(store)
	if len(report.Attempts) != 2 || report.Attempts[0].Usage[0].Events != 0 || report.Attempts[1].Usage[0].Events != 1 {
		t.Fatalf("incomplete line must wait for the next poll: %+v", report.Attempts)
	}

	mustNoError(t, os.WriteFile(workerLog, fixture, 0o600))
	mustNoError(t, collector.Poll(ctx))
	report = fetch(store)
	var workerGroups []domain.CodexEfficiencyGroup
	for _, group := range report.Groups {
		if group.Role == "worker" {
			workerGroups = append(workerGroups, group)
		}
	}
	if len(workerGroups) != 3 {
		t.Fatalf("worker groups = %+v", workerGroups)
	}
	want := map[string]struct {
		effort                        string
		input, cached, output, reason int64
		duration, events              int64
	}{
		"gpt-6-luna":    {"max", 140, 70, 35, 12, 4000, 3},
		"gpt-6.1-terra": {"medium", 10, 5, 3, 1, 2000, 1},
		"gpt-6.2-sol":   {"low", 10, -1, 4, -1, -1, 1},
	}
	for _, g := range workerGroups {
		w := want[g.Model]
		if g.Effort != w.effort || g.Events != w.events || g.Attempts != 1 || g.CompletedTurns != 1 {
			t.Fatalf("group=%+v want=%+v", g, w)
		}
		assertCodexEfficiencyCounter(t, g.Input, w.input)
		assertCodexEfficiencyCounter(t, g.Cached, w.cached)
		assertCodexEfficiencyCounter(t, g.Output, w.output)
		assertCodexEfficiencyCounter(t, g.Reasoning, w.reason)
		assertCodexEfficiencyCounter(t, g.Duration, w.duration)
		assertCodexEfficiencyCounter(t, g.Total, w.input+w.output)
		if g.Model == "gpt-6.2-sol" && (g.PartialAttempts != 1 || g.MissingCached != 1 || g.MissingReasoning != 1) {
			t.Fatalf("missing observations = %+v", g)
		}
	}
	reviewer := report.Attempts[1]
	if reviewer.Attribution != "verified" || reviewer.Role != "reviewer" || reviewer.ReviewID != "review" || !reflect.DeepEqual(reviewer.ReviewRuns, []string{"first-pass"}) {
		t.Fatalf("reviewer attribution = %+v", reviewer)
	}
	if len(report.Outcomes) != 1 || len(report.Outcomes[0].PRs) != 1 {
		t.Fatalf("session outcomes = %+v", report.Outcomes)
	}
	pr := report.Outcomes[0].PRs[0]
	if !pr.Merged || pr.CI != string(domain.CIPassing) || pr.HeadSHA != "head-b" ||
		len(pr.Reviews) != 2 || !pr.Reviews[0].FirstPass || pr.Reviews[1].FirstPass ||
		pr.Reviews[0].TargetSHA != "head-a" || pr.Reviews[1].Verdict != string(domain.VerdictApproved) {
		t.Fatalf("first review, retry, and delivery outcomes = %+v", pr)
	}
	snapshots, err := store.ListCodexQuotaSnapshots(ctx, since, until)
	mustNoError(t, err)
	if len(snapshots) != 2 || snapshots[0].At != snapshots[1].At {
		t.Fatalf("same account observation from overlapping rollouts = %+v", snapshots)
	}

	// Move the original into the archive and replay a copy with a new inode.
	mustNoError(t, os.Rename(workerLog, filepath.Join(homes[0], "archived_sessions", filepath.Base(workerLog))))
	mustNoError(t, os.WriteFile(workerLog, fixture, 0o600))
	mustNoError(t, store.Close())
	store, err = sqlite.Open(data)
	mustNoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	collector = NewCodexEfficiencyCollector(store, homes)
	mustNoError(t, collector.Poll(ctx))
	if replayed := fetch(store); !reflect.DeepEqual(report, replayed) {
		t.Fatalf("report changed during restart/replay: %+v", replayed)
	}

	// A truncated replacement can contain a later cumulative-only reading.
	// Carry the last durable counters across files to collect only its increment.
	suffix := lines[0] + "\n" + strings.Replace(lines[13], "02:00:09.001", "02:00:20.001", 1) + "\n" +
		`{"timestamp":"2026-12-01T02:00:21Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":165,"output_tokens":44,"total_tokens":209}}}}` + "\n"
	mustNoError(t, os.WriteFile(workerLog, []byte(suffix), 0o600))
	mustNoError(t, collector.Poll(ctx))
	after := fetch(store)
	for _, g := range after.Groups {
		if g.Role == "worker" && g.Model == "gpt-6.2-sol" {
			assertCodexEfficiencyCounter(t, g.Total, 21)
		}
	}
	conflict, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: worker.ProjectID, Harness: domain.HarnessCodex, Kind: domain.KindWorker})
	mustNoError(t, err)
	addBinding(store, conflict.ID, native)
	for _, a := range fetch(store).Attempts {
		if a.NativeID == native && (a.Attribution != "ambiguous" || a.SessionID != "" || a.ProjectID != "") {
			t.Fatalf("ambiguous ownership was attributed: %+v", a)
		}
	}
}

func TestCodexEfficiencyWaitsForIncompleteOlderSegment(t *testing.T) {
	ctx := t.Context()
	since := parseUsageTimestamp("2026-12-01T00:00:00Z")
	store, _ := seedUsageTestSession(t, t.TempDir(), "segments", domain.HarnessCodex, domain.ActivityIdle, codexEfficiencyWorkerID, since)
	home := t.TempDir()
	sessions := filepath.Join(home, "sessions")
	mustNoError(t, os.Mkdir(sessions, 0o700))
	older := filepath.Join(sessions, "rollout-2026-12-01T02-00-00-"+codexEfficiencyWorkerID+".jsonl")
	later := filepath.Join(sessions, "rollout-2026-12-01T02-00-06-"+codexEfficiencyWorkerID+".jsonl")

	fixture, err := os.ReadFile(filepath.Join("testdata", "codex-efficiency.jsonl"))
	mustNoError(t, err)
	lines := strings.Split(string(fixture), "\n")
	last := lines[5] // The last-only 15-token increment in the older segment.
	cut := len(last) - 10
	mustNoError(t, os.WriteFile(older, []byte(strings.Join(lines[:4], "\n")+"\n"+last[:cut]), 0o600))
	mustNoError(t, os.WriteFile(later, []byte(lines[0]+"\n"+strings.Join(lines[8:12], "\n")+"\n"), 0o600))

	collector := NewCodexEfficiencyCollector(store, []string{home})
	reader := usagesvc.NewCodexEfficiencyReader(store)
	poll := func() domain.CodexEfficiencyReport {
		t.Helper()
		mustNoError(t, collector.Poll(ctx))
		report, err := reader.Efficiency(ctx, since, since.Add(24*time.Hour), "")
		mustNoError(t, err)
		return report
	}

	// The first poll advances to the partial line. The second makes no progress.
	for i := range 2 {
		report := poll()
		if len(report.Groups) != 1 || report.Groups[0].Events != 1 {
			t.Fatalf("poll %d collected the later segment before the older record was complete: %+v", i+1, report.Groups)
		}
		assertCodexEfficiencyCounter(t, report.Groups[0].Total, 120)
	}

	appendJSONLRecord(t, older, []byte(last[cut:]))
	report := poll()
	if len(report.Groups) != 2 {
		t.Fatalf("expected usage from both segments after completing the record: %+v", report.Groups)
	}
	want := map[string]int64{"gpt-6-luna": 135, "gpt-6.1-terra": 53}
	for _, group := range report.Groups {
		assertCodexEfficiencyCounter(t, group.Total, want[group.Model])
	}
	if replay := poll(); !reflect.DeepEqual(replay, report) {
		t.Fatalf("repeated poll changed segment totals: %+v", replay.Groups)
	}
}

func assertCodexEfficiencyCounter(t *testing.T, got *int64, want int64) {
	t.Helper()
	if want < 0 && got == nil {
		return
	}
	if got == nil {
		t.Fatalf("got missing counter, want %d", want)
	}
	if *got != want {
		t.Fatalf("got %d, want %d", *got, want)
	}
}

func TestCodexEfficiencyReroutePreservesTurnEffort(t *testing.T) {
	for _, tc := range []struct {
		name, rerouteEffort, wantEffort string
	}{
		{name: "effort omitted", wantEffort: "max"},
		{name: "effort reported", rerouteEffort: `,"effort":"medium"`, wantEffort: "medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := codexEfficiencyCursor{NativeID: codexEfficiencyWorkerID}
			var batch codexEfficiencyBatch
			for _, line := range []string{
				`{"timestamp":"2026-12-02T00:00:01Z","type":"turn_context","payload":{"turn_id":"turn-a","model":"gpt-6-luna","effort":"max"}}`,
				`{"timestamp":"2026-12-02T00:00:02Z","type":"event_msg","payload":{"type":"model_reroute","from_model":"gpt-6-luna","to_model":"gpt-6.2-sol"` + tc.rerouteEffort + `}}`,
				`{"timestamp":"2026-12-02T00:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10,"output_tokens":2}}}}`,
			} {
				parseCodexEfficiencyRecord(&state, jsonlRecord{Data: []byte(line)}, &batch)
			}
			if len(batch.events) != 2 {
				t.Fatalf("expected configuration and usage events, got %+v", batch.events)
			}
			usage := batch.events[1]
			if usage.Kind != "usage" || usage.TurnID != "turn-a" || usage.Model != "gpt-6.2-sol" || usage.Effort != tc.wantEffort {
				t.Fatalf("rerouted usage = %+v, want gpt-6.2-sol/%s for turn-a", usage, tc.wantEffort)
			}
		})
	}
}

func TestCodexEfficiencyCounterResetAndUnattributedConfig(t *testing.T) {
	var state codexEfficiencyCursor
	state.NativeID = codexEfficiencyWorkerID
	var batch codexEfficiencyBatch
	for _, line := range []string{
		`{"timestamp":"2026-12-01T02:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":15,"output_tokens":5}}}}`,
		`{"timestamp":"2026-12-01T02:00:02Z","type":"turn_context","payload":{"turn_id":"turn","model":"known"}}`,
		`{"timestamp":"2026-12-01T02:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":5,"output_tokens":1},"last_token_usage":{"input_tokens":5,"output_tokens":1}}}}`,
		`{"timestamp":"2026-12-01T02:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":0,"output_tokens":0,"total_tokens":300},"model_context_window":300}}}`,
		`{"timestamp":"2026-12-01T02:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":4,"output_tokens":2}}}}`,
	} {
		parseCodexEfficiencyRecord(&state, jsonlRecord{Data: []byte(line)}, &batch)
	}
	if len(batch.events) != 5 || batch.events[0].Model != "" || batch.events[2].Kind != "gap" {
		t.Fatalf("unexpected events: %+v", batch.events)
	}
	assertCodexEfficiencyCounter(t, batch.events[0].Input, 15)
	assertCodexEfficiencyCounter(t, batch.events[3].Input, 5)
	assertCodexEfficiencyCounter(t, batch.events[4].Input, 4)
	if batch.events[4].Model != "known" || batch.events[4].Effort != "" {
		t.Fatalf("missing effort was defaulted: %+v", batch.events[4])
	}
}
