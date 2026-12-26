# Architecture V2 — independently deployable Agent Execution OS

> **已放弃，代码已删除，仅作历史记录。** Execution OS V2 was abandoned and will not be completed. The lab packages (`backend/internal/lab/`) and their CI check were deleted ([#363](https://github.com/wangyu0426/agent-orchestrator/issues/363)); the last tree that contains them is tag `archive/execution-os-v2`. Dormant production code is still in the tree. Everything below is kept as written and does not describe current behaviour, including statements about code under `lab/`.

**Decision requested** — review the architecture and proposed issue boundaries for [#186](https://github.com/wangyu0426/agent-orchestrator/issues/186). This is a documentation proposal. #186 remains an unassigned planning and owner acceptance tracker outside automatic intake. Approval to implement, create issues, register a graph, deploy or merge is separate.

## Executive summary

**Keep one control daemon and make it replaceable while qualified workers continue running.** Retain the existing per-session Chat and PTY hosts. Give each host cohort a tested contract with the next and previous daemon. Keep scheduling, resource admission, lifecycle transitions and durable commands together in SQLite. Isolate read-only GitHub polling in an optional process and use the existing independent operator gateway. Put approved deployment and rollback in the single independent executor planned in [#141](https://github.com/wangyu0426/agent-orchestrator/issues/141).

The [audit of main at 01151e32](audit.md) found that a normal replacement already detaches some providers. Desktop quit can stop them. Scheduling, review delivery, credential brokering and operator connections share the daemon lifetime. A live provider PID alone cannot prove that the provider can publish work or safely receive the same prompt again. The next investment should be proof of adoption, durable pending work and safe rollback.

**Operational payoff.** A poller or gateway release can happen without restarting the scheduler. A scheduler or primary API release replaces the control daemon once. During that bounded interval qualified workers keep their native turns and checkouts, new control effects pause, and credentials or approvals may have to wait. The replacement proves ownership, reconciles uncertain effects and resumes only safe scopes. Previously authorized work can run through review and dependency release with the planning LLM offline. Humans retain intent, risk, deployment and merge decisions.

**Principal risk.** The supervisor may kill the very hosts the application detached. An older daemon may mishandle a newer command even on a readable schema. External operations can succeed with a lost response. The plan therefore starts with disposable process tests and a compatibility bridge, requires evidence before retry, and treats unsupported or ambiguous cases as explicit holds. No live tuple has been certified. A short control outage is part of the proposed contract. Uninterrupted broker or API availability would require another design decision.

**Estimated complexity — high, incremental.** The [26-card graph](delivery.md#draft-dependency-manifest) has 11 dependency layers including acceptance, with parallel work on runtime, observation and delivery tooling. Rough planning estimate in engineering weeks, before measuring the lab, assuming existing adapters and one initial Linux headless profile.

| Work | Effort | Main uncertainty |
| --- | ---: | --- |
| Foundations and version inventory | 3–5 | Reproducible packaged fixtures and supervisor |
| Durable execution and host adoption | 9–16 | Pending-input proof, existing session migration, credential lifetimes |
| Observation and delivery | 4–7 | Read adapter separation, partial evidence and replay |
| #141 deployment workflow | 5–9 | OS stop scope, backup, compatibility and recovery |
| Qualification and owner evidence | 4–8 | Fault reproduction, provider availability and native runners |
| **Total** | **25–45** | Excludes external #16, owner wait, production rollout and broad provider expansion |

These are effort ranges, not elapsed dates. Budget roughly one to two weeks per ordinary card with more time on cross-process changes. Re-estimate after LAB and the first mixed-version adoption drill. The first useful checkpoint is a tested compatibility matrix and an explicit deny list. The first production candidate requires the entire safety and acceptance path.

## Freeze status: what is live, dormant or lab

**V2 is frozen (owner decision, 2026-12-25).** The cards below are merged, but V2 is not wired into the daemon or CLI and no further wiring is planned for now. Each part is in exactly one state:

- **live**: reachable from the running daemon or CLI.
- **dormant**: in production code and compiled in, but not activated. Marked `//ao:lifecycle dormant` in source (one line in the package doc comment or at the top of the file). `grep -rn '^//ao:lifecycle' backend` lists them.
- **lab**: under `backend/internal/lab/`. Built and tested in CI, never imported by production code. `scripts/check-lab-isolation.sh` fails if a non-test file outside `lab/` imports it or if the `cmd/ao` or backend root dependency closure contains a lab package on linux, darwin or windows. CI runs it as the `lab-isolation` job in `.github/workflows/go.yml`. Test-only imports are allowed (`observe/scm` to `scmjobs`, `persistenthost` and `conpty` to `compatwire`, `sqlite/store` to `reviewfeedback`).

| Part | State | Location |
| --- | --- | --- |
| Boot epoch fence | dormant | `internal/bootepoch`, `store/boot_epoch_store.go` |
| Command intent outbox | dormant | `internal/cmdoutbox`, `store/command_intent_store.go` |
| Launch claim and settlement | dormant | `internal/launchclaim`, `internal/launchsettle`, `store/launch_claim_store.go`, `store/launch_settlement_store.go` |
| Pending reaction | dormant | `internal/reactpending`, `store/pr_pending_reaction_store.go` |
| Task ledger store | dormant | `store/task_ledger_store.go` |
| Drain barrier | dormant | `internal/drainbarrier`, `store/drain_barrier_store.go`, `store/drain_admission.go`. Admission checkpoints are wired, but nothing activates the bridge. |
| Drain operator service | dormant | `internal/service/drainops` (kept in place: it is the drain barrier's operator end) |
| Build plan, compatibility wire, backup plan, switch and verify executors, execution events, SCM poll jobs and poller, chat adoption, PTY owner, release guard, review feedback, execution lab, crash campaign, rehearsal, skew matrix, soak qualification, release dossier | lab | `internal/lab/...` |

Do not activate the drain bridge before P1-2 is fixed. Wiring any of this is a separate, owner-approved change that moves the package out of `lab/` first.

## Review map

| Question | Evidence or proposal |
| --- | --- |
| What runs, stops, survives and commits today? | [Process diagram, import counts, shutdown, authority matrix, local tests and unknowns](audit.md) |
| Why these deployment boundaries? | [Target diagram, alternatives, identities, transactions, fencing and delivery ADRs](design.md) |
| How does AO update itself and recover? | [Mixed-version contract, runbook, telemetry, fault tests and soak](operations.md) |
| Which roadmap owns each behavior? | [Open and closed issue reconciliation](roadmap.md) |
| What can be built independently? | [Issue specifications, symbolic manifest and graph checks](delivery.md) |
| What do local processes say to each other? | [Hello, envelope, digest, framing and conformance vectors](local-wire-protocol.md), defined but not in use |

## Owner decision checklist

Each item is unresolved. The text describes the recommended starting choice and the evidence that could change it.

- [ ] **Release scope.** Start with Linux headless Codex Chat, AGY ACP and a qualified native PTY path, including reviewer roles. Which exact supervisors, harness versions and pending states are mandatory? Require a per-tuple evidence sheet. Keep other modes usable with explicit drain/restore or hold.
- [ ] **Continuity budget.** Accept bounded primary API, broker and admission interruption during daemon replacement? Review measured client retries, buffering, credential expiry and operator availability before setting a limit. If continuous access is mandatory, reconsider the broker boundary first.
- [ ] **Deployment units.** Approve one writer, version-pinned hosts, independent gateway and #141 executor. Approve optional SCM extraction only after comparing isolation, latency and authority against embedded polling. No separate scheduler or quota service.
- [ ] **State and durability.** Confirm task incarnation/reopen semantics, controller fencing, mandatory holds and the durability threshold for power loss. Require storage and throughput measurements before changing sync policy. Confirm audit retention and handling of sensitive recovery evidence.
- [ ] **Trust and rollout.** Select trusted artifact provenance, operator identity and approval lifetime. Verify service stop scope and write protection with owner-authorized evidence. Approve any required packaging, service or compatibility exception individually. No permission expansion is presumed.
- [ ] **Migration and fallback.** Approve a quiescent bridge installation, tested adjacent-version support and a minimum retained rollback set. Identify who can authorize forward repair when recovery would otherwise risk acknowledged work. No automatic database rewind.
- [ ] **Roadmap.** Confirm #16 ownership and the single #141 track, graph publication constraints, real issue membership and external evidence. Decide separately whether to authorize issue creation. Keep #186 out of scheduling.
- [ ] **Acceptance.** Ratify measured SLOs, supported tuples, zero-tolerance safety gates and soak length. Review fault results and a planner-offline self-update with parallel roots. Require a recorded human decision for the exact release set. Any subsequent live plan still requires separate approval.

Deferred work includes remote fleet execution, distributed storage or HA, new providers, autonomous routing, additional review policy, automatic production deployment or merge, product UI and generalized workflow engines. Existing desktop and headless behavior is the default compatibility requirement. No exception is taken in this pass.
