# Agent guidance audit baseline

This file records the first slice of the always-loaded agent-guidance audit and
defines a repeatable format for later slices. Scope is this AO repository only.

## Baseline and size

Issue #237 starts from `origin/main` at `2243e883948fa29d1c217d35a7e740b93ffc55a6`.
There was one repository `AGENTS.md` and no nested `AGENTS.md` files.

Measure the root file with `wc -l -w -c AGENTS.md`:

| Measure | Before | After | Change |
| --- | ---: | ---: | ---: |
| Lines | 190 | 99 | −91 |
| Words | 2,707 | 1,651 | −1,056 |
| Bytes | 19,553 | 12,256 | −7,297 |

These are direct line, word, and byte counts. No token count was measured.

## Before/after rule inventory

| Before | Action | Rationale | After / destination |
| --- | --- | --- | --- |
| Root command catalog and backend/frontend check lists | Delegated | Full command details belong in on-demand development guidance; direct daemon startup and the desktop bootstrapper are distinct operations. | `docs/development.md` covers build/test/typecheck, `go vet`, direct daemon startup, and optional Docker-dependent full workflow validation. The `ao start` bootstrapper remains described under `AGENTS.md` Distribution. Scoped local verification is in `CONTRIBUTING.md`. |
| Root real-Electron lab procedure | Delegated | Keep the safety-critical process available when desktop review is requested without loading it for every task. | `.agents/skills/ao-desktop-dev/SKILL.md` retains separate worktree, scratch data, real `npm ci`, logging, and process cleanup guidance. |
| Root API generation and parity walkthrough | Delegated | The contract map is the appropriate source for generated artifacts and their drift checks. | `docs/documentation-map.md#http-api-contract`; root keeps the code-first rule, generator, parity-test pointer, and generated-file pairing. |
| Run every CI validation job locally before any PR | Removed and replaced | Local effort should follow changed behavior and risk while preserving explicit acceptance, required checks, and security boundaries. | `CONTRIBUTING.md` defines scoped local verification, cases requiring broader suites, and remote evidence for every required branch-protection check and selected lane. CI workflows and `scripts/ci-lanes.mjs` are unchanged. |
| Review severity, independent delivery, and engineering-memory rules in separate root sections | Consolidated | These govern contributor delivery and review as one policy; technical reviewer behavior remains separately specified. | `CONTRIBUTING.md` is authoritative. `AGENTS.md` points to it. Automated reviewer contracts remain in `docs/native-review-policy-v1.md` and `docs/owner-review-policy-authority.md`. |
| Owner-approved DAG authority, listener/authentication boundary, offline triage exception, lifecycle evidence, storage/codegen rules, local state/privacy limits, release path, and single-publisher/macOS artifact rules | Retained | These are current implementation, security, data, or release contracts that must remain easy to find. | `AGENTS.md`, with the existing ADRs, dependency runbook, and desktop release guide as linked sources of detail. |
| Nested agent guidance | Retained as none | The baseline search found no nested `AGENTS.md`; no second always-loaded rule set needed consolidation. | No nested guidance added. |

## Local validation

- `git diff --check`: passed.
- Added local Markdown links and anchors: 14 references checked, all resolved.
- `scripts/ci-lanes.mjs` selection for the seven changed paths: no component
  lane; `ci-ok` still aggregates the pull request run. The workflow and lane
  selector files are unchanged.
- No runtime tests were applicable to these documentation and skill changes.

## Reusable audit format

For each later slice, record:

- repository, issue/slice, base commit, and the root plus nested guidance files searched;
- before/after `wc -l -w -c AGENTS.md` output and net lines, words, and bytes;
- one inventory row per rule group with its source, action (removed,
  consolidated, delegated, or retained), rationale, destination, and preserved
  hard requirement;
- link and contradiction checks, CI/lane files inspected, local checks run, and
  exact remote required-check evidence or an explicit validation gap.

Do not estimate tokens. If a later task requires token counts, name the tokenizer
and version and record the exact command.
