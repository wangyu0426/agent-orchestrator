# ao project

Manage projects: register repos, inspect, configure per-project settings, and remove.

## Safe configuration changes (agent checklist)

- Start with `ao version`, `ao status --json`, `ao doctor --json`, `ao project ls --json`, `ao project get <id> --json` and `ao project set-config --help`. Resolve the instance and exact project; inspect DAG state separately if configured.
- Distinguish daemon startup environment, saved project config, per-session overrides and owner-approved root manifests. Project settings cannot grant daemon-controlled credentials or workflow-write authority. An AO-wide quota primary can override project defaults for automatic workers.
- Prefer narrow field flags; list/map flags replace their collections. `--config-json` replaces everything and may silently ignore unknown keys. Never build a replacement from a partial or degraded read; preserve unrelated fields. A config write can add a dependency root but never remove one or change its `approvedManifestHash`; an omitted or empty `dependencyRoots` keeps the registered roots. Coordinate with the owner to avoid concurrent edits.
- Explain the exact proposed diff, scope, restart/dispatch impact and rollback. Only perform requested changes; owner authorization is required for credential/security changes, intake/root changes, full replacement/clear, restarts and destructive operations. Do not submit manifest approvals or review-budget owner capabilities yourself.
- Re-read after a write and compare unaffected fields. Verify effective behavior and report actual evidence or gaps. Never edit SQLite directly or print secrets. Configuration inspection does not authorize spawning sessions, assigning issues, restarting services or merging PRs.

The source checkout's `docs/configuration.md` links the full operator handbook and specialized runbooks. This checklist is embedded so installed agents can follow it without a checkout.

## Syntax

```
ao project <subcommand> [args] [flags]
```

## Subcommands

---

### ao project add

Register a local git repo as a project so sessions can be spawned in it. The path must be an existing git repository on disk. With `--as-workspace`, the path may be a parent folder containing direct child git repositories; Orchestrator initializes/adopts the parent as the root repo and gitignores children.

**Syntax:**
```
ao project add [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--as-workspace` | Register a parent folder as a workspace project (root-as-repo plus direct child repos) | - |
| `--id string` | Project id | Derived by the daemon from the path |
| `--name string` | Display name | - |
| `--orchestrator-agent string` | Default orchestrator session agent | - |
| `--path string` | Absolute path to the local git repo | Required |
| `--worker-agent string` | Default worker session agent | - |

**Examples:**

```bash
# Register a repo as a project
ao project add --path /path/to/agent-orchestrator --name "agent-orchestrator"
```

```bash
# Register a workspace (parent folder containing multiple repos)
ao project add --path /path/to/side-quests --as-workspace --name "side-quests"
```

---

### ao project ls

List registered projects. Aliases: `ls`, `list`.

**Syntax:**
```
ao project ls [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--json` | Output projects as JSON | - |

**Examples:**

```bash
# List all registered projects
ao project ls
```

---

### ao project get

Fetch one registered project.

**Syntax:**
```
ao project get <id> [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--json` | Output project as JSON | - |

**Examples:**

```bash
# Get details for the agent-orchestrator project
ao project get agent-orchestrator
```

---

### ao project auto-merge

Show a project's auto-merge policy, the gate that is holding each open PR, and the audit records of automatic merges. Agents may read it.

```bash
ao project auto-merge <id> [--json]
ao project auto-merge <id> --enable --require-check <name> [--require-check <name>]
ao project auto-merge <id> --pause | --resume | --disable
```

Changes are **owner-only** (operator gateway and `AO_OPERATOR_TOKEN`); generic config writes never change the policy. When on, AO squash-merges a tracked PR once, on one head: every required check passed, the AO reviewer approved, no review thread is unresolved, the body closes the session's issue (`Closes #n`), GitHub reports it mergeable, and there is no hold. A hold is a `hold` or `ao:hold` label on the PR or its issue, or a PR comment whose first line is `/ao hold` (released by `/ao unhold`). Do not add or lift a hold unless the owner asks.

### ao project dependency-graph

Read a project's dependency scheduler status and last graph snapshot, including each root's manifest revision and parse errors; `preview` validates a new pipeline and the owner's `apply` publishes it. The scheduling graph is the `ao-dag/v1` manifest in each configured root issue body; native sub-issues, blocked-by links and prose are not scheduling inputs. Read [dependency-dag.md](dependency-dag.md) for the exact format, bounds, owner-approval rules, workflow and fail-closed behavior before planning issues for such a project or touching a root.

**Syntax:**
```
ao project dependency-graph <id> [--json]
ao project dependency-graph preview <id> --plan-file <path>
ao project dependency-graph apply <id> --plan-file <path> --approved-identity <login> \
  --approved-plan-hash <hash> --approval-token <token> --idempotency-key <key>
```

Apply returns a `manifestBlock`; the owner adds it to the root issue body and reruns apply with the same key.

`apply`, `recover`, `remove-root` and `approve-manifest` with approval arguments are **owner-only**. They go through the operator gateway (`AO_OPERATOR_GATEWAY_URL`, default `http://127.0.0.1:3311`) with the token in `AO_OPERATOR_TOKEN`, and refuse to run in an agent session. `preview`, `operation` and `approve-manifest` without approval arguments are reads that agents may use.

---

### ao project dependency-graph operation

Inspect a durable dependency graph publication by its exact operation ID or preview idempotency key. Use the key when the apply response was lost; use the operation ID when apply returned it.

**Syntax:**
```
ao project dependency-graph operation <id> --operation-id <operation-id>
ao project dependency-graph operation <id> --idempotency-key <key>
```

---

### ao project dependency-graph recover

Owner-only. Explicitly terminate one stranded publication. Inspect it first. Use `--confirm-no-writes` only after verifying that GitHub has no issue or edge writes from the operation. Use `--quarantine` for ambiguous or partial provider changes; affected issue IDs and unresolved create markers stay fenced. Neither action deletes GitHub issues or edges.

**Syntax:**
```
ao project dependency-graph recover <id> --operation-id <id> --plan-hash <hash> \
  --idempotency-key <key> --reason <text> (--confirm-no-writes | --quarantine)
```

---

### ao project rm

Remove a registered project. Aliases: `rm`, `remove`, `delete`.

**Syntax:**
```
ao project rm <id> [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--json` | Output removal result as JSON | - |
| `-y, --yes` | Skip confirmation prompt | - |

**Examples:**

```bash
# Remove a project (with confirmation)
ao project rm agent-orchestrator
```

```bash
# Remove without prompt
ao project rm agent-orchestrator -y
```

---

### ao project set-config

Update a project's saved configuration. Orchestrator reads these settings when it spawns a session. Flags change only the fields they name and keep the rest of the saved config; a repeatable flag replaces that whole list or map. `--config-json` replaces the full object, and `--clear` removes all configuration.

**Warning:** `--config-json` replaces the whole config. The CLI silently ignores unknown keys in it, so a typo can leave the replacement empty. See the [full-config warning](https://docs.orchestrator.inc/configuration/projects/#update-from-the-cli) before updating project settings from the CLI.

**Syntax:**
```
ao project set-config <id> [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--agent-rules string` | Project-specific standing instructions appended to worker session prompts | - |
| `--agent-rules-file string` | Repo-relative file containing project-specific worker standing instructions | - |
| `--auto-review-round-limit int` | Positive per-PR automatic verdict-round limit for this project | - |
| `--canonical-repo-url string` | Explicit upstream HTTPS repository URL used for PR claims (same provider, host, and port as `origin`) | - |
| `--clear` | Clear all config | - |
| `--config-json string` | Full config as a JSON object (overrides field flags) | - |
| `--default-branch string` | Base branch new session worktrees are created from | - |
| `--env stringArray` | Env var `KEY=VALUE` forwarded into sessions (repeatable) | - |
| `--inherit-auto-review-round-limit` | Remove the project limit and inherit the daemon default | - |
| `--json` | Output the updated project as JSON | - |
| `--model string` | Agent model override (e.g. `claude-opus-4-5`) | - |
| `--orchestrator-agent string` | Harness override for orchestrator sessions | - |
| `--orchestrator-rules string` | Project-specific standing instructions appended to orchestrator session prompts | - |
| `--permission string` | Permission mode: `default`, `accept-edits`, `auto`, `bypass-permissions` | - |
| `--post-create stringArray` | Command to run after workspace creation (repeatable) | - |
| `--pre-remove stringArray` | Command to run before workspace removal (repeatable) | - |
| `--session-prefix string` | Displayed session-id prefix | - |
| `--symlink stringArray` | Repo-relative path to symlink into workspaces (repeatable) | - |
| `--tracker-assignee string` | Issue assignee required for tracker intake eligibility | - |
| `--tracker-intake` | Opt this project into GitHub or GitLab issue intake; inert unless the daemon also has `AO_TRACKER_INTAKE=on` | Disabled |
| `--tracker-repo string` | Provider-native issue repository (`owner/repo` or `group/subgroup/repo`); defaults to the Git origin | - |
| `--reviewer stringArray` | Reviewer harness for worker PRs (repeatable) | - |
| `--worker-agent string` | Harness override for worker sessions | - |

Use `--config-json` for fields without a dedicated flag, including
`trackerIntake.provider`, `autoReview`, `containerReap.disabled`,
`agentConfig.mode`, `worker.agentConfig.mode`,
`orchestrator.agentConfig.mode`, and `effort` under any `agentConfig`. The
full-config replacement warning above still applies.

The automatic review limit defaults to three completed verdict rounds per PR.
Set it with `--auto-review-round-limit`; use `--inherit-auto-review-round-limit`
to inherit the daemon-wide setting. See [automatic review round budgets](../../../../../docs/automatic-review-round-budgets.md)
for precedence and the audited per-PR owner override.

**Examples:**

```bash
# Set default branch and model for a project
ao project set-config agent-orchestrator --default-branch main --model claude-opus-4-5
```

```bash
# Replace the complete config; include every setting you want to keep
ao project set-config agent-orchestrator --config-json \
  '{"defaultBranch":"main","agentConfig":{"model":"claude-opus-4-5"}}'
```

```bash
# Set an env var and a post-create command
ao project set-config agent-orchestrator --env "NODE_ENV=development" --post-create "npm install"
```

```bash
# Set cleanup commands that run before a worktree is removed
ao project set-config agent-orchestrator --pre-remove "docker compose down -v" --pre-remove "rm -rf .cache"
```

```bash
# Set worker and orchestrator standing rules
ao project set-config agent-orchestrator --agent-rules "Run focused tests before reporting done." --orchestrator-rules "Delegate implementation work to worker sessions."
```

```bash
# Load worker rules from a repo-relative file
ao project set-config agent-orchestrator --agent-rules-file docs/ao-worker-rules.md
```

```bash
# Enable assignee-scoped issue intake (requires AO_TRACKER_INTAKE=on)
ao project set-config agent-orchestrator --tracker-intake \
  --tracker-repo owner/repo --tracker-assignee alice
```
