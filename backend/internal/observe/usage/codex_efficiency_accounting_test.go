package usage

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	usagesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/usage"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

func TestCodexEfficiencyDeliveryUsesWholeIssueLifecycle(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	store, _ := seedUsageTestSession(t, t.TempDir(), "delivery", domain.HarnessCodex, domain.ActivityIdle, "", now)

	cases := []struct {
		name, want, retryModel string
		retryAfterWindow       bool
		gap, missingRollout    bool
		missingTurn, ambiguous bool
		unsupported            bool
	}{
		{name: "work before window", want: "mixed", retryModel: "gpt-6-luna"},
		{name: "retry after window", want: "mixed", retryModel: "gpt-6-luna", retryAfterWindow: true},
		{name: "gap before window", want: "partial", gap: true},
		{name: "missing retry rollout", want: "partial", missingRollout: true},
		{name: "known retry turn absent from rollout", want: "partial", missingTurn: true},
		{name: "conflicting native owner", want: "ambiguous", ambiguous: true},
		{name: "unsupported retry harness", want: "unsupported", unsupported: true},
		{name: "unknown retry configuration", want: "unknown", retryModel: "unknown"},
		{name: "single configuration across two workers", want: "verified"},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issue := domain.IssueID(fmt.Sprintf("github:example/delivery#%d", i+1))
			windowStart := now.Add(time.Duration(i) * 24 * time.Hour)
			windowEnd := windowStart.Add(time.Hour)
			native := fmt.Sprintf("a1111111-1111-4111-8111-%012d", i+1)
			retry := fmt.Sprintf("b1111111-1111-4111-8111-%012d", i+1)
			if tc.ambiguous {
				retry = native
			}
			harness := domain.HarnessCodex
			if tc.unsupported {
				harness = domain.HarnessClaudeCode
			}
			newWorker := func(harness domain.AgentHarness, thread string, at time.Time) domain.SessionRecord {
				t.Helper()
				s, err := store.CreateSession(ctx, domain.SessionRecord{
					ProjectID: "delivery", IssueID: issue, Kind: domain.KindWorker, Harness: harness,
					Metadata:  domain.SessionMetadata{AgentSessionID: thread},
					Activity:  domain.Activity{State: domain.ActivityIdle, LastActivityAt: at},
					CreatedAt: at, UpdatedAt: at,
				})
				mustNoError(t, err)
				return s
			}
			worker := newWorker(domain.HarnessCodex, native, windowStart)
			retryAt := windowStart.Add(-2 * time.Hour)
			if tc.retryAfterWindow {
				retryAt = windowEnd.Add(time.Hour)
			}
			retryWorker := newWorker(harness, retry, retryAt)
			mustNoError(t, store.WritePR(ctx, domain.PullRequest{
				URL:       fmt.Sprintf("https://github.com/example/delivery/pull/%d", i+1),
				SessionID: retryWorker.ID, Merged: true, UpdatedAt: windowEnd.Add(3 * time.Hour),
			}, nil, nil))

			writeTurn := func(thread, turn, model string, at time.Time, gap bool) {
				t.Helper()
				var events []domain.CodexEfficiencyEvent
				for offset, kind := range []string{"started", "configured", "usage", "completed"} {
					event := domain.CodexEfficiencyEvent{
						Key: thread + ":" + turn + ":" + kind, NativeID: thread, TurnID: turn,
						At: at.Add(time.Duration(offset) * time.Second), Kind: kind,
					}
					if kind != "started" {
						event.Model, event.Effort = model, "medium"
					}
					if kind == "usage" {
						input, cached, output, reasoning := int64(10), int64(3), int64(2), int64(1)
						event.Input, event.Cached, event.Output, event.Reasoning = &input, &cached, &output, &reasoning
					}
					events = append(events, event)
				}
				if gap {
					events = append(events, domain.CodexEfficiencyEvent{
						Key: thread + ":gap", NativeID: thread, TurnID: turn, At: at.Add(time.Second), Kind: "gap",
					})
				}
				mustNoError(t, store.ApplyCodexEfficiencyChunk(ctx, thread, "{}", thread, "{}", events, nil))
			}
			writeTurn(native, "window-turn", "gpt-6.2-sol", windowStart.Add(time.Minute), false)
			if !tc.missingRollout && !tc.ambiguous && !tc.unsupported {
				model := tc.retryModel
				if model == "" {
					model = "gpt-6.2-sol"
				}
				writeTurn(retry, "retry-turn", model, retryAt, tc.gap)
			}
			if tc.missingTurn {
				mustNoError(t, store.RecordCompletedTerminalTurn(ctx, domain.TerminalTurn{
					SessionID: retryWorker.ID, Harness: domain.HarnessCodex, NativeSessionID: retry,
					ProviderTurnID: "missing-turn", UserRequest: "Retry task", RequestedAt: retryAt.Add(time.Minute),
				}, "done", retryAt.Add(2*time.Minute)))
			}

			project := domain.ProjectID("delivery")
			if tc.ambiguous {
				project = ""
			}
			report, err := usagesvc.NewCodexEfficiencyReader(store).Efficiency(ctx, windowStart, windowEnd, project)
			mustNoError(t, err)
			if len(report.Deliveries) != 1 || report.Deliveries[0].IssueID != string(issue) ||
				report.Deliveries[0].Attribution != tc.want {
				t.Fatalf("delivery = %+v, want %s for %s", report.Deliveries, tc.want, issue)
			}
			if len(report.Groups) != 1 || len(report.Attempts) != 1 || report.Groups[0].Model != "gpt-6.2-sol" {
				t.Fatalf("window observations included lifecycle data: groups=%+v attempts=%+v", report.Groups, report.Attempts)
			}
			assertCodexEfficiencyCounter(t, report.Groups[0].Total, 12)
			wantTasks := int64(0)
			if tc.want == "verified" {
				wantTasks = 1
			} else if report.Deliveries[0].Model != "" || report.Deliveries[0].Effort != "" {
				t.Fatalf("unverified delivery carries a single model or effort: %+v", report.Deliveries[0])
			}
			if report.Groups[0].CompletedTasks != wantTasks {
				t.Fatalf("completed tasks = %d, want %d", report.Groups[0].CompletedTasks, wantTasks)
			}
			if !tc.ambiguous && report.Attempts[0].SessionID != worker.ID {
				t.Fatalf("window owner changed: %+v", report.Attempts[0])
			}
		})
	}
}

func TestCodexEfficiencyBaselineConfidenceSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		verified   bool
		wantPrefix int64
		wantTotal  int64
		wantGaps   int64
	}{
		{name: "retained suffix", wantPrefix: 12, wantTotal: 20, wantGaps: 2},
		{name: "established cumulative origin", verified: true, wantPrefix: 132, wantTotal: 140},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := t.TempDir()
			now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
			store, _ := seedUsageTestSession(t, data, "baseline", domain.HarnessCodex, domain.ActivityIdle, codexEfficiencyWorkerID, now)
			home := t.TempDir()
			sessions := filepath.Join(home, "sessions")
			archive := filepath.Join(home, "archived_sessions")
			mustNoError(t, os.Mkdir(sessions, 0o700))
			mustNoError(t, os.Mkdir(archive, 0o700))
			name := "rollout-" + codexEfficiencyWorkerID + ".jsonl"
			path := filepath.Join(sessions, name)
			prefix := `{"timestamp":"2026-12-02T00:00:00Z","type":"session_meta","payload":{"id":"` + codexEfficiencyWorkerID + `"}}` + "\n" +
				`{"timestamp":"2026-12-02T00:00:01Z","type":"turn_context","payload":{"turn_id":"turn","model":"gpt-6.2-sol","effort":"low"}}` + "\n"
			if tc.verified {
				prefix += `{"timestamp":"2026-12-02T00:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":20}}}}` + "\n"
			}
			prefix += `{"timestamp":"2026-12-02T00:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":2}}}}` + "\n"
			mustNoError(t, os.WriteFile(path, []byte(prefix), 0o600))
			ctx := t.Context()
			mustNoError(t, NewCodexEfficiencyCollector(store, []string{home}).Poll(ctx))
			readReport := func() domain.CodexEfficiencyReport {
				t.Helper()
				r, err := usagesvc.NewCodexEfficiencyReader(store).Efficiency(ctx, now, now.Add(time.Hour), "")
				mustNoError(t, err)
				if len(r.Groups) != 1 || len(r.Attempts) != 1 {
					t.Fatalf("unexpected usage report: %+v", r)
				}
				return r
			}
			assertCodexEfficiencyCounter(t, readReport().Groups[0].Total, tc.wantPrefix)

			mustNoError(t, store.Close())
			reopened, err := sqlite.Open(data)
			mustNoError(t, err)
			store = reopened
			t.Cleanup(func() { _ = reopened.Close() })
			full := prefix +
				`{"timestamp":"2026-12-02T00:00:04Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":110,"output_tokens":22}}}}` + "\n" +
				`{"timestamp":"2026-12-02T00:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":115,"output_tokens":25}}}}` + "\n"
			mustNoError(t, os.WriteFile(path, []byte(full), 0o600))
			collector := NewCodexEfficiencyCollector(store, []string{home})
			mustNoError(t, collector.Poll(ctx))
			report := readReport()
			assertCodexEfficiencyCounter(t, report.Groups[0].Total, tc.wantTotal)
			if report.Attempts[0].Gaps != tc.wantGaps {
				t.Fatalf("collection gaps = %d, want %d", report.Attempts[0].Gaps, tc.wantGaps)
			}
			mustNoError(t, os.WriteFile(filepath.Join(archive, name), []byte(full), 0o600))
			mustNoError(t, collector.Poll(ctx))
			if replayed := readReport(); !reflect.DeepEqual(replayed, report) {
				t.Fatalf("archive replay changed the report: %+v", replayed)
			}
		})
	}
}
