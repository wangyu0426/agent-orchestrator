# Linux AppImage runtime leak (#165)

`ao start` on Linux used to leave one mounted AppImage runtime behind per
launch, each burning one CPU forever. This page records the root cause, the
fix, how it is tested, and how an operator finds and safely removes runtimes
leaked by an older `ao` build.

## Symptom

A process whose command line is `<dir>/agent-orchestrator.AppImage
--installed-via=npm-bootstrap` stays alive after the desktop app has exited.
It has two threads: the leader sleeps in `fuse_dev_do_read`, and the second
runs at ~100% CPU issuing millions of
`write(2</dev/null>, "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", 32)` calls per second.
Its fds are `0/1/2 -> /dev/null`, `3 -> the AppImage`, `4 -> /dev/fuse`, and it
holds no pipe. Its FUSE mount stays up. On a headless host every `ao start`
leaks one, because Electron exits at once with `Missing X server or $DISPLAY`.

## Root cause

AO and the upstream runtime interact:

1. **AO (the defect).** `openApp` launched the AppImage through
   `cli.startProcess` with `processStartConfig{}`. `startProcess` assigned the
   nil `*os.File` fields straight into `exec.Cmd.Stdout`/`Stderr`, which are
   `io.Writer`s. That stores a *typed* nil, so `os/exec` passes "no file"
   instead of opening `/dev/null`, and the child starts with **fds 1 and 2
   closed** (fd 0 is still `/dev/null`). The pattern came in with the Linux
   and Windows launch path in #2204. `startProcess` was written for the old
   daemon launcher, which always passed log files.
2. **Upstream runtime (the amplifier).** AppImage
   [type2-runtime](https://github.com/AppImage/type2-runtime) (the AO AppImage
   embeds commit `dd6cebe`, libfuse 3.15, squashfuse 0.5.2) keeps itself
   mounted only as long as the app holds one end of a keepalive pipe. In
   `src/runtime/runtime.c`, `pipe(keepalive_pipe)` runs before anything
   ensures fds 0-2 are open, so it returns **fds 1 and 2**. The forked FUSE
   process keeps the write end (fd 2). libfuse's `fuse_daemonize()` then
   unconditionally `dup2`s `/dev/null` onto fds 0-2, replacing the write end.
   Next, the `mounted()` callback starts `write_pipe_thread`:

   ```c
   memset(c, 'x', sizeof(c));            /* char c[32] */
   while (1) {
       /* Write until we block, on broken pipe, exit */
       res = write(keepalive_pipe[1], c, sizeof(c));
       if (res == -1) { kill(fuse_pid, SIGTERM); break; }
   }
   ```

   `keepalive_pipe[1]` is fd 2, which is now `/dev/null`. The write never
   blocks and never fails with `EPIPE`, so the thread spins forever and the
   runtime never learns that the app exited. Upstream already guards the
   *image* fd against this clobbering (the comment above
   `sqfs_ll_open`), but not the keepalive pipe. Upstream `main` is unchanged
   as of this writing.

Orphaned runtimes are adopted by the nearest subreaper. Inside an AO worker
session that is the session's `ao chat-host` or pty host, in the AO service's
cgroup. After that host exits, the runtime is reparented to `systemd --user`.
This is how the incident processes landed in `ao-orchestrator-eval.service`.

### Why SIGTERM sometimes did not work

A plain SIGTERM ends a leaked runtime: the kernel delivers it to the leader
thread blocked in `read(/dev/fuse)`. The incident sequence was SIGSTOP, then
SIGTERM, then SIGCONT. While a process is stopped, no thread can take the
signal. On SIGCONT the busy writer thread often dequeues it first. The handler
then runs on the wrong thread and the leader stays blocked. In isolated
reproduction, 3 of 6 runtimes survived that sequence.

## Fix

`startProcess` now builds its command with `detachedCommand`, which converts
each optional `*os.File` with `fileWriter` (nil file -> nil interface). Unset
streams reach `os/exec` as untyped nil and become `/dev/null`, so the AppImage
always starts with fds 0-2 open. The keepalive pipe then lands on fd 3 or
higher, and the runtime unmounts and exits as soon as the app exits.

AO keeps the FUSE runtime rather than extracting the AppImage. The runtime is
correct whenever fds 0-2 are open. `--appimage-extract-and-run` would unpack
~200 MB into `$TMPDIR` on every launch and leave the tree behind on a crash. No
periodic cleanup was added: the fix removes the source of leaks.

The npm `@aoagents/ao` package is frozen at 0.10.0 and does not receive this
fix. Desktop-bundled and source builds of `ao` do.

## Tests

- `process_test.go`: `detachedCommand` leaves unset streams as untyped nil and
  keeps explicit files.
- `process_linux_test.go`: the real `startProcess` gives a C child (`/bin/sh`)
  `/dev/null` on fds 0-2, read from `/proc`. Go and Rust children would mask
  the bug because their runtimes reopen closed standard fds.
- `appimage_runtime_linux_test.go` (opt-in): builds AppImages around the real
  runtime and launches them through `startProcess`. It covers repeated
  bootstrap (5), failed startup (3), upgrade while the old copy runs, and
  repeated app restarts (3). It asserts that no runtime process, FUSE mount,
  or busy thread remains. A control launch with closed stdio must leak a
  runtime, which proves the detector works. Everything runs in a re-executed
  helper that is its own child subreaper, so all processes and mounts stay
  under the test's temp dir.

  ```bash
  cd backend
  AO_TEST_APPIMAGE_RUNTIME=/path/to/agent-orchestrator.AppImage \
    go test ./internal/cli -run TestAppImageRuntime -count=1 -v
  ```

  This needs `/dev/fuse`, `fusermount3` (or `fusermount`), and `mksquashfs`.
  The test reads the runtime from the AppImage without executing the AppImage.

## Operator diagnostics

All commands below are read-only.

List AppImage runtimes, meaning processes whose executable is an AppImage and
that hold `/dev/fuse`. A healthy runtime holds its keepalive pipe. One started
by an affected `ao start` holds **no pipe** and has one thread near 100% CPU.
That is true from launch, while its app may still be running, so `pipes=0`
alone does not prove the mount is unused. The recovery steps below rely on the
kernel's busy check for that:

```bash
find /proc -mindepth 2 -maxdepth 2 -name exe -lname '*.AppImage*' 2>/dev/null | while read -r e; do
  p=${e%/exe}
  ls -l "$p/fd" 2>/dev/null | grep -q /dev/fuse || continue
  echo "pid=${p#/proc/} pipes=$(ls -l "$p/fd" | grep -c pipe:) threads=$(ls "$p/task" | wc -l) exe=$(readlink "$p/exe")"
done
# healthy: pipes=1 while its app runs; leaked: pipes=0 and a hot thread
top -H -p <pid>                      # per-thread CPU
cat /proc/<pid>/task/<tid>/io        # syscw climbing by millions per second
```

List AppImage mounts. The fstype is `fuse.<AppImage file name>`, for example
`fuse.agent-orchestrator.AppImage`, not `fuse.appimage`. The mountpoint is
`$TMPDIR/.mount_<name>XXXXXX` of the process that launched it. For an AO agent
session that is the session's tmp dir, not `/tmp`:

```bash
findmnt -rn -o TARGET,FSTYPE | grep '\.mount_'
fuser -vm <mountpoint>               # any consumers?
```

A mountpoint that returns `Transport endpoint is not connected` is dead: its
runtime was SIGKILLed.

## Operator recovery

1. **Unmount, don't kill.** Run `fusermount3 -u <mountpoint>` without `-z`.
   The kernel refuses with `Device or resource busy` while any process still
   uses the mount, so an app in use is never pulled out from under. When it
   succeeds, the runtime's FUSE loop ends and the process exits on its own.
   Confirm with the listing above.
2. If a runtime is still alive and its mount is gone, send a plain
   `kill -TERM <pid>`. Do not SIGSTOP it first (see above).
3. Use `kill -KILL <pid>` only as a last resort. It leaves a dead mount, which
   you then remove with `fusermount3 -u <mountpoint>` (or `-uz` if a stale
   working directory still pins it).
4. Verify before and after: `pidstat -t -u -p <pid> 2 5` while the runtime
   lives, and host-wide `mpstat 2 5` before and after. Each leaked runtime
   accounts for one logical CPU, mostly kernel time.
