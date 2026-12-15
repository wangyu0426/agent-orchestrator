# Muse remote worker (experimental, default off)

Status: design plus an unwired contract slice. No live dispatch exists
and no daemon configuration enables it: nothing registers a harness,
chat driver, reviewer, or routing target, and no environment variable
turns it on. Do not merge or deploy this as a live integration without
the follow-up slices and acceptance gates in this document.

## Summary

A remote Muse worker is an externally hosted agent that executes in its
own filesystem, under its own GitHub identity, with its own native
tools. AO communicates with it over ACP (Agent Client Protocol) through
a local adapter process; ACP is communication only. AO dispatches a task
envelope, observes GitHub facts, and owns review and dependency
release. The remote worker owns runtime, session, and process execution,
and delivers evidence as a branch and pull request authored by its own
identity.

This is distinct from the existing `muse` harness, which is the local
Muse Code CLI TUI adapter
(`backend/internal/adapters/agent/muse`). Muse Personal (remote) and
Muse Code (local) are different products with different entitlements;
this design must not conflate them or reuse the local adapter's binary,
auth, hooks, or reviewer mapping.

## Why this is not a plain ACP registration

Code-to-delta inspection of `main` found that registering another ACP
harness would be unsafe without larger changes:

- **Local worktree path is load-bearing.** `chatdriver/acp` requires an
  absolute `WorkspacePath`, sends it as ACP `session/new` `cwd`,
  validates additional directories against the local filesystem, derives
  the persistent-host workdir and ownership fingerprint from it, and
  `session_manager.Spawn` always creates and provisions a local
  worktree before any controller launches. A remote worker has no such
  path; sending one leaks host layout and names a tree that does not
  exist remotely.
- **Environment and credentials flow to the agent process.** ACP launch
  merges the daemon's full environment, rotates launch credentials into
  it, and forwards local MCP server commands with secret env/headers.
  None of that may cross to a remote worker with its own identity.
- **No unknown-outcome turn state.** Prompt failures classify as
  `Failed` or `Interrupted` and free the conversation. For remote
  execution, a post-submission disconnect, timeout, stall, or
  cancel-without-terminal-result is ambiguous: the work may still be
  running or may already have published. Classifying it as failed and
  allowing another dispatch risks duplicate remote execution.
- **Approvals cannot be honestly claimed.** AO's chat production floor
  requires streaming, approvals, interrupt, and resume. Remote Muse
  approvals surface in its own UI; the adapter prototype
  (`wangyu0426/muse-acp-adapter` PR #1) detects them heuristically and
  emits thought updates, which is not a formal ACP
  `session/request_permission` AO can park for a human. Declaring the
  approvals capability would be false; omitting it fails the floor for
  mutating sessions. This needs an owner decision, not a workaround.
- **PR discovery rejects the worker identity today.** SCM discovery
  attaches a PR only when the author is the human identity or the
  brokered Worker App actor and the branch matches a session branch.
  A PR authored by a dedicated remote-worker account is currently
  unclaimed, and explicit claim requires a local workspace.
- **Reviewer inheritance would break independence.** The local `muse`
  harness maps to `ReviewerMuse` for unattended review. A remote worker
  must never inherit that mapping: the identity that authors a PR must
  not review it.
- **Storage and vocabulary are threaded.** A new harness value needs a
  domain constant, `AllHarnesses` inclusion, a SQLite `CHECK`-widening
  migration, spawn/lifecycle handling, and chat-registry parity. There
  is no execution-location dimension on sessions today (`chat|tui`
  mode only).

## Scope boundaries

- **Outside Execution OS V2.** Issue #186 and
  `docs/execution-os-v2/` explicitly defer remote execution nodes and
  new providers (ADR V2-1: remote workspace custody, credential
  delegation, fencing, and recovery across trust domains are
  unresolved). This experiment is not a V2 card, does not modify the
  #188 delivery DAG or any approved manifest, and must not be
  registered in default routing or intake.
- **Delegated execution ownership stays with #151.** Issue #151 owns
  event-delegated external execution: durable delegated state/journal,
  single-flight pool, reconciliation, and external PR intake
  (#152–#155). A Muse remote attempt must plug into those semantics
  rather than building a parallel journal or dispatcher.
- **Adapter readiness is a gate.** `muse-acp-adapter` PR #1 is an ACP
  stdio shell with fake transport and an unqualified experimental
  browser backend; PR #2 is smoke-test evidence from one manually
  supervised session. Live authorization, completion/cancellation
  accuracy, approval semantics, dependency integrity, and AO
  interoperability remain unverified. Fake transport must never be
  registered as a live worker.
- **Human authority unchanged.** Human merge authority, approval
  boundaries, reviewer independence, exact-head evidence contracts, and
  DAG manifest approval are preserved. Automation never injects input
  into an approval-blocked session and never auto-approves.

## What this slice implements

`backend/internal/museremote` is an isolated contract package with no
dispatch wiring and no daemon configuration. It defines how a Muse ACP
transport and independently observed GitHub facts map onto the existing
delegated contract (#151/#153/#155); it is not a second lifecycle,
journal, dispatcher, or SCM observer.

- **Contract inputs** (`config.go`): expected worker login and
  repository allowlist as plain values a future owner-approved opt-in
  route would supply. Nothing loads them from the environment.
- **Task envelope** (`envelope.go`): task ID, idempotency key,
  repository (allowlisted), base ref, pinned base SHA, AO-generated
  branch, optional issue linkage, bounded instructions. Structured
  fields that look like local paths are rejected. No local worktree
  path, MCP server, or credential is representable in the envelope.
- **Separate turn and delivery dimensions** (`state.go`): ACP turn
  state (`submitted`, `awaiting_approval`, `turn_ended`,
  `not_submitted`, `unknown`) is distinct from delegated milestones
  classified only from independently observed SCM facts
  (`ack_observed` for a matching draft PR, `reviewable` for ready,
  `approved_awaiting_human`, `blocked_closed_unmerged`,
  `unknown_held`, `completed_verified_merge`, `owner_resolved`).
  Transport outcomes carry no evidence field by construction.
- **Occupancy** (`gate.go`): concurrency one, retained through turn
  end, draft ACK, ready/review handoff, approval, timeout, unknown
  outcomes, proven-not-submitted, and closed-unmerged. Occupancy
  releases only on verified merge into the expected base or explicit
  audited owner resolution, per #153/#155. All transitions and evidence
  publication are atomic under one pool mutex; callers receive value
  snapshots, never mutable pointers into pool state.
- **Observation classification**: repo, same-repo head, expected
  branch/base, issue linkage, actual worker identity, current exact
  head, and draft/ready/closed/merged state are validated before a PR
  binds to a dispatch. Approval is pinned to the observed head; a new
  head without fresh approval downgrades to reviewable. Zero or
  multiple matching candidates hold for reconciliation/operator
  decision; ambiguity never binds by guessing.
- **Evidence ownership**: repository/branch ownership is unique per
  dispatch identity for the life of the pool, including after occupancy
  release, and a PR binds to the first dispatch it is successfully
  observed for. A different dispatch can neither reuse the branch nor
  replay the bound PR — including an already-merged PR — to complete
  itself; the owning dispatch may keep reconciling/reworking on its
  original PR. This is prototype-local, in-memory protection only:
  durable ownership, restart-safe replay protection, authoritative
  current-head observations, and real dispatch correlation remain
  required integration gates owned by #153/#155.

Observed Muse behavior: an ACP `end_turn` may precede asynchronous
background messages or human decision widgets. Turn end therefore
proves neither delivery nor liveness nor completion, and unknown
outcomes stay held. A deterministic `FakeTransport` supports contract
tests only.

Focused tests cover envelope rejection (including local paths),
occupancy retention across every non-release milestone, evidence
attribution and mismatch holding, ambiguous candidates, exact-head
approval invalidation, invalid transitions, and genuinely concurrent
dispatch/outcome/observation/snapshot traffic under the race detector.

## Configuration (proposed, not implemented)

No configuration exists yet; the unused live daemon gate from the first
revision of this PR was removed in review. A future opt-in route should
be daemon-scope, default off, and fail-closed, mirroring the GitHub App
identity block, with per-project tri-state opt-in on top: daemon
enablement alone must never route a project's work remotely. Proposed
shape, for the follow-up slice that actually consumes it:

```sh
AO_MUSE_REMOTE_ENABLED=on
AO_MUSE_REMOTE_ADAPTER_COMMAND=/absolute/path/to/muse-acp-adapter
AO_MUSE_REMOTE_WORKER_LOGIN=<dedicated-worker-github-login>
AO_MUSE_REMOTE_REPOSITORIES=owner/repo[,owner/other-repo]
```

## Follow-up slices (dependency order)

1. **Durable delegated journal integration.** Persist intent,
   idempotency key, branch, base SHA, turn state, and milestone before
   dispatch, in the #153 journal, so daemon restart sees the occupied
   or held dispatch and refuses a second one. This package's in-memory
   pool defines semantics only; it must not become a second journal or
   lifecycle authority.
2. **Execution-location session dimension.** Typed local/remote field
   with migration; remote spawn seeds branch ownership without a local
   worktree, provisioning, hooks, or runtime. Lifecycle, kill/restore,
   activity, and reaper dispatch on execution location. Remote harness
   is explicit-only, never a default, never a quota-failover target,
   and never inherited as reviewer.
3. **ACP transport seam.** A `muse-remote` chat binding building
   `chatdriver/acp.Config` directly (not `nativeacp`, whose
   binary/auth/env assumptions are local): opaque remote workspace
   instead of local `cwd`, empty additional directories and MCP
   servers enforced, allowlisted adapter environment (no daemon env
   inheritance), pinned adapter identity via `ValidateInitialize`,
   permission modes AO cannot enforce remotely rejected rather than
   downgraded, and an unknown-outcome classification hook so ambiguous
   prompt results hold instead of failing. No `FreshIfMissing` fresh
   restart and no startup retry for remote sessions.
4. **SCM attribution and claim.** Extend the existing SCM observer
   (#155) author eligibility to the configured worker login, scoped to
   the repository allowlist, branch ownership, and same-repo head/base;
   allow explicit claim without a local workspace only for
   remote-execution sessions. Attribution remains provider-observed PR
   facts pinned to exact head; no second SCM observer or poller.
5. **Approval contract decision.** Owner decision on how remote
   approvals surface: formal ACP permission requests forwarded to the
   operator, or an explicitly bounded experiment mode that does not
   claim the approvals capability. Heuristic UI detection is not an
   approval channel.
6. **Adapter qualification.** Independent review of the adapter,
   dependency lock/integrity, verified completion/cancellation,
   credential storage that is not plain text, repository-scoped worker
   credentials, and one authorized end-to-end task producing a
   verifiable PR and CI result on a test repository.

## Failure matrix

| Failure | Required behavior |
| --- | --- |
| Disconnect/timeout/stall after submission | `unknown_held`; occupancy retained; reconcile from observed PR facts or audited owner resolution; never auto-retry |
| ACP `end_turn` before async background messages/widgets | Turn dimension only; no milestone, no release; later messages/approvals and SCM observation still reconcile the same dispatch |
| Draft ACK, ready PR, or current-head approval | `ack_observed` / `reviewable` / `approved_awaiting_human`; occupancy retained; approval never merges |
| PR closed without merge | `blocked_closed_unmerged`; occupancy retained pending audited owner resolution |
| Completion claimed by transport without PR evidence | No milestone change; transport claims are not evidence |
| PR authored by non-worker identity | Evidence rejected; held; attribution is not reassigned |
| Remote approval pending | `awaiting_approval`; slot retained; human acts in remote UI; AO never auto-approves or injects input |
| Cancel requested, no terminal result | `unknown_held`; occupancy retained until verified merge or audited owner resolution |
| Remote publishes after cancel/held | Reconcile by observed PR; do not dispatch replacement work until resolved |
| Daemon restart with active/held submission | Ledger restores the held slot; second dispatch refused |
| Worker credential expiry/revocation | Fail closed; no fallback to operator, Worker App, or personal credentials |
| Duplicate PRs for one branch/task | Ambiguity stays unclaimed/held for explicit operator resolution |
| Stale merged PR replayed against a later dispatch | Branch reuse rejected at admission; bound PR replay rejected and held; only the owning dispatch reconciles on its original PR |

## Acceptance gates for live dispatch

- Owner approval of this design and of the approval-contract decision.
- Delegated-state ownership (#151/#153) available or explicitly
  superseded by owner decision; no parallel authority.
- Durable ledger, execution-location dimension, transport seam, and
  SCM attribution slices merged with tests, all default-off.
- Adapter independently reviewed and qualified on a test repository:
  one real authorized task, draft PR by the worker identity, CI
  evidence read back at exact head, independent reviewer (distinct
  identity), human merge.
- Ambiguous-outcome drills: disconnect mid-prompt, duplicate PR,
  publish-after-cancel, daemon restart while held. Each must hold
  without duplicate execution.
- Existing local workers, routing, quota failover, reviewer selection,
  and desktop/CLI behavior unchanged with the gate off and on.
