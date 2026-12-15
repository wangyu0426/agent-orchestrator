# Typed review assessments

The existing review submission route accepts a version 1 typed assessment for
server-selected strict runs. The native lifecycle can prepare and pin a full
plan before launch, qualify the persisted assessment, and commit its decision
through the existing full-review ledger transaction. Production daemon wiring
leaves the server-controlled strict selector unset, so default automatic
reviews remain legacy and no live work is enrolled by this integration.

## Transport

`POST /api/v1/sessions/{sessionId}/reviews/submit` accepts `assessment` on a
single result, or on each item in `reviews`. The generated OpenAPI and frontend
TypeScript contract include the versioned assessment, coverage units, evidence
references, prior finding IDs/transitions, findings, completion, and consistency.
For a strict submission, the server ignores submitted verdict, body, provider
event, review ID and comments as decision authority. It persists the validated
assessment by run ID, then requalifies it against the current run, owner pin,
target head, prior ledger, evidence and receipts. A qualifiable assessment
reaches `CommitReviewFindingAssessment`, which atomically commits the ledger
decision, verdict, round debit and pending effect authority. Missing or
unresolved evidence commits a non-verdict hold. Identical retries replay the
stored result; a different packet cannot replace an accepted candidate.

The CLI accepts `--assessment <path|->` for a single result. Batch submissions
put `assessment` inside each item passed through `--reviews <path|->`. The
single-run `--assessment` flag cannot be combined with batch mode. The reviewer
prompt uses the same typed packet and tells the harness to copy the run ID, head,
policy pin, immutable policy definition, acceptance snapshot and digest, and plan
digest from server-issued context. Those values are never accepted as authority
from submitted JSON.

The shared reviewer launch and prompt contract covers the existing reviewer
harness registry: Claude Code, Codex, Copilot, Cursor, Kilo Code, Kimchi,
OpenCode, OpenCode 2, Kiro, Pi, Agy, Devin, Droid, Kimi, Muse, Amp, Aider,
Grok, Crush, Auggie, Cline, and Autohand. When daemon-owned GitHub submission
is configured, reviewers use the common native provider transport. A strict
task uses AO assessment submission even when that setting is off; in a mixed
queue, sibling tasks without strict context keep the existing legacy provider
flow. Runs without strict server authority otherwise keep legacy behavior.

## Admission, qualification and effects

The server determines strict mode from the persisted run and its authority. It
checks the assessment's closed schema, run ID, exact target SHA, immutable plan
digest, owner policy pin, acceptance snapshot and digest, required coverage,
evidence reference shape, and prior finding IDs. Submitted semantic claims and
declared evidence references remain reviewer-authored assertions and
coordinates until the separate qualification step verifies evidence for them.

The submitted verdict, body, provider event, review ID and comments do not
decide the authoritative result. Only the server-qualified assessment and
existing ledger reducer do. Verdict-only legacy clients cannot downgrade a
strict run. Legacy runs without server-selected strict authority preserve their
existing behavior.

The production call sites are:

- `daemon/lifecycle_wiring.go` provides the trusted owner policy and full-plan
  admission providers to `review.Engine`; the selector remains unset.
- `review.Engine.TriggerWithOptions` prepares a plan for an automatic native
  run, persists its full-plan digest and authority before launch, pins the owner
  snapshot, and revalidates it before launch and restart.
- `service/review.Service.submitStrictAssessment` validates and durably records
  ingress, qualifies the stored packet, and calls the existing
  `CommitReviewFindingAssessment` storage boundary.
- `storage/sqlite/store.CommitReviewFindingAssessment` checks strict run and
  owner-pin state in the same transaction that applies the reducer, ledger,
  verdict, round debit and pending native effects.

`LoadValidatedAssessmentIngress(ctx, workerID, runID)` reloads and revalidates
the stored candidate. `QualifyFullAssessment(ctx, workerID, runID)` revalidates
the current owner policy pin, provider PR identity, authoritative prior ledger
obligations, retained evidence and producer receipts before constructing a
bounded `reviewledger.FullRecord`. A missing native publisher leaves the
candidate pending. Missing or invalid receipts become explicit qualifier
missingness and cannot produce a verdict. Native handoff and publication use
the existing durable reconciliation path after commit.

The qualifier checks source-span bytes, Git blob IDs, repository paths and line
ranges against the immutable target snapshot. This proves the referenced bytes
and coordinates only. Files larger than 8 MiB remain unqualified. Assessment
packets are capped at 1 MiB, with bounded reference, finding, coverage and
witness-evidence counts. Reviewer claims about semantics, reachability, impact or
coverage stay explicit; a valid span or reviewer assertion cannot qualify those
claims. Coverage requires a daemon-resolved trusted receipt bound to the run,
PR, head, plan, policy, producer, subject digest and exact coverage unit. A
missing receipt provider, unresolved receipt, unverifiable comparison or other
uncertainty produces a sealed hold record. No production trusted-receipt source
is wired yet, so receipt-backed coverage remains unqualified until a separate
producer integration supplies that authenticated source. Historical source
spans outside the retained target tree also remain unqualified unless a trusted
comparison receipt supports the relevant witness. The record seal supports
deterministic replay; it is not evidence of correctness by itself.

The native path validates the exact provider target and actor identity
read-only before commit. After commit, the existing recovery path stores pending
publication and handoff state and rechecks the exact PR head and ownership
before effects. Tests cover failed publication across restart, replay of pending
effects after a crash, duplicate submission, target changes, manual takeover,
and final-round handoff suppression. This qualifies the current recovery
boundary; it does not implement the full #204 DAG or every future strict-mode
recovery scenario. Independent human GitHub feedback remains on its existing
provider path. Approval and merge remain manual.

The legacy automatic verdict transaction records a typed shadow evaluation
row with `kind=missing` and `reason=no_server_selected_full_plan` when no strict
plan was admitted. It is tied to the actual completed automatic run and causes
no extra provider write, worker send, notification, dispatch, model call,
verdict, or allowance debit. Strict runs do not write this legacy missingness
row.

Strict source selection is server-controlled. Incremental selection is an
explicitly injected qualification capability that defaults off and is not wired
by production daemon construction. When enabled by an offline qualification
test, the planner can issue a bounded, content-addressed impact plan from a
trustworthy covered baseline. The reviewer receives an immutable selected
snapshot and narrowed patch; restart and harness changes reload the same scope
by its durable digest. Qualification and the atomic ledger reducer enforce the
selected paths while preserving active finding obligations and selected
resolved history. Missing coverage, uncertain reach, policy/base drift, stale
objects, and any bound overflow take the existing full-fallback path. A
fallback cannot clear a hold, add a verdict/debit, or create a second reviewer
pass. No live cohort is enrolled. The trusted receipt provider is also not
wired, so assessments without verifiable receipts hold without a verdict or
debit. Comparative replay and rollout qualification remain in #181 and require
separate owner approval.

## Convergence diagnostics and replay limits

`GET /api/v1/sessions/{sessionId}/reviews/convergence?prUrl=<url>&limit=<n>`
returns a bounded page of persisted per-run facts. The caller must explicitly
request this route and name one PR; the default is 20 runs and the maximum is
50. Results are newest first with a stable run-ID tie break. If `hasMore` is
true, pass `nextBeforeRunId` back as `beforeRunId` to continue the replay. The
store filters by worker session and canonical PR identity using bounded
scheme/host aliases, then reads each page in one read-only SQLite snapshot. This
route does not call the reviewer engine, reconcile reviewer processes, rerun a
reducer, publish to the provider, or send work to a worker.

Each version 1 item reports the stored plan/policy digest, baseline and reviewed
SHAs, full/incremental/fallback mode, fallback reason, verdict, assessment rule
IDs and blocking/advisory/held counts, finding transitions and states, round,
and any durable escalation reason. `findingStates` summarizes the current PR
ledger, including outstanding obligations from earlier runs; `transitionStates`
and new/resolved/reopened counts describe the selected run. Legacy rows without
a plan, assessment, or structured ledger remain marked missing with a reason.
`legacyHistoryUnknown` and `findingHistoryTruncated` keep incomplete history
visible. Usage is explicitly marked missing while worker and reviewer usage
cannot be joined to an authoritative run/attempt. The harness is recorded, but
model, effort, and a task-context digest are not; the execution comparability
field lists those gaps. The projection does not infer zero cost, safe
acceptance, review quality, or why a worker changed code.

This read API is additive and opt-in. It does not change review selection,
verdict, publication, retry, CI, merge, or round-budget behavior. Existing
clients and the default reviews list retain their current shape. To roll back,
stop calling the diagnostics route; it writes no new rows and requires no live
configuration change. An owner-controlled smoke/evaluation must separately
approve its cohort and rubric before any shadow or live use. This issue does not
enable a cohort, add a reviewer, or relax an existing gate.

The checked-in tests use controlled synthetic assessments and ledgers to verify
deterministic replay, transition summaries, late escalation facts, missingness,
and read-only behavior. They do not measure model recall, false approvals,
rework, owner interruption, completion, or cost. The available sanitized PoR
#721 history and selected AO #92/#117 review evidence are described in
`docs/review-drift.md`; they do not provide a paired model/context cohort or a
complete join from AO attempts to authoritative submissions and usage. Thus
historical policy comparisons and owner-minute/cost results remain unavailable
from repository data. The sample floors, windows, intervals, thresholds, and
stop gates in the #217 refinement remain owner-calibration proposals, not
qualification results or universal acceptance criteria.

## Contract source

The #244 comparative qualification records the available AO #92/#117 joins,
synthetic-only outcomes, remaining evidence gaps, and a minimal collection
proposal in [`review-qualification.md`](review-qualification.md). It does not
authorize a cohort, live reviewer, or rollout.

The typed schema lives in `backend/internal/reviewcontract`; request and response
shapes live in `backend/internal/httpd/controllers/reviews.go`, and named schema
registration lives in `backend/internal/httpd/apispec/specgen/build.go`. Run
`npm run api` after changing these sources to regenerate
`backend/internal/httpd/apispec/openapi.yaml` and `frontend/src/api/schema.ts`.
The CLI keeps a manual transport mirror in `backend/internal/cli/review.go`.
