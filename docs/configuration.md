# AO configuration handbook

Start here when configuring the self-hosted Agent Orchestrator (AO) fork, whether you are its human operator or an agent acting on the operator's behalf. This is an operational map and safe-change procedure, not a second configuration schema. Check the running build with `ao version` and `ao <command> --help`; current code and tests win over prose. Upstream release documentation may lag this fork.

## 1. Configuration lives in different places

| Scope | Where it lives | How to change it |
| --- | --- | --- |
| Host/daemon | Service environment, data and run-file paths | Operator edits service environment; restart daemon deliberately |
| Project | Daemon database, registered project ID | Project Settings or `ao project set-config` |
| Session | Per-session harness, model, effort, interface, permissions and review policy | Session controls or explicit spawn options |
| Dependency pipeline | Root issue `ao-dag/v1` block plus approved revision in project configuration | Owner-approved manifest workflow |
| Credentials | Provider sign-in, saved accounts, daemon-only App keys and capability secrets | Operator-controlled authentication and protected files |

There is no current `agent-orchestrator.yaml` project registry. The root issue YAML is a scheduling manifest, not a daemon or project configuration file. Never edit SQLite directly to configure AO. Do not copy another machine's entire environment or database into a live installation.

## 2. Inspect before making changes (read-only)

```sh
ao version
ao status --json
ao doctor --json
ao agent ls --refresh
ao project ls --json
ao project get <project-id> --json
ao project dependency-graph <project-id> --json
ao project set-config --help
```

Resolve the exact project ID, daemon build/data directory, registered repository, current saved configuration and active sessions. A healthy daemon does not prove a particular project, quota route or root is ready. Inspect scheduler freshness and per-root errors separately. Redact tokens, credentials, private paths and sensitive environment values before sharing output.

## 3. Host and daemon configuration

The desktop app supervises its daemon. A headless source-build deployment should use `ao daemon` under a service manager rather than repeatedly launching `ao start`. AO-owned state defaults under `~/.ao`; `AO_DATA_DIR` and `AO_RUN_FILE` can select an isolated instance. Keep CLI and service pointed at the same instance. Do not point two daemons at the same live data.

Example **systemd user-service drop-in** (illustrative values, not a complete installation):

```ini
[Service]
Environment=AO_TRACKER_INTAKE=on
Environment=AO_DEFAULT_AUTO_REVIEW_ROUND_LIMIT=3
Environment=AO_WORKER_QUOTA_FAILOVER=on
EnvironmentFile=%h/.config/ao/daemon.env
```

Use the actual unit name and an operator-owned environment file (mode 0600). Do not commit it. Check the existing unit before choosing paths or replacing settings. For a planned change to an existing user service:

```sh
systemctl --user status <ao-unit>
# Operator: edit the existing environment file/drop-in and review the diff.
systemctl --user daemon-reload
systemctl --user restart <ao-unit>
ao status --json
ao doctor --json
```

Coordinate restart with active workers; do not use a restart as an automatic remedy for every failure. Roll back the changed environment values and restart the same unit if needed. Use the service journal locally for startup errors; do not dump secrets into reports. See [self-hosted remote hosts](self-hosted-remote.md) for installation/pairing and [remote access](../frontend/src/docs/content/configuration/remote-access.mdx) for network settings.

Keep the unauthenticated primary listener on loopback. Only the explicitly enabled authenticated mobile listener may bind on the LAN; do not expose the primary listener through a tunnel or public proxy.

## 4. Project registration and safe edits

```sh
ao project add --path /absolute/path/to/repo --name my-project
ao project ls
ao project get <project-id> --json
# Example of a narrow update after operator approval:
ao project set-config <project-id> --default-branch main
ao project get <project-id> --json
```

`set-config` flags preserve other modeled fields; repeatable list/map flags replace the entire corresponding collection (`--env`, `--reviewer`, `--symlink`, `--post-create`, `--pre-remove`). `--config-json` replaces the **entire** object; `--clear` removes all project configuration. Unknown JSON keys can be silently ignored. Never pass a one-field object to `--config-json` expecting a patch.

For fields without flags, use Project Settings or the documented daemon API, or an owner-reviewed full replacement based on a fresh complete saved config. Preserve unmodified fields. Config writes always keep registered `trackerIntake.dependencyRoots` and every `approvedManifestHash`; removing a root is a separate owner command. A write that would leave a kept root invalid, such as `--clear` while a root needs the intake assignee, is rejected. Check the current CLI's modeled keys before round-tripping. A read failure/degraded project is not an empty config. Do not proceed with a blind replacement. Serialize edits with the operator; a read-modify-write is not a compare-and-swap.

| Configuration group | Keys (saved project JSON) |
| --- | --- |
| Repository and workspace | `canonicalRepoURL`, `defaultBranch`, `sessionPrefix`, `env`, `symlinks`, `postCreate`, `preRemove` |
| Provider and role settings | `agentConfig` (`model`, `effort`, `mode`, `permissions`, `sandbox`), `worker`, `orchestrator` (each `agent`, `agentConfig`), `reviewers` (each `harness`, optional `agentConfig`) |
| Instructions | `agentRules`, `agentRulesFile`, `orchestratorRules`, `orchestratorRulesFile` |
| Review and lifecycle | `autoReview`, `autoReviewOverride`, `autoReviewRoundLimit`, `workersRequestReview`, `prCommentFeedback`, `terminateOnPrMerge`, `containerReap` |
| Issue intake and DAG | `trackerIntake` (`enabled`, `disabled`, `provider`, `repo`, `assignee`, `noPRCompletionPolicy`, `dependencyRoots`) |

This inventory follows the typed CLI mirror in [`backend/internal/cli/project.go`](../backend/internal/cli/project.go); it is not a promise that every field is mutable by a dedicated flag. For the user-facing field semantics see [Projects](../frontend/src/docs/content/configuration/projects.mdx) and the [project CLI reference](../backend/internal/skillassets/using-ao/commands/project.md). Use repository-relative instruction and symlink paths; treat workspace creation/removal commands as executable code, not harmless metadata.

## 5. Worker, reviewer and orchestrator routing

Choose harness, model, effort and interface for each role independently based on task needs. Discover installed harnesses with `ao agent ls --refresh`; model IDs and supported modes depend on the harness. A model name is not a credential or a guarantee of capability.

| Role | Opt-in toggle | Optional primary | Ordered JSON fallbacks |
| --- | --- | --- | --- |
| Worker | `AO_WORKER_QUOTA_FAILOVER` | `AO_WORKER_QUOTA_PRIMARY` | `AO_WORKER_QUOTA_FALLBACKS` |
| Reviewer | `AO_REVIEWER_QUOTA_FAILOVER` | `AO_REVIEWER_QUOTA_PRIMARY` | `AO_REVIEWER_QUOTA_FALLBACKS` |
| Orchestrator | `AO_ORCHESTRATOR_QUOTA_FAILOVER` | `AO_ORCHESTRATOR_QUOTA_PRIMARY` | `AO_ORCHESTRATOR_QUOTA_FALLBACKS` |

Set toggles to `on` to opt in. Example shell environment (replace model IDs with installed provider IDs; use appropriate quoting for the service manager):

```sh
export AO_WORKER_QUOTA_FAILOVER=on
export AO_WORKER_QUOTA_PRIMARY='{"harness":"codex","model":"YOUR_MODEL","effort":"high"}'
export AO_WORKER_QUOTA_FALLBACKS='[{"harness":"agy","model":"YOUR_AGY_MODEL","mode":"tui"}]'
```

Route objects require `harness`; optional `model`, `effort`, `mode` (`chat` or `tui`) and, for Worker/Orchestrator only, a saved `account` ID. Reviewer routes reject account overrides. Explicit worker spawn overrides bypass worker quota routing; automatic admission uses the configured primary (or project defaults) followed by ordered fallbacks. Omitted route mode uses daemon/default compatible interface resolution. Do not assume editing project defaults changes an AO-wide primary or existing sessions.

Optional shared quota observations: `AO_QUOTUM_URL`, `AO_QUOTUM_BOARD`, `AO_QUOTUM_SESSION_FILE`, `AO_QUOTUM_BINDINGS`. Keep the session cookie in a protected file; source IDs, model groups and account IDs must match the actual board. Unknown or stale quota evidence is not confirmed exhaustion. If all eligible routes are exhausted, inspect the deferred state instead of repeatedly spawning; in-flight orchestrators may park rather than switch automatically. See [quota failover](worker-quota-failover.md) for exact precedence, reserve floors, account bindings and recovery.

## 6. GitHub identity and review configuration

Keep the human operator, Worker App and Reviewer/daemon App distinct. For App credentials configure the operator-owned daemon environment using `AO_GITHUB_APP_ENABLED`, `AO_GITHUB_APP_ID`, `AO_GITHUB_APP_INSTALLATION_ID`, `AO_GITHUB_APP_PRIVATE_KEY_PATH`, `AO_GITHUB_APP_INSTALLATION_OWNER`, and `AO_GITHUB_APP_REPOSITORIES`. Separate worker identity uses `AO_GITHUB_APP_WORKER_BROKER_ENABLED`, `AO_GITHUB_APP_WORKER_APP_ENABLED`, `AO_GITHUB_APP_WORKER_APP_ID`, `AO_GITHUB_APP_WORKER_INSTALLATION_ID`, and `AO_GITHUB_APP_WORKER_PRIVATE_KEY_PATH`. See [identity and permission matrix](github-review-identities.md) for required installation scopes and rollout.

Worker Actions access is read-only by default; workflow-write requires the operator's daemon-start `AO_GITHUB_APP_WORKER_WORKFLOW_WRITE_BINDINGS` allowlist of `project-id=owner/repo` pairs. Never grant workflow-write through mutable project configuration. Do not place App keys, owner capabilities or general-purpose tokens in project `env`, prompts or worker files. Native approval, structured AO verdicts and provider `DEGRADED`/`COMMENTED` states are distinct.

Review behavior is separate from SCM observation and CI. Inspect both project default and session override; do not assume disabling automatic reviewer runs disables CI, feedback or branch protection. For a project round cap:

```sh
ao project set-config <project-id> --auto-review-round-limit 3
ao project set-config <project-id> --inherit-auto-review-round-limit
```

These are alternative examples, not sequential setup steps. Effective budget: audited per-PR override > project cap > daemon `AO_DEFAULT_AUTO_REVIEW_ROUND_LIMIT` > built-in 3. Completed authoritative automatic verdicts consume rounds; failed/interrupted runs do not. Exhaustion requires human attention, not automatic approval. Only the owner can authorize additional rounds using the protected `AO_AUTO_REVIEW_ROUND_OWNER_TOKEN`; never forward it to sessions. See [review budgets](automatic-review-round-budgets.md) and [automation reference](../frontend/src/docs/content/configuration/lifecycle-automation.mdx).

The daemon is the only dispatcher for unattended reviews and retries. It checks
the session's existing `autoReview` policy, current PR head, retry state,
evidence holds, deduplication, and durable round budget. Agent-originated
`ao review trigger` requests are rejected before refreshing a PR or starting a
review. A human operator can still request a manual review or second opinion
with `ao review trigger <worker-session-id>` from a local operator shell; manual
runs remain distinct from automatic verdict rounds.

`workersRequestReview` is retained as a legacy configuration field, but it no
longer tells workers to trigger or retry reviews. For unattended review, an
owner should explicitly configure `autoReview` and preserve any session-level
opt-outs. Existing agent-triggered review rows are not reclassified or
retroactively charged to the automatic budget because their historical intent
cannot be distinguished safely; existing budget records are not reset.

## 7. Issue intake and approved dependency roots

Tracker intake requires both daemon `AO_TRACKER_INTAKE=on` and effective project opt-in. To opt in an ordinary project after confirming its repository and assignee:

```sh
ao project set-config <project-id> --tracker-intake --tracker-repo owner/repo --tracker-assignee ASSIGNEE
```

Enabling intake may start real work. Inspect before enabling. Each configured DAG root lives under `trackerIntake.dependencyRoots` with `issue`, `releaseAssignee`, `approvedManifestHash`; completion policy is `trackerIntake.noPRCompletionPolicy`. Do not invent completion rules or write hashes directly to bypass approval.

Root issue body example (illustrative issue numbers):

<!-- The following is a documentation example, not a configured root. -->
````markdown
<!-- ao-dag:begin -->
```yaml
schema: ao-dag/v1
nodes:
  101: []
  102: [101]
  103: [101, 102]
external: []
```
<!-- ao-dag:end -->
````

Native sub-issues, blocked-by links and prose do not schedule tasks. Only a configured root with a valid manifest matching the owner-approved revision can release work. An invalid/unapproved revision fails closed; healthy independent roots continue. AO never edits root bodies. For new pipelines, use read-only `preview`, owner-approved `apply`, publish the exact returned manifest block manually, and retry with the same idempotency key. For an existing manifest, use the current owner-approved revision workflow, not a second root or native links.

```sh
ao project dependency-graph <project-id> --json
ao project dependency-graph approve-manifest <project-id> --root 100
```

The second command without approval arguments is read-only. Only the owner can submit the exact hash, previous hash, authenticated identity and short-lived token. Submitting it, like `apply`, `recover` and `remove-root`, goes through the operator gateway and needs `AO_OPERATOR_TOKEN` in a trusted operator shell (`AO_OPERATOR_GATEWAY_URL` overrides the default `http://127.0.0.1:3311`); see [Owner writes](dependency-graph-api.md#owner-writes). Never share either token or copy it into a ticket. After approval, inspect the next scheduler observation and actual release/assignment evidence; do not assume a fixed cycle time or manually assign blocked tasks. See the [DAG command contract](../backend/internal/skillassets/using-ao/commands/dependency-dag.md), [graph API](dependency-graph-api.md) and [migration runbook](dependency-manifest-cutover.md).

## 8. Agent operating procedure

1. **Read:** identify the actual instance, project and current config using read-only commands; read the installed `using-ao` command pages and live CLI help.
2. **Plan:** report the exact old/new values (redacted), scope, precedence, potential impact on active work and rollback. Choose narrow flags over full replacement. Separate project config from daemon environment, session overrides and owner-approved DAGs.
3. **Authorize:** execute only the requested scope; obtain explicit owner authorization for security boundaries, intake/root changes, full replacement/clear, review-budget overrides, credential changes, restarts and destructive cleanup. Root approval and review-budget owner capabilities remain operator-only.
4. **Apply:** use supported CLI/UI/API; never edit SQLite, fabricate approval hashes, grant extra privileges or fall back to native relationships. Do not expose secrets in commands, logs or reports.
5. **Verify:** re-read config, compare unchanged fields, check health and the relevant effective behavior (new sessions, scheduler revision, review budget or route). Report what was actually observed, what remains unverified and rollback instructions. If writes fail or response is ambiguous, inspect durable state before retrying; never blindly repeat a non-idempotent operation.

Do not start an orchestrator, dispatch a worker, edit the root body, approve a manifest, restart the daemon, merge a PR or change unrelated settings merely to check configuration. A request to explain configuration authorizes read-only inspection, not changes. This handbook is not an override of [AGENTS.md](../AGENTS.md) or the installed skill's authorization rules.

## 9. Troubleshooting map

| Symptom | Inspect first |
| --- | --- |
| CLI talks to wrong instance or daemon unavailable | `ao version`, `ao status`, service unit and `AO_DATA_DIR`/`AO_RUN_FILE` |
| No new worker despite intake | `ao doctor`, project intake gate, repository/assignee and harness readiness |
| DAG stopped after root edit | Graph snapshot, manifest validity and observed vs approved hash |
| Unexpected model/harness | Explicit session overrides, role settings and daemon quota primary/fallback ordering |
| Reviews stopped | Project/session review toggle, eligible HEAD, quota deferral, round cap, provider identity |
| Push/PR/auth failures | Durable repo binding, Worker App installation permissions, broker and provider login |
| Config lost or degraded | Stop further writes, inspect current state and last known-good backup; owner decides recovery |

## Maintaining this handbook

Update this index, relevant command skill and detailed runbook in the same change when configuration semantics change. Use CLI flags/types, domain types, daemon configuration loading, generated OpenAPI and tests as implementation authority; consult [documentation map](documentation-map.md). Do not confuse an illustrative configuration with a deployed one. Keep secrets and host-specific configuration outside the repository.
