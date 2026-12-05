package cli

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReviewExternalCLI_AdmitDryRunStatusTriggerAndErrors(t *testing.T) {
	cfg := setReviewEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/external-reviews/admit":
			var in admitExternalPRRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&in)
			_ = json.NewEncoder(w).Encode(admitExternalPRResponseDTO{
				DryRun:  in.DryRun,
				Created: !in.DryRun,
				Admission: externalPRAdmissionDTO{
					ID:              "extrev-1",
					ProjectID:       in.ProjectID,
					Repo:            in.Repo,
					PRNumber:        in.PRNumber,
					PRURL:           "https://github.com/" + in.Repo + "/pull/10",
					ExpectedHeadSHA: in.ExpectedHeadSHA,
					AllowedActor:    in.AllowedActor,
					LiveAuthor:      in.AllowedActor,
					LinkedIssue:     in.LinkedIssue,
				},
				Status: externalAdmissionStatusDTO{
					EffectiveState: "ready",
					ReadyForReview: true,
				},
				Route: externalPlannedRouteDTO{
					Harness:        "codex",
					Model:          "codex-luna-max",
					QuotaAvailable: true,
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/internal/external-reviews/extrev-1":
			_ = json.NewEncoder(w).Encode(externalReviewStatusResponseDTO{
				Status: externalAdmissionStatusDTO{
					Admission: externalPRAdmissionDTO{
						ID:           "extrev-1",
						PRURL:        "https://github.com/wangyu0426/ao-eval-lab/pull/10",
						AllowedActor: "wangyu0426",
						LiveAuthor:   "wangyu0426",
						LinkedIssue:  "wangyu0426/ao-eval-lab#10",
					},
					EffectiveState: "changes_requested",
					LatestRun: &externalPRReviewRunDTO{
						ID:                "extrun-1",
						Status:            "complete",
						Verdict:           "changes_requested",
						GithubReviewState: "DEGRADED",
						GithubReviewError: "transient github outage",
						HandoffStatus:     "operator_pending",
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/internal/external-reviews/extrev-1/trigger":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"kind":    "conflict",
				"code":    "EXTERNAL_PR_DRAFT",
				"message": "pull request is a draft and not ready for review",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	// Missing required flags -> usageError (exit 2)
	_, _, err := executeCLI(t, aliveDeps(), "review", "external", "admit", "--project", "eval-lab")
	var ue usageError
	if err == nil || !errors.As(err, &ue) {
		t.Fatalf("missing flags err = %v, want usageError", err)
	}

	// Manual re-review without --reason -> usageError
	_, _, err = executeCLI(t, aliveDeps(), "review", "external", "trigger", "extrev-1", "--rereview")
	if err == nil || !errors.As(err, &ue) {
		t.Fatalf("rereview without reason err = %v, want usageError", err)
	}

	// Dry-run admit happy path
	out, errOut, err := executeCLI(t, aliveDeps(),
		"review", "external", "admit",
		"--project", "eval-lab",
		"--repo", "wangyu0426/ao-eval-lab",
		"--pr", "10",
		"--base-sha", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"--head-sha", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"--issue", "#10",
		"--actor", "wangyu0426",
		"--dry-run",
	)
	if err != nil {
		t.Fatalf("admit --dry-run failed: %v (stderr=%s)", err, errOut)
	}
	if !strings.Contains(out, "DRY-RUN OK") || !strings.Contains(out, "codex") {
		t.Fatalf("unexpected dry-run output: %s", out)
	}

	// Status exposes degraded publication and operator handoff
	out, errOut, err = executeCLI(t, aliveDeps(), "review", "external", "status", "extrev-1", "--refresh")
	if err != nil {
		t.Fatalf("status failed: %v (stderr=%s)", err, errOut)
	}
	if !strings.Contains(out, "DEGRADED") || !strings.Contains(out, "operator_pending") {
		t.Fatalf("unexpected status output: %s", out)
	}

	// Daemon conflict envelope surfaces actionable error
	_, _, err = executeCLI(t, aliveDeps(), "review", "external", "trigger", "extrev-1")
	if err == nil || !strings.Contains(err.Error(), "draft") {
		t.Fatalf("trigger draft err = %v, want draft error", err)
	}
}
