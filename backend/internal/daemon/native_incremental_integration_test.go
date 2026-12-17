package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

func nativeIncrementalOn(cfg *config.Config) { cfg.NativeIncrementalReview = true }

func guardSource(body string) string {
	return "package app\n\nfunc Guard(v string) bool {\n\treturn " + body + "\n}\n"
}

// TestDaemonProductionNativeIncrementalWithoutStrict drives the real daemon
// wiring with strict qualification disabled: full first review, recorded
// baseline, bounded incremental plans across a changes-requested and an
// approved baseline, finding carryover, restart persistence and replay.
func TestDaemonProductionNativeIncrementalWithoutStrict(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	baseSHA, head1SHA := initStrictIntegrationGitRepo(t, repoDir)
	const prURL = "https://github.com/acme/app/pull/10"
	ghFake := newStrictFakeGitHubServer(t)
	ghFake.setBase(10, baseSHA)
	ghFake.setHead(10, head1SHA)

	store, revSvc, rt, _ := startRealProductionStrictHarness(t, dataDir, repoDir, "unused-owner-token-32-characters-xx",
		reviewauthority.StrictPilotConfig{}, config.StrictReviewReceiptConfig{}, ghFake, nil, nativeIncrementalOn)
	defer func() { _ = store.Close() }()
	pr := domain.PullRequest{URL: prURL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 10, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human"}
	worker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr, "rt-native")

	// First native review: full, no strict state, no CI receipt.
	trig1, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(trig1.CreatedRuns) != 1 {
		t.Fatalf("first trigger = (%+v, %v)", trig1, err)
	}
	run1 := trig1.CreatedRuns[0]
	if run1.StrictPlanDigest != "" || run1.AssessmentAuthority != nil || run1.ReviewPlan == nil || run1.ReviewPlan.Native == nil ||
		run1.ReviewPlan.Mode != domain.ReviewPlanModeFull || run1.ReviewPlan.QualificationProfile != "" {
		t.Fatalf("first run plan = %+v, want a native full plan without strict state", run1.ReviewPlan)
	}
	assertReviewerSawText(t, rt, dataDir, "Native review continuity")

	// Submit a changes-requested verdict with one inline finding.
	submit := func(run domain.ReviewRun, verdict domain.ReviewVerdict, event, body string, comments ...githubreview.Comment) domain.ReviewRun {
		t.Helper()
		out, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{RunID: run.ID, Verdict: verdict, Event: event, Body: body, Comments: comments}})
		if err != nil || len(out) != 1 {
			t.Fatalf("submit %s = (%+v, %v)", run.ID, out, err)
		}
		return out[0]
	}
	finding := githubreview.Comment{Path: "backend/app.go", Line: 4, Side: "RIGHT", Body: "Guard accepts only a literal token; validate the token format."}
	done1 := submit(run1, domain.VerdictChangesRequested, githubreview.EventRequestChanges, "Needs validation.", finding)
	if done1.Verdict != domain.VerdictChangesRequested {
		t.Fatalf("run1 = %+v", done1)
	}
	if posts, _ := ghFake.totalReviews(); posts != 1 {
		t.Fatalf("provider posts = %d, want 1", posts)
	}
	if got := len(rt.messages()); got == 0 {
		t.Fatal("changes-requested verdict produced no worker handoff")
	}
	// Replay is idempotent: no second provider post or handoff.
	handoffs := len(rt.messages())
	submit(run1, domain.VerdictChangesRequested, githubreview.EventRequestChanges, "Needs validation.", finding)
	if posts, _ := ghFake.totalReviews(); posts != 1 || len(rt.messages()) != handoffs {
		t.Fatalf("replay duplicated effects: posts=%d handoffs=%d->%d", posts, handoffs, len(rt.messages()))
	}
	if _, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{RunID: run1.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove}}); err == nil {
		t.Fatal("conflicting replay was accepted")
	}
	stored1, ok, err := store.GetReviewRun(ctx, run1.ID)
	if err != nil || !ok || stored1.ReviewPlan.CoverageOutcome != domain.ReviewPlanCoverageRecorded ||
		stored1.ReviewPlan.Native.Provenance != domain.NativeReviewProvenanceReviewerDeclared {
		t.Fatalf("baseline not recorded: %+v ok=%v err=%v", stored1.ReviewPlan, ok, err)
	}

	// Restart: reopen the database and rebuild the daemon wiring.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.OpenPreMigrated(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, revSvc, rt, _ = startRealProductionStrictHarness(t, dataDir, repoDir, "unused-owner-token-32-characters-xx",
		reviewauthority.StrictPilotConfig{}, config.StrictReviewReceiptConfig{}, ghFake, reopened, nativeIncrementalOn)

	// New head: bounded incremental plan carrying the outstanding finding.
	head2SHA := commitStrictRepoHead(t, repoDir, guardSource("v != \"\" && validToken(v)"), "round 2")
	pr.HeadSHA = head2SHA
	ghFake.setHead(10, head2SHA)
	writePR(t, store, pr)
	trig2, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(trig2.CreatedRuns) != 1 {
		t.Fatalf("second trigger = (%+v, %v)", trig2, err)
	}
	run2 := trig2.CreatedRuns[0]
	plan2 := run2.ReviewPlan
	if plan2 == nil || plan2.Mode != domain.ReviewPlanModeIncremental || plan2.Impact == nil || plan2.BaselineRunID != run1.ID ||
		plan2.Native == nil || len(plan2.Native.Carried) != 1 || plan2.Native.Carried[0].Path != "backend/app.go" ||
		plan2.Native.BaselineVerdict != domain.VerdictChangesRequested || plan2.Native.ChainDepth != 1 ||
		len(plan2.Impact.OutstandingFindingIDs) != 1 || plan2.Impact.OutstandingFindingIDs[0] != plan2.Native.Carried[0].ID {
		t.Fatalf("second plan = %+v impact=%+v, want incremental plan carrying the finding", plan2, plan2.Impact)
	}
	assertReviewerSawText(t, rt, dataDir, plan2.Native.Carried[0].ID)
	// A changes-requested incremental run keeps the finding outstanding.
	second := githubreview.Comment{Path: "backend/app.go", Line: 4, Side: "RIGHT", Body: "validToken is still missing a length bound."}
	submit(run2, domain.VerdictChangesRequested, githubreview.EventRequestChanges, "Still needs work.", second)

	head3SHA := commitStrictRepoHead(t, repoDir, guardSource("v != \"\" && validToken(v) && len(v) < 64"), "round 3")
	pr.HeadSHA = head3SHA
	ghFake.setHead(10, head3SHA)
	writePR(t, store, pr)
	trig3, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(trig3.CreatedRuns) != 1 {
		t.Fatalf("third trigger = (%+v, %v)", trig3, err)
	}
	run3 := trig3.CreatedRuns[0]
	plan3 := run3.ReviewPlan
	if plan3 == nil || plan3.Mode != domain.ReviewPlanModeIncremental || plan3.BaselineRunID != run2.ID ||
		len(plan3.Native.Carried) != 2 || plan3.Native.ChainDepth != 2 ||
		!containsCarried(plan3.Native.Carried, plan2.Native.Carried[0].ID) {
		t.Fatalf("third plan = %+v, want the finding carried through a chain of incrementals", plan3)
	}
	// An approved verdict is the explicit, recorded declaration that clears it.
	submit(run3, domain.VerdictApproved, githubreview.EventApprove, "Verified every carried finding is repaired.")

	head4SHA := commitStrictRepoHead(t, repoDir, guardSource("v != \"\" && validToken(v) && len(v) < 32"), "round 4")
	pr.HeadSHA = head4SHA
	ghFake.setHead(10, head4SHA)
	writePR(t, store, pr)
	// The existing automatic round limit still bounds native incremental rounds.
	if limited, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL}); err != nil ||
		len(limited.CreatedRuns) != 0 || limited.SkipReason != "automatic_review_round_limit_reached" {
		t.Fatalf("fourth automatic trigger = (%+v, %v), want the round limit", limited.SkipReason, err)
	}
	outcome4, err := revSvc.TriggerRequested(ctx, worker, reviewsvc.TriggerRequest{PRURL: prURL, Source: domain.ReviewTriggerManual})
	trig4 := outcome4.TriggerResult
	if err != nil || len(trig4.CreatedRuns) != 1 {
		t.Fatalf("fourth trigger = (%+v, %v)", trig4, err)
	}
	run4 := trig4.CreatedRuns[0]
	plan4 := run4.ReviewPlan
	if plan4.Mode != domain.ReviewPlanModeIncremental || plan4.BaselineRunID != run3.ID || len(plan4.Native.Carried) != 0 ||
		plan4.Native.BaselineVerdict != domain.VerdictApproved {
		t.Fatalf("fourth plan = %+v, want incremental from the approved baseline with nothing carried", plan4)
	}

	// A head that moves before submission is refused, not recorded.
	head5SHA := commitStrictRepoHead(t, repoDir, guardSource("v != \"\" && validToken(v) && len(v) < 16"), "round 5")
	ghFake.setHead(10, head5SHA)
	if _, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{RunID: run4.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove}}); err == nil {
		t.Fatal("stale-head submission was accepted")
	}
	stale, _, _ := store.GetReviewRun(ctx, run4.ID)
	if stale.Verdict != domain.VerdictNone || stale.ReviewPlan.CoverageOutcome == domain.ReviewPlanCoverageRecorded {
		t.Fatalf("stale submission recorded a result: %+v", stale)
	}
	// An unrelated worker cannot submit the run.
	if _, err := revSvc.SubmitMany(ctx, "other-worker", []reviewsvc.SubmittedReview{{RunID: run4.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove}}); err == nil {
		t.Fatal("submission from another worker was accepted")
	}
}

func writePR(t *testing.T, store *sqlite.Store, pr domain.PullRequest) {
	t.Helper()
	if err := store.WriteSCMObservation(context.Background(), pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
}

// assertReviewerSawText proves the queued reviewer received want, scanning the
// runtime launch configs, delivered messages and prompt files under dataDir.
func assertReviewerSawText(t *testing.T, rt *strictIntegrationRuntime, dataDir, want string) {
	t.Helper()
	rt.mu.Lock()
	for _, cfg := range rt.creates {
		if strings.Contains(fmt.Sprintf("%+v", cfg), want) {
			rt.mu.Unlock()
			return
		}
	}
	for _, msg := range rt.sentMessages {
		if strings.Contains(msg, want) {
			rt.mu.Unlock()
			return
		}
	}
	rt.mu.Unlock()
	found := false
	_ = filepath.Walk(dataDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return filepath.SkipDir
		}
		if info.IsDir() || info.Size() > 1<<20 || found || strings.HasSuffix(path, ".db") {
			return nil
		}
		if raw, readErr := os.ReadFile(path); readErr == nil && strings.Contains(string(raw), want) {
			found = true
		}
		return nil
	})
	if !found {
		t.Fatalf("reviewer never received %q", want)
	}
}

// TestDaemonNativeIncrementalCannotBypassStrictOrDefaultsOff proves the native
// toggle neither bypasses strict enrollment nor changes anything while off.
func TestDaemonNativeIncrementalCannotBypassStrictOrDefaultsOff(t *testing.T) {
	ctx := context.Background()
	const (
		strictURL = "https://github.com/acme/app/pull/10"
		plainURL  = "https://github.com/acme/app/pull/11"
		token     = "unused-owner-token-32-characters-xx"
	)
	dataDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	baseSHA, headSHA := initStrictIntegrationGitRepo(t, repoDir)
	ghFake := newStrictFakeGitHubServer(t)
	for _, n := range []int{10, 11} {
		ghFake.setBase(n, baseSHA)
		ghFake.setHead(n, headSHA)
	}
	strictCfg := reviewauthority.StrictPilotConfig{
		Enabled: true, QualificationProfile: reviewcontract.QualificationProfileStructuralOnly,
		Cohort: []reviewauthority.StrictCohortEntry{{ProjectID: "proj-1", PRURL: strictURL, SourceID: "owner-v1"}},
	}
	receiptsCfg := config.StrictReviewReceiptConfig{Producers: []config.StrictReviewReceiptProducerConfig{{
		ID: "gh-checks", Kind: "github-checks", Mode: config.StrictReceiptModeGitHubChecks,
		RequiredChecks: []string{"ci/unit"}, CoverageUnits: []string{"acceptance:AC-1"},
	}}}
	store, revSvc, _, router := startRealProductionStrictHarness(t, dataDir, repoDir, token, strictCfg, receiptsCfg, ghFake, nil, nativeIncrementalOn)
	defer func() { _ = store.Close() }()
	strictPR := domain.PullRequest{URL: strictURL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 10, BaseSHA: baseSHA, HeadSHA: headSHA, Author: "worker-human"}
	worker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, strictPR, "rt-strict-native")
	policy := strictIntegrationPolicy("owner-v1")
	policy.EvidenceProducers = []reviewcontract.EvidenceProducer{{
		ID: "gh-checks", Kind: "github-checks", Description: "Passing GitHub commit checks on the exact reviewed head.",
	}}
	registration, _ := json.Marshal(map[string]any{"policy": policy, "authorizationReason": "owner opted in"})
	if raw, status := doRouterJSON(t, router, http.MethodPut, "/api/v1/projects/proj-1/review-authority/owner-v1", string(registration), token); status != http.StatusCreated {
		t.Fatalf("register policy = %d body=%s", status, raw)
	}

	out, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: strictURL})
	if err != nil || len(out.CreatedRuns) != 1 {
		t.Fatalf("strict trigger = (%+v, %v)", out.SkipReason, err)
	}
	strictRun := out.CreatedRuns[0]
	if strictRun.StrictPlanDigest == "" || strictRun.AssessmentAuthority == nil || strictRun.ReviewPlan == nil ||
		strictRun.ReviewPlan.Native != nil || strictRun.ReviewPlan.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly {
		t.Fatalf("enrolled run = %+v, want a strict run untouched by the native toggle", strictRun.ReviewPlan)
	}
	head2 := commitStrictRepoHead(t, repoDir, guardSource("v != \"\""), "new head")
	ghFake.setHead(10, head2)
	strictPR.HeadSHA = head2
	writePR(t, store, strictPR)
	if _, err := revSvc.TriggerRequested(ctx, worker, reviewsvc.TriggerRequest{PRURL: strictURL, Source: domain.ReviewTriggerManual}); err == nil ||
		!strings.Contains(err.Error(), "strict") {
		t.Fatalf("manual trigger bypassed strict enrollment: %v", err)
	}
	// A legacy submission cannot complete a strict run.
	if _, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{RunID: strictRun.ID, Verdict: domain.VerdictApproved, Event: githubreview.EventApprove}}); err == nil {
		t.Fatal("verdict-only submission completed a strict run")
	}
}

func TestDaemonNativeIncrementalOffLeavesLegacyRunsUnplanned(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	baseSHA, head1SHA := initStrictIntegrationGitRepo(t, repoDir)
	const prURL = "https://github.com/acme/app/pull/10"
	ghFake := newStrictFakeGitHubServer(t)
	ghFake.setBase(10, baseSHA)
	ghFake.setHead(10, head1SHA)
	store, revSvc, _, _ := startRealProductionStrictHarness(t, dataDir, repoDir, "unused-owner-token-32-characters-xx",
		reviewauthority.StrictPilotConfig{}, config.StrictReviewReceiptConfig{}, ghFake, nil)
	defer func() { _ = store.Close() }()
	pr := domain.PullRequest{URL: prURL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 10, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human"}
	worker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr, "rt-native-off")
	out, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
	if err != nil || len(out.CreatedRuns) != 1 || out.CreatedRuns[0].ReviewPlan != nil || out.CreatedRuns[0].StrictPlanDigest != "" {
		t.Fatalf("toggle-off run = (%+v, %v), want an unplanned legacy run", out.CreatedRuns, err)
	}
}

// TestDaemonNativeFindingsSurviveScopeInvalidationAndBodyOnlyRequests covers
// continuity independent of scope eligibility: a recorded changes-requested
// review whose scope contract no longer matches cannot anchor incremental
// scope, yet its findings stay in the full-fallback plan and reviewer handoff,
// and a later body-only request adds to them instead of replacing them.
func TestDaemonNativeFindingsSurviveScopeInvalidationAndBodyOnlyRequests(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	baseSHA, head1SHA := initStrictIntegrationGitRepo(t, repoDir)
	const prURL = "https://github.com/acme/app/pull/10"
	ghFake := newStrictFakeGitHubServer(t)
	ghFake.setBase(10, baseSHA)
	ghFake.setHead(10, head1SHA)
	store, revSvc, rt, _ := startRealProductionStrictHarness(t, dataDir, repoDir, "unused-owner-token-32-characters-xx",
		reviewauthority.StrictPilotConfig{}, config.StrictReviewReceiptConfig{}, ghFake, nil, nativeIncrementalOn)
	defer func() { _ = store.Close() }()
	pr := domain.PullRequest{URL: prURL, Provider: "github", Host: "github.com", Repo: "acme/app", HeadRepo: "acme/app",
		Number: 10, BaseSHA: baseSHA, HeadSHA: head1SHA, Author: "worker-human"}
	worker := seedDaemonWorkerAndPR(t, store, "proj-1", repoDir, pr, "rt-native-continuity")

	trigger := func() domain.ReviewRun {
		t.Helper()
		out, err := revSvc.TriggerAutoWithOptions(ctx, worker, reviewcore.TriggerOptions{PRURL: prURL})
		if err != nil || len(out.CreatedRuns) != 1 {
			t.Fatalf("trigger = (%q, %v)", out.SkipReason, err)
		}
		return out.CreatedRuns[0]
	}
	submit := func(run domain.ReviewRun, body string, comments ...githubreview.Comment) {
		t.Helper()
		if _, err := revSvc.SubmitMany(ctx, worker, []reviewsvc.SubmittedReview{{
			RunID: run.ID, Verdict: domain.VerdictChangesRequested, Event: githubreview.EventRequestChanges, Body: body, Comments: comments,
		}}); err != nil {
			t.Fatalf("submit %s: %v", run.ID, err)
		}
	}
	newHead := func(body, msg string) {
		t.Helper()
		sha := commitStrictRepoHead(t, repoDir, guardSource(body), msg)
		pr.HeadSHA = sha
		ghFake.setHead(10, sha)
		writePR(t, store, pr)
	}

	run1 := trigger()
	findingA := githubreview.Comment{Path: "backend/app.go", Line: 4, Side: "RIGHT", Body: "Finding A: Guard must validate the token format."}
	submit(run1, "Needs validation.", findingA)

	// Invalidate scope eligibility: the recorded baseline now carries an older
	// scope contract. That is not a resolution of finding A.
	rawDB, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	stored1, _, err := store.GetReviewRun(ctx, run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := rawDB.ExecContext(ctx, `UPDATE review_run SET review_evidence_json = replace(review_evidence_json, ?, 'sha256:older-scope-contract') WHERE id = ?`,
		stored1.ReviewPlan.PolicyHash, run1.ID); err != nil {
		t.Fatal(err)
	} else if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("scope invalidation touched %d rows", n)
	}
	_ = rawDB.Close()

	newHead("v != \"\" && validToken(v)", "round 2")
	run2 := trigger()
	idA := nativeFindingIDFor(findingA)
	if run2.ReviewPlan.Mode != domain.ReviewPlanModeFullFallback || run2.ReviewPlan.FallbackReason != "policy_changed" ||
		len(run2.ReviewPlan.Native.Carried) != 1 || run2.ReviewPlan.Native.Carried[0].ID != idA ||
		run2.ReviewPlan.Native.Carried[0].Body != findingA.Body {
		t.Fatalf("run2 plan = %+v carried=%+v, want policy_changed fallback still carrying finding A", run2.ReviewPlan, run2.ReviewPlan.Native.Carried)
	}
	assertReviewerSawText(t, rt, dataDir, idA)
	assertReviewerSawText(t, rt, dataDir, findingA.Body)

	// A body-only request for a distinct finding B joins A instead of replacing it.
	const bodyB = "Finding B: the retry path leaks the connection."
	submit(run2, bodyB)
	newHead("v != \"\" && validToken(v) && len(v) < 64", "round 3")
	run3 := trigger()
	if run3.ReviewPlan.Mode != domain.ReviewPlanModeIncremental && run3.ReviewPlan.Mode != domain.ReviewPlanModeFullFallback {
		t.Fatalf("run3 plan = %+v", run3.ReviewPlan)
	}
	var sawA, sawB bool
	for _, finding := range run3.ReviewPlan.Native.Carried {
		sawA = sawA || finding.ID == idA
		sawB = sawB || (finding.Path == "" && finding.Body == bodyB)
	}
	if !sawA || !sawB || len(run3.ReviewPlan.Native.Carried) != 2 {
		t.Fatalf("run3 carried %+v, want A and body-only B", run3.ReviewPlan.Native.Carried)
	}
	// B cannot be scoped to a file, so the run is a full review.
	if run3.ReviewPlan.Mode != domain.ReviewPlanModeFullFallback || run3.ReviewPlan.FallbackReason != "active_finding_scope_unknown" {
		t.Fatalf("run3 plan = %+v, want the safe full fallback for an unscopable finding", run3.ReviewPlan)
	}
	assertReviewerSawText(t, rt, dataDir, bodyB)
}

func nativeFindingIDFor(c githubreview.Comment) string {
	return reviewcore.NativeFindingID(c.Path, c.Line, c.Side, c.Body)
}

func containsCarried(carried []domain.NativeCarriedFinding, id string) bool {
	for _, finding := range carried {
		if finding.ID == id {
			return true
		}
	}
	return false
}
