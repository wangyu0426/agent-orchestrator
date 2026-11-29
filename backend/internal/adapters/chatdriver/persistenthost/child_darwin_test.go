//go:build darwin

package persistenthost

import (
	"errors"
	"fmt"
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

	var childRecord []string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, readErr := os.ReadFile(pidFile)
		if readErr == nil {
			childRecord = strings.Fields(string(data))
			if len(childRecord) == 3 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(childRecord) != 3 {
		t.Fatalf("provider fixture did not publish escaped child identity: %q", childRecord)
	}
	childPID, err := strconv.Atoi(childRecord[0])
	if err != nil || childPID <= 0 {
		t.Fatalf("provider fixture published invalid escaped child PID %q", childRecord[0])
	}
	childIdentity := processidentity.Identity{BootID: childRecord[1], StartTime: childRecord[2]}
	if childIdentity.Empty() {
		t.Fatalf("provider fixture published empty escaped child identity: %q", childRecord)
	}
	t.Cleanup(func() {
		if inspectProcessIdentity(childPID, childIdentity) == processidentity.Exact {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})

	err = closeTree()
	if !errors.Is(err, ErrOwnershipInconclusive) {
		t.Fatalf("close provider tree = %v, want inconclusive while escaped child is live", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("pid %d", childPID)) {
		t.Fatalf("close provider tree = %v, want unresolved evidence for escaped child pid %d", err, childPID)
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
		identity, err := processidentity.Capture(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		record := fmt.Sprintf("%d\n%s\n%s\n", os.Getpid(), identity.BootID, identity.StartTime)
		if err := os.WriteFile(pidFile, []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		// Keep the fixture alive long enough to be observed after its parent
		// exits, while still self-cleaning if the test fails before teardown.
		time.Sleep(5 * time.Second)
	}
}
