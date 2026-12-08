//go:build linux

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The fd probe child must be a C program: the Go and Rust runtimes reopen
// closed standard fds on /dev/null at startup, which would hide exactly the
// defect this guards (#165). The shell reports its pid and then waits on an
// external sleep, so its own descriptors stay as startProcess left them while
// the test reads them from /proc.
const fdProbeScript = `echo $$ > "$1.tmp" && mv "$1.tmp" "$1"; sleep 30`

func probeChildFDs(t *testing.T, cfg processStartConfig) []string {
	t.Helper()
	if sh, err := os.Stat("/bin/sh"); err != nil || sh.IsDir() {
		t.Skip("/bin/sh is required for the fd probe")
	}
	pidFile := filepath.Join(t.TempDir(), "probe.pid")
	cfg.Path = "/bin/sh"
	cfg.Args = []string{"-c", fdProbeScript, "sh", pidFile}
	if err := startProcess(cfg); err != nil {
		t.Fatalf("startProcess: %v", err)
	}
	var pid int
	deadline := time.Now().Add(10 * time.Second)
	for pid == 0 && time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if pid == 0 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if pid == 0 {
		t.Fatal("fd probe child did not report its pid")
	}
	// startProcess puts the child in its own session; end the whole group.
	t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
	got := make([]string, 3)
	for fd := range got {
		target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%d", pid, fd))
		if err != nil {
			target = "closed"
		}
		got[fd] = target
	}
	return got
}

// TestStartProcessGivesDetachedChildDevNullStdio is the regression for #165:
// `ao start` launches the AppImage with no Stdout/Stderr, and the child must see
// /dev/null on fds 0-2 rather than closed descriptors.
func TestStartProcessGivesDetachedChildDevNullStdio(t *testing.T) {
	got := probeChildFDs(t, processStartConfig{})
	for fd, target := range got {
		if target != os.DevNull {
			t.Fatalf("child fd %d = %q, want %s (all fds: %v)", fd, target, os.DevNull, got)
		}
	}
}

func TestStartProcessWiresExplicitOutputFiles(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "child.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logFile.Close() }()
	got := probeChildFDs(t, processStartConfig{Stdout: logFile, Stderr: logFile})
	if got[0] != os.DevNull {
		t.Fatalf("child fd 0 = %q, want %s", got[0], os.DevNull)
	}
	for fd := 1; fd <= 2; fd++ {
		if got[fd] != logPath {
			t.Fatalf("child fd %d = %q, want %s", fd, got[fd], logPath)
		}
	}
}
