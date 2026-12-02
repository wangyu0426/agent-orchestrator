# Worker quota failover

Worker failover is a daemon-wide opt-in. It applies to tracker intake, scheduled
workers, and workers spawned by another AO session. Each project's existing
worker harness, model, and reasoning effort are the default primary. AO checks
routes in configuration order and skips a route when a current applicable
quota window is exhausted.

## Precedence

1. **Explicit spawn overrides** — manual task creation, or any explicit spawn
   harness, account, model, interface (`--mode`), native mode, or reasoning
   effort — take precedence and bypass worker quota routing.
2. **Selected worker quota route** (`AO_WORKER_QUOTA_PRIMARY` if set, otherwise
   the project's worker settings as primary, followed by
   `AO_WORKER_QUOTA_FALLBACKS` in order): the selected route's `harness`,
   `model`, `effort`, and optional `mode` override project defaults and the
   daemon's default session interface.
3. **Daemon and project defaults** — when a route omits `mode`, AO resolves the
   session interface from the daemon default (falling back to TUI if default
   Chat is unavailable for that harness, or Chat if the harness is Chat-only).

Interactive task creation and explicit manual overrides continue to use their
own settings.

## Role-specific policies (Worker, Reviewer, Orchestrator)

Quota failover can be opted into independently per role. All enabled roles share
the same Quotum hub cache (`AO_QUOTUM_*`) and durable native refusal evidence,
so a shared provider or account limit (such as Codex weekly quota exhaustion) is
respected consistently across Worker, Reviewer, and Orchestrator.

| Role | Toggle | Optional primary | Ordered fallbacks |
| --- | --- | --- | --- |
| Worker | `AO_WORKER_QUOTA_FAILOVER=on` | `AO_WORKER_QUOTA_PRIMARY` | `AO_WORKER_QUOTA_FALLBACKS` |
| Reviewer | `AO_REVIEWER_QUOTA_FAILOVER=on` | `AO_REVIEWER_QUOTA_PRIMARY` | `AO_REVIEWER_QUOTA_FALLBACKS` |
| Orchestrator | `AO_ORCHESTRATOR_QUOTA_FAILOVER=on` | `AO_ORCHESTRATOR_QUOTA_PRIMARY` | `AO_ORCHESTRATOR_QUOTA_FALLBACKS` |

Each target object supports:
- `"harness"` (required): known agent harness (or reviewer harness for Reviewer).
- `"model"` (optional): provider model ID; omitted uses the provider default.
- `"effort"` (optional): reasoning effort.
- `"mode"` (optional): `"chat"` or `"tui"`.
- `"account"` (optional, Worker and Orchestrator): saved AO agent account ID.
  Repeated harnesses with different models or distinct saved accounts are
  allowed and evaluated in order; computer-login Quotum bindings do not falsely
  block a distinct saved account. Reviewer routes do not support `"account"`
  overrides and reject them at configuration load.

### Multi-role example

```sh
# Worker: prefer a fast model with ordered fallbacks
export AO_WORKER_QUOTA_FAILOVER=on
export AO_WORKER_QUOTA_FALLBACKS='[{"harness":"agy","model":"your-worker-agy-model","mode":"tui"}]'

# Reviewer: independently prefer stronger models
export AO_REVIEWER_QUOTA_FAILOVER=on
export AO_REVIEWER_QUOTA_PRIMARY='{"harness":"codex","model":"your-codex-review-model","effort":"high"}'
export AO_REVIEWER_QUOTA_FALLBACKS='[{"harness":"agy","model":"your-agy-review-model","mode":"tui"}]'

# Orchestrator: independent route order
export AO_ORCHESTRATOR_QUOTA_FAILOVER=on
export AO_ORCHESTRATOR_QUOTA_PRIMARY='{"harness":"codex","model":"your-codex-orch-model","effort":"high"}'
export AO_ORCHESTRATOR_QUOTA_FALLBACKS='[{"harness":"agy","model":"your-agy-orch-model","mode":"tui"}]'
```

### Reviewer and Orchestrator recovery semantics

- **Reviewer.** Automatic reviews bypass quota routing when a session sets an
  explicit `ReviewerHarness`. When quota failover selects a fallback reviewer,
  AO deduplicates across harnesses on the same PR HEAD (never starting a
  duplicate pass when a review is already running, approved, or requesting
  changes on that SHA). If all reviewer routes are exhausted, AO defers the
  review with a reset-aware retry deadline (`reviewer_quota_deferred`) and never
  fabricates approval or authorizes merge.
- **Orchestrator.** Automatic orchestrator launches select the first eligible
  route; if all routes are exhausted, AO defers before creating a session or
  worktree (`WORKER_QUOTA_DEFERRED` with reset-aware retry deadline). If an
  in-flight orchestrator hits a confirmed quota failure, AO records the native
  refusal and **parks** the session safely rather than forcing an automatic
  in-flight switch, preventing duplicate worker dispatches or replayed actions.

## Configuration

Set the following environment variables for the AO daemon and restart it.
The optional primary takes precedence over every project's worker settings.
A target with an omitted model or effort uses the target provider's default.
An optional `"mode"` (`"chat"` or `"tui"`) pins the session interface for new
workers admitted on that route; omitting `"mode"` preserves default behavior.
Invalid mode values and incompatible harness/mode combinations (such as `"tui"`
on a Chat-only harness or `"chat"` on a harness without a Chat driver) are
rejected at configuration load.
Use the model IDs accepted by the chosen harness.

```sh
export AO_WORKER_QUOTA_FAILOVER=on
export AO_WORKER_QUOTA_FALLBACKS='[{"harness":"agy","model":"your-agy-model-id","mode":"tui"}]'
# Optional AO-wide primary override
export AO_WORKER_QUOTA_PRIMARY='{"harness":"codex","model":"your-codex-model-id","effort":"high"}'
```

### Rollout example (Codex primary with AGY TUI fallback)

To keep Codex as the primary worker harness and fall back to AGY Hydrogen Low
in Terminal UI mode when Codex weekly quota is exhausted:

```sh
export AO_WORKER_QUOTA_FAILOVER=on
export AO_WORKER_QUOTA_FALLBACKS='[{"harness":"agy","model":"gemini-4-hydrogen-low","mode":"tui"}]'
export AO_QUOTUM_URL='https://quotum.example.com'
export AO_QUOTUM_BOARD='board-id'
export AO_QUOTUM_SESSION_FILE='/path/to/private/quotum-session'
export AO_QUOTUM_BINDINGS='{
  "codex":{"sourceId":"codex-source-id"},
  "agy":{"sourceId":"agy-source-id","modelGroups":{"gemini-4-hydrogen-low":["gemini:session","gemini:weekly"]}}
}'
```

When `"mode":"tui"` is configured, AO admits the route using TUI prerequisites
(installed binary and terminal runtime) without requiring AGY ACP Chat
authentication, and launches the worker directly in TUI. Optional AI task naming
is best-effort and falls back to a deterministic prompt slug if background Chat
naming is unavailable.

AO can run without Quotum. A confirmed Codex Chat refusal with a known
rolling reset can defer new work for the same model on the computer login.
For an omitted Codex model, AO reads the configured default from an ephemeral
read-only thread and pins that concrete model for the launch. If discovery
cannot identify the model, native evidence for a specific model leaves that
route eligible. With no confirmed quota evidence a route remains eligible. A missing reading,
stale snapshot, expired window, authentication error, transport error, or
transient throttle is treated as unknown quota. If none of the configured routes can launch, AO
reports that no route is ready. An AO-wide primary override replaces the
project default in the admission policy.

### Optional Quotum hub

Use the [self-hosted Quotum hub](https://github.com/padurets/Quotum), with a
board that can see the subscriptions AO runs under. AO reads the hub's
[`GET /api/overview?board=…` dashboard projection](https://github.com/padurets/Quotum/blob/7b9c8af7fc811b5859b39c3f3c81da9269ca2895/spec/dashboard-v1.md).
AO sends the existing `quotum_session` cookie over HTTPS or loopback HTTP.
It reads cached observations and issues no refresh, login, or mutation requests.

```sh
export AO_QUOTUM_URL='https://quotum.example.com'
export AO_QUOTUM_BOARD='board-id'
export AO_QUOTUM_SESSION_FILE='/path/to/private/quotum-session'
export AO_QUOTUM_BINDINGS='{
  "codex":{"sourceId":"codex-source-id"},
  "agy":{"sourceId":"agy-source-id","modelGroups":{"your-agy-model-id":["gemini:session","gemini:weekly"]}}
}'
```

Store only the cookie value in the session file and keep the file private to the
daemon user. Renew the file and restart the daemon when the hub session expires.
The board selection defaults to the hub's first board for that account.

Copy each source ID and the relevant window IDs from your board's overview.
Map the top-level source for each harness to the computer login AO uses. To
bind a saved AO account, add its exact account ID under that harness's accounts
map with its own sourceId, modelGroups, and reserveFloors. AO ignores a source
binding for saved accounts that do not have an exact account ID match.
Unscoped windows apply to every model on that source. For model groups such as
Antigravity's Gemini and third-party pools, list each applicable window ID for
each configured model. Use an empty model key to bind scoped windows for a
provider-default model. Models that share a pool should reference the same window
IDs. AO treats fresh 100% readings as exhausted until the reported reset or the
snapshot loses freshness, whichever comes first. Board source IDs and window
schema are tied to the Quotum hub release.

### Optional worker reserve floors

Each Quotum binding may set reserveFloors, a map from stable bucket/window ID
to a minimum remaining percentage. The binding's sourceId identifies the
account or provider pool; its reserve floors apply only to fresh buckets from
that source. For model-scoped buckets, include the same IDs in that model's
modelGroups entry. Omit reserveFloors to keep the existing exhaustion-only
behavior. Reserve floors apply only when worker quota failover is enabled with
AO_WORKER_QUOTA_FAILOVER=on; they do not change reviewer or orchestrator
routing.

This illustrative configuration shows independent Codex 5-hour/weekly and AGY
Gemini 5-hour/weekly floors. The numbers and IDs are examples: copy actual bucket
IDs and units from the configured Quotum board, and choose thresholds for the
specific account. AO does not install or enable these values by default.

    export AO_QUOTUM_BINDINGS='{
      "codex":{
        "sourceId":"your-codex-account-source",
        "reserveFloors":{"session":20,"weekly":10},
        "accounts":{
          "your-saved-account-id":{
            "sourceId":"your-saved-codex-source",
            "reserveFloors":{"session":15,"weekly":5}
          }
        }
      },
      "agy":{
        "sourceId":"your-agy-account-source",
        "modelGroups":{
          "your-gemini-model":["gemini:session","gemini:weekly"]
        },
        "reserveFloors":{"gemini:session":20,"gemini:weekly":10}
      }
    }'

Quotum's used percentage is converted to remaining percentage. A route passes
only when every applicable configured bucket has fresh evidence and its
remaining value is strictly greater than that bucket's floor. A shared account
bucket therefore applies to every model mapped to it. At or below a floor the
route is excluded as quota_reserved; confirmed full exhaustion remains
quota_exhausted. AO tries only the already-authorized configured fallbacks.
If every route is blocked, tracker intake uses its existing durable deferral and
rechecks using current quota evidence.

For a configured floor, missing or stale bucket evidence is
quota_evidence_unavailable: that route cannot prove it is above the floor.
Other routes with no configured floor keep the existing unknown-quota behavior.
A window reset is only a recheck hint. A fresh 5-hour reading cannot clear a
weekly reserve, and a predicted reset or expired snapshot cannot release a
reserve deferral without a new observation above every applicable floor.

The existing WORKER_QUOTA_DEFERRED error details and tracker intake logs expose
the admission decision and per-bucket ID, observed remaining value, configured
floor, freshness, and bucket decision. This is a soft admission guard: concurrent
launches can use the same observed snapshot, and already-running sessions plus
authorized reviewer/orchestrator work can continue consuming the pool. AO does
not estimate task cost, reserve quota in advance, or guarantee a provider-side
allocation. Confirm the provider/account sharing semantics, window identifiers,
and observation units before enabling a floor.

## Exhaustion and recovery

- **New workers.** The first eligible route is selected at spawn. On exhaustion
  AO returns `WORKER_QUOTA_DEFERRED` before creating a session or worktree.
  Tracker intake retains the assigned issue and retries through its periodic
  reconciliation. Scheduled runs retain their original occurrence and retry
  after one minute. A recovered primary takes precedence on the next spawn. A
  healthy fallback keeps running.
- **Chat workers.** AO recognizes Codex's native `usageLimitExceeded` failure.
  For a settled turn it can use an eligible cross-provider Chat driver, including
  AGY on installations with its Chat driver available and a compatible approval
  mode. The switch retains the AO session, worktree, issue and PR associations,
  and canonical history. The target starts a new native conversation with the
  handoff note and a continuation prompt. AO saves the order of remaining routes
  at admission, so a worker that started on a fallback can only move forward
  in its original order. Changes to route order apply to new workers.
  One durable attempt per session prevents repeated switching, including after
  daemon restart. If interrupted after
  switching, inspect the active provider and send a continuation in that session.
  Remaining fallback routes that pin `"mode":"tui"` are not reinterpreted as Chat
  for an in-flight Chat session; if no Chat-compatible fallback remains, the
  session parks safely for manual recovery.
- **Parking.** An unsupported or unavailable fallback leaves the failed turn
  available for manual recovery. AO stops the provider when existing idle and
  ownership checks permit it. Terminal UI workers with a confirmed Codex
  transcript failure use this path because automatic terminal replacement
  requires conclusive rollback of a failed target launch. Resume the existing
  session or use its provider switch controls. No separate worktree is created.
  Pending Chat input, queued work, and user-armed usage-limit auto-resume take
  precedence over automatic switching.

### Tracker intake deferrals

#14/#21 already routed automatic tracker intake through the worker quota policy:
an all-routes-exhausted result happened before session or worktree creation, and
the still-open assigned issue appeared in later tracker polls without another
assignment event. Before this change, the retry deadline lived only in an
in-memory project backoff, one blocked issue stopped the rest of that project
scan, and intake retained no task-specific quota evidence.

Intake now stores one SQLite deferral per `(project, canonical issue ID)` with
the ordered effective route constraints, normalized quota windows, pending
reason, last observation time, reset hint and next check. The reset is only a
wake-up hint: each due retry passes through the existing spawn admission and
quota policy again, so any still-fresh exhausted 5-hour, weekly or shared pool
continues to block dispatch. Missing or stale evidence keeps the existing
unknown-quota behavior and is never logged as a confirmed recovery. The next
check is bounded to five minutes, or sooner when an observed reset is nearer;
this also lets a fresh manual-reset observation release work ahead of forecast.

Each poll rechecks issue assignment/open state and dependency admission before
retrying. Deferrals clear when an issue is cancelled, unassigned, already has a
session, becomes dependency-blocked, or successfully dispatches. A quota-blocked
issue does not stop other ready issues in the batch. Pending logs include the
reason, next check, reset hint, last quota observation and route constraints;
the actual selected harness/model/effort is logged on dispatch and remains
visible through the existing session read model. Authentication, transport,
route-readiness and concurrency failures are not persisted as quota exhaustion.

This uses the existing tracker intake poll loop and admission path; it does not
add a second scheduler or a new public pending-task endpoint. Intake still needs
the daemon gate and project tracker-intake policy enabled. Live Codex/AGY reset
behavior remains unverified; CI uses fake quota and tracker fixtures.

## Diagnosing and recovering paused launches

Repeated identical configuration or authentication failures (3 consecutive
failures) pause only the failing effective route configuration `(project,
harness, model, effort, mode)` rather than poisoning the configured primary or
unrelated routes. Healthy alternative routes remain eligible according to policy.

To inspect active pauses without modifying credentials or sessions:

- Check daemon logs for `worker quota selected configured route` and
  `session: automatic launch configuration paused` (both record the effective
  `harness`, `mode`, and `code`).
- Query `GET /api/v1/projects` and inspect each project's `autoSpawnPauses`
  list (showing `harness`, `model`, `effort`, `mode`, `errorCode`, `message`,
  `failures`, and `pausedAt`).

To recover from a pause without deleting credentials or sessions:

- **Restart the daemon** after fixing environment configuration (for example,
  switching a fallback route to `"mode":"tui"`). Pause streaks are held in
  daemon memory and clear on restart while preserving all sessions and
  credentials.
- **Run one manual session** matching the paused harness, model, effort, and
  interface; a successful manual start clears the matching pause immediately.
- **Update the project's agent/worker settings**, which invalidates the cached
  pause fingerprint for that project.
- **Wait for the 30-minute cooldown**, after which the daemon automatically
  admits one probe attempt for that configuration.

Selected non-primary routes, deferred intake, and handoff or parking reasons are
recorded in daemon logs. The session shows its active harness and model. Review
the failed turn and daemon logs using the session ID when manual recovery is
needed. Codex is the initial source of native quota refusals. Quotum can route
new workers around an exhausted AGY pool, but AO needs an authoritative native
AGY failure signal before an AGY turn can trigger automatic handoff. Live Codex
and AGY quota exhaustion and a production Quotum instance require separate live
verification. The automated suite uses deterministic quota windows and simulated
provider failures.
