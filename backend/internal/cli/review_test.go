package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/daemonmeta"
)

// reviewCapture records the method/path/body of the request the CLI made.
type reviewCapture struct {
	method        string
	path          string
	rawQuery      string
	body          string
	authorization string
	caller        string
}

func reviewServer(t *testing.T, status int, respBody string) (*httptest.Server, *reviewCapture) {
	t.Helper()
	capture := &reviewCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]any{"service": daemonmeta.ServiceName, "pid": os.Getpid()})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/internal/") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			capture.method = r.Method
			capture.path = r.URL.Path
			capture.rawQuery = r.URL.RawQuery
			capture.body = string(body)
			capture.authorization = r.Header.Get("Authorization")
			capture.caller = r.Header.Get("X-AO-Caller-Session")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, respBody)
	}))
	t.Cleanup(srv.Close)
	return srv, capture
}

func aliveDeps() Deps { return Deps{ProcessAlive: func(int) bool { return true }} }

// setReviewEnv is setConfigEnv for review commands, which default to the
// calling AO session: it clears inherited session ids so the suite stays
// hermetic when it runs inside an AO worker or reviewer.
func setReviewEnv(t *testing.T) testConfig {
	t.Helper()
	cfg := setConfigEnv(t)
	t.Setenv("AO_SESSION_ID", "")
	t.Setenv("AO_REVIEW_SESSION_ID", "")
	t.Setenv("AO_SHELL_TERMINAL", "")
	t.Setenv("AO_AUTO_REVIEW_ROUND_OWNER_TOKEN", "")
	t.Setenv("AO_REVIEW_POLICY_OWNER_TOKEN", "")
	return cfg
}

func TestReviewSubmitReadsBodyFile(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"review":{"id":"run-1","verdict":"changes_requested"}}`)
	writeRunFileFor(t, cfg, srv)

	bodyFile := filepath.Join(t.TempDir(), "review.md")
	if err := os.WriteFile(bodyFile, []byte("please fix"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, errOut, err := executeCLI(t, aliveDeps(),
		"review", "submit", "mer-1", "--run", "run-1", "--verdict", "changes_requested", "--body", bodyFile)
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.method != http.MethodPost || capture.path != "/api/v1/sessions/mer-1/reviews/submit" {
		t.Fatalf("request = %s %s", capture.method, capture.path)
	}
	var req submitReviewRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if req.RunID != "run-1" || req.Verdict != "changes_requested" || req.Body != "please fix" {
		t.Fatalf("request = %+v", req)
	}
}

func TestReviewSubmitSingleAssessmentUsesTypedRequestAndPendingResponse(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"review":{"id":"run-1","status":"running"},"assessmentAccepted":true}`)
	writeRunFileFor(t, cfg, srv)
	assessment := filepath.Join(t.TempDir(), "assessment.json")
	if err := os.WriteFile(assessment, []byte(cliAssessmentJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	out, errOut, err := executeCLI(t, aliveDeps(), "review", "submit", "mer-1", "--run", "run-1", "--verdict", "approved", "--assessment", assessment)
	if err != nil {
		t.Fatalf("strict assessment submit: %v\nstderr=%s", err, errOut)
	}
	var req submitReviewRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if req.RunID != "run-1" || req.Assessment == nil || req.Assessment.RunID != "run-1" {
		t.Fatalf("request = %+v", req)
	}
	if strings.Contains(out, "recorded approved") || !strings.Contains(out, "qualification pending") {
		t.Fatalf("output presented reviewer proposal as a verdict: %q", out)
	}
}

func TestReviewSubmitSingleAssessmentReportsCommittedVerdictAndHold(t *testing.T) {
	for _, tc := range []struct {
		name, response, want string
	}{
		{name: "committed verdict", response: `{"review":{"id":"run-1","status":"complete","verdict":"approved","githubReviewState":"APPROVED"},"assessmentAccepted":true}`, want: "recorded approved strict assessment"},
		{name: "hold", response: `{"review":{"id":"run-1","status":"complete","githubReviewState":"NOT_POSTED"},"assessmentAccepted":true}`, want: "recorded strict assessment hold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setReviewEnv(t)
			srv, _ := reviewServer(t, http.StatusOK, tc.response)
			writeRunFileFor(t, cfg, srv)
			assessment := filepath.Join(t.TempDir(), "assessment.json")
			if err := os.WriteFile(assessment, []byte(cliAssessmentJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			out, errOut, err := executeCLI(t, aliveDeps(), "review", "submit", "mer-1", "--run", "run-1", "--verdict", "changes_requested", "--assessment", assessment)
			if err != nil {
				t.Fatalf("strict assessment submit: %v\nstderr=%s", err, errOut)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("output = %q, want %q", out, tc.want)
			}
		})
	}
}

func TestReviewSubmitBatchRoundTripsTypedAssessment(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"review":{"id":"run-1","status":"running"},"reviews":[{"id":"run-1","status":"running"}],"assessmentAccepted":true}`)
	writeRunFileFor(t, cfg, srv)
	deps := aliveDeps()
	deps.In = strings.NewReader(`{"reviews":[{"runId":"run-1","verdict":"approved","assessment":` + cliAssessmentJSON + `}]}`)
	out, errOut, err := executeCLI(t, deps, "review", "submit", "mer-1", "--reviews", "-")
	if err != nil {
		t.Fatalf("batch assessment submit: %v\nstderr=%s", err, errOut)
	}
	var req submitReviewRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if len(req.Reviews) != 1 || req.Reviews[0].Assessment == nil || req.Reviews[0].Assessment.RunID != "run-1" {
		t.Fatalf("request = %+v", req)
	}
	if !strings.Contains(out, "accepted strict assessment") || strings.Contains(out, "recorded approved") {
		t.Fatalf("output = %q", out)
	}
}

func TestReviewSubmitMixedBatchReportsPendingAssessmentsSeparately(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"review":{"id":"strict-run","status":"running"},"reviews":[{"id":"strict-run","status":"running"},{"id":"legacy-run","status":"complete","verdict":"approved"}],"assessmentAccepted":true}`)
	writeRunFileFor(t, cfg, srv)
	deps := aliveDeps()
	assessment := strings.Replace(cliAssessmentJSON, `"runId":"run-1"`, `"runId":"strict-run"`, 1)
	deps.In = strings.NewReader(`{"reviews":[{"runId":"strict-run","verdict":"changes_requested","assessment":` + assessment + `},{"runId":"legacy-run","verdict":"approved","githubReviewId":"gh-1"}]}`)
	out, errOut, err := executeCLI(t, deps, "review", "submit", "mer-1", "--reviews", "-")
	if err != nil {
		t.Fatalf("mixed assessment submit: %v\nstderr=%s", err, errOut)
	}
	var req submitReviewRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if len(req.Reviews) != 2 || req.Reviews[0].Assessment == nil || req.Reviews[0].Assessment.RunID != "strict-run" || req.Reviews[1].Assessment != nil || req.Reviews[1].GithubReviewID != "gh-1" {
		t.Fatalf("request = %+v", req)
	}
	if !strings.Contains(out, "recorded 2 review(s)") || !strings.Contains(out, "accepted strict assessment") || strings.Contains(out, "recorded approved") {
		t.Fatalf("output = %q", out)
	}
}

func TestReviewSubmitBatchReportsCommittedAssessmentVerdict(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, _ := reviewServer(t, http.StatusOK, `{"review":{"id":"run-1","status":"complete","verdict":"changes_requested","githubReviewState":"CHANGES_REQUESTED"},"reviews":[{"id":"run-1","status":"complete","verdict":"changes_requested","githubReviewState":"CHANGES_REQUESTED"}],"assessmentAccepted":true}`)
	writeRunFileFor(t, cfg, srv)
	deps := aliveDeps()
	deps.In = strings.NewReader(`{"reviews":[{"runId":"run-1","verdict":"approved","assessment":` + cliAssessmentJSON + `}]}`)
	out, errOut, err := executeCLI(t, deps, "review", "submit", "mer-1", "--reviews", "-")
	if err != nil {
		t.Fatalf("batch assessment submit: %v\nstderr=%s", err, errOut)
	}
	if !strings.Contains(out, "recorded changes_requested strict assessment") {
		t.Fatalf("output = %q, want committed assessment verdict", out)
	}
}

const cliAssessmentJSON = `{"version":1,"runId":"run-1","targetSha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","policy":{"ownerId":"owner","revision":"r1","sourceKind":"owner_config","sourceId":"settings","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"acceptance":[],"acceptanceDigest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","planDigest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","completion":"complete","consistency":"checked","coverage":[],"evidence":[],"prior":[],"findings":[]}`

func TestReviewSubmitNativeEventReportsVerifiedProviderState(t *testing.T) {
	cfg := setReviewEnv(t)
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	srv, capture := reviewServer(t, http.StatusOK, `{"review":{"id":"run-1","verdict":"changes_requested","githubReviewState":"CHANGES_REQUESTED","githubReviewAuthor":"reviewer-app[bot]","githubReviewCommitSha":"`+sha+`"}}`)
	writeRunFileFor(t, cfg, srv)

	deps := aliveDeps()
	deps.In = strings.NewReader("please fix")
	out, errOut, err := executeCLI(t, deps,
		"review", "submit", "mer-1", "--run", "run-1", "--verdict", "changes_requested", "--event", "REQUEST_CHANGES", "--body", "-")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	var req submitReviewRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if req.Event != "REQUEST_CHANGES" {
		t.Fatalf("event = %q, want REQUEST_CHANGES", req.Event)
	}
	if !strings.Contains(out, "verified GitHub state CHANGES_REQUESTED by reviewer-app[bot] on aaaaaaaa") {
		t.Fatalf("stdout does not show the verified provider state: %q", out)
	}
}

func TestReviewSubmitReadsBodyFromStdin(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"review":{"id":"run-1","verdict":"changes_requested"}}`)
	writeRunFileFor(t, cfg, srv)

	deps := aliveDeps()
	deps.In = strings.NewReader("please fix from stdin")
	_, errOut, err := executeCLI(t, deps,
		"review", "submit", "mer-1", "--run", "run-1", "--verdict", "changes_requested", "--body", "-")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	var req submitReviewRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if req.Body != "please fix from stdin" {
		t.Fatalf("body = %q, want the stdin contents", req.Body)
	}
}

func TestReviewSubmitAcceptsUnderscoreFlags(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"review":{"id":"run-1","verdict":"changes_requested"}}`)
	writeRunFileFor(t, cfg, srv)

	// Reviewer agents often spell --review-id as --review_id; both must work.
	_, errOut, err := executeCLI(t, aliveDeps(),
		"review", "submit", "mer-1", "--run", "run-1", "--verdict", "changes_requested", "--review_id", "98765")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	var req submitReviewRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if req.GithubReviewID != "98765" {
		t.Fatalf("githubReviewId = %q, want 98765", req.GithubReviewID)
	}
}

func TestReviewSubmitBatchReadsReviewsFromStdin(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"reviews":[{"id":"run-1","verdict":"changes_requested"},{"id":"run-2","verdict":"approved"}]}`)
	writeRunFileFor(t, cfg, srv)

	deps := aliveDeps()
	deps.In = strings.NewReader(`{"reviews":[{"runId":"run-1","verdict":"changes_requested","body":"fix auth","githubReviewId":"101"},{"runId":"run-2","verdict":"approved","body":"looks good"}]}`)
	out, errOut, err := executeCLI(t, deps, "review", "submit", "mer-1", "--reviews", "-")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if !strings.Contains(out, "recorded 2 review(s) for mer-1") {
		t.Fatalf("stdout = %q", out)
	}
	var req submitReviewRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(req.Reviews) != 2 || req.Reviews[0].RunID != "run-1" || req.Reviews[0].GithubReviewID != "101" || req.Reviews[1].Verdict != "approved" {
		t.Fatalf("request = %+v", req)
	}
	if req.RunID != "" || req.Verdict != "" {
		t.Fatalf("batch request should not also set legacy fields: %+v", req)
	}
}

func TestReviewSubmitBatchRetriesAcrossDaemonRestart(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"reviews":[{"id":"run-1","verdict":"changes_requested"}]}`)

	deps := aliveDeps()
	deps.In = strings.NewReader(`{"reviews":[{"runId":"run-1","verdict":"changes_requested","body":"fix auth","githubReviewId":"101"}]}`)
	retries := 0
	deps.Sleep = func(time.Duration) {
		retries++
		writeRunFileFor(t, cfg, srv)
	}

	out, errOut, err := executeCLI(t, deps, "review", "submit", "mer-1", "--reviews", "-")
	if err != nil {
		t.Fatalf("submit should survive a daemon restart: %v\nstderr=%s", err, errOut)
	}
	if retries != 1 {
		t.Fatalf("retry waits = %d, want 1", retries)
	}
	if !strings.Contains(out, "recorded 1 review(s) for mer-1") {
		t.Fatalf("stdout = %q", out)
	}
	var req submitReviewRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(req.Reviews) != 1 || req.Reviews[0].RunID != "run-1" || req.Reviews[0].Body != "fix auth" || req.Reviews[0].GithubReviewID != "101" {
		t.Fatalf("retried request = %+v", req)
	}
}

func TestReviewSubmitRetriesUncertainTransportFailureWithIdenticalPayload(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bodyErr error
	}{
		{name: "before response headers"},
		{name: "unexpected EOF in response body", bodyErr: io.ErrUnexpectedEOF},
		{name: "closed pipe in response body", bodyErr: io.ErrClosedPipe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setReviewEnv(t)
			srv, _ := reviewServer(t, http.StatusOK, `{}`)
			writeRunFileFor(t, cfg, srv)

			var bodies []string
			deps := aliveDeps()
			deps.In = strings.NewReader(`{"reviews":[{"runId":"run-1","verdict":"approved","githubReviewId":"101"}]}`)
			deps.Sleep = func(time.Duration) {}
			deps.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/api/v1/sessions/mer-1/reviews/submit" {
					return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody}, nil
				}
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				bodies = append(bodies, string(raw))
				if len(bodies) == 1 {
					// The daemon may have committed before the connection broke.
					// This also covers a successful status followed by a body read failure.
					if tc.bodyErr == nil {
						return nil, io.ErrUnexpectedEOF
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body: io.NopCloser(io.MultiReader(
							strings.NewReader(`{"reviews":[`), iotest.ErrReader(tc.bodyErr),
						)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"reviews":[{"id":"run-1","verdict":"approved"}]}`)),
				}, nil
			})}

			out, errOut, err := executeCLI(t, deps, "review", "submit", "mer-1", "--reviews", "-")
			if err != nil {
				t.Fatalf("retry uncertain result: %v\nstderr=%s", err, errOut)
			}
			if len(bodies) != 2 || bodies[0] != bodies[1] {
				t.Fatalf("request bodies = %#v, want two identical attempts", bodies)
			}
			if !strings.Contains(out, "recorded 1 review(s) for mer-1") {
				t.Fatalf("stdout = %q", out)
			}
		})
	}
}

func TestReviewSubmitDoesNotRetryInvalidJSONResponse(t *testing.T) {
	for _, body := range []string{
		`{"reviews":[}`,
		`{"reviews":"invalid type"}`,
		`{"reviews":[{"createdAt":"invalid timestamp"}]}`,
	} {
		t.Run(body, func(t *testing.T) {
			cfg := setReviewEnv(t)
			srv, _ := reviewServer(t, http.StatusOK, body)
			writeRunFileFor(t, cfg, srv)

			deps := aliveDeps()
			deps.Sleep = func(time.Duration) { t.Fatal("must not retry invalid response JSON") }
			_, _, err := executeCLI(t, deps, "review", "submit", "mer-1", "--run", "run-1", "--verdict", "approved")
			if err == nil || !strings.Contains(err.Error(), "decode response") {
				t.Fatalf("err = %v, want response decoding failure", err)
			}
		})
	}
}

func TestReviewRestartDoesNotRetryResponseBodyFailure(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, _ := reviewServer(t, http.StatusOK, `{}`)
	writeRunFileFor(t, cfg, srv)

	attempts := 0
	deps := aliveDeps()
	deps.Sleep = func(time.Duration) { t.Fatal("must not retry a review trigger") }
	deps.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/v1/sessions/mer-1/reviews/trigger" {
			return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody}, nil
		}
		attempts++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(io.MultiReader(strings.NewReader(`{"created":`), iotest.ErrReader(io.ErrUnexpectedEOF))),
		}, nil
	})}

	_, _, err := executeCLI(t, deps, "review", "restart", "mer-1")
	if !errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "decode response") {
		t.Fatalf("err = %v, want wrapped response body failure", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestReviewSubmitDoesNotRetryDaemonAPIRejection(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, _ := reviewServer(t, http.StatusConflict, `{"message":"review run already recorded a different body","code":"REVIEW_INVALID"}`)
	writeRunFileFor(t, cfg, srv)

	deps := aliveDeps()
	waits := 0
	deps.Sleep = func(time.Duration) { waits++ }
	_, _, err := executeCLI(t, deps, "review", "submit", "mer-1", "--run", "run-1", "--verdict", "approved")
	if err == nil || !strings.Contains(err.Error(), "REVIEW_INVALID") {
		t.Fatalf("err = %v, want daemon rejection", err)
	}
	if waits != 0 {
		t.Fatalf("retry waits = %d, want 0", waits)
	}
}

func TestReviewSubmitCancellationStopsUnavailableRetry(t *testing.T) {
	setReviewEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	deps := aliveDeps()
	waits := 0
	deps.Sleep = func(time.Duration) {
		waits++
		cancel()
	}
	c := &commandContext{deps: deps.withDefaults()}
	err := c.postReviewJSON(ctx, "sessions/mer-1/reviews/submit", submitReviewRequest{
		RunID: "run-1", Verdict: "approved",
	}, &reviewRunResponse{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context cancellation", err)
	}
	if waits != 1 {
		t.Fatalf("retry waits = %d, want 1", waits)
	}
}

func TestReviewSubmitUsesSessionFlag(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"review":{"id":"run-7","verdict":"approved"}}`)
	writeRunFileFor(t, cfg, srv)

	if _, errOut, err := executeCLI(t, aliveDeps(), "review", "submit", "--session", "mer-7", "--run", "run-7", "--verdict", "approved"); err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/sessions/mer-7/reviews/submit" {
		t.Fatalf("path = %q, want mer-7", capture.path)
	}
}

func TestReviewSubmitTooManyArgsIsUsageError(t *testing.T) {
	setReviewEnv(t)
	_, _, err := executeCLI(t, aliveDeps(), "review", "submit", "mer-1", "mer-2")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2 (usage); err=%v", got, err)
	}
}

func TestReviewSubmitMissingVerdictIsUsageError(t *testing.T) {
	setReviewEnv(t)
	_, _, err := executeCLI(t, aliveDeps(), "review", "submit", "mer-1", "--run", "run-1")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2 (usage); err=%v", got, err)
	}
}

func TestReviewSubmitMissingWorkerIsUsageError(t *testing.T) {
	setReviewEnv(t)
	_, _, err := executeCLI(t, aliveDeps(), "review", "submit", "--run", "run-1", "--verdict", "approved")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2 (usage); err=%v", got, err)
	}
}

func TestReviewSubmitMissingRunIsUsageError(t *testing.T) {
	setReviewEnv(t)
	_, _, err := executeCLI(t, aliveDeps(), "review", "submit", "mer-1", "--verdict", "approved")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2 (usage); err=%v", got, err)
	}
}

func TestReviewStopPostsCancel(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "stop", "mer-1")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.method != http.MethodPost || capture.path != "/api/v1/sessions/mer-1/reviews/cancel" {
		t.Fatalf("request = %s %s", capture.method, capture.path)
	}
	if !strings.Contains(out, "cancelled review for mer-1") {
		t.Fatalf("stdout = %q", out)
	}
}

func TestReviewStopUsesSessionFlag(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{}`)
	writeRunFileFor(t, cfg, srv)

	if _, errOut, err := executeCLI(t, aliveDeps(), "review", "stop", "--session", "mer-7"); err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/sessions/mer-7/reviews/cancel" {
		t.Fatalf("path = %q, want mer-7", capture.path)
	}
}

func TestReviewStopMissingSessionIsUsageError(t *testing.T) {
	setReviewEnv(t)
	_, _, err := executeCLI(t, aliveDeps(), "review", "stop")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2 (usage); err=%v", got, err)
	}
}

func TestReviewStopTooManyArgsIsUsageError(t *testing.T) {
	setReviewEnv(t)
	_, _, err := executeCLI(t, aliveDeps(), "review", "stop", "mer-1", "mer-2")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2 (usage); err=%v", got, err)
	}
	// Assert the message so the test distinguishes the cobra atMostOneArg error
	// from the fallback "worker session id is required" usage error (both exit 2).
	if err == nil || !strings.Contains(err.Error(), "accepts at most 1 arg") {
		t.Fatalf("err = %v, want an \"accepts at most 1 arg\" usage error", err)
	}
}

func TestReviewRestartTooManyArgsIsUsageError(t *testing.T) {
	setReviewEnv(t)
	_, _, err := executeCLI(t, aliveDeps(), "review", "restart", "mer-1", "mer-2")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2 (usage); err=%v", got, err)
	}
	// Assert the message so the test distinguishes the cobra atMostOneArg error
	// from the fallback "worker session id is required" usage error (both exit 2).
	if err == nil || !strings.Contains(err.Error(), "accepts at most 1 arg") {
		t.Fatalf("err = %v, want an \"accepts at most 1 arg\" usage error", err)
	}
}

func TestReviewRestartPostsTriggerCreated(t *testing.T) {
	cfg := setReviewEnv(t)
	// 201 with created:true means a new review pass was started.
	srv, capture := reviewServer(t, http.StatusCreated, `{"created":true}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "restart", "mer-1")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.method != http.MethodPost || capture.path != "/api/v1/sessions/mer-1/reviews/trigger" {
		t.Fatalf("request = %s %s", capture.method, capture.path)
	}
	if !strings.Contains(out, "started a new review for mer-1") {
		t.Fatalf("stdout = %q, want the created message", out)
	}
}

func TestReviewRestartPostsTriggerReused(t *testing.T) {
	cfg := setReviewEnv(t)
	// 200 with created:false means an existing run for the same commit was reused.
	srv, capture := reviewServer(t, http.StatusOK, `{"created":false}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "restart", "mer-1")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.method != http.MethodPost || capture.path != "/api/v1/sessions/mer-1/reviews/trigger" {
		t.Fatalf("request = %s %s", capture.method, capture.path)
	}
	if !strings.Contains(out, "reused the existing review for mer-1") {
		t.Fatalf("stdout = %q, want the reused message", out)
	}
}

func TestReviewRestartUsesSessionFlag(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{}`)
	writeRunFileFor(t, cfg, srv)

	if _, errOut, err := executeCLI(t, aliveDeps(), "review", "restart", "--session", "mer-7"); err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/sessions/mer-7/reviews/trigger" {
		t.Fatalf("path = %q, want mer-7", capture.path)
	}
}

func TestReviewRestartMissingSessionIsUsageError(t *testing.T) {
	setReviewEnv(t)
	_, _, err := executeCLI(t, aliveDeps(), "review", "restart")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2 (usage); err=%v", got, err)
	}
}

func TestReviewListGetsReviews(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{
		"reviewerHandleId":"handle-1",
		"reviews":[{
			"prUrl":"https://github.com/example/repo/pull/42",
			"prNumber":42,
			"title":"Fix session resume",
			"targetSha":"abc123",
			"status":"changes_requested",
			"latestRun":{"id":"run-1","reviewId":"review-1","verdict":"changes_requested"}
		}]
	}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "ls", "mer-1")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.method != http.MethodGet || capture.path != "/api/v1/sessions/mer-1/reviews" {
		t.Fatalf("request = %s %s", capture.method, capture.path)
	}
	for _, want := range []string{"PR", "STATUS", "VERDICT", "TITLE", "#42", "changes_requested", "Fix session resume"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}
}

func TestReviewListJSONPreservesResponse(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, _ := reviewServer(t, http.StatusOK, `{
		"reviewerHandleId":"handle-1",
		"reviews":[{
			"prUrl":"https://github.com/example/repo/pull/42",
			"prNumber":42,
			"title":"Fix session resume",
			"targetSha":"abc123",
			"status":"running",
			"latestRun":{"id":"run-1","reviewId":"review-1","status":"running"},
			"previousRun":{"id":"run-0","reviewId":"review-1","status":"completed","verdict":"approved"}
		}]
	}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "ls", "mer-1", "--json")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	var res listReviewsResponse
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if res.ReviewerHandleID != "handle-1" || len(res.Reviews) != 1 {
		t.Fatalf("response = %+v", res)
	}
	if res.Reviews[0].LatestRun == nil || res.Reviews[0].LatestRun.ReviewID != "review-1" {
		t.Fatalf("latest run = %+v", res.Reviews[0].LatestRun)
	}
	if res.Reviews[0].PreviousRun == nil || res.Reviews[0].PreviousRun.ID != "run-0" {
		t.Fatalf("previous run = %+v", res.Reviews[0].PreviousRun)
	}
}

func TestReviewListEmpty(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, _ := reviewServer(t, http.StatusOK, `{"reviewerHandleId":"","reviews":[]}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "list", "mer-1")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if !strings.Contains(out, "No reviews found for mer-1.") {
		t.Fatalf("stdout = %q", out)
	}
}

func TestReviewListRequiresExactlyOneArgument(t *testing.T) {
	setReviewEnv(t)

	for _, args := range [][]string{
		{"review", "ls"},
		{"review", "ls", "mer-1", "mer-2"},
	} {
		_, _, err := executeCLI(t, aliveDeps(), args...)
		if got := ExitCode(err); got != 2 {
			t.Fatalf("args = %v, exit code = %d, want 2; err=%v", args, got, err)
		}
	}
}

func TestReviewListSurfacesDaemonError(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, _ := reviewServer(t, http.StatusNotFound, `{"message":"session not found","code":"SESSION_NOT_FOUND","requestId":"req-2"}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, aliveDeps(), "review", "ls", "missing")
	if got := ExitCode(err); got != 1 {
		t.Fatalf("exit code = %d, want 1; err=%v", got, err)
	}
	for _, want := range []string{"session not found", "SESSION_NOT_FOUND", "req-2"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, want %q", err, want)
		}
	}
}

func TestReviewActionCommandNames(t *testing.T) {
	tests := []struct {
		name string
		cmd  string
		path string
	}{
		{name: "cancel", cmd: "cancel", path: "/api/v1/sessions/mer-1/reviews/cancel"},
		{name: "trigger", cmd: "trigger", path: "/api/v1/sessions/mer-1/reviews/trigger"},
		{name: "execute alias", cmd: "execute", path: "/api/v1/sessions/mer-1/reviews/trigger"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := setReviewEnv(t)
			srv, capture := reviewServer(t, http.StatusOK, `{}`)
			writeRunFileFor(t, cfg, srv)

			if _, errOut, err := executeCLI(t, aliveDeps(), "review", tt.cmd, "mer-1"); err != nil {
				t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
			}
			if capture.method != http.MethodPost || capture.path != tt.path {
				t.Fatalf("request = %s %s", capture.method, capture.path)
			}
		})
	}
}

func TestReviewBudgetWritesAuditedOwnerOverride(t *testing.T) {
	cfg := setReviewEnv(t)
	t.Setenv("AO_AUTO_REVIEW_ROUND_OWNER_TOKEN", "test-review-round-owner-capability-123456")
	response := `{"budget":{"roundsUsed":3,"effectiveLimit":5,"limitSource":"pull_request","limitOverride":5,"exhausted":false,"needsHuman":false,"latestAuthorizationReason":"Owner approved two more rounds"}}`
	srv, capture := reviewServer(t, http.StatusOK, response)
	writeRunFileFor(t, cfg, srv)
	out, errOut, err := executeCLI(t, aliveDeps(), "review", "budget", "mer-1", "--pr", "https://github.com/acme/app/pull/4", "--limit", "5", "--reason", "Owner approved two more rounds")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.method != http.MethodPut || capture.path != "/api/v1/sessions/mer-1/reviews/round-budget" {
		t.Fatalf("request = %s %s, want PUT /api/v1/sessions/mer-1/reviews/round-budget", capture.method, capture.path)
	}
	if capture.authorization != "Bearer test-review-round-owner-capability-123456" {
		t.Fatalf("authorization = %q, want configured owner capability", capture.authorization)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(capture.body), &body); err != nil {
		t.Fatalf("decode request %q: %v", capture.body, err)
	}
	if body["pullRequestUrl"] != "https://github.com/acme/app/pull/4" || body["limit"] != float64(5) || body["reason"] != "Owner approved two more rounds" {
		t.Fatalf("request body = %v", body)
	}
	for _, want := range []string{"3/5 used", "pull_request", "Owner approved two more rounds"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}
}

func TestReviewBudgetRequiresExplicitPositiveLimitOrInheritanceAndReason(t *testing.T) {
	cfg := setReviewEnv(t)
	t.Setenv("AO_AUTO_REVIEW_ROUND_OWNER_TOKEN", "test-review-round-owner-capability-123456")
	srv, capture := reviewServer(t, http.StatusOK, `{}`)
	writeRunFileFor(t, cfg, srv)
	for _, args := range [][]string{
		{"review", "budget", "mer-1", "--pr", "https://github.com/o/r/pull/1", "--reason", "owner"},
		{"review", "budget", "mer-1", "--pr", "https://github.com/o/r/pull/1", "--limit", "0", "--reason", "owner"},
		{"review", "budget", "mer-1", "--pr", "https://github.com/o/r/pull/1", "--inherit", "--reason", " "},
	} {
		_, _, err := executeCLI(t, aliveDeps(), args...)
		if err == nil || ExitCode(err) != 2 {
			t.Fatalf("args %v error = %v, want usage error", args, err)
		}
	}
	if capture.path == "/api/v1/sessions/mer-1/reviews/round-budget" {
		t.Fatalf("invalid CLI request reached round-budget route: %+v", capture)
	}
}

func TestReviewBudgetRejectsManagedWorkerBeforeDaemonRequest(t *testing.T) {
	cfg := setReviewEnv(t)
	t.Setenv("AO_AUTO_REVIEW_ROUND_OWNER_TOKEN", "test-review-round-owner-capability-123456")
	t.Setenv("AO_SESSION_ID", "worker-1")
	srv, capture := reviewServer(t, http.StatusOK, `{}`)
	writeRunFileFor(t, cfg, srv)
	_, _, err := executeCLI(t, aliveDeps(), "review", "budget", "worker-1", "--pr", "https://github.com/o/r/pull/1", "--limit", "5", "--reason", "owner")
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("managed worker error = %v, want owner-only usage error", err)
	}
	if capture.method != "" {
		t.Fatalf("managed worker reached daemon: %+v", capture)
	}
}

func TestReviewTriggerIdentifiesCallingSessionOutsideTheRequestBody(t *testing.T) {
	cfg := setReviewEnv(t)
	t.Setenv("AO_SESSION_ID", "mer-9")
	srv, capture := reviewServer(t, http.StatusCreated, `{"created":true,"autoInjectEnabled":true,"reviews":[{"prUrl":"https://github.com/acme/app/pull/4","prNumber":4,"status":"running","latestRun":{"id":"run-4","harness":"codex","prUrl":"https://github.com/acme/app/pull/4","targetSha":"0123456789abcdef","status":"running"}}]}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "trigger")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/sessions/mer-9/reviews/trigger" {
		t.Fatalf("path = %q, want the calling session", capture.path)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(capture.body), &body); err != nil {
		t.Fatalf("decode body %q: %v", capture.body, err)
	}
	if body["rejectReviewedHead"] != true || body["enableAutoInject"] != true {
		t.Fatalf("body = %v, want rejectReviewedHead and enableAutoInject", body)
	}
	if _, ok := body["source"]; ok || capture.caller != "mer-9" {
		t.Fatalf("request body/source = %v caller=%q, want no caller-supplied source and caller session mer-9", body, capture.caller)
	}
	if _, ok := body["rerun"]; ok {
		t.Fatalf("body = %v, want no rerun by default", body)
	}
	for _, want := range []string{"started a new review for mer-9", "codex reviewing https://github.com/acme/app/pull/4 at 0123456789ab (run run-4)", "turned on review auto-inject for mer-9"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}
}

func TestReviewTriggerFromUserOpenedSessionTerminalDoesNotIdentifyAsAgent(t *testing.T) {
	cfg := setReviewEnv(t)
	t.Setenv("AO_SESSION_ID", "mer-9")
	t.Setenv("AO_SHELL_TERMINAL", "1")
	srv, capture := reviewServer(t, http.StatusCreated, `{"created":true}`)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, aliveDeps(), "review", "trigger")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/sessions/mer-9/reviews/trigger" || capture.caller != "" {
		t.Fatalf("path=%q caller=%q, want selected session and no agent caller for a user-opened shell", capture.path, capture.caller)
	}
}

func TestReviewTriggerForwardsReviewerAndPolicyFlags(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusCreated, `{"created":true}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "trigger", "mer-1", "--agent", "codex", "--interface", "tui", "--model", "gpt-5.5", "--effort", "high", "--rerun", "--no-inject", "--pr", "https://github.com/o/r/pull/4")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(capture.body), &body); err != nil {
		t.Fatalf("decode body %q: %v", capture.body, err)
	}
	cfgBody, _ := body["agentConfig"].(map[string]any)
	if body["harness"] != "codex" || body["interfaceMode"] != "tui" || cfgBody["model"] != "gpt-5.5" || cfgBody["effort"] != "high" {
		t.Fatalf("body = %v, want codex/gpt-5.5/high", body)
	}
	if body["rerun"] != true {
		t.Fatalf("body = %v, want rerun", body)
	}
	if body["prUrl"] != "https://github.com/o/r/pull/4" {
		t.Fatalf("body = %v, want the --pr URL as prUrl", body)
	}
	for _, key := range []string{"rejectReviewedHead", "enableAutoInject", "source"} {
		if _, ok := body[key]; ok {
			t.Fatalf("body = %v, want no %s", body, key)
		}
	}
	if !strings.Contains(out, "left review auto-inject unchanged for mer-1") {
		t.Fatalf("stdout = %q, want the unchanged-inject note", out)
	}
}

// TestReviewTriggerRejectsInvalidInterfaceBeforeDaemonCall proves that CLI
// typos cannot accidentally start an unrequested reviewer surface.
func TestReviewTriggerRejectsInvalidInterfaceBeforeDaemonCall(t *testing.T) {
	setReviewEnv(t)
	_, _, err := executeCLI(t, aliveDeps(), "review", "trigger", "mer-1", "--interface", "sandbox")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want usage error (2); err = %v", got, err)
	}
	if err == nil || !strings.Contains(err.Error(), "--interface must be tui or chat") {
		t.Fatalf("err = %v, want valid interface selection guidance", err)
	}
}

func TestReviewTriggerRefusesInsideReviewer(t *testing.T) {
	cfg := setReviewEnv(t)
	t.Setenv("AO_REVIEW_SESSION_ID", "review-1")
	srv, capture := reviewServer(t, http.StatusCreated, `{"created":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, aliveDeps(), "review", "trigger", "mer-1")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2; err=%v", got, err)
	}
	if !strings.Contains(err.Error(), "cannot run inside a reviewer") {
		t.Fatalf("err = %v, want the reviewer refusal", err)
	}
	if strings.Contains(capture.path, "/reviews/") {
		t.Fatalf("a reviewer must not start a review, got %s", capture.path)
	}
}

func TestReviewTriggerSurfacesAlreadyReviewedConflict(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, _ := reviewServer(t, http.StatusConflict, `{"message":"review: conflict: head already reviewed: PR #4 head 0123456789ab was already reviewed (approved); push new commits, or pass --rerun to review this commit again","code":"REVIEW_HEAD_ALREADY_REVIEWED","requestId":"req-9"}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, aliveDeps(), "review", "trigger", "mer-1")
	if got := ExitCode(err); got != 1 {
		t.Fatalf("exit code = %d, want 1; err=%v", got, err)
	}
	for _, want := range []string{"REVIEW_HEAD_ALREADY_REVIEWED", "pass --rerun", "req-9"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, want %q", err, want)
		}
	}
}

func TestReviewListDefaultsToCallingSession(t *testing.T) {
	cfg := setReviewEnv(t)
	t.Setenv("AO_SESSION_ID", "mer-3")
	srv, capture := reviewServer(t, http.StatusOK, `{"reviews":[]}`)
	writeRunFileFor(t, cfg, srv)

	if _, errOut, err := executeCLI(t, aliveDeps(), "review", "ls"); err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/sessions/mer-3/reviews" {
		t.Fatalf("path = %q, want the calling session", capture.path)
	}
}

func TestReviewListRendersStrictReviewStatusAndReasons(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, _ := reviewServer(t, http.StatusOK, `{
		"reviews":[{
			"prUrl":"https://github.com/acme/app/pull/10",
			"prNumber":10,
			"title":"Strict pilot PR",
			"targetSha":"abc",
			"status":"needs_review",
			"strictReview":{
				"enrolled":true,
				"enrollmentState":"blocked",
				"effectiveMode":"blocked",
				"sourceId":"owner-v1",
				"policyRevision":"rev-1",
				"holdActive":true,
				"holdReason":"trusted_receipt_unavailable",
				"refusalReason":"strict review held: trusted_receipt_unavailable",
				"trustedReceiptSourceReady":false,
				"incrementalEnabled":false
			}
		}]
	}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "ls", "mer-1")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	for _, want := range []string{"MODE", "blocked", "source=owner-v1", "hold=trusted_receipt_unavailable", "refusal=strict review held"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}
}

func TestReviewConvergenceFetchesAndFormatsDiagnostics(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{
		"version":1,
		"pullRequestUrl":"https://github.com/acme/app/pull/10",
		"items":[{
			"version":1,
			"runId":"run-strict-1",
			"planState":"recorded",
			"reviewedHeadSha":"abc123",
			"mode":"full",
			"coverageOutcome":"held",
			"reviewHoldActive":true,
			"holdReason":"trusted_receipt_unavailable",
			"outstandingFindings":0,
			"blockingFindings":0,
			"roundNumber":1
		}],
		"hasMore":false
	}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "convergence", "mer-1", "--pr", "https://github.com/acme/app/pull/10", "--limit", "5")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.method != http.MethodGet || capture.path != "/api/v1/sessions/mer-1/reviews/convergence" {
		t.Fatalf("request = %s %s", capture.method, capture.path)
	}
	if !strings.Contains(capture.rawQuery, "limit=5") || !strings.Contains(capture.rawQuery, "pull%2F10") {
		t.Fatalf("query = %q", capture.rawQuery)
	}
	for _, want := range []string{"run-strict-1", "full", "held", "trusted_receipt_unavailable"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
	}
}

func TestReviewStrictPilotAndAuthorityCommandsEnforceOwnerTokenAndForwardRequests(t *testing.T) {
	const ownerToken = "strict-pilot-owner-capability-token-32ch"

	t.Run("rejects managed caller without daemon request", func(t *testing.T) {
		cfg := setReviewEnv(t)
		t.Setenv("AO_REVIEW_POLICY_OWNER_TOKEN", ownerToken)
		t.Setenv("AO_SESSION_ID", "worker-1")
		srv, capture := reviewServer(t, http.StatusOK, `{}`)
		writeRunFileFor(t, cfg, srv)
		for _, args := range [][]string{
			{"review", "strict-pilot", "status"},
			{"review", "strict-pilot", "stop", "--reason", "pause"},
			{"review", "authority", "inspect", "proj-1", "--source", "src-1"},
		} {
			_, _, err := executeCLI(t, aliveDeps(), args...)
			if err == nil || ExitCode(err) != 2 {
				t.Fatalf("args %v err=%v, want usage error", args, err)
			}
			if capture.method != "" {
				t.Fatalf("managed caller reached daemon: %+v", capture)
			}
		}
	})

	t.Run("strict-pilot status stop and resume", func(t *testing.T) {
		cfg := setReviewEnv(t)
		t.Setenv("AO_REVIEW_POLICY_OWNER_TOKEN", ownerToken)

		srv, capture := reviewServer(t, http.StatusOK, `{"pilot":{"enabled":true,"enrollmentPaused":false,"incrementalEnabled":false,"nativeTransportReady":true,"trustedReceiptReady":false,"cohort":[{"projectId":"proj-1","sourceId":"owner-v1","authorityState":"active","policyRevision":"rev-1"}]}}`)
		writeRunFileFor(t, cfg, srv)
		out, errOut, err := executeCLI(t, aliveDeps(), "review", "strict-pilot", "status")
		if err != nil {
			t.Fatalf("status error: %v\nstderr=%s", err, errOut)
		}
		if capture.path != "/api/v1/reviews/strict-pilot" || capture.authorization != "Bearer "+ownerToken {
			t.Fatalf("status capture = %+v", capture)
		}
		for _, want := range []string{"Strict pilot enabled: true", "Incremental selection: false", "owner-v1", "active"} {
			if !strings.Contains(out, want) {
				t.Fatalf("status out = %q, want %q", out, want)
			}
		}

		stopSrv, stopCap := reviewServer(t, http.StatusOK, `{"control":{"enrollmentPaused":true,"actor":"owner_capability","reason":"eval stop"}}`)
		writeRunFileFor(t, cfg, stopSrv)
		out, errOut, err = executeCLI(t, aliveDeps(), "review", "strict-pilot", "stop", "--reason", "eval stop")
		if err != nil {
			t.Fatalf("stop error: %v\nstderr=%s", err, errOut)
		}
		if stopCap.method != http.MethodPost || stopCap.path != "/api/v1/reviews/strict-pilot/stop" || !strings.Contains(stopCap.body, `"eval stop"`) {
			t.Fatalf("stop capture = %+v", stopCap)
		}
		if !strings.Contains(out, "paused: true") {
			t.Fatalf("stop out = %q", out)
		}
	})

	t.Run("authority register inspect and revoke", func(t *testing.T) {
		cfg := setReviewEnv(t)
		t.Setenv("AO_REVIEW_POLICY_OWNER_TOKEN", ownerToken)
		policyFile := filepath.Join(t.TempDir(), "policy.json")
		if err := os.WriteFile(policyFile, []byte(`{"version":"v1","sourceId":"owner-v1"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		regSrv, regCap := reviewServer(t, http.StatusCreated, `{"revision":{"projectId":"proj-1","sourceId":"owner-v1","sequence":1,"policy":{},"policyPin":{"digest":"sha256:abc"},"acceptanceDigest":"sha256:def","lineageDigest":"sha256:ghi","authorization":{"reason":"seed policy"},"active":true}}`)
		writeRunFileFor(t, cfg, regSrv)
		out, errOut, err := executeCLI(t, aliveDeps(), "review", "authority", "register", "proj-1", "--source", "owner-v1", "--policy", policyFile, "--reason", "seed policy")
		if err != nil {
			t.Fatalf("register error: %v\nstderr=%s", err, errOut)
		}
		if regCap.method != http.MethodPut || regCap.path != "/api/v1/projects/proj-1/review-authority/owner-v1" || regCap.authorization != "Bearer "+ownerToken {
			t.Fatalf("register capture = %+v", regCap)
		}
		if !strings.Contains(out, "sequence=1 active=true policyDigest=sha256:abc") {
			t.Fatalf("register out = %q", out)
		}

		revSrv, revCap := reviewServer(t, http.StatusOK, `{"revision":{"projectId":"proj-1","sourceId":"owner-v1","sequence":1,"policy":{},"policyPin":{"digest":"sha256:abc"},"authorization":{"reason":"revoke source"},"active":false}}`)
		writeRunFileFor(t, cfg, revSrv)
		out, errOut, err = executeCLI(t, aliveDeps(), "review", "authority", "revoke", "proj-1", "--source", "owner-v1", "--reason", "revoke source")
		if err != nil {
			t.Fatalf("revoke error: %v\nstderr=%s", err, errOut)
		}
		if revCap.method != http.MethodPost || revCap.path != "/api/v1/projects/proj-1/review-authority/owner-v1/revoke" {
			t.Fatalf("revoke capture = %+v", revCap)
		}
		if !strings.Contains(out, "active=false") {
			t.Fatalf("revoke out = %q", out)
		}
	})

	t.Run("hold inspect dispose recover and receipt ls submit", func(t *testing.T) {
		cfg := setReviewEnv(t)
		t.Setenv("AO_REVIEW_POLICY_OWNER_TOKEN", ownerToken)

		// Managed session caller is rejected without dialing daemon.
		t.Setenv("AO_SESSION_ID", "worker-1")
		srvManaged, capManaged := reviewServer(t, http.StatusOK, `{}`)
		writeRunFileFor(t, cfg, srvManaged)
		for _, args := range [][]string{
			{"review", "hold", "inspect", "mer-1"},
			{"review", "receipt", "ls", "mer-1", "--run", "run-1"},
		} {
			if _, _, err := executeCLI(t, aliveDeps(), args...); err == nil || ExitCode(err) != 2 || capManaged.method != "" {
				t.Fatalf("managed %v = %v cap=%+v", args, err, capManaged)
			}
		}

		t.Setenv("AO_SESSION_ID", "")
		// Strict pilot status surfaces receipt producer readiness errors.
		srvStatus, _ := reviewServer(t, http.StatusOK, `{"pilot":{"enabled":true,"enrollmentPaused":false,"incrementalEnabled":false,"nativeTransportReady":true,"trustedReceiptReady":false,"receiptReadinessError":"gh: GitHub SCM check observer is unavailable","receiptProducers":[{"id":"gh","kind":"github-checks","mode":"github_checks","ready":false,"error":"GitHub SCM check observer is unavailable"}],"cohort":[]}}`)
		writeRunFileFor(t, cfg, srvStatus)
		out, errOut, err := executeCLI(t, aliveDeps(), "review", "strict-pilot", "status")
		if err != nil || !strings.Contains(out, "GitHub SCM check observer is unavailable") {
			t.Fatalf("strict-pilot status out=%q errOut=%q err=%v", out, errOut, err)
		}

		// Hold inspect.
		srvHold, capHold := reviewServer(t, http.StatusOK, `{"pullRequestUrl":"https://github.com/acme/app/pull/10","holdActive":true,"holdReason":"trusted_receipt_unavailable","revision":2,"targetSha":"aaa","currentHeadSha":"aaa","outstandingFindings":1,"heldFindings":1,"findings":[{"id":"f-1","ruleId":"correctness","origin":"first_pass","state":"held","disposition":"hold","latestRunId":"run-1"}]}`)
		writeRunFileFor(t, cfg, srvHold)
		out, errOut, err = executeCLI(t, aliveDeps(), "review", "hold", "inspect", "mer-1", "--pr", "https://github.com/acme/app/pull/10")
		if err != nil || !strings.Contains(out, "Hold active: true") || capHold.authorization != "Bearer "+ownerToken {
			t.Fatalf("hold inspect out=%q errOut=%q err=%v cap=%+v", out, errOut, err, capHold)
		}

		evFile := filepath.Join(t.TempDir(), "evidence.json")
		if err := os.WriteFile(evFile, []byte(`[{"id":"e1","kind":"pinned_source_span","role":"repair","headSha":"aaa","path":"a.go","blobSha":"`+strings.Repeat("b", 40)+`","startLine":1,"endLine":1,"contentSha256":"sha256:`+strings.Repeat("c", 64)+`"}]`), 0o600); err != nil {
			t.Fatal(err)
		}

		// Hold dispose.
		srvDisp, capDisp := reviewServer(t, http.StatusOK, `{"pullRequestUrl":"https://github.com/acme/app/pull/10","ledgerRevision":4,"holdActive":true,"heldFindings":0,"disposition":{"dispositionId":"disp-1","findingId":"f-1","disposition":"confirmed","ledgerRevision":4}}`)
		writeRunFileFor(t, cfg, srvDisp)
		out, errOut, err = executeCLI(t, aliveDeps(), "review", "hold", "dispose", "mer-1", "--disposition-id", "disp-1", "--finding", "f-1", "--disposition", "confirmed", "--expected-revision", "2", "--target-sha", "aaa", "--evidence", evFile, "--reason", "confirmed")
		if err != nil || !strings.Contains(out, "Disposed finding f-1 (confirmed)") || !strings.Contains(capDisp.body, `"confirmed"`) {
			t.Fatalf("hold dispose out=%q errOut=%q err=%v cap=%+v", out, errOut, err, capDisp)
		}

		// Hold recover.
		srvRec, capRec := reviewServer(t, http.StatusOK, `{"pullRequestUrl":"https://github.com/acme/app/pull/10","holdActive":false,"adjudication":{"adjudicationId":"adj-1","ledgerRevision":5,"action":"recover_for_rereview","currentHeadSha":"bbb"}}`)
		writeRunFileFor(t, cfg, srvRec)
		out, errOut, err = executeCLI(t, aliveDeps(), "review", "hold", "recover", "mer-1", "--adjudication-id", "adj-1", "--expected-revision", "4", "--target-sha", "aaa", "--current-head-sha", "bbb", "--evidence", evFile, "--reason", "new commit fixed")
		if err != nil || !strings.Contains(out, "Recovered hold adj-1") || !strings.Contains(capRec.body, `"adj-1"`) {
			t.Fatalf("hold recover out=%q errOut=%q err=%v cap=%+v", out, errOut, err, capRec)
		}

		// Receipt submit & ls.
		rcptFile := filepath.Join(t.TempDir(), "receipt.json")
		if err := os.WriteFile(rcptFile, []byte(`{"payload":{"version":1}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		srvSub, capSub := reviewServer(t, http.StatusCreated, `{"receipt":{"producerId":"ext-1","producerKind":"attestor","receiptSha256":"sha256:111","subjectSha256":"sha256:222"},"replay":false}`)
		writeRunFileFor(t, cfg, srvSub)
		out, errOut, err = executeCLI(t, aliveDeps(), "review", "receipt", "submit", "--run", "run-1", "--file", rcptFile)
		if err != nil || !strings.Contains(out, "Recorded trusted receipt producer=ext-1") || capSub.path != "/api/v1/reviews/runs/run-1/receipts" {
			t.Fatalf("receipt submit out=%q errOut=%q err=%v cap=%+v", out, errOut, err, capSub)
		}

		srvLs, capLs := reviewServer(t, http.StatusOK, `{"runId":"run-1","receipts":[{"producerId":"gh","producerKind":"github-checks","sourceKind":"github_checks","receiptSha256":"sha256:333","subjectSha256":"sha256:444","coverageUnitIds":["cu-1"]}]}`)
		writeRunFileFor(t, cfg, srvLs)
		out, errOut, err = executeCLI(t, aliveDeps(), "review", "receipt", "ls", "mer-1", "--run", "run-1")
		if err != nil || !strings.Contains(out, "github_checks") || capLs.path != "/api/v1/sessions/mer-1/reviews/runs/run-1/receipts" {
			t.Fatalf("receipt ls out=%q errOut=%q err=%v cap=%+v", out, errOut, err, capLs)
		}
	})
}

func TestReviewListSurfacesEvidenceCaptureState(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, _ := reviewServer(t, http.StatusOK, `{
		"reviews":[{
			"prUrl":"https://github.com/o/r/pull/10",
			"prNumber":10,
			"title":"Blocked PR",
			"targetSha":"abc",
			"status":"needs_review",
			"evidenceCapture":{
				"sessionId":"mer-1",
				"prUrl":"https://github.com/o/r/pull/10",
				"targetSha":"abc",
				"baseSha":"base",
				"classification":"deterministic",
				"reasonCode":"gitlink_changed",
				"reason":"git submodule private/ao-cloud changed",
				"blocked":true,
				"attemptCount":1,
				"lastFailedAt":"2026-08-05T12:00:00Z",
				"updatedAt":"2026-08-05T12:00:00Z"
			}
		}]
	}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "review", "ls", "mer-1")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	for _, want := range []string{"evidence_blocked", "#10 evidence: state=blocked classification=deterministic attempts=1 code=gitlink_changed reason=git submodule private/ao-cloud changed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("review ls out missing %q:\n%s", want, out)
		}
	}
}

func TestReviewSubmitBatchPreservesActionableAssessmentDecodeError(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{}`)
	writeRunFileFor(t, cfg, srv)
	deps := aliveDeps()
	deps.In = strings.NewReader(`{"reviews":[{"runId":"run-1","verdict":"approved","assessment":{"coverage":[{"unitId":"x"}]}}]}`)
	_, _, err := executeCLI(t, deps, "review", "submit", "mer-1", "--reviews", "-")
	if err == nil || !strings.Contains(err.Error(), `unknown field "unitId"`) || !strings.Contains(err.Error(), "coverage[] {id, status, evidenceIds, reason}") {
		t.Fatalf("envelope path must keep the specific decode hint: %v", err)
	}
	if capture.body != "" {
		t.Fatalf("malformed payload must not be submitted: %s", capture.body)
	}
}

func TestReviewSubmitBatchAcceptsBareArrayAndRejectsBadShape(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"review":{"id":"run-1","status":"complete","verdict":"approved"},"reviews":[{"id":"run-1","status":"complete","verdict":"approved"}]}`)
	writeRunFileFor(t, cfg, srv)
	deps := aliveDeps()
	deps.In = strings.NewReader(`[{"runId":"run-1","verdict":"approved"}]`)
	if _, errOut, err := executeCLI(t, deps, "review", "submit", "mer-1", "--reviews", "-"); err != nil {
		t.Fatalf("bare array: %v\nstderr=%s", err, errOut)
	}
	if !strings.Contains(capture.body, `"runId":"run-1"`) {
		t.Fatalf("bare array not submitted: %s", capture.body)
	}
	capture.body = ""
	deps = aliveDeps()
	deps.In = strings.NewReader(`"nope"`)
	_, _, err := executeCLI(t, deps, "review", "submit", "mer-1", "--reviews", "-")
	if err == nil || !strings.Contains(err.Error(), `{"reviews"`) || capture.body != "" {
		t.Fatalf("bad shape must show expected envelope and submit nothing: %v %q", err, capture.body)
	}
}
