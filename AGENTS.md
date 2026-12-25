# AGENTS.md

Operational guidance for coding agents working in this repository. Keep changes small, match the current rewrite architecture, and prefer the documented daemon/API boundaries over behavior from the old TypeScript implementation.

Follow [CONTRIBUTING.md](CONTRIBUTING.md) before choosing an issue or starting work.

## Repo layout

- `backend/`: Go rewrite of Agent Orchestrator with the Cobra `ao` CLI, loopback HTTP daemon, services, SQLite storage, lifecycle/reaper, runtime/workspace/agent/tracker adapters, terminal mux, and tests.
- `frontend/`: Electron + React supervisor wired to the daemon through the generated typed client. Treat it as a thin supervisor/UI surface; do not move daemon logic into it.
- `docs/`: Current architecture and status notes. Start here before changing lifecycle, CLI, agents, storage, or daemon behavior.
- `test/`: External smoke/e2e assets, including the CLI fresh-install container check.
- `contracts/cloud/` and `packages/cloud-client/`: the AO Cloud API contract and its typed client. The AO Cloud control plane is not in this repository: it lives in the private `OrchestratorInc/ao-control-plane`, and code here reaches it only through this contract (`scripts/check-public-boundary.sh` enforces it).
- `.github/workflows/`: CI definitions. See [CONTRIBUTING.md](CONTRIBUTING.md) for lane selection and verification guidance.

## Development and verification

Use [docs/development.md](docs/development.md) for setup and commands. Use
`ao preview [url]` for the session browser; for real Electron review, follow the
[ao-desktop-dev skill](.agents/skills/ao-desktop-dev/SKILL.md), which requires a
separate worktree and scratch data. See [CONTRIBUTING.md](CONTRIBUTING.md) for
scoped local verification and remote required-check evidence.

## Where to look first

- `README.md`: Current run/config/test quickstart.
- `docs/README.md`: Docs index.
- `docs/documentation-map.md`: Which artifacts are the machine-readable contract layer (`openapi.yaml`, `AGENTS.md`, `skills/`, sqlc `gen/`), what each is source of truth for, and how CI keeps them from drifting.
- `docs/architecture.md`: Backend mental model, package layout, lifecycle/session/service boundaries, and load-bearing rules.
- `docs/STATUS.md`: What is shipped on `main` today and what is still in flight.
- `docs/cli/README.md`: Intended CLI shape, a thin Cobra client over daemon HTTP with no direct storage/runtime access.
- `CLAUDE.md`: Compatibility pointer for Claude Code. It directs agents back to `AGENTS.md`.

For code entry points:

- CLI commands: `backend/internal/cli/*.go`; follow nearby command/test patterns before adding a new style.
- HTTP controllers and DTOs: `backend/internal/httpd/controllers/`.
- Service read/write boundaries: `backend/internal/service/`.
- Domain vocabulary: `backend/internal/domain/`.
- Port contracts: `backend/internal/ports/`.
- SQLite queries/migrations/store: `backend/internal/storage/sqlite/`.
- Generated sqlc code: `backend/internal/storage/sqlite/gen/`.

## Distribution

- The **desktop app** (GitHub Releases) is the canonical, auto-updating install path. Point users there first.
- **npm still works but is no longer recommended.** `0.10.0` is the final version published to npm; the `@aoagents/ao` package is frozen and will not receive further updates. It remains a legacy on-ramp for users who already have `ao` on their PATH, where `ao start` fetches and opens the desktop build. Do not add features, docs, or flows that treat npm as the intended way to install AO.
- **Exactly one publisher.** Only the designated release conductor runs a real publish, on any channel. Divergent artifacts from multiple publishers made the 28-29 Jul macOS incident unreadable. Use the fork dev loop for test builds. Full rule and rationale: `frontend/docs/desktop-release.md`, "Hard rule: exactly one publisher".
- **Verify macOS artifacts with `frontend/scripts/verify-mac-artifact.sh`, never by hand.** It extracts with `ditto -x -k` and runs `codesign --verify --deep --strict`, `spctl -a -vv -t exec`, `xcrun stapler validate`. Plain `unzip` breaks the seal and yields a convincing false failure; `spctl` without `-vv` prints nothing at all on success.
- **macOS ships both a `.zip` and a `.dmg`.** The dmg is first install only. The zip and `latest-mac.yml` must keep publishing forever: electron-updater cannot install an update from a dmg. macOS differential updates are permanently disabled (full download only); see issues #3151 and #3267.

## Coding conventions

- Keep every change surgical and directly tied to the task. Avoid drive-by cleanup, broad renames, formatting churn, speculative abstractions, and architectural refactors unless the task explicitly asks for them.
- Follow existing Go package boundaries. CLI code should call daemon HTTP routes through shared CLI client helpers; it should not open SQLite, spawn runtimes, or call adapters directly.
- Keep provider capabilities and lifecycle adapters behind existing ports; do not move orchestration or review policy into the frontend.
- Keep Cobra commands in the relevant command file and table-test them in the style of `backend/internal/cli/*_test.go`.
- Mirror existing response/request DTOs in the CLI instead of importing HTTP controller packages into CLI code, unless the package already establishes that dependency.
- Return usage errors as `usageError` so CLI misuse exits 2; runtime/daemon failures should exit 1.
- Preserve API error envelopes and request IDs when surfacing daemon errors.
- Use `context.Context` as the first argument for functions that do I/O or blocking work.
- Do not add abstractions for one-off use cases. Add helpers only when they remove duplication across real call sites.
- Tests should cover changed behavior and relevant validation or failure paths, following the existing package patterns.

## Hard rules and boundaries

- **Dependency scheduling comes only from the root issue's `ao-dag/v1` manifest.** GitHub native sub-issues, blocked-by links and issue prose are not scheduling inputs, and AO never writes a root issue body. A valid manifest is not authority: a root schedules only its owner-approved revision (`approvedManifestHash`), and an edited-but-unapproved root releases nothing. Do not edit a configured root's manifest without owner approval. Registering a root with an approved revision, removing a root, approving a revision, applying a plan and recovering an operation are owner actions that agents cannot run; agents read the graph, read operations and preview. Ordinary project config writes are not owner actions: they can add a root, which starts unapproved and releases nothing, but cannot remove a registered root or change its approved revision. Removing a project and adding it again drops its registered roots and their approvals. Agents planning or authoring issues read the `using-ao` skill's `commands/dependency-dag.md` (source: `backend/internal/skillassets/using-ao/commands/dependency-dag.md`); the parser (`backend/internal/dagmanifest`) and its tests are the source of truth, and operators use `docs/dependency-manifest-cutover.md`.

- **Owner actions run only on owner routes.** They live under `/api/v1/owner`, are registered through `controllers.OwnerEntry.Route`, and require the operator token that `operator-gateway` verified and forwarded. The daemon reads only that token's SHA-256, from the gateway's `~/.config/ao-operator-gateway/merge.json` (`AO_GATEWAY_MERGE_CONFIG`), on every request; this is a read of another component's config, not AO state. No valid hash means every owner write is refused. `X-AO-Caller-Session` is self-declared attribution and never grants or denies an owner action. Do not add an owner action to a shared route: `TestDependencyGraphWriteRoutesDeclareTheirSurface` fails for a dependency graph write that does not declare its surface. The LAN listener never serves `/api/v1/owner`.

- The daemon's **primary (loopback) listener** stays bound to `127.0.0.1` and unauthenticated. Do not change its bind host or add auth to it.
- The daemon MAY run a **second, opt-in LAN listener** (the "Connect Mobile" feature) that binds `0.0.0.0` **only while explicitly enabled**, **only** behind the bearer-password `authMiddleware`, serving the app API but never the loopback-gated control routes (`/shutdown`, internal telemetry control, mobile control). Authenticated `GET /api/v1/telemetry/identity` is an app API route available to a paired phone; it returns the Cloud user ID and GitHub login when present, but no email. **Exactly one route is exempt from `authMiddleware`: `GET /api/v1/identity`**, which returns an opaque host id and the mobile contract version so a phone can confirm which machine answered before presenting a credential. See `docs/adr/0003-unauthenticated-identity-probe.md`. The exemption is an exact path, `GET` only, and checked ahead of the lockout; any further unauthenticated route needs its own ADR. The direct LAN listener is plaintext for trusted home networks. See `docs/adr/0001-lan-listener-for-mobile.md` and `CONTEXT.md` for the original decision. Current managed cloudflared and Tailscale TLS endpoints wrap this authenticated mobile path; they do not authorize exposing the primary listener or adding an unauthenticated route. See `frontend/src/docs/content/configuration/remote-access.mdx` for current pairing behavior. Do not add any other network-facing bind.
- Offline exception: `ao triage` reads bounded diagnostics and resolves/launches a coding agent directly so reporting works with the daemon down. It never starts the daemon or opens SQLite.
- The CLI is a thin client. Do not port old in-process TypeScript CLI behavior that bypasses daemon HTTP routes.
- Do not store derived/display session status. Status is derived from durable facts (`activity_state`, `is_terminated`, PR/check/comment facts) at service read time.
- Failed or unknown runtime probes do not prove a session is dead. Distinguish idle, waiting, probe unavailable, and confirmed exit with durable lifecycle evidence; do not reap on inference alone, and add a regression for a newly identified false-death path.
- Do not force-delete dirty registered worktrees.
- Do not modify already-merged SQLite migrations. Add a new migration instead.
- Create new SQLite migrations with `npm run migration:create -- <snake_case_name>` (UTC `YYYYMMDDHHMMSSsss` IDs); append the generated ID and filename to `shippedMigrations` in `migrate_burned_versions_test.go`.
- Do not hand-edit `backend/internal/storage/sqlite/gen/*`; change `backend/internal/storage/sqlite/queries/*` or migrations and run `npm run sqlc`.
- SQLite change events come from DB triggers into `change_log`; do not add parallel manual CDC emission from store methods unless the architecture changes explicitly.
- Keep generated OpenAPI/API DTO drift in mind: controller response shapes live in `backend/internal/httpd/controllers/dto.go` and tests may assert CLI/HTTP wire compatibility.
- Do not add network calls to tests unless the package already has an integration/e2e pattern for them. Prefer `httptest`, fakes, and injected dependencies.
- Do not commit local run state, daemon data, temporary worktrees, build outputs, or credentials.
- All AO-owned app state lives under `~/.ao` only. The daemon's data dir, `running.json`, worktrees, and the Electron supervisor's `userData` (Chromium cache, cookies, local/session storage, crash dumps) must resolve under `~/.ao` (overridable via `AO_DATA_DIR`/`AO_RUN_FILE`). Never write to or otherwise use `~/Library/Application Support` or any other OS default app-data location for AO state. The sole read exception is an explicit, user-initiated browser-profile import: it may read only validated, known source-browser profile files, must never write to the source profile, must keep source paths out of the renderer, and must place every snapshot, staging file, and imported result under `~/.ao`. Session import may also read Conductor's `~/Library/Application Support/com.conductor.app/conductor.db`, opened with SQLite `mode=ro` and never written or checkpointed. The sole write exception is Chrome mode's native-messaging host manifest (`dev.ao.browser_bridge.json`): Chrome only discovers native hosts in its own `NativeMessagingHosts` directory (the registry on Windows), so `ao browser chrome setup` writes that one pointer file there, only on the user's explicit setup, and `remove` deletes it. It must point at a host wrapper under `~/.ao` and hold no AO state; the wrapper, endpoint file, and unpacked extension all live under `~/.ao`. `main.ts` pins Electron's `userData` to `~/.ao/electron`; do not remove that override or rely on Electron's default path.

## API contract changes

The API is code-first. Edit its Go DTO and operation registry, run `npm run api`,
verify the HTTP spec tests, and commit generated OpenAPI and TypeScript files with
the Go change. See [docs/documentation-map.md](docs/documentation-map.md#http-api-contract)
for source files, parity checks, and artifact details. CLI DTOs remain a manual
boundary.

## PR hygiene

Follow [CONTRIBUTING.md](CONTRIBUTING.md) for issue intake, scoped local
verification, remote required-check evidence, PR descriptions, review severity,
independent delivery, and engineering-memory proposals. Read this file and any
applicable nested `AGENTS.md` before changing a module. Project contracts and
security boundaries below remain authoritative for implementation.
