# agent-orchestrator rewrite docs

Agent Orchestrator runs as a long-running Go backend daemon
(`backend/`) plus an Electron + TypeScript frontend (`frontend/`). The backend
supervises coding-agent sessions and exposes daemon control, project/session
state, terminal streaming, and CDC/event infrastructure.

Start with [architecture.md](architecture.md) for the current backend model and
[cli/README.md](cli/README.md) for the CLI surface.

## Long-term direction

[Agent execution OS vision](agent-os-vision.md) describes the self-hosted fork's
long-term goal: deterministic task execution and recovery without requiring an
orchestrator LLM to remain online. It is a vision, not shipped functionality or
a mandate to rewrite the existing architecture.

[Architecture V2 proposal](execution-os-v2/README.md) audits restart behavior and
proposes deployment boundaries, recovery gates and a draft delivery graph.

## Reference docs

Gemini CLI setup, permission mapping, and current capability limits are documented
in [gemini-cli.md](gemini-cli.md).

| Doc                                                    | What it covers                                                                                                        |
| ------------------------------------------------------ | --------------------------------------------------------------------------------------------------------------------- |
| [agent-guidance-audit.md](agent-guidance-audit.md) | Before/after inventory and reusable audit format for always-loaded agent guidance. |
| [configuration.md](configuration.md) | Human and agent configuration handbook: daemon, projects, role routing, identity, review and dependency roots. |
| [documentation-coverage.md](documentation-coverage.md) | Stable-release baseline, covered user paths, and hands-on verification still needed. |
| [documentation-map.md](documentation-map.md) | Human-facing docs vs the machine-readable contract layer, source of truth per concern, and the CI gates that hold it. |
| [Public manual sources](../frontend/src/docs/content/index.mdx) | Existing user guides, configuration, capability catalog, CLI reference, and mobile access pages. |
| [architecture.md](architecture.md)                     | Current backend model, package layout, status derivation, persistence/CDC, and load-bearing rules.                    |
| [dependency-graph-api.md](dependency-graph-api.md) | Project-scoped resolver graph API, snapshot freshness, bounds, and dashboard gateway contract. |
| [dependency-manifest-cutover.md](dependency-manifest-cutover.md) | Operator runbook for moving dependency roots from native GitHub relationships to the root `ao-dag` manifest: migration audit, cutover, rollback, request-cost evidence and the live BVT checklist. |
| [roadmap-api.md](roadmap-api.md) | Versioned roadmap read model: graph snapshot plus per-issue stage evidence, schema, and examples. |
| [operator-gateway/README.md](../operator-gateway/README.md) | Read-only operator gateway route contract, tests, versioned deployment, rollback, and HTTPS smoke. |
| [scm-observer.md](scm-observer.md)                     | SCM subsystem: polling pipeline, durable-state invariants, PR identity model, and the rename/transfer design.         |
| [github-review-identities.md](github-review-identities.md) | Separate Worker and Reviewer GitHub Apps, native review events, permissions, ruleset effects, migration, and rollback. |
| [review-assessments.md](review-assessments.md) | Typed run-bound assessments, full-only strict admission and qualification, atomic submission, evidence holds, and rollout fences. |
| [review-qualification.md](review-qualification.md) | #244 comparative review evidence, joinability gaps, and offline qualification proposal for owner approval. |
| [native-review-policy-v1.md](native-review-policy-v1.md) | Versioned owner policy, typed findings and evidence, reducer behavior, and strict-review compatibility and rollout contract. |
| [owner-review-policy-authority.md](owner-review-policy-authority.md) | Daemon-owned owner policy registration, immutable revision/run pins, authorization, and remaining owner decisions. |
| [strict-full-review-pilot.md](strict-full-review-pilot.md) | Eval-instance configuration, owner-selected qualification profiles, CLI/HTTP activation, diagnostics, stop gates, and safe rollback for the bounded Strict Full Review pilot. |
| [native-incremental-review.md](native-incremental-review.md) | Opt-in incremental scope for ordinary native review without strict qualification: baseline provenance, invalidation, finding carryover, rollout and rollback. |
| [automatic-review-round-budgets.md](automatic-review-round-budgets.md) | Per-PR automatic verdict limits, configuration precedence, owner authorization, and upgrade baseline. |
| [worker-quota-failover.md](worker-quota-failover.md) | Daemon-wide worker quota routing, Quotum configuration, and session recovery. |
| [codex-efficiency.md](codex-efficiency.md) | Local Codex token and duration comparison by model, reasoning effort, role, and project. |
| [token-usage-contract.md](token-usage-contract.md) | Harness-neutral native token usage data contract, limitations, and before/after comparison method. |
| [merged-session-archive-recovery.md](merged-session-archive-recovery.md) | Safe diagnostics and post-reboot smoke checks for merged session ownership reconciliation. |
| [appimage-runtime-leak.md](appimage-runtime-leak.md) | Linux `ao start` AppImage runtime leak (#165): root cause, fix, regression tests, and safe operator diagnostics/recovery. |
| [local-ci-storage.md](local-ci-storage.md) | Local CI (`@redwoodjs/agent-ci` / `run-local-ci`) storage ownership, workspace cleanup, cache/diagnostic retention, and historical remediation (#157). |
| [backend-code-structure.md](backend-code-structure.md) | Package ownership rules for the Go backend: domain, services, ports, adapters, storage, HTTP, CLI, and daemon wiring. |
| [cli/README.md](cli/README.md)                         | CLI commands and daemon control surface.                                                                              |
| [cloud-development.md](cloud-development.md)           | Current public Cloud sources, local stack, tests, and hosted-environment boundaries. |
| [cloud-refactor.md](cloud-refactor.md)                 | Historical split design for shared Cloud contracts and UI; not the current setup guide. |
| [self-hosted-remote.md](self-hosted-remote.md)         | Set up a VM as a remote host and link it to an AO account (by hand or as an agent over SSH), client workflow, security boundary, and current limits. |
| [upstream-sync-v0.15.5.md](upstream-sync-v0.15.5.md)   | Fork integration record for upstream stable v0.15.5, preserved fork behavior, migration validation, and self-hosted upgrade/rollback. |
| [development.md](development.md)                       | Prerequisites, build steps, running tests, and troubleshooting for local development.                                 |
| [harnesses/unreal-agent.md](harnesses/unreal-agent.md) | Built-in Unreal Agent Chat setup, provider environment, persistence, and current limits.                              |
| [harnesses/mimo-code.md](harnesses/mimo-code.md)       | MiMo Code TUI setup, permissions, activity hooks, exact restore, and current limits.                                 |
| [harnesses/deepseek-harness.md](harnesses/deepseek-harness.md) | DeepSeek Harness Chat over ACP, headless task mode, credentials, and current limits.                        |
| [harnesses/command-code.md](harnesses/command-code.md)   | Command Code TUI setup, activity hooks, Chat over `cmd acp`, exact restore, and current limits.                 |
| [harnesses/stakpak.md](harnesses/stakpak.md)             | Stakpak Agent TUI setup, screen-read activity, permissions, exact restore, and current limits.                  |
| [STATUS.md](STATUS.md)                                 | What is shipped on `main` today and what is still in flight.                                                          |
| [stack.md](stack.md)                                   | Accepted library/runtime choices, pending stack decisions, and dependencies explicitly avoided for V1.                |
| [telemetry.md](telemetry.md)                           | User-facing overview of product telemetry, privacy safeguards, and opt-out controls.                                    |
| [posthog-cost-controls.md](posthog-cost-controls.md)   | PostHog event-name migration, ingestion drop rules, and dashboard queries for reducing telemetry spend.              |

See [startup-cues.md](startup-cues.md) for command cues that gate a new worktree’s opening turn.

## Mental model

Persist durable facts, derive display status:

- session table: `activity_state`, `is_terminated`, identity, metadata
- PR tables: PR/CI/review facts
- derived read model: `service.Session` computes display status from session + PR facts
