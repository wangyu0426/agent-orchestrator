//go:build linux

package persistenthost

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLinuxProviderSubreaperFixture(t *testing.T) {
	if os.Getenv("AO_PERSISTENTHOST_SUBREAPER_FIXTURE") != "1" {
		return
	}
	pidPath := os.Getenv("AO_PERSISTENTHOST_SUBREAPER_CHILD_PID")
	if pidPath == "" {
		os.Exit(2)
	}
	child := exec.Command("/bin/sleep", "60")
	if err := child.Start(); err != nil {
		os.Exit(3)
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
		os.Exit(4)
	}
	sigC := make(chan os.Signal, 1)
	signal.Notify(sigC, syscall.SIGTERM)
	<-sigC
	// Deliberately exit without Wait: the host subreaper must adopt and reap
	// the same-group child, which also exits on the group's TERM signal.
	os.Exit(0)
}

func TestProviderTreeCleanupRechecksGroupAfterReapingZombie(t *testing.T) {
	pidPath := filepath.Join(t.TempDir(), "child.pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestLinuxProviderSubreaperFixture$")
	cmd.Env = append(os.Environ(),
		"AO_PERSISTENTHOST_SUBREAPER_FIXTURE=1",
		"AO_PERSISTENTHOST_SUBREAPER_CHILD_PID="+pidPath,
	)
	configureProviderProcess(cmd)
	closeTree, err := startProviderProcess(cmd)
	if err != nil {
		t.Fatalf("start provider fixture: %v", err)
	}
	providerReaped := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(providerReaped)
	}()
	cleanupComplete := false
	var childPID int
	childPIDFD := -1
	t.Cleanup(func() {
		if !cleanupComplete {
			_ = closeTree()
		}
		<-providerReaped
		if childPIDFD >= 0 {
			_ = unix.PidfdSendSignal(childPIDFD, unix.SIGKILL, nil, 0)
			_ = unix.Close(childPIDFD)
		}
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, readErr := os.ReadFile(pidPath)
		if readErr == nil {
			childPID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			if childPID > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("provider fixture did not start its same-group child")
	}
	childPIDFD, err = unix.PidfdOpen(childPID, 0)
	if err != nil {
		t.Fatalf("pin provider child identity: %v", err)
	}

	if err := closeTree(); err != nil {
		t.Fatalf("close provider tree after reaping adopted zombie: %v", err)
	}
	cleanupComplete = true
	<-providerReaped
	if err := syscall.Kill(childPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("provider child %d still exists after tree cleanup: %v", childPID, err)
	}
}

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
