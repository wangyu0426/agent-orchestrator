//go:build darwin

package persistenthost

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
)

func TestDarwinProviderTreeReleasesAfterProviderExit(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
	cmd.Env = darwinFixtureEnv("AO_DARWIN_PROVIDER_FIXTURE=direct")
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

func TestDarwinProviderStartGatePreservesArgv(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "provider-argv.json")
	cmd := exec.Command(os.Args[0])
	cmd.Args = []string{"fixture-provider-argv0", "-test.run=^TestDarwinProviderTreeFixture$", "argument with spaces"}
	cmd.Env = darwinFixtureEnv("AO_DARWIN_PROVIDER_FIXTURE=argv", "AO_DARWIN_PROVIDER_ARGS_FILE="+argsFile)
	configureProviderProcess(cmd)
	closeTree, err := startProviderProcess(cmd)
	if err != nil {
		t.Fatalf("start provider fixture: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for provider fixture: %v", err)
	}
	if err := closeTree(); err != nil {
		t.Fatalf("close provider fixture: %v", err)
	}

	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode provider argv %q: %v", data, err)
	}
	want := []string{"fixture-provider-argv0", "-test.run=^TestDarwinProviderTreeFixture$", "argument with spaces"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("provider argv = %#v, want %#v", got, want)
	}
}

func TestDarwinProviderTreeKeepsEscapedDescendantInconclusiveAfterRootExit(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "escaped-child.pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
	cmd.Env = darwinFixtureEnv("AO_DARWIN_PROVIDER_FIXTURE=root", "AO_DARWIN_PROVIDER_PID_FILE="+pidFile)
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

func TestDarwinProviderTreeKeepsUnobservedDescendantInconclusiveAfterRootExit(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "escaped-child.pid")
	readyFile := filepath.Join(dir, "provider-ready")
	releaseFile := filepath.Join(dir, "provider-release")
	cmd := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
	cmd.Env = darwinFixtureEnv(
		"AO_DARWIN_PROVIDER_FIXTURE=root-fast",
		"AO_DARWIN_PROVIDER_PID_FILE="+pidFile,
		"AO_DARWIN_PROVIDER_READY_FILE="+readyFile,
		"AO_DARWIN_PROVIDER_RELEASE_FILE="+releaseFile,
	)
	configureProviderProcess(cmd)
	closeTree, tree, err := startProviderProcessWithPollInterval(cmd, time.Hour)
	if err != nil {
		t.Fatalf("start provider fixture: %v", err)
	}

	waitForFile(t, readyFile)
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for provider root: %v", err)
	}

	childPID, childIdentity := readEscapedChildIdentity(t, pidFile)
	t.Cleanup(func() {
		if inspectProcessIdentity(childPID, childIdentity) == processidentity.Exact {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})

	tree.mu.Lock()
	trackedDescendants := len(tree.descendants)
	tree.mu.Unlock()
	if trackedDescendants != 0 {
		t.Fatalf("tracked descendants = %d, want zero to model a transition between samples", trackedDescendants)
	}

	err = closeTree()
	if !errors.Is(err, ErrOwnershipInconclusive) {
		t.Fatalf("close provider tree = %v, want inconclusive while the unobserved child is live", err)
	}
	if !strings.Contains(err.Error(), "exited before a complete descendant inventory") {
		t.Fatalf("close provider tree = %v, want the root-exit inventory reason", err)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for fixture file %s", path)
}

func readEscapedChildIdentity(t *testing.T, path string) (int, processidentity.Identity) {
	t.Helper()
	var childRecord []string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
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
	return childPID, childIdentity
}

func darwinFixtureEnv(overrides ...string) []string {
	overriddenKeys := make(map[string]struct{}, len(overrides))
	for _, override := range overrides {
		key, _, _ := strings.Cut(override, "=")
		overriddenKeys[key] = struct{}{}
	}

	env := os.Environ()
	result := make([]string, 0, len(env)+len(overrides))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if _, overridden := overriddenKeys[key]; !overridden {
			result = append(result, entry)
		}
	}
	return append(result, overrides...)
}

func TestDarwinProviderTreeFixture(t *testing.T) {
	switch os.Getenv("AO_DARWIN_PROVIDER_FIXTURE") {
	case "argv":
		data, err := json.Marshal(os.Args)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv("AO_DARWIN_PROVIDER_ARGS_FILE"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	case "direct":
		select {}
	case "root":
		pidFile := os.Getenv("AO_DARWIN_PROVIDER_PID_FILE")
		child := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
		child.Env = darwinFixtureEnv("AO_DARWIN_PROVIDER_FIXTURE=child", "AO_DARWIN_PROVIDER_PID_FILE="+pidFile)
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
	case "root-fast":
		pidFile := os.Getenv("AO_DARWIN_PROVIDER_PID_FILE")
		child := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
		child.Env = darwinFixtureEnv("AO_DARWIN_PROVIDER_FIXTURE=child", "AO_DARWIN_PROVIDER_PID_FILE="+pidFile)
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := os.WriteFile(os.Getenv("AO_DARWIN_PROVIDER_READY_FILE"), []byte("ready"), 0o600); err != nil {
			t.Fatal(err)
		}
		releaseFile := os.Getenv("AO_DARWIN_PROVIDER_RELEASE_FILE")
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(releaseFile); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if _, err := os.Stat(releaseFile); err != nil {
			t.Fatal("provider fixture was not released")
		}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		waitForFixtureFile(pidFile)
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

func waitForFixtureFile(path string) {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	panic("provider fixture timed out waiting for child identity")
}
