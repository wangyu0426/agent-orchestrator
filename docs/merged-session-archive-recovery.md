# Merged session archive recovery

## What happened

The issue report confirms that archive deferrals persisted across a daemon
restart and full host reboot. The report does not establish whether the old
process trees were still running. The code trace found two recovery gaps: the
archive preflight did not use generation-scoped release evidence for a stopped
runtime, and startup did not persist an equivalent release fact for an absent
Chat controller. The older TUI `RuntimeReleasedLaunchID` records that a launch
was intentionally ended; it does not prove that its complete process tree was
confirmed absent.

New PTY and Chat host records carry a process start identity and host boot
identity. A different boot positively establishes that every process from the
recorded boot has ended, including descendants. Same-boot PID absence or reuse,
missing legacy identity, and unavailable platform evidence remain unresolved
and fail closed. A separate TUI tree-release marker is written only after
confirmed teardown or exact prior-boot reconciliation. Chat records a release
for the exact controller generation after authenticated shutdown confirms the
host/provider tree is gone, or startup proves its previous boot ended. Existing
legacy records are not upgraded from timestamps, PID absence, or older release
markers alone.

## Operator diagnostics

Use the daemon API through the CLI to see the current per-session decision:

```sh
ao session archive-merged --project <project-id> --json
```

Each candidate includes `eligible` and a `reason` when it is deferred. Common
ownership reasons include `runtime_process_ownership_unknown`,
`runtime_process_liveness_unknown`, `workload_process_ownership_unknown`, and
`chat_process_ownership_unknown`. Review those reasons alongside the session's
current activity and PR state:

```sh
ao session get <session-id>
ao session ls --project <project-id>
```

An unresolved reason is actionable state, not a cleanup instruction. Preserve
the session and worktree; do not edit AO's SQLite database, remove host or PTY
ownership files, or kill a PID by number. Retry the preview after the daemon
has completed startup reconciliation and SCM polling. If the reason remains,
collect the session ID, reason, daemon log excerpt, and whether host boot
identity evidence is available for investigation.

## yuworker cold-boot smoke test

After a normal deployment, use the host's ordinary shutdown/reboot procedure;
do not manually edit the database or clean up processes. Wait for the daemon to
report healthy and for at least one SCM polling cycle, then:

1. Run the preview command above for one project containing a known merged
   worker. Confirm the PR is still authoritatively merged and check each
   candidate's reason.
2. For a controlled eligible test session created or relaunched under the new
   build, verify the session is idle or exited, its workspace has no dirty or
   unpreserved work, and no other PR is open. If applying the preview, scope it
   to a project where every eligible candidate is intended to be archived:

   ```sh
   ao session archive-merged --project <controlled-project-id> --apply --json
   ```

3. Confirm the eligible session is terminated and its history remains
   available. Confirm genuinely unknown, live, dirty, active, handoff, or
   otherwise ineligible sessions remain deferred with an actionable reason.
4. Repeat the preview after another SCM poll and after a daemon restart. It
   should be safe and idempotent, with no repeated identical error-log spam.

Older ownership files without a saved boot and process start identity cannot
be upgraded to positive absence by inference. They remain deferred until a
safe path obtains exact ownership evidence or an operator resolves the state
through normal AO session controls. This leaves the listed pre-upgrade legacy
sessions unresolved when their old records contain no process identity; the
incident logs and cgroup task counts cannot safely resolve them retroactively.

On Windows, the current ConPTY adapter can terminate its exact child process
handle but cannot yet verify that every descendant has exited. It withholds the
runtime release acknowledgment in that case, so a same-boot merge archive may
remain deferred. A changed boot identity still confirms that the old tree is
gone. Windows chat hosts use Job Objects and confirm their provider tree before
releasing ownership.
