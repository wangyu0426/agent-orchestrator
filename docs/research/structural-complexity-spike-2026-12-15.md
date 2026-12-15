# Spike: structural complexity and agent retrieval cost

Date: 2026-12-15. Status: advisory findings; no implementation or rollout authorized.
Source baseline: [`2243e883948fa29d1c217d35a7e740b93ffc55a6`](https://github.com/wangyu0426/agent-orchestrator/tree/2243e883948fa29d1c217d35a7e740b93ffc55a6) (main at inspection). Owner requested a documentation-only record of this audit directly on fork main. This is not a new architecture root, a replacement for the V2 plan, or an approval to change runtime behavior.

## Question

Which existing complexity makes the next correct code change more expensive, and which can be eliminated without copying the problem into Execution OS V2? Optimize agent context and investigation cost, change blast radius, authority consistency and verification cost rather than LOC or aesthetic uniformity. Preserve upstream compatibility where useful; do not introduce needless fork divergence.

## Method and limits

Read the Git tree (8,380 entries, non-truncated), selected Go source files and registries, the current architecture/status documents, and the published scope of [#177](https://github.com/wangyu0426/agent-orchestrator/issues/177), [#188](https://github.com/wangyu0426/agent-orchestrator/issues/188) and [#236](https://github.com/wangyu0426/agent-orchestrator/issues/236). This is a static reconnaissance spike, not a complete architecture audit or confirmed bug report. File bytes and approximate source spans are hotspot indicators only. No local Go builds/tests, full import/call graph, production profiling, live daemon inspection, or agent/token benchmarks were executed. No runtime or configuration was changed.

| Selected source hotspot | File bytes | Observed scope |
| --- | ---: | --- |
| [session_manager/manager.go](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/session_manager/manager.go) | 370,897 | 8,705 lines; spawn, restore, relaunch, termination, delivery |
| [storage/sqlite/store/conversation_store.go](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/storage/sqlite/store/conversation_store.go) | 214,743 | size-only observation |
| [service/chat/controller.go](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/service/chat/controller.go) | 182,072 | size-only observation |
| [service/chat/service.go](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/service/chat/service.go) | 136,451 | size-only observation |
| [observe/scm/observer.go](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/observe/scm/observer.go) | 102,881 | polling, discovery, refresh and reconciliation |
| [review/review.go](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/review/review.go) | 100,748 | review selection, capture, launch, recovery and cancellation |
| [daemon/daemon.go](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/daemon/daemon.go) | 95,240 | composition and lifecycle of services |
| [lifecycle/manager.go](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/lifecycle/manager.go) | 82,522 | activity/runtime facts, lifecycle and controller epochs |

Approximate spans to the next top-level function: daemon Run 1,721 lines; session Spawn 807; review TriggerWithOptions 635; lifecycle ApplyActivitySignal 626; SCM Poll 399. These include intervening declarations/comments and are not exact function-body LOC or complexity scores. The chat/store files above were located by size, not audited for defects.

## A. Provider capability declarations — candidate for a bounded spike

Evidence:
- [Agent registry](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/adapters/agent/registry/registry.go) already centralizes worker constructors.
- [Chat registry Build](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/adapters/chatdriver/registry/registry.go#L91-L141) separately assembles Chat drivers and their agent plugins.
- [Reviewer registry Constructors/NewResolver](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/adapters/reviewer/registry.go#L35-L99) maintains its own constructors and checks them against domain.AllReviewerHarnesses.
- [Lifecycle wiring](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/daemon/lifecycle_wiring.go) already queries adapter-declared readiness, blocked-input and active-turn capabilities through ports; preserve that good pattern.

Hypothesis: a shared, typed capability inventory may reduce repeated edits and discovery cost when a provider gains or loses a supported mode. Existing separate registries are intentional and already provide some consistency checks; no divergence or incident is established here.

Next spike: map actual registration, domain vocabulary, UI/catalog consumers and runtime capability probes; compare two recent provider additions and count required manual edits and consistency tests. Identify only genuinely duplicated static facts. Consider generating or deriving a read-only descriptor from existing constructors/interfaces before creating a new registry. Do not combine provider implementations, infer Chat/Review support from Worker support, flatten permission differences, share credentials, or treat declared support as installation/auth/runtime readiness.

Acceptance for a later selected implementation: demonstrate fewer independently maintained facts and equivalent per-harness, per-mode support, model selection and permission/restore behavior; unknown capability remains unsupported. Existing registry, API/UI compatibility and adapter tests remain green. If the current registry arrangement is clearer or the change has no measurable payoff, retain it.

## B. Repository and issue identity — candidate for differential tests first

Evidence:
- [Tracker intake repo/host parsing](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/observe/trackerintake/observer.go#L993-L1100) handles provider-native paths, GitHub hosts, GitLab nested namespaces and self-managed GitLab.
- [Dependency resolver repo/issue identity](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/observe/dependencyresolver/resolver.go#L1065-L1129) uses domain.ResolveGitHubDependencyRepository plus GitHub-specific canonical issue parsing and active keys.

Hypothesis: duplicated normalization may increase context cost and permit inconsistent identities across release, intake, PR and credential boundaries. The inspected functions have different provider scopes; duplication is not proof of conflicting behavior or a security defect.

Next spike: enumerate real callers and supported identity formats; add a differential fixture matrix for HTTPS/SSH, host/case, explicit overrides, nested GitLab namespaces, GitHub Enterprise, invalid/ambiguous inputs, and persisted identifiers. Identify truly equivalent semantics and any intentionally different scope. Prefer a common pure normalization primitive only where equivalence is proven. Keep broker/SCM authorization and repository scope strict; never collapse distinct hosts or accept new inputs as incidental cleanup.

Acceptance for later implementation: one authoritative normalization path for equivalent inputs, with provider-specific validation and explicit error behavior; preserve existing persisted identities and graph/PR/broker compatibility. Any semantic correction or migration requires separately scoped evidence and approval. No changes to DAG authority or live intake.

## C. Session Manager, lifecycle, observation and daemon composition — fold into V2

- [Spawn](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/session_manager/manager.go#L1113-L1185) already combines client request replay, project policy, branch rules, permissions and quota; the rest of the function spans workspace/runtime launch. Candidate logical phases are admission, immutable launch plan, execution and reconciliation.
- [ApplyActivitySignal](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/lifecycle/manager.go#L587-L665) normalizes signals, distinguishes root/subagent provenance and coordinates pending launches. [ApplyPRObservation](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/lifecycle/reactions.go#L110) spans observations and reactions. These have real ordering/fencing requirements; extraction must preserve them.
- [SCM Poll](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/observe/scm/observer.go#L506) and [daemon Run](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/daemon/daemon.go#L170) are additional coordination hotspots.

The existing [V2 audit](../execution-os-v2/audit.md), [design](../execution-os-v2/design.md) and [#188](https://github.com/wangyu0426/agent-orchestrator/issues/188) already cover task/attempt identity, epoch fencing, durable outbox, observation/effect authority, admission, launch, recovery and ordered feedback. In particular [#194](https://github.com/wangyu0426/agent-orchestrator/issues/194), [#198](https://github.com/wangyu0426/agent-orchestrator/issues/198), [#202](https://github.com/wangyu0426/agent-orchestrator/issues/202), [#203](https://github.com/wangyu0426/agent-orchestrator/issues/203), [#204](https://github.com/wangyu0426/agent-orchestrator/issues/204) and [#206](https://github.com/wangyu0426/agent-orchestrator/issues/206) own related work. Do not create a parallel migration or mechanically split files as a substitute for their acceptance criteria. Keep one writer, explicit unknown observations, idempotent effects, recovery and compatibility.

## D. Review Engine — reassess after existing work

[TriggerWithOptions](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/review/review.go#L370) spans review selection, evidence capture, policy/budget admission and launch, alongside independent restore/cancel/list paths. [Review service](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/service/review/review.go) and [automatic review coordinator](https://github.com/wangyu0426/agent-orchestrator/blob/2243e883948fa29d1c217d35a7e740b93ffc55a6/backend/internal/autoreview/coordinator.go) own additional orchestration.

[#177](https://github.com/wangyu0426/agent-orchestrator/issues/177) already covers strict admission, evidence, findings, incremental review and qualification ([#235](https://github.com/wangyu0426/agent-orchestrator/issues/235), [#181](https://github.com/wangyu0426/agent-orchestrator/issues/181)). [#236](https://github.com/wangyu0426/agent-orchestrator/issues/236) covers instruction and prompt reduction, dispatch authority and reviewer transport wording ([#237](https://github.com/wangyu0426/agent-orchestrator/issues/237)–[#240](https://github.com/wangyu0426/agent-orchestrator/issues/240)). Reassess after those slices merge: use actual callers, support envelope and replay tests to determine whether old paths can be retired. No legacy deletion, extra reviewer loop, changed review mode, weaker evidence or changed merge gate authorized by this spike.

## E. Revision-pinned code knowledge index — independent, proposed first experiment

Reuse the existing dev-rag-service foundation (separate repository, retrieval-only and domain-agnostic core). Do not add a second vector store or mandatory model to AO. Source-specific Go extraction belongs in a read-only adapter/tool, not the AO execution authority or retrieval core.

Proposed layers:

| Index | Deterministic evidence | Limits |
| --- | --- | --- |
| Symbol | Go AST/types, package, qualified symbol, source span | Build tags/platform and generated sources explicit |
| Dependency | imports, statically resolved caller/callee and interface relations | Dynamic dispatch/reflection/unknown edges labeled, not invented |
| Contract | test names, interfaces, schemas, assertions and linked specification excerpts | A test declaration is not a passing test or proof of semantic coverage |
| Decision | ADR, issue, PR and explicit owner decision references | Mutable tracker evidence needs independent capture provenance; not an inferred invariant |

Start with a bounded AO Go-only symbol/import index. Evaluate go/ast, go/types and go/packages in an isolated, controlled checkout with pinned source/toolchain and no execution of repository scripts. Record namespace, source ID, exact full commit SHA, path, line range, stable record ID, extractor version and evidence class. No stale revision fallback; an unavailable exact revision must report a miss or use explicit local-source fallback. Index content is untrusted evidence, not instructions or authority to act.

Update on merged commits, not only refactors. Prefer immutable revision publication with a verified incremental build or full rebuild where invalidation is uncertain; preserve prior index on failed rebuild. Never mix revisions, expose private source publicly, ingest credentials/local session data, or assume indexing grants redistribution rights. Decision indexing may follow separately; do not publish mutable issue/PR data under a misleading immutable source pin.

Experiment: fixed task questions (provider capability discovery, issue identity, spawn admission, review ownership), pinned code revision, known reference answers/source locations. Compare ordinary source navigation against symbol/import retrieval, recording correctness, source files/bytes read, tool calls, time, missing/incorrect references and tokens only when observed. If later testing with models, use identical task/model/effort and safe-acceptance rubric, bounded owner-approved spend. No invented token savings. Measure index build/update cost and stale/missing-revision behavior as well as retrieval benefits. Extend to typed callers/contracts only if baseline usefulness justifies it.

## Decision and next steps

1. Candidate P1: bounded code index experiment; validate retrieval benefit before expanding.
2. Candidate P1: capability inventory and identity differential tests; implement only selected, evidence-backed reductions.
3. Session/lifecycle/SCM/daemon: use the existing V2 roadmap, not a second root.
4. Review: revisit after #177 and #236.
5. No LOC target, broad formatting, speculative interface layers, blanket provider unification or full rewrite.

For any selected refactor, compare before/after state authority, cross-module dependency surface, task-specific retrieval burden, and verification scope. Preserve externally observable behavior except for explicitly authorized fixes, and minimize unnecessary divergence from upstream. Document negatives as valid outcomes. This report creates no tasks, changes no DAG, assigns no workers, runs no model experiments and authorizes no deployment.
