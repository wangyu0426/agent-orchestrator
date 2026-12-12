# What a daemon replacement actually interrupts

[Decision brief](README.md) · [Target contracts](design.md) · [Qualification](operations.md)

**Source baseline** — [wangyu0426/agent-orchestrator main at 01151e32918390e98a5c2aeba1b0148018be3240](https://github.com/wangyu0426/agent-orchestrator/tree/01151e32918390e98a5c2aeba1b0148018be3240).
Paths below start at [backend/internal](../../backend/internal/) unless rooted at the repository. Line numbers refer to that commit. Evidence is production-path **source inspection** and the explicitly identified **local tests**. No live service, data directory, unit, credential, graph or configuration was inspected. The [architecture](../architecture.md), [status](../STATUS.md), [vision](../agent-os-vision.md) and [gateway guide](../../operator-gateway/README.md) give context. The code decides what is wired.

**Finding** — the main deployment boundary cuts through control, observation, delivery and authentication. Several execution processes already have a different lifetime. Replacing just the daemon can leave a worker editing files while it has no working broker, cannot answer an approval through AO and cannot report completion. A second daemon pointed at the same data is not a recovery strategy.

## Processes, artifacts and dependencies

```mermaid
flowchart TB
  E[Electron and React] -->|supervisor link and HTTP SSE WS| D
  C[ao CLI] -->|running.json and HTTP| D
  G[Python gateway on loopback 3311] -->|allowlisted GET to 3301| D
  subgraph D[Go daemon process]
    H[HTTP and broker] --> S[Services and session manager]
    O[SCM poll] --> L[Lifecycle and reactions]
    R[Runtime probes and hooks] --> L
    L -->|mode aware send| S
    I[Tracker intake and automation] --> S
    F[Dependency resolver] --> Q[SQLite store]
    O --> Q
    S --> Q
    L --> Q
    Q -->|trigger log| B[CDC poll and broadcast]
    B --> H
    V[Review and quota loops] --> S
  end
  F -->|read and assign| GH[Tracker and SCM]
  O --> GH
  S --> W[Git worktrees and AO files]
  S -->|loopback frames| P[Detached pty-host or legacy tmux]
  S -->|private descriptor and hello| A[Detached chat-host]
  P --> Z[Launch supervisor where enabled]
  Z --> T[TUI and tools]
  A --> U[Provider and tools]
  U -->|worker broker and callbacks| H
  T -->|hooks and broker| H
```

- `frontend/scripts/build-daemon.mjs` builds `backend/cmd/ao` with version flags. The desktop build workflow packages platform artifacts with digests. The executable also enters daemon, PTY and Chat host modes. Re-exec of the current binary makes old hosted processes and new controllers a real mixed-version case even with one download. Keep the old executable, shims and referenced resources reachable. Headless has no guaranteed Electron supervisor. The repository's gateway unit and installer do not establish how a particular daemon is supervised.
- `frontend/src/main.ts`, `main/desktop-shutdown.ts` under that source tree, `httpd/server.go`, `daemon/supervisor`, `runfile` and `cli/stop.go` distinguish replacement, update and quit. Primary API binds 127.0.0.1, can fall back to a different port and publishes discovery. SSE and terminal WebSockets are connections to this process. Optional LAN/mobile access is separately gated. `operator-gateway/{gateway.py,allowlist.json,deploy.py}` is a separate Python release with fixed loopback upstream, 10 s timeout and 8 MiB cap. Its GET list includes dependency graph, excludes roadmap. Dynamic daemon port changes can strand this gateway.
- Measured on Linux with Go 1.27.4 via `go list -f '{{.ImportPath}} {{join .Imports " "}}' ./internal/...` from `backend`, counting direct imports under this module's `internal/` prefix, excluding tests. 255 packages. These counts measure compile-time coupling, not runtime throughput.

| Package | Direct internal imports | Examples and implication |
| --- | ---: | --- |
| domain / ports | 0 / 1 | ports imports domain. Good contract vocabulary, Go interfaces alone give no wire compatibility. |
| observe/dependencyresolver / observe/scm | 4 / 5 | domain, ports and observe. Small import surface, substantial provider I/O. |
| observe/trackerintake / lifecycle | 8 / 8 | Intake also sees HTTP error types and quota. Lifecycle reaches service code and session guards. |
| service/chat / service/review | 12 / 6 | Chat reaches storage and process code. Review delegates to the launcher. |
| storage/sqlite/store / session_manager | 9 / 25 | Store imports CDC, service and quota types. Manager coordinates adapters, gates, files and launch. |
| httpd/controllers / daemon / cli | 52 / 125 / 34 | Controllers reach store and manager types. CLI includes daemon entry and offline import code. Ordinary commands use HTTP. Moving all handlers to a proxy would cross many internal contracts. |

### Two different process trees

* `cli/ptyhost.go` enters the native terminal host. `session_manager/manager.go:1817,4567` wraps eligible launches with `cli/agent_process.go` supervision keyed to a session or review and launch ID. A terminal can outlive its managed workload. The supervisor has a bounded exit-report path. A missed report requires later observation. In `adapters/runtime/conpty/client.go:59-117` message chunks and Enter are separate writes with no durable provider receipt. A disconnect after a chunk leaves an uncertain input effect.
* `cli/chat_host.go` selects raw, ACP or Unreal. In `adapters/chatdriver/persistenthost`, Unix spawn uses a new session. `child_linux.go` uses a provider process group and an exclusive subreaper to collect adopted descendants. One host owns one provider tree. The daemon retains the typed controller. A surviving host can continue work but cannot replace daemon services.
* `daemon/github_auth_wiring.go` requires a distinct Worker App when the broker is enabled. Its in-process token sources and permission checks share the control outage. Source supports multiple auth paths. No specific installed App, provider, grant or quota route is assumed.

## Boot and shutdown order

1. `daemon/daemon.go:305-447` takes the data-directory lock before opening/migrating the store, constructs the terminal manager, runtime and lifecycle stack. `storage/sqlite/db.go` uses WAL, foreign keys, 5 s busy timeout, synchronous NORMAL, one writer connection and pooled readers. Boot also requeues claimed reports at :320. This store serializes individual writes. It gives neither an atomic Git operation nor a power-loss durability guarantee for the newest commit. Offline maintenance such as `cli/import.go` also needs exclusion.
2. `daemon/{lifecycle_wiring,tracker_intake_wiring,scm_wiring,automation_wiring}.go` compose services against the same store, context and callbacks. Reaper startup is gated. Activity, turn failures and artifacts have goroutines. Tracker intake and dependency polling are started conditionally at :967-968 and SCM at :1205, before startup safety at :1245. Automations and auto-review start before the server-ready callback. Order of creation does not prove a poll mutates anything before recovery. It also gives no global drain barrier.
3. `session_manager/manager.go:5082-5177` handles safety checks and interrupted provisioning, then background cleanup and checking. An in-memory async launch can be marked failed. `daemon.go:1590-1770` binds HTTP, reconciles persistent hosts against sessions and recoverable reviews, opens the Chat launcher gate, recovers Chat reviews, checks sessions, reconciles runtime and opens periodic reaping. Some errors are logged and gates still open. Four startup workers by default reserve candidates before checking. `startup_health.go` checks existing controllers with reconnect semantics. Chat retries can outlive that pass. Explicit `reconcileLive`/resume and `RestoreAll` can relaunch or restore workspaces. Do not infer those actions from a successful boot. When Chat reports a missing host, startup records exit and releases the controller. A missing terminal handle or confirmed dead runtime takes the stopped/resumable path. A probe error returns without that conclusion. The reaper also guards against mass-death observations. Usage-limit and quota sweeps wait for the background pass. HTTP readiness alone cannot attest to adoption.
4. `daemon.go:1771-1874` cancels loops, waits for workers and switch operations with a mix of joins and deadlines, closes preview and computer-use resources, handles chats, drains usage/lifecycle and shuts down mobile plumbing. Deferred terminal close drops attachments. Server loss interrupts HTTP, broker, feedback, review orchestration, intake, assignment, scheduled runs, quota sampling, CDC/SSE and desktop bridges together. Already issued external calls may still complete. SIGKILL runs none of this cleanup.
5. `httpd/server.go:237-256` and `session_manager/quit.go` matter. Normal daemon signal or bare shutdown for replacement detaches through `service/chat.Service.StopAll`. Desktop quit requests agent stop unless preserving for replacement/update. Loss of an established supervisor link after a 5 s grace can request the same destructive-to-processes path, subject to prior replacement shutdown. It invokes `StopAgentsForQuit` and `TerminateAll`, preserving session/worktree records for resume. Explicit session kill/merge cleanup is yet another operation with its own policy.

## Process survival and failure domains at the pin

“Can survive” assumes the OS keeps the process tree, descriptors, working directory, account and compatible executable available. A detached session is not isolation from a service cgroup kill, job-object cleanup, logout, OOM, disk failure or reboot. No row below certifies live deployment support.

| Mode or failure | Daemon-only graceful replacement | Crash, loss or incompatibility | Evidence and recovery limit |
| --- | --- | --- | --- |
| Native TUI, including TUI reviewer | PTY host owns terminal and child. Attach stream dies. Reopen by runtime handle and registry. | Host may survive a daemon crash. Missing response or pending PID cannot prove death. Host loss may lose terminal and in-flight input. | `adapters/runtime/runtimeselect`, `adapters/runtime/conpty/{spawn_unix,spawn_windows,host_main,proto,attach,workload}.go`. Linux/macOS use detached native PTY for new sessions, Windows uses detached ConPTY. Unix Setsid, Windows detached/new process group. Protocol reports v5. Scrollback is no input receipt. |
| Legacy tmux / fallback | Independent server and panes can remain. Reattach by socket and session if verified. | Dead server, stale socket, or missing supervised child requires separate proof. | `adapters/runtime/{runtimeselect/hybrid,tmux/tmux}.go`. Legacy handles on Linux/macOS, default on other non-Windows platforms. No generic safe resend. |
| Codex native Chat | Detached host owns app-server, reconnects controller with request ID high-water and pending server requests. | Raw detached frames are host memory. At 32 MiB forwarding can wait. Loss of host requires native history inspection, no proof of pending effect. | `adapters/chatdriver/{codexappserver/driver,persistenthost/host}.go`, [host ADR](../adr/0003-persistent-chat-provider-host.md). Descriptor version 1, session, token and protocol checks. Raw skips the newer launch fingerprint comparison in `validateDescriptor`. |
| ACP Chat with durable session and data directory | Persistent relay retains setup, request correlation and interactions. Prompt journal replays until acknowledged after durable commit. | Incomplete setup, incompatible identity, stall timeout (default 30 minutes) or journal limit can interrupt progress even with a live PID. Journal quota 256 MiB. Host death cannot be equated with reconnect. | `adapters/chatdriver/{acp/driver,persistenthost/acp_relay,persistenthost/acp_journal,persistenthost/acp_timeout}.go`. A direct transport without durable host identity has no such guarantee. |
| Unreal Chat | Own detached host protocol and ownership fingerprint. | Recheck exact compatibility and pending interactions independently of ACP. | `adapters/chatdriver/unrealagent/driver.go`. Compiled-in provider path. |
| Reviewer, side and hibernated Chat | `review/launcher.go` selects runtime or Chat. Recoverable Chat reviews retain review-specific hosts. Side hosts depend on same app run ID. Hibernated sessions have no live process. | New desktop run can retire earlier side hosts. Cold native resume differs from in-place adoption. Review publication can be pending independently. | `daemon/{persistent_chat_wiring,native_review_recovery}.go`, `service/review`, `service/chat`. No assumption of side-chat continuity. |
| Worker tools and credentials | Existing local tool may continue. Broker token issuance, AO hooks, browser and operator requests can fail during outage. | Expiry or lost grants deny calls. Neither OS ancestry nor a reconnected conversation proves authorization. | `daemon/{github_auth_wiring,github_broker_bindings}.go`, `service/githubbroker/{broker,env}.go`. Private persisted verifier, project, repository and branch bindings are rechecked. Keep worker, reviewer, SCM and human identities separate. |
| Desktop quit / explicit stop-agents | Best-effort exit includes shell and reviewer teardown. | Partial shutdown must be probed. Distinguish app loss from daemon-only kill. | `terminal/manager.go:403`, `session_manager/quit.go`. Shell tab, preview and browser processes are not certified worker hosts. |
| Reboot / host crash / service-wide kill | No volatile execution continuity assumed. | Preserve durable records, Git and native checkpoints. Verify process birth, boot and ownership before cleanup or explicit resume. | `processidentity`, `observe/reaper/reaper.go`, `lifecycle/runtime.go`, `session_manager/merge_archive.go`. Separate runtime and workload probes. Failed probes are unknown. Recent or sticky activity guards some death decisions. |

The Chat registry at `adapters/chatdriver/registry/registry.go:87-142` builds Codex and Unreal plus ACP bridges for Claude Code, OpenCode, OpenCode v2, Droid, Grok, Kimi, Kimchi, Pi, Cursor, OMP, Qwen, DeepSeek Harness, Command Code, Copilot, AGY, Docker Agent and Hermes. A directory such as `geminiacp` alone is insufficient evidence of registration. TUI selection comes separately through `daemon/lifecycle_wiring.go` and the agent registry. Provider-specific histories, prompts, credentials and descendants require separate evaluation even on a shared transport.
## Current authority and transaction map

Table names refer to the SQLite store, whose implementation files below are relative to `storage/sqlite/store/`. A store transaction and a logical operation often have different boundaries.

| Fact | Producer and durable owner | Commit boundary and exposure |
| --- | --- | --- |
| Intent and dependencies | Tracker issue and configured project supply intent. Only approved root manifest hash authorizes membership and edges. `observe/dependencyresolver/{manifest_graph,resolver,frontier,scheduler}.go` and `dagmanifest` read and evaluate. | `tracker_dependency_graph_observations` is a snapshot. `tracker_dependency_graph_operations` journals publication, separate from scheduler state. Fresh release check precedes `AddAssignee` at resolver:1033. That remote mutation can succeed without a local acknowledgement. Cache, health or a READY snapshot cannot authorize spawn. |
| Admission and scheduling | `observe/trackerintake/observer.go:189,345,447-561,821-856` checks existing sessions, assignment, time, graph, required merge commits and policy under gates. `tracker_scheduled_intakes`, `tracker_intake_quota_deferrals`, automation runs. | Process admission gate and per-issue publication gate with project reread through Spawn. Active schedule uniqueness, request prefix and committed bit distinguish confirmed vs ambiguous. Schedule dispatched update follows launch. Ordinary intake, manual spawn and automation have different replay keys. No universal dispatch receipt. |
| Task, attempt and execution | `domain/session.go:433`, `session_manager/manager.go:1125,1360-1406,1585,1696,1838-1907`, `session_store.go`. `sessions` holds project, issue (optional), harness, mode, request identity, activity, metadata and termination. | Unique nonempty client request ID plus hash/replay checks, or automation run binding, or plain seed. A preparation may be promoted. Seed, Git setup, runtime creation, metadata and request completion span multiple steps. Rollback and startup cleanup exist. Session identity can persist across relaunch. `domain/roadmap.go` projects attempts from evidence. No general persistent task-to-many-dispatch ledger was found. |
| Workspace and branch | Manager, workspace adapter, Git refs and filesystem, session metadata and `session_worktrees` for per-repo bindings and preservation. `session_worktree_store.go`, `workspace_restore_context.go` in session manager. | Workspace gates serialize local operations. Git creation/removal, preserved refs, uncommitted edits and SQLite commits are separate. Reattachment to a PR cannot reconstruct a dirty tree. Protect scratch and multi-repo identities too. |
| Runtime and conversation | Lifecycle applies runtime and activity observations. Manager coordinates explicit start, switch, exit, restore. Chat service owns live controllers. `sessions`, `session_terminal_turns`, `conversations`, `conversation_turns`, `conversation_provider_events`, provider history and host descriptors. | `session_interface_transition_store.go` commits controller epoch via transaction, checkpoints `session_interface_transitions`, queues `session_interface_transition_messages` and marks deliveries. Active-transition uniqueness and generation fencing protect one controller. Process operations remain outside. Derived display status never becomes a writer. |
| PR association, head, checks, reviews, comments | SCM is upstream truth. `pr_store.go` transacts `ClaimPR` and observation writes separately across `pr`, `pr_checks`, `pr_reviews`, `pr_review_threads`, `pr_comment` with alias handling and review write modes. | `observe/scm/observer.go:773-828` can preserve partial facts, write, call `lifecycle/reactions.go:647` synchronously, then update again. Crash between write and reaction is possible. A successful remote publish can precede local discovery (#133). Reconcile by repository, PR and revision. |
| Review, notifications and pending work | `autoreview`, `service/review`, `review/launcher.go`, lifecycle, `review_run`, `pr_review_round_budget`, `pr_review_round`, feedback signatures and retry state, `agent_switch_failure_outbox`, `reports` and `report_outputs`. | `auto_review_round_budget.go` reserves automatic run against budget transactionally. Native review recovery repairs publication/handoff. `report_store.go` creates report and outputs together, separately claims and acknowledges batches. Sending to a worker and GitHub posting cannot share the DB transaction. These receipts cover particular flows only. |
| Capacity, routing and accounting | `workerquota/policy.go`, `session_manager/worker_quota.go`, `daemon/worker_quota.go`, `worker_quota_session`, reviewer/automation deferrals, agent limits, usage and optional Codex efficiency collection. | Route selection and parked session facts do not reserve global CPU or resident slots. Configured floors require fresh known evidence, scheduled admission is stricter, ordinary routing can allow unknown and manual overrides can bypass routing. Token use cannot supply quota. |
| Reads, change delivery and permissions | `service/roadmap`, session services and HTTP derive views. DB triggers populate `change_log` in mutation transactions. Grant files, OS process state and host journals have separate lifetimes. | `cdc/{poller,broadcast,retention}.go` does synchronous in-process fanout, with default retention bounds 7 days / 100,000 rows. `daemon/cdc_wiring.go` seeks to the current head on restart. SSE cursor replay can age out. No per-effect commit ACK. Slow callbacks, writer contention, network deadlines and local guards can delay other work without a crash. |

**Example crash window.** A tracker assignment is visible to other clients before AO records a response. Intake can subsequently find a seed with a valid worktree and no committed request bit. Separately a PR can appear on GitHub before discovery. Fresh assignment, a matching scheduled request, host inventory and matching PR head answer four distinct questions. A single “running” or “done” flag cannot answer all four.

## Measurements and evidence limits

Linux Go 1.27.4, fresh test execution with temporary data/run paths, no race instrumentation. From `backend` run `go test -count=1 -json ./internal/{dagmanifest,observe/{dependencyresolver,trackerintake,reaper},adapters/{chatdriver/persistenthost,runtime/conpty},workerquota}` in Bash. Count JSON pass records with a Test field, including nested tests. Wall times are illustrative package elapsed times from one run, unsuitable as production SLOs.

| Package | Passed | Seconds | Relevant coverage |
| --- | ---: | ---: | --- |
| dagmanifest | 32 | 0.018 | grammar and graph validation |
| dependencyresolver | 131 | 0.806 | approval changes, cross-root holds, frontier, starvation simulation |
| trackerintake | 77 | 0.007 | schedules, dependency admission and ambiguity |
| reaper | 13 | 0.055 | failed and separate workload probes |
| persistenthost | 103 | 21.032 | process detach, replay, old-controller exclusion, Linux descendant reaping |
| conpty | 253 | 7.956 | pending reservations, attach replay, workload and native platform paths compiled here |
| workerquota | 34 | 0.005 | floors, exhaustion, reset and unknown |

All seven packages passed. `scheduler_sim_test.go:626` logged 266 requests / 186.2 virtual seconds on cycle 0 and 66 / 46.2 on cycle 1. `frontier_test.go:186` logged 61 steady requests at 100, 300 and 480 historical entries. Compare like fixtures only. No network timing is implied.

Additional focused tests passed in six packages. This combined filter reproduces the selected cases, including a separate startup-health run, with the same isolation from `backend`.

```bash
go test -count=1 -run 'Test(StartupHealth.*|Broker_PersistsGrantVerifiersAcrossDaemonRestart|NativeReview.*(Restart|Crash|AmbiguousWrite)|FeedbackRedelivery.*|ReconcileLive_Inconclusive.*|ReconcileLive_DoesNotTeardown.*|RestoreRoundTripPreservesMetadata|SpawnPRKillRoundTrip|ShutdownRetainsSignalHandlingThroughRestoration|GitHubBrokerSessionBranches.*)$' \
  ./internal/{service/{githubbroker,review},lifecycle,session_manager,integration,daemon}
```

[CI selection](../../scripts/ci-lanes.mjs) routes backend changes to [Go](../../.github/workflows/go.yml) and [CLI smoke](../../.github/workflows/cli-e2e.yml), with separate gateway tests, frontend and optional native lanes. This directory alone selects none of those suites. Existing unit, subprocess and SQLite integration evidence leaves a gap between a fake reconnect and an upgrade of two packaged releases under a real supervisor with active workers. See the [fault campaign](operations.md#qualification-campaign).

**Reported history, not verified live here.** [#167](https://github.com/wangyu0426/agent-orchestrator/issues/167) reports healthy endpoints during starvation. [#142](https://github.com/wangyu0426/agent-orchestrator/issues/142) reports worker broker failures after restart. [#91](https://github.com/wangyu0426/agent-orchestrator/issues/91) describes zombie accumulation under a live Linux host. [#76](https://github.com/wangyu0426/agent-orchestrator/issues/76) reports unknown ownership after reboot. They motivate tests even where fixes have landed.

**Unknown today.** Installed SHAs, unit stop scope, inherited descriptors, desktop parent/job behavior, versions and native history guarantees, actual pinning of tools, queue depth, downtime, load and quota quality are unknown. With separate owner permission collect redacted read-only unit properties, component digests, process birth/cgroup membership and health snapshots. Reproduce that topology on disposable data, compare before/after identity and output, and record distributions before a support decision. Until then classify each live tuple as unqualified.
