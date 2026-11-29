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

	if err := clientKill(addr); err != nil {
		t.Fatalf("kill host: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for pidAlive(hostPID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if pidAlive(hostPID) {
		t.Fatalf("detached pty-host pid %d survived kill", hostPID)
	}
}

func TestDarwinPTYCloseReapsTermIgnoringProcessGroup(t *testing.T) {
	conn, err := newConPTY(t.TempDir(), "/bin/sh", []string{
		"-c", `trap '' TERM; (trap '' TERM; printf 'child-ready\n'; sleep 30) & wait`,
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

	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for darwinProcessGroupAlive(pgid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if darwinProcessGroupAlive(pgid) {
		t.Fatalf("process group %d survived PTY close", pgid)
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
	if err := conn.Close(); err == nil || !strings.Contains(err.Error(), "PTY leader exited before teardown preflight") {
		t.Fatalf("Close after leader exit = %v, want inconclusive ancestry evidence", err)
	}
	if alive, err := darwinConn.processTree.ownedProcessGroupAlive(darwinConn.processGroup); err != nil || alive {
		t.Fatalf("owned process group after cleanup = (%v, %v), want absent", alive, err)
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
	if err := conn.Close(); err == nil || !strings.Contains(err.Error(), "PTY leader exited before teardown preflight") {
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

func TestDarwinPTYEscapedDescendantFixture(t *testing.T) {
	switch os.Getenv("AO_DARWIN_PTY_FIXTURE") {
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

// An interactive shell ignores SIGTERM. Closing must not wait out the full
// grace for it: AO closes a terminal the way a closing terminal window would.
func TestDarwinPTYCloseDoesNotWaitOutAShellThatIgnoresSIGTERM(t *testing.T) {
	conn, err := newConPTY(t.TempDir(), "/bin/sh", []string{"-c", `trap '' TERM; printf 'ready\n'; while :; do sleep 1; done`}, initialConPTYColumns, initialConPTYRows)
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
