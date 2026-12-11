# Repo-Scoped GitHub App Credential Broker for Workers

The worker credential broker extends [GitHub App Authentication for AO Daemon](github-app-auth.md). In broker mode, worker pushes use a repo-scoped Worker App token, and supported PR creation goes through a daemon operation that verifies the Worker App actor before reporting success. Commit author metadata remains independent of both identities.

## Architecture & Trust Boundary

- **Daemon-side only**: The GitHub App RSA private key and `githubapp.Provider` remain strictly inside the AO daemon process.
- **Per-session capability**: Each worker session receives an unguessable per-session bearer token (`AO_GITHUB_BROKER_TOKEN`) bound to its `AO_SESSION_ID` and registered project repository identities (`owner/repo`). The daemon stores only a constant-time-verified SHA-256 digest bound to the session ID.
- **Loopback-only HTTP API**: Workers request short-lived tokens on demand via `POST /internal/github/broker/token` (and evict rejected tokens via `POST /internal/github/broker/invalidate`). Both routes are blocked on the LAN/mobile listener (`lanControlBlock` on `/internal/`) and require loopback host validation plus `Authorization: Bearer <AO_GITHUB_BROKER_TOKEN>`.
- **Least-privilege, single-repository worker tokens**: The broker mints installation access tokens scoped to a single registered repository (verified against both the session's registered repo(s) and `AO_GITHUB_APP_REPOSITORIES`) with least-privilege permissions:
  - `contents: write`
  - `pull_requests: read`
  - `issues: write`
  - `metadata: read`
  - `checks: read`
  - `statuses: read`
  - `actions: read`
  - `workflows: write` only when the daemon's `AO_GITHUB_APP_WORKER_WORKFLOW_WRITE_BINDINGS` allowlist includes the session's durable project ID and canonical repository.
  - `actions: write`, administrative, and organization permissions are excluded.
- **Role-aware Actions scope**: The daemon resolves the authenticated session's durable kind, project, and repository from SQLite and the broker grant. Worker tokens include `actions:read`; the shared Orchestrator launch path retains its prior baseline scope without Actions access. `workflows:write` is limited to allowlisted Worker sessions. The resolver fails closed when durable session, project, and repository bindings disagree or are ambiguous. Worker request fields, issue text, and mutable worktree configuration cannot request extra permissions.
- **No static `GH_TOKEN` & no global `gh` mutation**:
  - Git operations use `ao github-broker git-credential` (`get` fetches/refreshes on demand, `store` is a no-op, `erase` invalidates the cached token).
  - Read-only and other supported `gh` operations run through a session-scoped `gh` shim (`ao github-broker gh`) that fetches a fresh token on demand, injects it into only that child `gh` process, and sets `GH_CONFIG_DIR` to an isolated temporary directory.
  - `gh pr create` is parsed and sent to the daemon's loopback-only `/internal/github/broker/pull-requests` operation. The daemon binds the request to the session's durable repository and head branch, creates with a separate Worker App token (`contents:read`, `pull_requests:write`, `metadata:read`), and verifies the returned repository, head, base, and author. The ordinary worker token has no `pull_requests:write` permission.
  - The brokered command accepts explicit `--title`, optional `--body`/`--body-file`, `--base`, `--head`, `--repo`, and `--draft`; unsupported prompt, fill, web, and direct `gh api POST .../pulls` flows fail closed. If AO has no durable base branch, pass `--base`.
  - Inline review replies are sent to the daemon's loopback-only `/internal/github/broker/review-replies` operation (see [Inline review replies](#inline-review-replies)).
  - Sessions exceeding the 1-hour GitHub App token lifetime refresh transparently.

## Inline review replies

A worker answers an existing inline review finding with the usual REST call:

```sh
gh api repos/{owner}/{repo}/pulls/<pull-number>/comments/<comment-id>/replies -f body="Fixed in <sha>."
```

`<comment-id>` is the numeric REST id of the **top-level** comment (from `gh api repos/{owner}/{repo}/pulls/<pull-number>/comments`). The body may be given as `-f body=...`, `-F body=@file` (`@-` for stdin), or `--input` with a JSON object containing only `body`. `--method POST`, `--hostname`, `--silent`, and the `Accept` / `X-GitHub-Api-Version` headers are also accepted. Other options, including `--jq`, are rejected before anything is sent. The command prints the reply's `id`, `html_url`, `in_reply_to_id`, `body`, and `user.login` as JSON.

Authorization boundary. The daemon requires all of the following, and fails closed otherwise:

- a valid broker capability for an active **worker** session (not an orchestrator);
- a repository bound to that session, its registered project, and the App allowlist;
- a pull request that Orchestrator durably associates with that session (attach one with `ao session claim-pr`);
- a target that is a top-level inline review comment on exactly that pull request.

The reply is posted with a daemon-held, single-repository token (`pull_requests:write`, `metadata:read`) that is never returned to the worker, and is reported as successful only when GitHub attributes it to the Worker App. The generic worker token keeps `pull_requests:read`. This operation cannot submit review verdicts, resolve threads, edit or delete comments, or merge. No configuration or new App permission is needed: the Worker App already requires `Pull requests: write` for PR creation. Ordinary PR conversation comments (`gh pr comment`) are unchanged.

Retries. If the newest reply in the thread is already the Worker App's with the same body, it is returned instead of posting another. When GitHub's response is lost or is a server error, the broker looks for the reply once and otherwise reports `GITHUB_BROKER_REPLY_OUTCOME_UNKNOWN`; check the thread before retrying. A target or association problem returns `403 GITHUB_BROKER_REVIEW_TARGET_FORBIDDEN`.

Not yet verified against live GitHub: coverage uses a fake GitHub API. A live smoke needs an operator-authorized disposable repository: reply once to an inline comment on a worker-owned PR, confirm the author is the Worker App bot, repeat the command and confirm no duplicate appears, then confirm a comment id from another PR is rejected.

## Configuration

The worker broker is **opt-in** and requires `AO_GITHUB_APP_ENABLED=on`.

| Variable | Required | Description |
| --- | --- | --- |
| `AO_GITHUB_APP_WORKER_BROKER_ENABLED` | Yes (to enable broker) | Set to `on` / `true` / `1`. Fails closed if `AO_GITHUB_APP_ENABLED` is not `on`. |
| `AO_GITHUB_APP_INSTALLATION_OWNER` | Yes (when broker enabled) | GitHub org/account owner for the installation, used to bind `AO_GITHUB_APP_REPOSITORIES` to canonical `owner/repo` identities. |
| `AO_GITHUB_APP_WORKER_WORKFLOW_WRITE_BINDINGS` | No (default empty) | Comma-separated `project-id=owner/repo` bindings that may receive `workflows:write`; list each authorized repository for workspace projects. Set before daemon startup. |
| `AO_GITHUB_APP_WORKER_ISOLATION` | No (default `strict`) | Isolation verification mode: `strict`, `external-sandbox`, or `unsafe-same-uid`. |
| `AO_GITHUB_APP_HOST` | No (default `github.com`) | GitHub host served by the broker. |

Every brokered Worker token includes `actions:read` so workers can inspect workflow runs, jobs, logs, and artifacts. Orchestrator sessions use the same repo-scoped broker launch path but retain the prior baseline without `actions:read` or `workflows:write`. The Worker App installation must approve Actions read for its repositories before the daemon is upgraded to request this scope for workers. A denied installation scope returns a redacted error directing the operator to approve the requested permissions and verify repository access; AO does not retry with a weaker or personal credential.

Workflow-write opt-in is the daemon-owned `AO_GITHUB_APP_WORKER_WORKFLOW_WRITE_BINDINGS` allowlist, for example `trusted-release=org/release,docs-site=org/docs`. An empty or unset value grants no workers `workflows:write`. Each entry binds one registered project ID to one canonical `owner/repo`; workspace projects need one entry per authorized repository. This repository snapshot prevents a worker from archiving an approved project and recycling its ID for a different repository. The daemon loads the list at startup and scrubs it from its process environment; restart the daemon after changing it. This authority is unavailable through project settings, `PUT /api/v1/projects/{id}`, or `ao project set-config`: the loopback API is unauthenticated and worker processes can call it. The broker requires a durable Worker session, an exact project/repository allowlist pair, and exactly one matching repository binding. It still mints a single-repository token. The PR-create token remains separate (`contents:read`, `pull_requests:write`, `metadata:read`), and Reviewer App permissions and identities are unchanged.

Grant workflow-write only to trusted repositories with controlled workflow execution, appropriate runner isolation, scoped secrets, and review of workflow changes. A pull request can execute workflows before merge, particularly on self-hosted runners. Human merge approval remains required, but it does not isolate code that runs before merge. Actions logs and artifacts can contain sensitive data; keep tokens single-repository scoped and retain AO's credential redaction.

All `AO_GITHUB_APP_*` variables are scrubbed from the daemon environment at startup via `config.ScrubGitHubAppEnv()`.

## OS & Sandbox Isolation (Fail-Closed)

Same-UID `chmod 600` alone is **insufficient**: if the AO daemon and worker processes run under the same OS UID on the same host without an OS/container sandbox, any worker can read `AO_GITHUB_APP_PRIVATE_KEY_PATH` directly.

- **`strict` (default)**: Fails closed at daemon startup (`ErrUnsupportedIsolation`) if `AO_GITHUB_APP_PRIVATE_KEY_PATH` is readable by the daemon/worker UID.
- **`external-sandbox`**: Use when workers run inside a verified OS, container, or VM sandbox (e.g., separate UID/service user, Docker/Podman container without the key bind-mounted, macOS Seatbelt/Linux AppArmor/nsjail) that prevents workers from accessing the daemon's private key path.
- **`unsafe-same-uid`**: Explicit local development and operator-approved smoke-test override only. Logs a warning at startup. Do not use in untrusted multi-tenant or production environments.

## Inventory: Remotes, Inherited Credentials, Helper Bypasses & Launch Paths

When broker mode is active, `githubbroker.WorkerEnv` enforces the following across all agent worker launch paths (tmux/ConPTY terminal sessions, Codex, AGY, and Claude Code; user-opened interactive `shellterm` shells retain the operator's own environment and clear `AO_GITHUB_BROKER_TOKEN`):

| Vector | Mitigation |
| --- | --- |
| **SSH remotes & agent** (`git@github.com:...`, `ssh://git@github.com/...`, `SSH_AUTH_SOCK`, `GIT_SSH`, `GIT_SSH_COMMAND`) | Environment-only Git config `url.https://<host>/.insteadOf` rewrites SSH remotes to HTTPS without mutating `.git/config` or `~/.gitconfig`; `SSH_AUTH_SOCK`, `GIT_SSH`, and `GIT_SSH_COMMAND` are scrubbed from worker environments. |
| **Inherited personal tokens** (`GH_TOKEN`, `GITHUB_TOKEN`, `AO_GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN`, `GITHUB_ENTERPRISE_TOKEN`) | Explicitly scrubbed to empty in worker env and in every `ao github-broker gh` child process. |
| **Credential helper bypasses** (system/global `credential.helper`, `GIT_ASKPASS`, `SSH_ASKPASS`) | `GIT_CONFIG_KEY_0=credential.helper` with empty value clears inherited helpers; `GIT_CONFIG_KEY_1` installs `!ao github-broker git-credential`; `credential.useHttpPath=true` ensures repo path validation; `GIT_ASKPASS`/`SSH_ASKPASS` are scrubbed and `GIT_TERMINAL_PROMPT=0`. |
| **Global `gh` auth state** (`~/.config/gh/hosts.yml`) | `GH_CONFIG_DIR` is pointed to an isolated empty directory; global `gh` auth is never read or mutated. |
| **Commit author metadata vs push actor** | `GIT_AUTHOR_NAME`/`GIT_AUTHOR_EMAIL` and `GIT_COMMITTER_*` are untouched. Commits retain their configured author metadata while the authenticated GitHub push/PR actor is the GitHub App installation (`<app-slug>[bot]`). |

The broker-enabled daemon requires `AO_GITHUB_APP_WORKER_APP_ENABLED=on` and a
distinct Worker App. It does not route PR creation through the Reviewer App or a
personal token. The built-in worker PR-create route found in this repository is
the `gh pr create` shim path; direct `gh api` PR POSTs are rejected and the
generic worker token lacks pull-request write permission. External MCP servers
or tools that bring their own GitHub credentials are outside this boundary and
must not be configured as worker PR creators in broker mode.

The shim is routing and credential hygiene, not an adversarial sandbox. A
same-UID process can bypass PATH wrappers, invoke another `gh` binary, unset
environment protections, or inspect same-UID process state. Use a real external
sandbox that withholds the App key and unrelated credentials when workers are
adversarial or untrusted. `unsafe-same-uid` does not provide that isolation.

## Preserved Invariants

- **Legacy auth mode**: When `AO_GITHUB_APP_WORKER_BROKER_ENABLED` is unset/off, existing `AO_GITHUB_TOKEN` / `GITHUB_TOKEN` / `gh auth` behavior is unchanged.
- **Separated actors**: Worker pushes and daemon-verified PR creation use the Worker App; formal native reviews use the Reviewer App; the operator keeps the human merge gate. PR commit author metadata is not treated as the push or PR creation actor.
- **Human final merge gate & branch protection**: The broker does not add any automatic merge path and respects repository branch protection rules.
- **Feedback routing**: Human review feedback continues to route to workers; App-authored status comments do not self-loop.

## Migration & Rollback

Production deployment must be operator-approved (never performed automatically by a worker).

The reported #77/#78/WebPoB identity difference cannot be assigned to a
specific command or tool from the available evidence: the issue contains no
retained PR-create invocation or MCP call, and pre-change broker logs did not
attribute token requests to a session. The existing shim could forward PR
creation to native `gh` with the generic broker token; this implementation
closes that supported path, but does not establish which path created the
reported PRs. A stale `running.json` makes broker CLI routing fail closed
before it sends the request to a daemon. A subsequent daemon startup atomically
writes a fresh run-file; `ao start` opens the desktop app that owns that daemon.
This affects routing availability only and is not evidence of the observed PR
author.

### Rollout / Live Smoke Verification Checklist

1. Obtain operator approval before running any live smoke; this change does not create live PRs or deploy.
2. Before deploying the new default token scope, approve the Worker App's **Actions: read** permission on its GitHub installation and verify it is approved for each repository AO should manage. Refreshing a token cannot change an installation's approved permissions.
3. Configure distinct Reviewer and Worker Apps, `AO_GITHUB_APP_WORKER_APP_ENABLED=on`, `AO_GITHUB_APP_WORKER_BROKER_ENABLED=on`, and an appropriate `AO_GITHUB_APP_WORKER_ISOLATION` setting.
4. In a disposable authorized repository and worker session, run the ordinary read-only Actions smoke through the brokered `gh` shim:
   ```sh
   gh run view <run-id> --log-failed --repo owner/repo
   gh run download <run-id> --repo owner/repo
   ```
   Confirm both use the expected run in the authorized repository. Logs and artifacts may contain sensitive data; keep downloaded files private and remove them after review. This procedure is guidance only; it is not evidence of a live smoke.
5. For workflow engineering, opt in only a trusted project with appropriate runner, secrets, and workflow execution controls. Confirm the Worker App installation has approved **Workflows: write** before attempting a workflow-file push. In a disposable branch, exercise **Codex** and **AGY** separately:
   - Push with the Worker App, then create through `gh pr create`; confirm the PR author is the Worker App bot, including after token refresh/expiry.
   - Try a wrong session, repository, or head branch and direct `gh api POST .../pulls`; confirm each fails without a personal-token fallback.
   - Submit the native review and confirm its actor is the Reviewer App.
   - Confirm the operator remains the final merge actor and repository branch protection still applies.
   - Confirm a stale run file fails closed; start the desktop app/daemon again and retry only after the new daemon has written its run file.

### Rollback

1. Unset `AO_GITHUB_APP_WORKER_BROKER_ENABLED` (or set it to `off`) to revert worker credentials while keeping daemon App auth, or also unset `AO_GITHUB_APP_ENABLED` to return fully to legacy PAT/`gh` mode.
2. Restart the AO daemon.
3. Restart/relaunch any live worker sessions that were started while broker mode was enabled. Because daemon startup adopts surviving worker runtimes, those existing processes still carry the broker `PATH` shim and scrubbed personal credentials in their environment and will receive `503` from the disabled broker until relaunched.
4. Verify newly launched workers resume using the configured legacy credential chain. A forward deployment that keeps broker mode enabled requires the distinct Worker App and its repository `Pull requests: write` permission; older persisted grants regain branch bindings from durable session/worktree state at daemon startup without rotating their session capability.

Workers that already received an installation token may hold its previous
permission set until that token expires (at most one hour). A project setting
transition changes the scope requested on the next broker call and selects a
different provider cache key, but cannot revoke a token already issued to a
worker or held by GitHub. Restart workers after disabling workflow-write and
allow any previously issued token to expire before treating the permission
reduction as complete. The broker invalidates only the current effective scope;
it does not claim to revoke previously issued installation tokens.

## Repository-Scoped PR Authorization

- **Repository-scoped policy:** Under AO's trusted-worker model, a valid active session capability may create a PR within its authorized repository using any valid same-repository `head` and `base`. Cross-repository/fork heads (for example `other-owner:branch`) are rejected fail-closed (`GITHUB_BROKER_BRANCH_FORBIDDEN`).
- **Tracked branch defaults & warnings:** Tracked session branch/base metadata is preserved as orchestration state and defaults (preferring AO's dependency-pinned `base` when `--base` is omitted). When a requested `head` or `base` differs from AO's tracked branch/base, the broker logs a structured warning rather than failing authorization.
- **Structured rejection stages:** Every `create_pr` attempt logs redacted `stage`, `code`, `reason`, `authorized_head`, `requested_head`, `base`, `expected_actor`, `actual_actor`, and `result` fields, separating local `auth`/`session_state`/`branch_binding`/`request_validation` rejections from `actor_resolution`, `token_mint`, `github_api`, and `pr_verification` failures.

## OS Isolation Boundary and Limitations

- **Supported Codex and AGY routes:** Both Codex (`codexappserver` and terminal launches) and AGY (`agyacp` and terminal launches) receive `githubbroker.WorkerEnv` on initial launch, resume, and controller-env preparation: inherited GitHub/MCP token env vars (`GH_TOKEN`, `GITHUB_TOKEN`, `AO_GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN`, `GITHUB_ENTERPRISE_TOKEN`, `GITHUB_PERSONAL_ACCESS_TOKEN`, `GITHUB_PAT`) and SSH env vars are scrubbed, `GH_CONFIG_DIR` is isolated per session, and `AugmentRuntimePATHForLaunchBinary` preserves the session's `github-broker-bin` `gh` shim directory ahead of prepended launch-binary and Node runtime directories so a host `gh` in `/opt/homebrew/bin` or `/usr/local/bin` cannot shadow the shim.
- **External MCP servers & configurations not covered:** Scrubbing `GITHUB_PERSONAL_ACCESS_TOKEN` and `GITHUB_PAT` prevents env-inherited personal tokens from reaching external GitHub MCP servers without disabling unrelated MCP capabilities. However, static personal tokens stored directly in user-managed MCP config files, custom/absolute-path `gh` invocations, or pre-existing worker processes started before broker mode was enabled (which retain their launch environment until relaunched) are outside this boundary.
- **Same-UID PATH hygiene is not an adversarial sandbox.** Scrubbing env vars and prepending the `gh` shim prevents accidental personal-credential fallback in supported Codex and AGY worker paths, but a process running under the same OS UID as the operator can still access host files (such as `~/.config/gh` or external MCP configs) if it intentionally bypasses the shim.
- **Enforced boundary:** `AO_GITHUB_APP_WORKER_ISOLATION=strict` (default) fails closed if the Worker App private key is readable by the worker UID. Production deployments that require adversarial isolation must run workers in a separate OS user, container, or VM (`external-sandbox`). `unsafe-same-uid` is strictly for local development and operator-approved smoke tests.

## Publication-Blocked State and Operator Handoff

If broker PR creation fails, the `gh` shim **never** falls back to personal credentials or `realGH`. Instead, it retains the pushed branch/commit and returns a `publication-blocked` error containing:
- `session`, `repo`, `branch`, `base`, `commit`, and the redacted rejection reason.

When a worker hits `publication-blocked`:
1. Do not rerun implementation or switch to personal credentials.
2. Report the exact branch and commit SHA to the operator.
3. **Operator-created PR handoff:** The operator may open the PR manually from the pushed branch/commit (via GitHub UI or their own local `gh pr create`) and attach it to the session with `ao session claim-pr <pr-url>` so Orchestrator tracks CI and review comments. Operator-created PRs are attributed to the operator's GitHub account rather than the Worker App; independent review and human merge requirements remain unchanged.

## Daemon Restart, Live Reconnect, and Mismatch Recovery

- **Launch-only credential rotation:** Persisted session grants (`github-broker-grants.json`) are loaded across daemon restarts without rotating capabilities. Ordinary Chat resume (`resumeChatController`) keeps the base environment unprivileged and defers `applyGitHubBrokerEnv` to `PrepareControllerEnv`, which `persistenthost.Connect` invokes only on an actual cold launch—never when adopting a surviving AGY (`acp`) or Codex (`codexappserver`) persistent host. Failed/inconclusive reconnects, stale controller-ownership CAS failures, and read-only update probes (`terminalResumesNatively`) never rotate or revoke an active host's grant. When a cold launch or failover replaces the host, a fresh capability is minted and the prior capability is immediately invalidated.
- **Sanitized rejection diagnostics:** Unauthorized `/internal/github/broker/*` requests log a structured warning with `operation`, `session`, `project`, and `reason` (`missing_credentials`, `missing_grant`, `revoked_grant`, `verifier_mismatch`, `inactive_session`) and return HTTP 401 with `code=GITHUB_BROKER_UNAUTHORIZED` and `reason`. Raw broker tokens, verifiers, `Authorization` headers, and private keys are never logged or returned. This separates local capability mismatches (`401`) from installation permission denials (`403`, `GITHUB_BROKER_PERMISSION_GRANT_REQUIRED`), out-of-scope repositories (`403`, `GITHUB_BROKER_REPOSITORY_FORBIDDEN`), and upstream mint failures (`502`).
- **Deterministic recovery for already-mismatched sessions:** If a surviving worker started before this fix (or whose runtime environment drifted out of sync with the persisted grant) fails with HTTP 401 `reason=verifier_mismatch`, replace only the agent process while preserving the session, worktree, local commits, native conversation, and PR binding:
  1. `ao session exit-agent <session-id>`
  2. `ao session resume-agent <session-id>`
  3. Retry the blocked Git/GitHub operation (`gh pr view`, `git ls-remote`, or scoped `git push`).
  Do not fall back to personal credentials or widen GitHub App permissions.
- **Limitations:** Live OS processes cannot have their environment variables mutated in place. Persistent hosts keep their launch-time capability across daemon restarts; any process that already holds a stale capability (or non-persistent/external runtimes outside AO's launch boundary) requires the `exit-agent` + `resume-agent` relaunch above to receive a fresh capability.

## Operator-Approved Disposable-Repo Smoke Test (Codex and AGY)

Run only against an operator-approved disposable test repository (no production deployment, no automatic merge, no permission broadening):

1. **Configure broker** with the distinct Worker App installed on the disposable repo (`pull_requests:read` on generic worker tokens; daemon-only `pull_requests:write` for `create_pr`).
2. **Spawn a Codex worker and an AGY worker** on the disposable repo and verify `gh auth status` / generic `gh` calls use the broker shim and cannot create PRs via `gh api repos/<owner>/<repo>/pulls`.
3. **Verify rejected requests:**
   - Attempt `gh pr create --head other-owner:bad --title "reject test" --body "test"` (cross-repository head) -> confirm rejection with `publication-blocked`, `stage=branch_binding`, `code=GITHUB_BROKER_BRANCH_FORBIDDEN`, and **no** personal-account PR created.
4. **Verify successful request:**
   - Commit and push on a valid same-repository branch (root or sibling), then run `gh pr create --title "smoke test" --body "test"`.
   - Confirm the returned PR URL exists on GitHub and its `user.login` matches the configured Worker App (`<worker-app>[bot]`), not the operator's personal account.
   - Clean up by closing the smoke PR and deleting the disposable branch.
