//go:build linux

package persistenthost

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDetachedHostReapsEscapedDescendantAfterProviderExits(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "escaped.pid")
	script := `
setsid /bin/sh -c 'trap "" TERM; echo $$ > "$1"; while :; do sleep 60; done' escaped-provider "$1" </dev/null >/dev/null 2>&1 &
while IFS= read -r line; do :; done
`
	cfg := Config{
		SessionID: "escaped-provider-tree", DataDir: t.TempDir(), Workdir: t.TempDir(),
		Env:  os.Environ(),
		Argv: []string{"/bin/sh", "-c", script, "provider", pidFile},
	}

	// This process is a sibling of the detached host, not part of its provider
	// tree. Teardown must leave it alone while it reaps the escaped descendant.
	unrelated := exec.Command("/bin/sh", "-c", `trap '' TERM; while :; do sleep 60; done`)
	unrelated.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	unrelated.Stdin = nil
	unrelated.Stdout = nil
	unrelated.Stderr = nil
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-unrelated.Process.Pid, syscall.SIGKILL)
		_ = unrelated.Wait()
	})

	transport, err := ConnectOrStart(context.Background(), cfg)
	if err != nil {
		t.Fatalf("start detached host: %v", err)
	}
	shutdownComplete := false
	t.Cleanup(func() {
		_ = transport.Stdin.Close()
		if !shutdownComplete {
			_ = Shutdown(context.Background(), cfg.DataDir, cfg.SessionID)
		}
	})

	var escapedPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, readErr := os.ReadFile(pidFile)
		if readErr == nil {
			escapedPID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			if escapedPID > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if escapedPID <= 0 {
		t.Fatal("provider did not start its escaped descendant")
	}
	t.Cleanup(func() {
		if !shutdownComplete {
			_ = syscall.Kill(-escapedPID, syscall.SIGKILL)
		}
	})

	if err := Shutdown(context.Background(), cfg.DataDir, cfg.SessionID); err != nil {
		t.Fatalf("shutdown detached host: %v", err)
	}
	shutdownComplete = true
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(escapedPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(escapedPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("escaped provider descendant %d survived teardown: %v", escapedPID, err)
	}
	if err := unrelated.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("unrelated sibling process exited during provider teardown: %v", err)
	}
}
