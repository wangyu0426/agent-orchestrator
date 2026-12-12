# Proposed decisions and contracts

[Decision brief](README.md) · [Evidence](audit.md) · [Operations](operations.md) · [Delivery graph](delivery.md)

All decisions are **proposed**. Protocol names and records below describe semantics to test, with no new public route or configuration implied. Humans govern intent and risk. Agents reason. Software owns scheduling, execution state and evidence. The planner can disappear after authorization. Worker and reviewer providers still need to be available for their own tasks.

## ADR V2-1 — Separate by lifetime, keep one command authority

| Option | Continuity and independent release | Consistency, cost and failure | Decision |
| --- | --- | --- | --- |
| Modular monolith with replaceable builds, existing hosts and gateway | Smallest first increment. Rebuild or select modules at startup. Provider processes can survive compatible replacement. | SQLite transactions remain local. Observer panic, memory pressure or a bad binary still replaces HTTP, broker and admission together. Hot Go plugins add ABI and rollback risk. | Keep as the compatibility profile and baseline. Insufficient isolation for frequent polling changes alone. |
| Multiple local processes with selected boundaries | Keep existing per-session hosts, add an opt-in read-only SCM polling process and a separately supervised deployment executor. Upgrade each without cycling others. | One writer, one new observation protocol, no consensus. Requires stale-result rejection, version skew tests and supervisor isolation. Control outage still pauses new work. | **Select** for qualified self-hosted deployments. Require measured isolation benefit before enabling the observer. |
| Selectively distributed execution with local authority and remote runtime nodes | Independent machine upgrades, potentially more capacity. | Network partitions can leave remote writers editing or publishing after local takeover. Requires node identity, remote workspace custody, credential delegation, fencing and recovery across trust domains. No corresponding requirement or proof here. | Defer. Retain opaque host identity and capabilities. No remote listener, fleet, distributed DB or broker. |

```mermaid
flowchart TB
  H[Human operator] -->|approved immutable plan| X[Independent deployment executor under 141]
  X -->|switch only selected unit| D
  G[Read-only gateway] -->|existing allowlist| API
  C[CLI desktop and optional planner] --> API
  subgraph D[One control daemon per data directory]
    API[API and projections] --> A[Admission and lifecycle]
    F[Manifest resolver and intake] --> A
    R[Review and resource policy] --> A
    A -->|one write transaction| DB[(SQLite facts and intents)]
    DB -->|pending effects| E[Guarded dispatch and reconciliation]
    DB -->|CDC| API
    E --> B[Existing adapters and credential broker]
  end
  O[Replaceable SCM poller] -->|scoped facts only| A
  B -->|bounded subject reads| O
  B -->|external operations| P[GitHub and providers]
  B -->|adopt or command| T[Separate PTY and Chat hosts]
  T --> W[Native agents tools and Git trees]
  W -->|scoped calls| B
```

Deployment units and operational consequences follow from [the current coupling](audit.md).

* **Control daemon** owns scheduler, lifecycle, resource decisions, mutable API, projections, broker, adapter calls and review rules. Replace as one version. Changes to scheduler or primary HTTP still interrupt control functions, including new grants, for the measured interval. Queue boundaries, deadlines and per-project concurrency limit slow paths. Fatal failures still lose the daemon. Host processes remain separate. No claim of independent hot replacement for each module. Splitting the API now would move streaming terminals, mobile gating and dozens of controller dependencies across RPC without moving the writer. Revisit if observed outages exceed budget after adoption tests.
* **Execution hosts** are already supervisors. Keep their protocols and add only needed capability and receipt extensions. Version their executable choice for *new* launches, pin old cohorts until natural exit. No universal parent process or forced live upgrade. New cohorts may use the same compiled Go artifact at a separately pinned digest. Per-host OS isolation from the replaceable service is required for the live tier.
* **SCM polling** is the first optional process extraction. Move remote read orchestration, pagination, normalization and cache work for the supported GitHub polling path. Keep subject selection, authorization, tracker release checks, exact-head revalidation, review launch and side effects in the daemon. GitLab and unsupported credentials retain existing embedded paths. Compare incident fixture cost, process faults and lost control time against the embedded profile. If the added hop or credential boundary fails qualification, keep embedded and present the shortfall to the owner.
* **Gateway** retains its own versioned process and current route policy. **Deployment executor** belongs to [#141](https://github.com/wangyu0426/agent-orchestrator/issues/141), with a private operation journal outside the daemon's lifecycle and no task write access. It can restart only the approved units. Neither runs a scheduler.

**Linux pilot topology.** In the disposable user service manager, place the controller, executor, optional poller and each qualifying host tree in distinct units or scopes under the same user. Start the host in its own lifetime scope before releasing the provider launch gate, with no stop propagation from the controller. Track the exact unit, process birth and artifact binding in inventory. Demonstrate that stopping the controller leaves both host and tool descendant present and that explicit session termination reaps only that tree. Unix Setsid alone does not move a process out of its service control group. If scope separation cannot be verified, drain. Do not weaken the whole service's cleanup policy. Other supervisors must prove equivalent behavior.

**Access surface.** Keep the primary listener unauthenticated on 127.0.0.1, existing loopback-only control routes, opt-in mobile bearer protection and the exact GET identity exception in the [identity ADR](../adr/0003-unauthenticated-identity-probe.md). Keep private IPC, release state and recovery evidence under the existing AO data boundary. Validate peer, length, role, capability and scope on every new channel. Neither planner nor worker-visible API gains deployment rights.

## ADR V2-2 — Preserve identity and commit related facts together

A general task database beside sessions would create conflicting answers after partial writes. Add the smallest missing bindings to the existing store, with a single transaction per row group below. Extend existing request, scheduled, automation, review and outbox records where they already own an identity. Never mirror a status machine into an analytics table.

| Identifier | Lifetime and uniqueness |
| --- | --- |
| Task | Stable local ID keyed to project, canonical tracker instance/repository and issue plus authorized intake incarnation. Renames use verified aliases. Manual work uses a durable request identity, automation a run identity. An edited title, new head, reassignment or unapproved manifest never creates a new incarnation. Reopen requires an authorized decision. Preserve explicit independent manual sessions without implicitly granting them the same write claim. |
| Attempt | One execution responsibility for a task, with predecessor, reason and evidence. A relaunch after proven loss or deliberate replacement gets a successor. Controller reattach keeps the attempt. At most one write-enabled attempt per task, also enforce workspace and PR exclusivity across tasks. Review-only access does not transfer ownership. |
| Session and controller | Preserve AO session ID, creation identity and committed mode. A session may span attempts. Retain existing controller generation and provider conversation/turn or runtime handle. Distinguish daemon boot epoch, controller generation and host birth ID. A reconnect changes the command epoch, never silently changes conversation or mode. |
| Work and evidence | Bind registered repository IDs, canonical paths, branch, expected base/merge commits and Git worktree identity per checkout, or scratch identity. PR identity is provider, host, stable repository and PR number/ID with verified aliases. Head and base are revision evidence. Keep multiple PRs per session. |
| Dispatch | Stable effect ID and request digest for one operation, with origin event and ordered target stream. Retries keep the ID. A new daemon epoch changes authority, never the dedupe key. |

### Target authority and transaction matrix

All SQLite mutations pass through the one daemon holding the directory lock. “Owner” below is its sole logical writer for that transition. Other modules submit requests. No open write transaction waits for Git, a host, HTTP or a model.

| Owner | Inputs and atomic write set | Outside the transaction and recovery |
| --- | --- | --- |
| Intent / graph service | Owner-authorized config revision, approved hash, publication gates and audit. Keep existing graph operations. | Only the owner controls root text and approval. Refresh all roots and prerequisite evidence for action. Snapshot writes never grant execution. |
| Scheduler / admission | Under project and issue gates compare policy, approval, drain, candidate evidence revision and capacity. Claim task, allocate attempt and reservation, link schedule or run and session seed, record launch intent together. If a seed needs a preparation, conditionally promote or link it under the same claim. | Use existing session manager to prepare workspace and launch once. Persist evidence at each step. Confirm request/run, schedule, attempt binding, occupied reservation and effect receipt in one final transaction. Incomplete launch holds its slot. |
| Session manager / lifecycle | Manager exclusively commits controller epochs, resource bindings and handoffs through existing transition transactions. Lifecycle consumes fenced observations for activity and termination. Serialize both through session gates, expected version and generation checks. Terminal transition and release of proven-free capacity commit together. | Host is sole owner of live PTY or native connection. Close, terminate and adopt have distinct semantics. Cleanup follows proof, never timeout alone. No takeover of dirty worktrees. |
| SCM ingestion and PR service | Accept verified observations with subject revision, monotonic scan token and completeness. Commit PR facts with a pending reaction reference. Explicit claim uses existing ownership checks and same identity constraints. | Dispatch reactions after commit, revalidate latest head and branch before action. A transfer fences old pending work and worker broker bindings before enabling the new writer. |
| Review and feedback | Existing review budget reservation plus run and launch intent. Terminal authoritative verdict, budget debit once, pending publication/handoff under existing gates. Use native recovery records as the receipt where available. | Re-read exact PR revision and policy before publishing or delivering. Never infer approval from retry exhaustion. Human controls merge. |
| Resource module | Pure evaluation supplies evidence versions to admission. Reservation/counter changes only inside admission, handoff or terminal transactions. | Rebuild occupied and uncertain counts from bindings and host inventory. Rate limits and telemetry are observations. |
| Command delivery | Effect owner appends intent in its domain transaction. Conditional claim, receipt and applied watermark use the same writer and existing outboxes. | Host receipt or provider proof precedes settlement. CDC remains trigger-driven invalidation. Read models, gateway and LLM cannot acknowledge effects. |
| Deployment | Daemon commits scoped admission barrier and monotonic epoch. Executor alone stores immutable plan, approval and step receipts under AO data, independently of daemon availability. | Executor queries barrier by plan ID. Neither file switch nor backup shares a DB transaction. Resume requires matching durable evidence on both sides. Disagreement holds. |

## ADR V2-3 — Fence writers at the effect boundary

A TTL, PID or advisory lease alone cannot prevent a paused writer from waking. Use existing directory lock through shutdown, a monotonic persisted boot epoch, per-session generation, per-attempt write claim and endpoint-specific proof. No second active daemon. On store restore also require a new random authority incarnation and explicit re-pairing of surviving hosts, so restored counters cannot authorize old messages.

1. Boot with admission closed. Acquire exclusive lock, check compatible schema, commit new epoch, then enumerate outstanding effects and hosts. A successor cannot steal a held lock. If the predecessor is wedged, stop and escalate through the approved supervisor procedure. Never unlink a live lock to force takeover.
2. Verify host descriptor or registry, capability, boot/birth identity, session, native ID, workspace, ownership fingerprint and outstanding sequence. Authenticate a single replacement controller. Host atomically retires the old connection and accepts only the new epoch/generation before any mutation. Reject buffered old frames at execution. An old host lacking this guarantee qualifies only if exclusive detach and absence of outstanding writes are proven. Otherwise drain. Unreachable is unknown.
3. Every mutator checks current generation and claim at commit and again before an external call. A Git or provider process already started is not fenced by a DB token. Reconcile or quiesce it before conflicting effects. Before transfer revoke prior broker authority, account for previously issued credential lifetime, prove prior processes and helper descendants cannot write, preserve dirty changes and bind the successor. If proof is unavailable hold for owner resolution. No handoff merely because a lease elapsed.
4. Keep current trusted single-user boundary. A process under the same OS identity may access files or loopback outside the protocol. Worktrees are not hostile-code isolation. Do not extend this design to adversarial tenants. No elevation, new network bind, permission widening or changes to existing human approval routes.

## ADR V2-4 — Record intent before acting and reconcile uncertainty

Use the existing transaction helper and scoped outboxes. A missing durable command can be represented by a small pending row, unique on origin, effect kind and logical target/revision. Store payload references with restricted access and a digest. Reuse a domain record when it already supplies that key, lifecycle and pending query. Reject a second generic event store or treating SSE as a queue.

```mermaid
sequenceDiagram
  participant A as Admission
  participant S as SQLite
  participant D as Dispatcher
  participant H as Host or provider
  A->>S: Commit claim plus intent and sequence
  S-->>A: Durable acceptance
  D->>S: Claim eligible head under epoch
  D->>H: Guarded command with stable ID
  H--xD: Reply lost
  D->>S: Record uncertainty or recover interrupted claim
  D->>H: Read authoritative receipt or inventory
  alt Applied
    D->>S: Commit proof and advance cursor once
  else Proven absent and safe
    D->>H: Retry same ID under current authority
  else Indeterminate
    D->>S: Hold claim and expose reason
  end
```

**Wire contract.** Use bounded, deadline-controlled versioned messages. Hello exchanges role, instance nonce, supported major/minor ranges, mandatory capabilities, build digest, protocol and schema ranges where relevant. Select the highest mutually tested tuple or reject before side effects. Envelope fields include method/version, authenticated peer, request ID, trace/causation IDs, stable effect or observation ID, subject, expected revision, authority incarnation/epoch, attempt/controller generation where applicable, sequence, deadline, payload digest and bounded body/reference. Never trust identity or time from payload alone. Same ID and digest returns prior status, conflicting reuse fails. Distinguish accepted, applied with receipt, stale, incompatible, busy, denied and unknown. Preserve existing HTTP response meanings, error envelopes and request IDs. Do not reinterpret synchronous success as merely queued.

**Delivery.** Allocate ordered sequences per task/attempt stream or PR/revision. One unsettled conflicting effect at a time. Domain-specific urgent stop and revocation invalidate queued sends before proceeding. Deduplicate before applying. A gap blocks dependent work and requests replay or authoritative refresh. Supersede stale work with a recorded reason. A persisted acceptance survives restart even when its effect is pending. Record applied ACK only with evidence. Reconcile abandoned claims on boot and periodically by pending index even if every CDC event is lost. Use bounded backoff with jitter and retry-after, per-provider budgets, fair project rotation and explicit escalation after the configured deadline. Preserve unresolved records and dedupe tombstones through the maximum replay and rollback window. Unknown non-idempotent outcomes never auto-retry.

| Effect | Proof after a lost reply | If evidence is incomplete |
| --- | --- | --- |
| Assignment or launch | Fresh roots, assignee and issue policy. Host receipt or verified process birth, native conversation, checkout and completed setup for this dispatch. | Re-list and reconcile. An identical-looking process alone is insufficient. Keep slot, prohibit duplicate start. |
| Chat, PTY or feedback | Stable provider/host receipt or existing durable acknowledged delivery tied to prompt/turn and generation. | No replay of raw PTY keystrokes or ambiguous provider prompts. Pause delivery and request reconciliation. Retain pending human interactions. |
| Publish PR, review or comment | Query canonical remote object, exact target, actor, marker/receipt and head. Bind existing result once. | Do not post again on timeout, 401, incomplete pagination or changed head. Refresh authorization separately. |
| Merge observation or cancellation | Fresh authoritative merge and expected base/commit evidence, or positive proof of scoped process exit. | No inferred merge, dependent release, cleanup or blind retry. An in-flight human merge request with lost reply is read back only. |

No distributed transaction with GitHub is available. Revalidate immediately before action and at intake, invalidate on change and hold on uncertainty. An external edit can still race a request already in flight. Audit and quarantine any resulting mismatch, never convert the response into broader authorization. If an effect needs strict external compare-and-set and the provider lacks it, exclude that operation from automated retry.

## ADR V2-5 — Isolate polling without delegating decisions

The daemon issues bounded, read-only jobs for approved provider/repository/PR subjects. Use a private inherited channel or user-restricted local socket/named pipe with peer verification and per-launch capability, rotated on restart. No general URL proxy or worker credentials. Reuse the daemon's existing authenticated read adapter through fixed operations and scoped pagination handles. Keep token minting, Git discovery, host selection and writes inside the daemon. This isolates polling work and parsing faults, while read calls still consume daemon resources. Put them behind independent deadlines, connection/concurrency limits and circuit breakers. No full credential copy or access to SQLite.

One active source generation per scope. Issue a monotonic scan ID and subject revision. Accept only matching, complete, bounded results from the current source and matching requested identity. Preserve partial positive facts only where existing policy permits. Missing checks, inaccessible reviews, older heads, stale scans or lost pages cannot clear blockers. Expire results by daemon time. On disconnect revoke jobs, show stale age, withhold affected reactions and obtain fresh baselines on replacement. A shadow comparison consumes recorded reads and cannot write. Switching back to embedded requires revoking the prior generation first. Tracker refresh at release and review publication remain independent checks. A separate scheduler process would duplicate fences around closely coupled reads and writes for little benefit.

## ADR V2-6 — Unify admission checks without changing policy

Keep `dagmanifest`, resolver and intake as the sole graph path. Validate all roots fresh before release, including exact owner hash, cross-root ownership, merge evidence, expected base and explicit no-PR policy. Preserve invalid-root containment, held unknown membership, publication gates and required merge commits at workspace setup. Never schedule external prerequisites. Continue respecting not-before, enabled scope, assignment, worker limits, manual overrides and review budgets. Store each decision's policy/evidence versions and reason. An assignment is separate from execution admission.

Charge a reservation before launch and reconcile it to occupancy. Count reserved, running and unresolved distinct attempts once, also count resident parked hosts while they consume resources. Account for orphaned or unclassified residents conservatively. Separate global and project worker/reviewer slots, CPU, memory, disk and process headroom from provider windows. Protect capacity for recovery. Respect existing role-specific routes and account-level reserves. Freshness is required for every gate that depends on measured quota. Preserve explicit legacy permissive paths only where quota is not required by policy, record unknown as unknown. No token-to-quota conversion or new fallback. Recheck on fresh evidence/reset and rotate projects fairly. Backpressure stops affected admissions while existing work can finish.
