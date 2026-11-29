//go:build darwin

package persistenthost

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
)

func TestDarwinProviderTreeReleasesAfterProviderExit(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
	cmd.Env = append(os.Environ(), "AO_DARWIN_PROVIDER_FIXTURE=direct")
	configureProviderProcess(cmd)
	closeTree, err := startProviderProcess(cmd)
	if err != nil {
		t.Fatal(err)
	}

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	if err := closeTree(); err != nil {
		t.Fatalf("close provider tree: %v", err)
	}
	<-waitDone // TerminateGroup is expected to end the fixture with a signal.
}

func TestDarwinProviderTreeKeepsEscapedDescendantInconclusiveAfterRootExit(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "escaped-child.pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
	cmd.Env = append(os.Environ(), "AO_DARWIN_PROVIDER_FIXTURE=root", "AO_DARWIN_PROVIDER_PID_FILE="+pidFile)
	configureProviderProcess(cmd)
	closeTree, err := startProviderProcess(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for provider root: %v", err)
	}

	var childPID int
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, readErr := os.ReadFile(pidFile)
		if readErr == nil {
			childPID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			if childPID > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("provider fixture did not publish its escaped child PID")
	}
	childIdentity, err := processidentity.Capture(childPID)
	if err != nil {
		t.Fatalf("capture escaped child identity: %v", err)
	}
	t.Cleanup(func() {
		if inspectProcessIdentity(childPID, childIdentity) == processidentity.Exact {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})

	if err := closeTree(); !errors.Is(err, ErrOwnershipInconclusive) {
		t.Fatalf("close provider tree = %v, want inconclusive while escaped child is live", err)
	}
}

func TestDarwinProviderTreeFixture(t *testing.T) {
	switch os.Getenv("AO_DARWIN_PROVIDER_FIXTURE") {
	case "direct":
		select {}
	case "root":
		pidFile := os.Getenv("AO_DARWIN_PROVIDER_PID_FILE")
		child := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
		child.Env = append(os.Environ(), "AO_DARWIN_PROVIDER_FIXTURE=child", "AO_DARWIN_PROVIDER_PID_FILE="+pidFile)
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(pidFile); err == nil {
				// Keep the root alive long enough for the host's process-table
				// sampler to record the child before this root exits.
				time.Sleep(300 * time.Millisecond)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("escaped child did not publish its PID")
	case "child":
		pidFile := os.Getenv("AO_DARWIN_PROVIDER_PID_FILE")
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			t.Fatal(err)
		}
		select {}
	}
}
