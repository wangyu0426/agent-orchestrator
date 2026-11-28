//go:build windows

package conpty

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestConPTYChildExitClosesOutputAndRejectsResize(t *testing.T) {
	cmdPath := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	conn, err := newConPTY(t.TempDir(), cmdPath, []string{
		"/d", "/s", "/c", "echo ao-conpty-exit",
	}, initialConPTYColumns, initialConPTYRows)
	if err != nil {
		t.Fatalf("newConPTY: %v", err)
	}
	defer conn.Close()

	type readResult struct {
		output []byte
		err    error
	}
	resultC := make(chan readResult, 1)
	go func() {
		output, readErr := io.ReadAll(conn)
		resultC <- readResult{output: output, err: readErr}
	}()

	select {
	case result := <-resultC:
		if result.err != nil {
			t.Fatalf("read ConPTY output: %v", result.err)
		}
		if !bytes.Contains(result.output, []byte("ao-conpty-exit")) {
			t.Fatalf("output %q does not contain completion marker", result.output)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ConPTY output did not close after the child exited")
	}
	if err := conn.Resize(120, 40); err == nil {
		t.Fatal("Resize succeeded after the pseudoconsole closed")
	}

	select {
	case <-conn.Done():
	case <-time.After(time.Second):
		t.Fatal("Done was not closed after the child exited")
	}
	if code, exited := conn.ExitCode(); !exited || code != 0 {
		t.Fatalf("ExitCode() = (%d, %v), want (0, true)", code, exited)
	}
}

// TestConPTYStartsAtRequestedGrid is the Windows half of the early-start path:
// a shell opened with a client grid (pty-host --size) starts its ConPTY at that
// grid, and the child sees it from its first output.
func TestConPTYStartsAtRequestedGrid(t *testing.T) {
	cols, rows, deferred := hostStartGrid(HostOptions{StartOnAttach: true, Cols: 146, Rows: 37})
	if deferred {
		t.Fatal("an explicit grid must start the ConPTY immediately")
	}
	cmdPath := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	conn, err := newConPTY(t.TempDir(), cmdPath, []string{"/d", "/s", "/c", "mode con"}, cols, rows)
	if err != nil {
		t.Fatalf("newConPTY: %v", err)
	}
	defer conn.Close()

	resultC := make(chan []byte, 1)
	go func() {
		output, _ := io.ReadAll(conn)
		resultC <- output
	}()
	var output []byte
	select {
	case output = <-resultC:
	case <-time.After(10 * time.Second):
		t.Fatal("mode con did not finish")
	}
	if !regexp.MustCompile(`Columns:\s+146\b`).Match(output) || !regexp.MustCompile(`Lines:\s+37\b`).Match(output) {
		t.Fatalf("mode con output %q, want Columns 146 and Lines 37", output)
	}
}

func TestConPTYCloseVerifiesDescendantTeardownAndPreservesForeignProcess(t *testing.T) {
	testExe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}

	foreign := exec.Command(testExe, "-test.run=^TestWindowsPTYProcessTreeFixture$")
	foreign.Env = windowsPTYFixtureEnv("foreign")
	if err := foreign.Start(); err != nil {
		t.Fatalf("start unrelated fixture process: %v", err)
	}
	t.Cleanup(func() {
		_ = foreign.Process.Kill()
		_ = foreign.Wait()
	})
	foreignHandle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(foreign.Process.Pid))
	if err != nil {
		t.Fatalf("open unrelated fixture process: %v", err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(foreignHandle) })
	waitForWindowsPTYProcessRunning(t, foreignHandle)

	t.Setenv("AO_WINDOWS_PTY_TREE_FIXTURE", "parent")
	conn, err := newConPTY(t.TempDir(), testExe, []string{"-test.run=^TestWindowsPTYProcessTreeFixture$"}, initialConPTYColumns, initialConPTYRows)
	if err != nil {
		t.Fatalf("newConPTY: %v", err)
	}
	pty := conn.(*conptyConn)
	t.Cleanup(func() { _ = conn.Close() })
	var jobProbe windows.Handle
	if err := windows.DuplicateHandle(windows.CurrentProcess(), pty.job, windows.CurrentProcess(), &jobProbe, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		t.Fatalf("duplicate PTY job handle: %v", err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(jobProbe) })
	waitForWindowsPTYJobProcesses(t, pty.job, 2)

	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if pty.job != 0 {
		t.Fatal("Close succeeded without releasing the verified empty process job")
	}
	if active, err := windowsPTYJobActiveProcessCount(jobProbe); err != nil || active != 0 {
		t.Fatalf("job after Close has active processes=%d, err=%v; want 0", active, err)
	}
	waitForWindowsPTYProcessRunning(t, foreignHandle)
}

// TestWindowsPTYProcessTreeFixture runs as a child of the PTY integration
// test. The parent fixture creates a descendant and both remain alive until
// the Job Object terminates them. The foreign mode verifies that a process
// started by the test process outside the job remains untouched.
func TestWindowsPTYProcessTreeFixture(t *testing.T) {
	switch os.Getenv("AO_WINDOWS_PTY_TREE_FIXTURE") {
	case "parent":
		exe, err := os.Executable()
		if err != nil {
			t.Fatalf("resolve fixture executable: %v", err)
		}
		child := exec.Command(exe, "-test.run=^TestWindowsPTYProcessTreeFixture$")
		child.Env = windowsPTYFixtureEnv("child")
		if err := child.Start(); err != nil {
			t.Fatalf("start descendant fixture process: %v", err)
		}
		for {
			time.Sleep(time.Hour)
		}
	case "child", "foreign":
		for {
			time.Sleep(time.Hour)
		}
	}
}

func windowsPTYFixtureEnv(mode string) []string {
	const key = "AO_WINDOWS_PTY_TREE_FIXTURE="
	env := os.Environ()
	filtered := env[:0]
	for _, item := range env {
		if len(item) >= len(key) && strings.EqualFold(item[:len(key)], key) {
			continue
		}
		filtered = append(filtered, item)
	}
	return append(filtered, key+mode)
}

func waitForWindowsPTYJobProcesses(t *testing.T, job windows.Handle, minimum uint32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		active, err := windowsPTYJobActiveProcessCount(job)
		if err != nil {
			t.Fatalf("inspect PTY process job: %v", err)
		}
		if active >= minimum {
			return
		}
		time.Sleep(windowsPTYJobPollInterval)
	}
	active, err := windowsPTYJobActiveProcessCount(job)
	t.Fatalf("PTY job did not reach %d active processes: count=%d err=%v", minimum, active, err)
}

func waitForWindowsPTYProcessRunning(t *testing.T, process windows.Handle) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		state, waitErr := windows.WaitForSingleObject(process, 0)
		if waitErr != nil {
			t.Fatalf("inspect process handle: %v", waitErr)
		}
		running := state == uint32(windows.WAIT_TIMEOUT)
		if running {
			return
		}
		time.Sleep(windowsPTYJobPollInterval)
	}
	t.Fatal("process did not remain running")
}
