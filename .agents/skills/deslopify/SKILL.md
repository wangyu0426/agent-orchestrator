---
name: deslopify
description: Survey the repository for evidence-backed reductions in architectural complexity, or implement a maintainer-approved subset of the survey.
---

# Deslopify

A periodic architecture retro, not a replacement for scoped PR review. Inspired by the [Asyncband deslopify workflow](https://github.com/apache/asyncband/blob/b6b8adff/.agents/skills/deslopify/SKILL.md); this skill is independently written for this repository.

## Survey (default)

- Read the repository's instructions and architecture documents. Inspect the current fork's main branch at a recorded commit SHA (or an explicitly requested ref); fetch when possible, otherwise disclose staleness. Use git object reads if the checkout differs. Do not switch branches, edit files, write reports to disk, open issues/PRs, deploy, or mutate external systems during a survey.
- Review recent merges, open PRs, ADRs and maintainer decisions. Avoid duplicating pending work or reopening a rejected design without new evidence. Expand the scope across module boundaries where the callers lead.
- Follow actual call chains, ownership, persisted facts and observable behavior. Prefer a simpler invariant or single authority over superficial deduplication. Count concrete friction: repeated state transitions, redundant translation layers, inconsistent recovery paths, maintenance duplication or test complexity. Leave intentional compatibility and safety checks alone unless their replacement preserves the contract.

## AO-specific lenses

Read `AGENTS.md`, `CONTRIBUTING.md`, `DESIGN.md`, `docs/architecture.md`, applicable ADRs and current subsystem docs.

- Session lifecycle: trace durable facts, derived status, runtime identity, reaping and restart recovery. Unknown probes are not proof of death; preserve dirty worktrees and durable migrations.
- Intake, dependency scheduling, quota routing and reviewer loops: identify duplicated transition authority or competing retry/handoff paths. Preserve scheduling constraints, provider capabilities, explicit owner merge gates and fail-closed behavior. Do not turn advisory findings into runtime review gates.
- GitHub credential broker and PR publication: trace actor identity, grant scope, branch binding, reconciliation and retry idempotency. Never simplify by broadening grants, exposing credentials or removing an authorization boundary.
- Daemon, CLI, frontend and storage: retain thin-client boundaries, code-first API generation, SQLite CDC and existing listener/authentication rules. Inspect adapters, tests and generated contracts before suggesting consolidation.

## Survey output

Return the inspected SHA, scope, constraints and ranked findings in the conversation. For each finding include:

1. Evidence: exact paths, symbols, line ranges at that SHA, real callers, and relevant decisions/PRs.
2. Cost: the concrete complexity or maintenance burden and why it matters.
3. Proposal: the smaller model or invariant, with a bounded implementation slice and dependencies.
4. Impact: behavior, compatibility, data, security and public-contract implications; distinguish internal cleanup from contract redesign.
5. Verification: the regression, comparison or benchmark that would falsify the proposal; identify evidence gaps.

Report suspected correctness defects separately from simplification candidates, distinguishing confirmed observations from hypotheses. No worthwhile findings is an acceptable outcome. Stop after the report; selection is the maintainer's decision, not an implicit mandate to implement.

## Implement selected findings

Only implement explicitly selected findings, preserving their agreed scope and review constraints. Recheck the target SHA and callers against current main; return materially changed proposals for approval. Use independent reviewable slices (one finding per commit where practical), and separate PRs for independent work or incompatible risk profiles under the repository's PR rules. Avoid incidental churn. Confirm suspected defects with a focused regression before claiming a fix.

Follow the root PR hygiene and contribution rules. Choose targeted Go tests and race tests for lifecycle/concurrency, restart/reconciliation and authorization regressions for persisted state and broker changes, and HTTP/CLI parity checks for contract changes. Regenerate API or sqlc artifacts through the documented commands when applicable. Run the required CI-equivalent checks; use isolated scratch data for UI/runtime validation and never touch live daemon state. Compare performance claims with identical workload and toolchain.

Report the PR URL, head SHA, commits, observed validation results and exact gaps. Do not auto-merge or enable recurring execution. Leave unselected findings advisory.
