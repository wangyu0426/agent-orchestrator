//go:build darwin

package conpty

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// TestMain lets the detached-spawn integration test re-exec this test binary
// through the same hidden pty-host entrypoint used by the production AO binary.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "pty-host" {
		os.Exit(RunHost(os.Args[2:], os.Stdout))
	}
	os.Exit(m.Run())
}

func TestDarwinPTYConnStreamsResizesAndReportsExit(t *testing.T) {
	conn, err := newConPTY(t.TempDir(), "/bin/sh", []string{
		"-c", `printf 'ready\n'; IFS= read -r line; printf 'received:%s\n' "$line"; exit 7`,
	}, initialConPTYColumns, initialConPTYRows)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	darwinConn, ok := conn.(*darwinPTYConn)
	if !ok {
		t.Fatalf("connection type = %T", conn)
	}
	if err := conn.Resize(101, 43); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	size, err := pty.GetsizeFull(darwinConn.pty)
	if err != nil {
		t.Fatalf("GetsizeFull: %v", err)
	}
	if size.Cols != 101 || size.Rows != 43 {
		t.Fatalf("PTY size = %dx%d, want 101x43", size.Cols, size.Rows)
	}
	if err := conn.Resize(70_000, 43); err == nil {
		t.Fatal("Resize accepted a column count that overflows the Darwin winsize")
	}

	outputC := make(chan []byte, 1)
	go func() {
		var output bytes.Buffer
		_, _ = io.Copy(&output, conn)
		outputC <- output.Bytes()
	}()
	if _, err := conn.Write([]byte("hello\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	select {
	case <-conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("PTY child did not exit")
	}
	code, exited := conn.ExitCode()
	if !exited || code != 7 {
		t.Fatalf("ExitCode = (%d, %v), want (7, true)", code, exited)
	}

	select {
	case output := <-outputC:
		text := strings.ReplaceAll(string(output), "\r", "")
		if !strings.Contains(text, "ready\n") || !strings.Contains(text, "received:hello\n") {
			t.Fatalf("PTY output = %q", text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PTY output reader did not finish")
	}
}

func TestDarwinDefaultSpawnHostEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	addr, hostPID, err := defaultSpawnHost(ctx, "spawn-e2e", t.TempDir(), []string{
		"env", "AO_PREFIX_VALUE=prefix", "/bin/sh", "-c",
		`printf '\033[c'; sleep 0.05; printf 'ready:%s:%s\n' "$AO_DIRECT_PTY_TEST" "$AO_PREFIX_VALUE"; IFS= read -r line; printf 'received:%s\n' "$line"; sleep 30`,
	}, map[string]string{"AO_DIRECT_PTY_TEST": "works"}, HostOptions{})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	// The request context owns startup only. A host that reported READY must
	// stay alive after that request ends so daemon restarts cannot kill agents.
	cancel()
	t.Cleanup(func() {
		_ = clientKill(addr)
		if pidAlive(hostPID) {
			if process, findErr := os.FindProcess(hostPID); findErr == nil {
				_ = process.Kill()
			}
		}
	})

	if err := clientSendInput(addr, "hello\n"); err != nil {
		t.Fatalf("send input: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		output, outputErr := clientGetOutput(context.Background(), addr, 20)
		if outputErr != nil {
			t.Fatalf("get output: %v", outputErr)
		}
		text := strings.ReplaceAll(output, "\r", "")
		// The host answers the script's DA1 query on its stdin, and nothing reads
		// that reply before the input does, so it may arrive ahead of "hello".
		received := strings.ReplaceAll(text, string(da1Reply), "")
		if strings.Contains(text, "ready:works:prefix") && strings.Contains(received, "received:hello") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for host output: %q", text)
		}
		time.Sleep(10 * time.Millisecond)
	}

	acked, killErr := clientKillWithAck(addr)
	if killErr == nil || acked {
		t.Fatalf("kill host = (acked=%v, err=%v), want no acknowledgement while fork evidence is unresolved", acked, killErr)
	}
	deadline = time.Now().Add(3 * time.Second)
	for pidAlive(hostPID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if pidAlive(hostPID) {
		t.Fatalf("detached pty-host pid %d survived kill", hostPID)
	}
}

func TestDarwinPTYCloseReportsInconclusiveForkAggregationAfterReapingProcessGroup(t *testing.T) {
	conn, err := newConPTY(t.TempDir(), "/bin/sh", []string{
		"-c", `trap '' TERM; /bin/sh -c 'trap "" TERM; printf "child-ready\n"; exec sleep 30' & wait`,
	}, initialConPTYColumns, initialConPTYRows)
	if err != nil {
		t.Fatal(err)
	}
	pgid := conn.PID()
	if !darwinProcessGroupAlive(pgid) {
		t.Fatalf("process group %d was not alive after launch", pgid)
	}
	ready := make([]byte, 128)
	n, err := conn.Read(ready)
	if err != nil || !strings.Contains(string(ready[:n]), "child-ready") {
		t.Fatalf("waiting for process-group fixture readiness: output=%q err=%v", ready[:n], err)
	}
	darwinConn := conn.(*darwinPTYConn)
	deadline := time.Now().Add(time.Second)
	for len(darwinConn.processTree.trackedDescendants()) == 0 && time.Now().Before(deadline) {
		if err := darwinConn.processTree.observe(); err != nil {
			darwinConn.processTree.recordObservationError(err)
			t.Fatalf("observe ready PTY process tree: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(darwinConn.processTree.trackedDescendants()) == 0 {
		t.Fatal("PTY process tree did not record the ready child")
	}
	// Let the child exec sleep and let the fork watcher reconcile the launch
	// event while the leader is still alive. Teardown then exercises group
	// signaling without introducing an unobserved fork after its preflight.
	time.Sleep(2 * darwinPTYTreePollInterval)
	if err := darwinConn.processTree.observe(); err != nil {
		darwinConn.processTree.recordObservationError(err)
		t.Fatalf("reconcile ready PTY process tree: %v", err)
	}
	if err := darwinConn.processTree.observationError(); err == nil || !strings.Contains(err.Error(), "kqueue coalesces fork notifications") {
		t.Fatalf("PTY process tree fork evidence = %v, want sticky inconclusive coalescing evidence", err)
	}

	if err := conn.Close(); err == nil || !strings.Contains(err.Error(), "kqueue coalesces fork notifications") {
		t.Fatalf("Close = %v, want inconclusive ownership after reaping the process group", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for darwinProcessGroupAlive(pgid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if darwinProcessGroupAlive(pgid) {
		t.Fatalf("process group %d survived PTY close", pgid)
	}
}

func TestDarwinPTYProcessTreeDoesNotAcceptAnyChildForCoalescedForkEvent(t *testing.T) {
	root := unix.KinfoProc{}
	root.Proc.P_pid = 4242
	root.Proc.P_starttime.Sec = 1
	root.Proc.P_starttime.Usec = 2
	root.Proc.P_stat = 2
	child := unix.KinfoProc{}
	child.Proc.P_pid = 4243
	child.Proc.P_starttime.Sec = 3
	child.Proc.P_starttime.Usec = 4
	child.Proc.P_stat = 2
	child.Eproc.Ppid = 4242
	identity := processidentity.Identity{BootID: "fixture-boot", StartTime: "1:2"}
	tree := &darwinPTYProcessTree{
		rootPID:             4242,
		rootIdentity:        identity,
		forkQueue:           -1,
		forkWatchers:        map[int]processidentity.Identity{4242: identity},
		pendingForkWatchers: make(map[int]processidentity.Identity),
		descendants:         make(map[darwinPTYProcessKey]processidentity.Identity),
	}
	events := []darwinPTYForkEvent{{pid: 4242, identity: identity, watched: true, forked: true}}

	if err := tree.observeProcessSnapshotWithForkEvents([]unix.KinfoProc{root, child}, true, events, false); err != nil {
		t.Fatalf("observe snapshot with visible direct child: %v", err)
	}
	if _, tracked := tree.trackedDescendants()[darwinPTYProcessKey{pid: 4243, startTime: "3:4"}]; !tracked {
		t.Fatal("visible direct child was not tracked")
	}
	if got := tree.observationError(); got == nil || !strings.Contains(got.Error(), "kqueue coalesces fork notifications") {
		t.Fatalf("fork evidence = %v, want sticky inconclusive evidence despite a visible child", got)
	}
}

func TestDarwinPTYCloseReapsProcessGroupAfterLeaderExit(t *testing.T) {
	conn, err := newConPTY(t.TempDir(), "/bin/sh", []string{
		"-c", `(trap '' TERM HUP; printf 'orphan-ready\\n'; sleep 30) & sleep 0.3; exit 0`,
	}, initialConPTYColumns, initialConPTYRows)
	if err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, 128)
	n, err := conn.Read(ready)
	if err != nil || !strings.Contains(string(ready[:n]), "orphan-ready") {
		t.Fatalf("waiting for orphan readiness: output=%q err=%v", ready[:n], err)
	}
	select {
	case <-conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("PTY leader did not exit")
	}
	darwinConn := conn.(*darwinPTYConn)
	if alive, err := darwinConn.processTree.ownedProcessGroupAlive(darwinConn.processGroup); err != nil || !alive {
		t.Fatalf("owned process group before cleanup = (%v, %v), want live", alive, err)
	}
	if err := conn.Close(); err == nil || !strings.Contains(err.Error(), "escaped descendants may still be running") {
		t.Fatalf("Close after leader exit = %v, want inconclusive ancestry evidence", err)
	}
	if alive, err := darwinConn.processTree.ownedProcessGroupAlive(darwinConn.processGroup); err != nil || alive {
		t.Fatalf("owned process group after cleanup = (%v, %v), want absent", alive, err)
	}
}

func TestDarwinPTYKeventRetriesInterruptedCall(t *testing.T) {
	calls := 0
	output := make([]unix.Kevent_t, 1)
	count, err := retryDarwinPTYKeventOnInterrupt(func(_ int, _ []unix.Kevent_t, events []unix.Kevent_t, _ *unix.Timespec) (int, error) {
		calls++
		if calls == 1 {
			return 0, syscall.EINTR
		}
		return 0, nil
	}, 3, nil, output, &unix.Timespec{})
	if err != nil || count != 0 || calls != 2 {
		t.Fatalf("interrupted kevent = (%d, %v) after %d calls; want retry and no error", count, err, calls)
	}
}

func TestDarwinPTYCloseReapsEscapedDescendantAfterLeaderExit(t *testing.T) {
	pidFile := t.TempDir() + "/escaped-child.pid"
	t.Setenv("AO_DARWIN_PTY_FIXTURE", "root")
	t.Setenv("AO_DARWIN_PTY_PID_FILE", pidFile)
	conn, err := newConPTY(t.TempDir(), os.Args[0], []string{"-test.run=^TestDarwinPTYEscapedDescendantFixture$"}, initialConPTYColumns, initialConPTYRows)
	if err != nil {
		t.Fatal(err)
	}
	darwinConn := conn.(*darwinPTYConn)

	var childPID int
	var childIdentity processidentity.Identity
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, readErr := os.ReadFile(pidFile)
		if readErr == nil {
			fields := strings.Fields(string(data))
			if len(fields) == 3 {
				childPID, err = strconv.Atoi(fields[0])
				if err != nil || childPID <= 0 {
					t.Fatalf("escaped child fixture published invalid PID %q", fields[0])
				}
				childIdentity = processidentity.Identity{BootID: fields[1], StartTime: fields[2]}
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if childIdentity.Empty() {
		t.Fatalf("escaped child fixture did not publish its identity")
	}
	t.Cleanup(func() {
		if processidentity.Inspect(childPID, childIdentity) == processidentity.Exact {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})

	childKey := darwinPTYProcessKey{pid: childPID, startTime: childIdentity.StartTime}
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, ok := darwinConn.processTree.trackedDescendants()[childKey]; ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := darwinConn.processTree.trackedDescendants()[childKey]; !ok {
		t.Fatalf("PTY process monitor did not capture escaped child pid %d before leader exit", childPID)
	}

	select {
	case <-conn.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("PTY leader did not exit")
	}
	if alive, err := darwinConn.processTree.ownedProcessGroupAlive(darwinConn.processGroup); err != nil || alive {
		t.Fatalf("original PTY process group after leader exit = (%v, %v), want empty", alive, err)
	}
	if err := conn.Close(); err == nil || !strings.Contains(err.Error(), "escaped descendants may still be running") {
		t.Fatalf("Close with escaped descendant = %v, want inconclusive ancestry evidence", err)
	}
	if evidence := processidentity.Inspect(childPID, childIdentity); evidence == processidentity.Exact {
		t.Fatalf("escaped PTY descendant pid %d remains live after Close", childPID)
	}
}

func TestDarwinPTYProcessTreeMissingRootBeforeTeardownIsInconclusive(t *testing.T) {
	tree := &darwinPTYProcessTree{
		rootPID:      4242,
		rootIdentity: processidentity.Identity{BootID: "fixture-boot", StartTime: "1:2"},
		descendants:  make(map[darwinPTYProcessKey]processidentity.Identity),
	}

	err := tree.observeProcessSnapshot(nil, true)
	if err == nil || !strings.Contains(err.Error(), "PTY leader exited before teardown preflight") {
		t.Fatalf("observe missing root before teardown = %v, want inconclusive ownership", err)
	}
	tree.recordObservationError(err)
	if got := tree.observationError(); got == nil || !strings.Contains(got.Error(), "PTY leader exited before teardown preflight") {
		t.Fatalf("recorded process-tree observation error = %v, want retained inconclusive ownership", got)
	}
}

func TestDarwinPTYProcessTreeKeepsWatcherInstallGapInconclusiveWhenSourceExits(t *testing.T) {
	identity := processidentity.Identity{BootID: "fixture-boot", StartTime: "1:2"}
	tree := &darwinPTYProcessTree{
		pendingForkWatchers: map[int]processidentity.Identity{4242: identity},
	}

	err := tree.reconcilePendingForkWatchers(map[int]darwinPTYProcessSnapshot{}, nil)
	if err == nil || !strings.Contains(err.Error(), "before its new fork watcher could be reconciled") {
		t.Fatalf("reconcile exited watcher source = %v, want inconclusive fork coverage", err)
	}
	if got := tree.observationError(); got == nil || !strings.Contains(got.Error(), "escaped descendants may still be running") {
		t.Fatalf("sticky PTY observation error = %v, want unresolved escaped descendants", got)
	}
}

func TestDarwinPTYProcessTreeClearsWatcherInstallGapAfterExactSnapshot(t *testing.T) {
	identity := processidentity.Identity{BootID: "fixture-boot", StartTime: "1:2"}
	tree := &darwinPTYProcessTree{
		pendingForkWatchers: map[int]processidentity.Identity{4242: identity},
	}

	if err := tree.reconcilePendingForkWatchers(map[int]darwinPTYProcessSnapshot{4242: {startTime: identity.StartTime}}, nil); err != nil {
		t.Fatalf("reconcile live watcher source: %v", err)
	}
	if tree.hasPendingForkWatcherReconciliation() {
		t.Fatal("exact post-watch snapshot left fork coverage pending")
	}
}

func TestDarwinPTYProcessTreeKeepsWatcherInstallGapInconclusiveWhenSourceWasZombieBeforeWatcherRegistration(t *testing.T) {
	identity := processidentity.Identity{BootID: "fixture-boot", StartTime: "1:2"}
	tree := &darwinPTYProcessTree{
		pendingForkWatchers: map[int]processidentity.Identity{4242: identity},
	}

	// A zombie may remain in kern.proc.all with the same PID and start time.
	// The watcher was installed too late to receive NOTE_EXIT, so the process
	// state in the post-registration snapshot must keep the gap inconclusive.
	snapshots := map[int]darwinPTYProcessSnapshot{4242: {startTime: identity.StartTime, zombie: true}}
	err := tree.reconcilePendingForkWatchers(snapshots, nil)
	if err == nil || tree.observationError() == nil {
		t.Fatalf("reconcile exited zombie watcher source = %v, observation error = %v; want sticky inconclusive evidence", err, tree.observationError())
	}
}

func TestDarwinPTYProcessTreeKeepsWatcherInstallGapInconclusiveWhenWatchedSourceExits(t *testing.T) {
	identity := processidentity.Identity{BootID: "fixture-boot", StartTime: "1:2"}
	tree := &darwinPTYProcessTree{
		pendingForkWatchers: map[int]processidentity.Identity{4242: identity},
	}
	events := []darwinPTYForkEvent{{pid: 4242, identity: identity, watched: true, exited: true}}
	err := tree.reconcilePendingForkWatchers(map[int]darwinPTYProcessSnapshot{4242: {startTime: identity.StartTime}}, events)
	if err == nil || tree.observationError() == nil {
		t.Fatalf("reconcile exited watched source = %v, observation error = %v; want sticky inconclusive evidence", err, tree.observationError())
	}
}

func TestDarwinPTYProcessTreeKeepsForkEvidenceWhenRootExitsAfterTeardownPreflight(t *testing.T) {
	dir := t.TempDir()
	readyFile := dir + "/root-ready"
	releaseFile := dir + "/root-release"
	pidFile := dir + "/escaped-child.pid"
	t.Setenv("AO_DARWIN_PTY_FIXTURE_READY_FILE", readyFile)
	t.Setenv("AO_DARWIN_PTY_FIXTURE_RELEASE_FILE", releaseFile)
	t.Setenv("AO_DARWIN_PTY_PID_FILE", pidFile)

	cmd := exec.Command(os.Args[0], "-test.run=^TestDarwinPTYEscapedDescendantFixture$")
	cmd.Env = darwinPTYFixtureEnv("AO_DARWIN_PTY_FIXTURE=root-after-preflight")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(releaseFile, []byte("cleanup"), 0o600)
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if pid, identity := readPTYFixtureIdentityFile(pidFile); pid > 0 && processidentity.Inspect(pid, identity) == processidentity.Exact {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	waitForDarwinPTYFixtureFile(readyFile)

	rootIdentity, err := processidentity.Capture(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	forkQueue, err := watchDarwinPTYProcessForks(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("watch PTY root forks: %v", err)
	}
	tree := &darwinPTYProcessTree{
		rootPID:      cmd.Process.Pid,
		rootIdentity: rootIdentity,
		forkQueue:    forkQueue,
		forkWatchers: map[int]processidentity.Identity{cmd.Process.Pid: rootIdentity},
		descendants:  make(map[darwinPTYProcessKey]processidentity.Identity),
	}
	t.Cleanup(func() { _ = unix.Close(forkQueue) })

	tree.beginTeardown()
	// Hold out the sampler after the preflight until the root has forked and
	// exited. The queued NOTE_FORK event is the only evidence left for the
	// detached child after reparenting.
	tree.observeMu.Lock()
	func() {
		defer tree.observeMu.Unlock()
		if err := os.WriteFile(releaseFile, []byte("fork"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForDarwinPTYFixtureFile(pidFile)
		if err := cmd.Wait(); err != nil {
			t.Fatalf("wait for PTY root fixture: %v", err)
		}
	}()

	childPID, childIdentity := readPTYFixtureIdentityFile(pidFile)
	if childPID <= 0 || childIdentity.Empty() {
		t.Fatalf("fixture published invalid escaped child identity: pid=%d identity=%+v", childPID, childIdentity)
	}
	if err := tree.observe(); err != nil {
		t.Fatalf("observe after PTY root exit: %v", err)
	}
	if got := tree.observationError(); got == nil || !strings.Contains(got.Error(), "escaped descendants may still be running") {
		t.Fatalf("PTY tree observation error = %v, want retained fork evidence after root exit", got)
	}
	if evidence := processidentity.Inspect(childPID, childIdentity); evidence != processidentity.Exact {
		t.Fatalf("escaped child evidence = %s, want exact live child while teardown is unresolved", evidence)
	}
}

func TestDarwinPTYEscapedDescendantFixture(t *testing.T) {
	switch os.Getenv("AO_DARWIN_PTY_FIXTURE") {
	case "root-after-preflight":
		if err := os.WriteFile(os.Getenv("AO_DARWIN_PTY_FIXTURE_READY_FILE"), []byte("ready"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForDarwinPTYFixtureFile(os.Getenv("AO_DARWIN_PTY_FIXTURE_RELEASE_FILE"))
		child := exec.Command(os.Args[0], "-test.run=^TestDarwinPTYEscapedDescendantFixture$")
		child.Env = darwinPTYFixtureEnv("AO_DARWIN_PTY_FIXTURE=child", "AO_DARWIN_PTY_PID_FILE="+os.Getenv("AO_DARWIN_PTY_PID_FILE"))
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		waitForDarwinPTYFixtureFile(os.Getenv("AO_DARWIN_PTY_PID_FILE"))
	case "root":
		pidFile := os.Getenv("AO_DARWIN_PTY_PID_FILE")
		child := exec.Command(os.Args[0], "-test.run=^TestDarwinPTYEscapedDescendantFixture$")
		child.Env = append(os.Environ(), "AO_DARWIN_PTY_FIXTURE=child", "AO_DARWIN_PTY_PID_FILE="+pidFile)
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(pidFile); err == nil {
				// Leave the parent alive for several process-table scans so the
				// tracker records the child before it is reparented.
				time.Sleep(300 * time.Millisecond)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("escaped child did not publish its PID")
	case "child":
		identity, err := processidentity.Capture(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		pidFile := os.Getenv("AO_DARWIN_PTY_PID_FILE")
		data := fmt.Sprintf("%d %s %s\n", os.Getpid(), identity.BootID, identity.StartTime)
		if err := os.WriteFile(pidFile, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
	}
}

func readPTYFixtureIdentityFile(path string) (int, processidentity.Identity) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, processidentity.Identity{}
	}
	fields := strings.Fields(string(data))
	if len(fields) != 3 {
		return 0, processidentity.Identity{}
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return 0, processidentity.Identity{}
	}
	return pid, processidentity.Identity{BootID: fields[1], StartTime: fields[2]}
}

func waitForDarwinPTYFixtureFile(path string) {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	panic("timed out waiting for PTY fixture file " + path)
}

func darwinPTYFixtureEnv(overrides ...string) []string {
	overridden := make(map[string]struct{}, len(overrides))
	for _, override := range overrides {
		key, _, _ := strings.Cut(override, "=")
		overridden[key] = struct{}{}
	}
	env := os.Environ()
	result := make([]string, 0, len(env)+len(overrides))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if _, ok := overridden[key]; !ok {
			result = append(result, entry)
		}
	}
	return append(result, overrides...)
}

// An interactive shell ignores SIGTERM. Closing must not wait out the full
// grace for it: AO closes a terminal the way a closing terminal window would.
func TestDarwinPTYCloseDoesNotWaitOutAShellThatIgnoresSIGTERM(t *testing.T) {
	conn, err := newConPTY(t.TempDir(), "/bin/sh", []string{"-c", `trap '' TERM; printf 'ready\n'; exec sleep 30`}, initialConPTYColumns, initialConPTYRows)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	go func() {
		buf := make([]byte, 64)
		for {
			n, err := conn.Read(buf)
			if n > 0 && strings.Contains(string(buf[:n]), "ready") {
				close(ready)
				return
			}
			if err != nil {
				return
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("shell did not start")
	}
	started := time.Now()
	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= darwinPTYCloseGrace {
		t.Fatalf("Close took %s; a SIGTERM-ignoring shell waited out the %s grace", elapsed, darwinPTYCloseGrace)
	}
}
