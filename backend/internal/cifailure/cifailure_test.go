package cifailure

import (
	"testing"
	"time"
)

func steps(pairs ...string) []Step {
	var out []Step
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, Step{Name: pairs[i], Status: "completed", Conclusion: pairs[i+1], Started: pairs[i+1] != "skipped"})
	}
	return out
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		ev   Evidence
		want Class
	}{
		{"111-style cancellation with runner error, no user step executed", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "cancelled",
			Steps:       steps("Set up job", "cancelled", "Run tests", "skipped", "Complete job", "skipped"),
			Annotations: []string{"The hosted runner encountered an error"}}, ClassInfra},
		{"cancelled before any step with no runner evidence may be manual", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "cancelled",
			Steps: steps("Set up job", "cancelled", "Run tests", "skipped")}, ClassUnknown},
		{"cancelled with zero steps and no evidence", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "cancelled"}, ClassUnknown},
		{"test assertion failure", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "failure",
			Steps: steps("Set up job", "success", "Run tests", "failure", "Complete job", "success")}, ClassCode},
		{"timeout during test execution", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "timed_out",
			Steps: steps("Set up job", "success", "Run tests", "cancelled")}, ClassCode},
		{"timeout before any step ran, no runner evidence", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "timed_out",
			Steps: steps("Set up job", "skipped")}, ClassUnknown},
		{"superseded by concurrency", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "cancelled",
			Annotations: []string{"Canceling since a higher priority waiting request for 'ci-1' exists"}}, ClassSuperseded},
		{"runner shutdown annotation", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "failure",
			Steps: steps("Set up job", "success", "Build", "cancelled"), Annotations: []string{"The runner has received a shutdown signal."}}, ClassInfra},
		{"runner annotation never hides a failed step", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "failure",
			Steps: steps("Build", "failure"), Annotations: []string{"The runner has received a shutdown signal."}}, ClassCode},
		{"cancelled after steps ran is unknown", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "cancelled",
			Steps: steps("Set up job", "success", "Run tests", "success", "Deploy", "cancelled")}, ClassUnknown},
		{"missing logs/permission", Evidence{Fetched: false, Denied: true}, ClassUnknown},
		{"job still running", Evidence{Fetched: true, JobStatus: "in_progress"}, ClassUnknown},
		{"failure with no steps", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "failure"}, ClassUnknown},
		{"setup failure without runner error", Evidence{Fetched: true, JobStatus: "completed", JobConclusion: "failure",
			Steps: steps("Set up job", "failure")}, ClassUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.ev); got.Class != tc.want {
				t.Fatalf("class = %s (%s), want %s", got.Class, got.Reason, tc.want)
			}
		})
	}
}

func TestReserveBudgetBackoffAndIdempotency(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	key := Incident{PRURL: "pr", HeadSHA: "h", CheckName: "go"}
	p := DefaultPolicy

	act, inc := Reserve(p, nil, key, "100", "r", true, now)
	if act != ActionRerun || inc.Attempts != 1 {
		t.Fatalf("first: %s %d", act, inc.Attempts)
	}
	// Duplicate event for the same job: never a second rerun.
	if act, inc2 := Reserve(p, &inc, key, "100", "r", true, now.Add(time.Second)); act != ActionWait || inc2.Attempts != 1 {
		t.Fatalf("duplicate: %s %d", act, inc2.Attempts)
	}
	// New job failing again inside the backoff window: wait.
	if act, _ := Reserve(p, &inc, key, "101", "r", true, now.Add(time.Minute)); act != ActionWait {
		t.Fatalf("backoff: %s", act)
	}
	act, inc = Reserve(p, &inc, key, "101", "r", true, now.Add(3*time.Minute))
	if act != ActionRerun || inc.Attempts != 2 {
		t.Fatalf("second: %s %d", act, inc.Attempts)
	}
	// Budget exhausted: blocked, no more reruns, even much later.
	act, inc = Reserve(p, &inc, key, "102", "r", true, now.Add(time.Hour))
	if act != ActionBlock || inc.State != StateBlocked || inc.Attempts != 2 {
		t.Fatalf("exhausted: %s %+v", act, inc)
	}
}

func TestReserveUnsupportedAndStale(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	key := Incident{PRURL: "pr", HeadSHA: "h", CheckName: "go"}
	if act, inc := Reserve(DefaultPolicy, nil, key, "1", "r", false, now); act != ActionBlock || inc.Attempts != 0 {
		t.Fatalf("unsupported: %s %+v", act, inc)
	}
	_, inc := Reserve(DefaultPolicy, nil, key, "1", "r", true, now)
	if act, _ := Reserve(DefaultPolicy, &inc, key, "1", "r", true, now.Add(time.Hour)); act != ActionBlock {
		t.Fatalf("stale rerun should escalate, got %s", act)
	}
}

func TestReserveKeepsKnownDenialBlocked(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	key := Incident{PRURL: "pr", HeadSHA: "h", CheckName: "go"}
	_, inc := Reserve(DefaultPolicy, nil, key, "1", "r", true, now)
	inc.State, inc.Reason = StateBlocked, "rerun denied"
	act, got := Reserve(DefaultPolicy, &inc, key, "1", "r", true, now.Add(time.Minute))
	if act != ActionBlock || got.State != StateBlocked || got.Reason != "rerun denied" {
		t.Fatalf("denial lost: %s %+v", act, got)
	}
}
