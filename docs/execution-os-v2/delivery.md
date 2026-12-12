# Proposed issue specifications and dependency graph

[Brief](README.md) · [Existing issue ownership](roadmap.md) · [Contracts](design.md) · [Acceptance protocol](operations.md)

This is a backlog for review. No issues, assignments, release authority or scheduling configuration are created. Each heading is one proposed issue. The **Needs** line is its exact direct dependency set. Source paths start in [backend/internal](../../backend/internal/) unless explicitly repository-relative. The following common scope is part of **every** card.

* Branch independently from then-current main after prerequisites have merged and been verified. Ship disabled or in shadow where a later consumer is required. A fixture, adapter or migration must have a testable contract on its own. No partial cutover, duplicate writer or unguarded fallback.
* Preserve owner hash, current evidence, human merge and approval authority, permissions, configured routing, desktop and CLI behavior. Planner availability is never a prerequisite. Use the [authority matrix](design.md#target-authority-and-transaction-matrix). Unknown means hold. No live service actions, production credentials, new external topology, default routing or product UI work.
* Each card includes focused failure tests below plus affected CI suites. Run race checks on changed stateful Go paths. Preserve generated contract and migration discipline. For additive data keep old evidence readable, test the previous supported reader and prohibit rollback if it cannot honor current records. No destructive down migration.
* #141 work below is its proposed child work, cross-referenced once. #16 is an existing external prerequisite. See [reconciliation](roadmap.md) before creating any issue. Evidence-only and human gates require explicit approval records even where prerequisites are merged.

## Foundations

### LAB — Reproduce the installation and establish a baseline

**Needs** — none. **Sources** — #141 L0, #76, #91, #167, `daemon/daemon.go`, `observe/dependencyresolver/scheduler_sim_test.go`, repository `frontend/scripts/build-daemon.mjs`.

Build a disposable two-release fixture with independent supervisor, fake native providers, Git repos, tracker clock and redacted before/after inventory. Distinguish actual process survival from subsequent restore. Exclude live inspection and release logic.

**Accept and test** — record control outage, call counts, birth IDs, native IDs, request backlog and worktree/PR bindings. Reproduce daemon-only termination, quit, whole service stop and failed probe as distinct cases. Demonstrate a negative control where service scope removes a host. **Migration and rollback** — fixture data only, destroy scratch resources and preserve results by digest.

### WIRE — Define and test local compatibility negotiation

**Needs** — none. **Sources** — #141, #89, `ports`, `adapters/chatdriver/persistenthost/host.go`, `adapters/runtime/conpty/proto.go`, `httpd/apispec`.

Specify the private role-specific hello, envelope, canonical digest, capability ranges, error classes and bounded framing in [ADR V2-4](design.md#adr-v2-4--record-intent-before-acting-and-reconcile-uncertainty). Provide conformance vectors. Exclude routing, network listeners and public API changes.

**Accept and test** — round-trip adjacent versions, reject unknown mandatory feature, wrong role, conflicting digest, oversized/truncated frame and expired request before mutation. Preserve legacy transcripts. **Migration and rollback** — additive readers first, no new sender enabled. Retain original protocols.

### LEDGER — Bind task and attempt identity to existing records

**Needs** — none. **Sources** — #73, #162, `domain/{session,roadmap}.go`, `storage/sqlite/store/{session_store,session_worktree_store,pr_store}.go`.

Add stable task, incarnation, attempt and predecessor bindings with exclusive active-write constraints for task, workspace and PR. Keep sessions and PR facts authoritative. No new status or scheduling logic.

**Accept and test** — backfill fixtures for repeated issues, renamed repo, manual sessions, automation, scratch, multi-repo, suspended and terminated histories. Preserve IDs and dirty trees. Conflicting or unknown matches are quarantined. Concurrent double claims lose once. **Migration and rollback** — additive nullable references, bounded restartable backfill and parity report. Disable new claims and retain mappings on revert.

### TELEMETRY — Correlate lifecycle evidence and measure progress

**Needs** — LAB, WIRE. **Sources** — #50, #62, #146, #161, `deliverytelemetry`, `lifecyclelog`, `daemon/{usage_telemetry,codex_efficiency}.go`, `service/roadmap`.

Establish redacted event fields, scoped readiness and counters specified in [operations](operations.md#instrumentation-and-acceptance). Expose local diagnostics and fixtures to consuming cards. No token collection, ingress or new approval surface.

**Accept and test** — follow one fake effect from decision to receipt across process versions. Detect healthy HTTP with stalled release, dropped telemetry, absent quota and stale observer. Check redaction, cardinality, rotation and full disk. **Migration and rollback** — optional fields and bounded logs only. Disable export without changing decisions or pruning recovery evidence.

### BUILD — Produce a pinned component plan

**Needs** — LAB, WIRE. **Sources** — #141 L1, #89, #165, repository `.github/workflows/build-artifacts.yml`, `frontend/scripts/build-daemon.mjs`, `operator-gateway/package.py`.

Compute affected units from transitive build inputs and emit an immutable release set, read-only plan and compatibility/blocker report. Include detached host selectors, per-tree supervisor scope declarations and retained shims. No switch, signing changes or production build publication.

**Accept and test** — select an older green revision explicitly. Shared dependency, generated schema, gateway-only and host-only edits yield appropriate scopes. Reject tampering, newer substituted head, missing provenance or unsupported version. **Migration and rollback** — inventory installed legacy set read-only. Discard candidate without changing selectors.

## Durable execution

### EPOCH — Fence the controller and close boot admission

**Needs** — LEDGER, WIRE. **Sources** — #76, #142, `datadirlock`, `daemon/daemon.go`, `session_manager/startup_health.go`, `storage/sqlite/store/session_interface_transition_store.go`.

Introduce boot epoch and incarnation under existing lock, expected-generation checks and scoped recovery status. Preserve the session transition controller. No host takeover by timeout or second daemon.

**Accept and test** — contend two boots, pause old writer, reorder startup callbacks, restore old epoch in scratch and inject failed store reads. Only one writer commits. Unresolved scope cannot send, spawn or reap. Healthy scopes recover independently. **Migration and rollback** — initialize at quiescent bridge boot. Prevent downgrade to a writer missing fences.

### OUTBOX — Persist and reconcile authorized command intent

**Needs** — EPOCH. **Sources** — #134, #57, `storage/sqlite/store/{report_store,session_interface_transition_store}.go`, `service/report/coordinator.go`, `daemon/cdc_wiring.go`.

Extend existing domain outboxes with ordered ID, digest, pending query, durable receipt and fenced retry semantics. Supply transaction participation for missing launch/assignment effects. No second queue service or generic event-sourcing rewrite.

**Accept and test** — crash on each side of commit, send and ACK. Duplicate IDs converge, conflicting payloads reject, sequence gaps hold, lost CDC catches up, full disk refuses ACK. Test sync policy and compaction against replay horizon. **Migration and rollback** — classify old pending rows without resending. Require capable reader until all new kinds settle.

### CHAT — Prove and extend detached Chat adoption

**Needs** — EPOCH, LAB. **Sources** — #71, #72, #91, `daemon/persistent_chat_wiring.go`, `adapters/chatdriver/{persistenthost,acp,codexappserver,unrealagent}`, `service/chat`.

Bind compatible controller epoch, provider birth and receipt capabilities to existing authenticated host descriptors. Adopt in reconnect-only mode. Scope to continuity, excluding native history conversion and new providers.

**Accept and test** — preserve native turn, pending human interaction, request high-water and journal ACK across daemon loss. Inject old client, replay, stall, host disappearance, exhausted journal and detached backpressure. Test review owner and side-host exclusion. **Migration and rollback** — retain legacy decoder and pinned host binary. Unknown protocol drains or holds without termination.

### PTY — Qualify terminal ownership and attachment

**Needs** — EPOCH, LAB. **Sources** — #58, #76, `adapters/runtime/{runtimeselect,conpty,tmux}`, `terminal/manager.go`, `observe/reaper`.

Bind registry, host birth, supervised workload and controller to the correct launch. Separate attach/replay from input delivery. Add verified peer/epoch checks where required. Qualify partial message writes and the separate Enter frame. No new idle-injection policy or automatic typing on reconnect.

**Accept and test** — test native Linux/macOS PTY, Windows ConPTY and legacy tmux explicitly. Include PID zero, reused PID, host alive with dead workload, partial keystrokes, lost attach, sticky activity and old-generation input. No inferred death or duplicate message. **Migration and rollback** — continue recognizing old handles, disallow live transfer without proof and preserve previous launch path.

### BROKER — Preserve authorization through replacement

**Needs** — EPOCH, LAB. **Sources** — #68, #116, #142, #149, `daemon/{github_auth_wiring,github_broker_bindings}.go`, `service/githubbroker`.

Revalidate grant verifier, worker authority, project, repo, branch and active attempt during adoption. Verify shim and hook discovery after endpoint changes. No broader permissions, fallback identity or new PR policy.

**Accept and test** — grant remains scoped after replacement. Reject expired, revoked, terminated, wrong-worktree and transferred claims. Inject failed grant persistence, 401 and stale port. Verify no credential exposure or second launch. **Migration and rollback** — retain protected legacy verifier reader, fail closed on uncertainty. Never restore revoked grants by reverting files.

### ADMIT — Commit one launch claim with capacity

**Needs** — #16, OUTBOX. **Sources** — #16, #110, #143, `workerquota/policy.go`, `session_manager/{manager,worker_quota}.go`, `storage/sqlite/store/auto_review_round_budget.go`.

Bind #16 reservation and policy versions to the existing session seed, task attempt and launch intent transaction. Support worker and reviewer claim variants. No second allocator, automatic routing or changed reserve policy.

**Accept and test** — concurrent last-slot contenders, duplicate request and interrupted claim leave exactly one reservation and intent. Test manual override, exhausted route, stale floor, resident idle, failed launch rollback and reconstruction from inventory. **Migration and rollback** — shadow compare capacities, account for legacy residents first. Disable new admissions without discarding uncertain slots.

### RELEASE — Guard assignment and intake against stale evidence

**Needs** — ADMIT. **Sources** — #115, #168, #169, `observe/{dependencyresolver,trackerintake}`, `service/scheduledintake`, `dagmanifest`.

Use existing evaluator and intake gates to bind current approved graph, policy and required base evidence to release and launch. Reconcile assignment separately by stable intent. Cover scheduled and automatic entry paths. No second graph evaluator or new completion policy.

**Accept and test** — mid-release hash edit, cross-root ambiguity, missing commit, closed-unmerged PR, unknown merge, assignment timeout, uncommitted schedule and stale quota prevent unsafe spawn. Independent eligible lanes progress within fixture budget. **Migration and rollback** — recognize legacy assigned and deferred rows. Quarantine incomplete evidence, retain approved hashes and never unassign on rollback.

### LAUNCH — Settle or adopt a partially completed spawn

**Needs** — ADMIT, BROKER, CHAT, PTY. **Sources** — #73, #115, #142, `session_manager/{manager,chat_spawn_async,workspace_cleanup,interface_transition}.go`, `review/launcher.go`.

Journal Git preparation and launch boundaries against dispatch identity. Coordinate host receipt, grant proof, session commit, occupied reservation and schedule/run outcome. Include reviewer launch. No model fallback or automatic dirty checkout repair.

**Accept and test** — kill after worktree creation, provider start and before final commit. Confirm same birth/checkout on adoption, failed async startup held correctly, no duplicate prompt or setup and no second PR owner. Test ambiguous cleanup and competing explicit restore. **Migration and rollback** — classify legacy seeds with existing checks. Preserve workspaces and freeze unprovable claims for manual repair.
## Observation and delivery

### OBSERVE — Separate read jobs from effect authority

**Needs** — WIRE. **Sources** — #132, #167, `observe/scm/observer.go`, `daemon/scm_wiring.go`, `adapters/scm`.

Define bounded subject jobs, fixed authenticated read operations and result envelopes. Run the embedded implementation through recorded comparisons. Keep credential minting and canonical attribution in the daemon. No process switch or external write.

**Accept and test** — reproduce existing GitHub attribution and partial-write semantics. Reject cross-repo substitution, invalid page token, unknown source generation and stale head. Preserve GitLab paths. **Migration and rollback** — compare in shadow, discard ephemeral results and retain embedded reads.

### POLL — Isolate GitHub polling in an optional local process

**Needs** — LAB, OBSERVE. **Sources** — #89, #132, #167, `observe/scm`, `daemon/{scm_wiring,github_auth_wiring}.go`, repository `operator-gateway/ao-operator-gateway.service` for packaging precedent.

Implement private job transport, source generation, process health and explicit embedded fallback selection. No direct DB, credential file, assignment, review, general proxy or new network port.

**Accept and test** — kill and upgrade poller while workers progress. Reject stale or malformed results, simultaneous sources, invalid peer and stalled pagination. Bound queues, respect rate limit and measure isolation versus embedded baseline. **Migration and rollback** — default embedded, then shadow recorded reads, then opt-in per supported scope. Revoke old generation before reverting and refresh all affected subjects.

### REACT — Close the fact-to-reaction crash window

**Needs** — OBSERVE, OUTBOX. **Sources** — #67, #113, #133, `storage/sqlite/store/pr_store.go`, `observe/scm/observer.go`, `lifecycle/reactions.go`.

Commit canonical PR/check/comment observations and pending reaction together. Make lifecycle consume by revision under the existing claim, respecting partial writes and explicit transfers. Exclude PR creation, CI classification and review-policy redesign.

**Accept and test** — crash between persistence and callback, replay an old check after force-push, transfer ownership during recovery and drop final page. Apply current reaction once, preserve unknown blockers, never infer merge. **Migration and rollback** — reconcile older facts against durable signatures before enabling pending scans. Hold uncertain historical reactions.

### FEEDBACK — Preserve bounded review and worker delivery

**Needs** — OUTBOX. **Sources** — #57, #68, #134, #177, `service/review/native.go`, `storage/sqlite/store/auto_review_round_budget.go`, `lifecycle/feedback_recovery_test.go`.

Bind terminal verdict, existing budget debit, publication and worker handoff to ordered effect evidence. Preserve operator interaction requests, pending report delivery and blocked-input checks. No new verdict, finding ledger or changed retry authority.

**Accept and test** — crash after publication before receipt, redeliver duplicate feedback, change target head, exhaust final round, interrupt reviewer and block TUI input. Verify one debit per authoritative verdict and no stale/duplicate handoff. **Migration and rollback** — consume existing reservations and retry records in place. Refuse downgrade with unreadable outstanding work.

## One deployment workflow

### BACKUP — Validate durable storage and recoverable releases

**Needs** — BUILD. **Sources** — #141 L3, `storage/sqlite/db.go`, `datadirlock`, repository `operator-gateway/deploy.py`.

Implement a restricted offline plan journal and consistent backup/integrity validation in scratch. Record watermarks and retained artifacts. Exclude automatic restore and live switch.

**Accept and test** — back up amid WAL writes, restore into isolation, compare integrity, later writes and missing private sidecars. Inject ENOSPC, partial rename and journal interruption. No viable receipt on mismatch. **Migration and rollback** — version the journal separately, retain predecessor reader and backups. Discard incomplete staging only.

### DRAIN — Make admission barriers durable and scoped

**Needs** — FEEDBACK, LAUNCH, REACT, RELEASE. **Sources** — #141 L2, #16, `daemon/{daemon,automation_wiring,tracker_intake_wiring}.go`, `autoreview`, `session_manager`.

Implement barrier, inventory and quiescence checks across all creation/retry/transfer paths, with operator plan/status/cancel primitives. Preserve eligible existing computation and safe receipts. No switching or forced stop.

**Accept and test** — race every admission source with barrier commit and restart, including queued automations, scheduled intake, manual launch, review, quota wake and interface transitions. Confirm no new conflicting effects and healthy unrelated scope progress. Idle alone fails safety check. **Migration and rollback** — initialize open only at known-safe bridge activation. Unknown barrier state holds. Clear only against matching plan and verified owner request.

### SWITCH — Execute one approved local transition

**Needs** — BACKUP, DRAIN. **Sources** — #141 L3, #89, #165, `daemon/supervisor`, `httpd/server.go`, repository `operator-gateway/deploy.py`, `frontend/src/main/desktop-shutdown.ts`.

Add independent restricted executor, exclusive lock, approval binding, staged selector switch and supervisor-specific preserve path in the lab. Cover controller, new-host selector, poller and gateway through typed unit operations. Exercise independent host scopes before provider launch in the Linux fixture. No arbitrary shell, self-approval or resume.

**Accept and test** — reject stale signed evidence, malicious path, expired plan, unsafe service stop scope and parallel executor. Crash either side of the pointer swap. Recover actual running digest, preserve host birth IDs and leave admission held. **Migration and rollback** — install dormant executor in scratch, retain previous set and journal. On mismatch stop before activation.

### VERIFY — Reconcile, roll back or resume

**Needs** — POLL, SWITCH, TELEMETRY. **Sources** — #141 L4/L5, #76, #80, `daemon/{persistent_chat_wiring,native_review_recovery}.go`, `session_manager/startup_health.go`, `runfile`.

Complete operator verification, status, compatible rollback and compare-and-clear resume in #141 workflow. Join version evidence, store and grants, process inventory, current observations and pending commands. No automatic restore or production authorization.

**Accept and test** — bad new binary, healthy endpoint with stalled adoption, failed migration, grant denial, executor reboot, newer incompatible effects, stale release pointer and duplicate resume. Compatible rollback preserves newer writes, failures remain held with recovery reason. **Migration and rollback** — old executor must read active plan or block. Keep bridge controls until all holds are cleared.

## Release evidence

### SKEW — Verify packaged compatibility and migration

**Needs** — VERIFY. **Sources** — #141, #140, #161, `httpd/apispec`, `storage/sqlite`, repository `frontend/src/api/schema.ts`, `operator-gateway/tests`, `.github/workflows/go.yml`.

Build the [compatibility matrix](operations.md#adr-v2-7--support-mixed-cohorts-explicitly) for actual release digests and every claimed platform. No implicit compatibility exceptions.

**Accept and test** — both adjacent directions, legacy cohorts, unsupported versions, mixed pending records, backup restore, interrupted backfill, signed desktop quit/update, CLI, SSE/WS, mobile and denied gateway methods have recorded outcomes. Refuse unsafe downgrade. **Migration and rollback** — disposable copies only. Preserve last certified matrix and reject mismatched candidate.

### CRASH — Run the adversarial recovery campaign

**Needs** — VERIFY. **Sources** — #58, #76, #91, #134, `integration`, `adapters/chatdriver/persistenthost`, `observe/reaper`, `lifecycle`.

Implement the seeded crash and transport matrix in [qualification](operations.md#qualification-campaign), using process boundaries and race builds. No live faults.

**Accept and test** — meet fault schedule count, trace every accepted effect to proof or hold, detect deliberately seeded double owner and lost receipt. Exercise rollback, stale authority, quota/credential failure, ambiguous external effects, broker and unsupported tuple refusal. **Migration and rollback** — reset disposable image per seed, retain minimized failure and block promotion on invariant breach.

### REHEARSE — Deploy an AO-produced update with planner offline

**Needs** — VERIFY. **Sources** — #141, #168, #169, #177, `observe/dependencyresolver/scheduler_sim_test.go`, `integration`, [vision](../agent-os-vision.md).

Exercise two concurrent roots, independent tasks, a merge-gated chain and invalid root while an active task produces the candidate. Model the separate human approvals. No live assignment, merge or deployment.

**Accept and test** — deny planner access throughout. Replace and revert one component at a time during tool use, pending input, CI failure and review. Compare exact identity, dirty edits, grants and pending work. Prove one feedback delivery, no stale release and downstream progress after legitimate human merge. **Migration and rollback** — keep fixture and immutable results for repeatable staged rollback. Quarantine unsupported combinations.

### SOAK — Qualify the support envelope

**Needs** — CRASH, REHEARSE, SKEW. **Sources** — #16, #91, #146, #167, `observe/dependencyresolver/frontier_test.go`, `deliverytelemetry`, [qualification thresholds](operations.md#qualification-campaign).

Run the prescribed duration and repeated forward/back cycles per advertised tuple. Include separately authorized staging provider evidence where required. No automatic promotion or broadening via shared protocol.

**Accept and test** — publish distributions, maxima, external request counts, holds, pending reconciliation and resource trends against baseline. Inject provider loss, silent long tool, partial observation and unrelated unit restart. Any unsupported case is explicitly excluded or held. **Migration and rollback** — restore stage only to a compatible tested set. Preserve counterexamples and downgrade failed support claims.

### ACCEPT — Record owner release decision

**Needs** — SOAK. **Sources** — #186, #141, [owner checklist](README.md#owner-decision-checklist), [release contract](operations.md).

Prepare immutable release dossier with approved scope, per-tuple evidence, remaining risks, exception requests and operator recovery drill. The human alone records accept, narrow, defer or reject. No automated approval, deploy, merge or root closure.

**Accept and test** — independently reconcile digests and gate results. Missing proof, changed revision, unapproved exception or simulated missing signature prevents acceptance. Require explicit owner record for exact set and scope. A task merge alone never constitutes that record. **Migration and rollback** — retain previous approved set on rejection. Changed input requires requalification. A later production plan needs separate approval.
## Draft dependency manifest

**Symbolic planning example only.** Each key is a proposed issue above. Values point to prerequisites. The integer 16 is the real external issue, evidence only. This deliberately lacks live block markers. The current [parser](../../backend/internal/dagmanifest/manifest.go) rejects symbolic IDs. No approval hash can be inferred from this example.

```yaml
schema: ao-dag/v1
nodes:
  LAB: []
  WIRE: []
  LEDGER: []
  TELEMETRY: [LAB, WIRE]
  BUILD: [LAB, WIRE]
  EPOCH: [LEDGER, WIRE]
  OUTBOX: [EPOCH]
  CHAT: [EPOCH, LAB]
  PTY: [EPOCH, LAB]
  BROKER: [EPOCH, LAB]
  ADMIT: [16, OUTBOX]
  RELEASE: [ADMIT]
  LAUNCH: [ADMIT, BROKER, CHAT, PTY]
  OBSERVE: [WIRE]
  POLL: [LAB, OBSERVE]
  REACT: [OBSERVE, OUTBOX]
  FEEDBACK: [OUTBOX]
  BACKUP: [BUILD]
  DRAIN: [FEEDBACK, LAUNCH, REACT, RELEASE]
  SWITCH: [BACKUP, DRAIN]
  VERIFY: [POLL, SWITCH, TELEMETRY]
  SKEW: [VERIFY]
  CRASH: [VERIFY]
  REHEARSE: [VERIFY]
  SOAK: [CRASH, REHEARSE, SKEW]
  ACCEPT: [SOAK]
external: [16]
```
### Validation and activation limits

The offline audit found **26 symbolic members, 43 prerequisite edges including one to external #16, 11 topological layers and one sink**. All card names and direct Needs lists matched exactly. No missing, duplicate, self or cyclic edges. Every other member and #16 is an ancestor of ACCEPT. The two visible marked blocks in the retrieved issue inventory (#83 and #177) name no proposed member or #16. This is a collision check against issue bodies only. Configured ownership, current approvals, active closures and #16 completion were **not** verified. #16 was open.

| Earliest layer | Work that can proceed together if prerequisites hold |
| --- | --- |
| 1 | LAB, WIRE, LEDGER. #16 remains separately governed. |
| 2 | TELEMETRY, BUILD, OBSERVE, EPOCH |
| 3 | BACKUP, POLL, OUTBOX, CHAT, PTY, BROKER |
| 4 | ADMIT after #16, REACT, FEEDBACK |
| 5 | RELEASE, LAUNCH |
| 6–8 | DRAIN → SWITCH → VERIFY |
| 9 | SKEW, CRASH, REHEARSE |
| 10–11 | SOAK → ACCEPT |

Layers describe earliest start, never a barrier between unrelated cards. For example, POLL need not wait on #16. SWITCH may use a fixture unit while POLL is pending. VERIFY must exercise the real component switches. The control-path integration gate DRAIN depends on every effect producer. The three qualification branches all require VERIFY and all converge before SOAK. An owner decision is a separate human act even when ACCEPT is ready.

**Reproduce offline.** Parse the fenced YAML, check unique keys and set equality with headings and Needs lists, then repeatedly remove nodes whose prerequisites are complete, treating the external as a structural leaf only. A nonempty remainder indicates a cycle or missing input. Walk backward from ACCEPT and require coverage of every key. For the parser rehearsal only, map members in listing order to temporary integers starting at 1001, use synthetic root 1000, preserve 16, sort each numeric list, and wrap the YAML using the exact marker lines in [the parser](../../backend/internal/dagmanifest/manifest.go). A temporary Go test overlay ran `dagmanifest.Extract` and round-tripped `Block()` through Extract with equal normalized hashes. The 589-byte test block was well below 48 KiB and the graph below 500 members, 5,000 edges and 100 externals. Synthetic IDs and hashes are disposable and must never be used for publication.

**Owner boundary.** Initial Preview/Apply does not support external prerequisites at this pin. Do not feed it this draft. Preferred path is to wait for separately authorized #16 completion, verify its actual merged contract, then propose a revised graph with that dependency satisfied as a documented baseline and revalidate before approval. If it must remain a live external, defer activation until a supported owner-reviewed workflow exists. No silent edge removal. Do not register #186, alter a root, assign work or use native links to bypass this.

Before any future activation, reconcile real IDs and project-wide memberships, resolve external ownership and cross-root cycles, enforce observed closure limits (500 per root, 1,000 per project, 20 roots), check actual prerequisite and merge evidence, and review the exact plan and revision with the owner. Approval of these documents, publication, registration, hash approval and enabling intake are distinct decisions. An invalid or unapproved revision releases nothing.
