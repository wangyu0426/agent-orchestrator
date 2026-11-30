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
	"golang.org/x/sys/unix"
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

func TestDarwinProviderKeventRetriesInterruptedCall(t *testing.T) {
	calls := 0
	output := make([]unix.Kevent_t, 1)
	count, err := retryDarwinProviderKeventOnInterrupt(func(_ int, _ []unix.Kevent_t, _ []unix.Kevent_t, _ *unix.Timespec) (int, error) {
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
	if !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("close provider tree = %v, want unresolved descendant evidence", err)
	}
}

func TestDarwinProviderTreeKeepsCoalescedForkInconclusiveWithVisibleChild(t *testing.T) {
	dir := t.TempDir()
	survivingPIDFile := filepath.Join(dir, "surviving-child.pid")
	escapedPIDFile := filepath.Join(dir, "escaped-grandchild.pid")
	rootReadyFile := filepath.Join(dir, "root-ready")
	forkReleaseFile := filepath.Join(dir, "fork-release")
	shortDoneFile := filepath.Join(dir, "short-child-done")
	rootExitFile := filepath.Join(dir, "root-exit")
	cmd := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
	cmd.Env = darwinFixtureEnv(
		"AO_DARWIN_PROVIDER_FIXTURE=root-with-coalesced-forks",
		"AO_DARWIN_PROVIDER_SURVIVING_PID_FILE="+survivingPIDFile,
		"AO_DARWIN_PROVIDER_ESCAPED_PID_FILE="+escapedPIDFile,
		"AO_DARWIN_PROVIDER_READY_FILE="+rootReadyFile,
		"AO_DARWIN_PROVIDER_FORK_RELEASE_FILE="+forkReleaseFile,
		"AO_DARWIN_PROVIDER_SHORT_DONE_FILE="+shortDoneFile,
		"AO_DARWIN_PROVIDER_ROOT_EXIT_FILE="+rootExitFile,
	)
	configureProviderProcess(cmd)
	closeTree, tree, err := startProviderProcessWithPollInterval(cmd, time.Hour)
	if err != nil {
		t.Fatalf("start provider fixture: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(forkReleaseFile, []byte("cleanup"), 0o600)
		_ = os.WriteFile(rootExitFile, []byte("cleanup"), 0o600)
		_ = closeTree()
		if cmd.ProcessState == nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		killDarwinFixtureIdentityFile(survivingPIDFile)
		killDarwinFixtureIdentityFile(escapedPIDFile)
	})
	waitForFile(t, rootReadyFile)
	if err := os.WriteFile(forkReleaseFile, []byte("fork"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, shortDoneFile)
	escapedPID, escapedIdentity := readEscapedChildIdentity(t, escapedPIDFile)
	survivingPID, survivingIdentity := readEscapedChildIdentity(t, survivingPIDFile)
	t.Cleanup(func() {
		if inspectProcessIdentity(escapedPID, escapedIdentity) == processidentity.Exact {
			_ = syscall.Kill(escapedPID, syscall.SIGKILL)
		}
		if inspectProcessIdentity(survivingPID, survivingIdentity) == processidentity.Exact {
			_ = syscall.Kill(survivingPID, syscall.SIGKILL)
		}
	})

	if err := tree.observe(); err != nil {
		t.Fatalf("observe after coalesced forks: %v", err)
	}
	tree.mu.Lock()
	_, survivingTracked := tree.descendants[darwinProcessKey{pid: survivingPID, startTime: survivingIdentity.StartTime}]
	tree.mu.Unlock()
	if !survivingTracked {
		t.Fatalf("visible child pid %d was not tracked", survivingPID)
	}
	tree.mu.Lock()
	forkEvidenceErr := tree.forkEvidenceErr
	tree.mu.Unlock()
	if forkEvidenceErr == nil || !strings.Contains(forkEvidenceErr.Error(), "kqueue coalesces fork notifications") {
		t.Fatalf("coalesced fork error = %v, want sticky inconclusive evidence despite a visible child", forkEvidenceErr)
	}

	if err := os.WriteFile(rootExitFile, []byte("exit"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for provider root: %v", err)
	}
	if err := closeTree(); !errors.Is(err, ErrOwnershipInconclusive) || !strings.Contains(err.Error(), "kqueue coalesces fork notifications") {
		t.Fatalf("close provider tree = %v, want inconclusive coalesced fork evidence", err)
	}
}

func TestDarwinProviderTreeKeepsTrackedChildForkInconclusiveAfterChildExit(t *testing.T) {
	dir := t.TempDir()
	trackedPIDFile := filepath.Join(dir, "tracked-child.pid")
	escapedPIDFile := filepath.Join(dir, "escaped-grandchild.pid")
	rootReadyFile := filepath.Join(dir, "root-ready")
	forkReleaseFile := filepath.Join(dir, "fork-release")
	childDoneFile := filepath.Join(dir, "child-done")
	childExitFile := filepath.Join(dir, "child-exit")
	rootExitFile := filepath.Join(dir, "root-exit")
	cmd := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
	cmd.Env = darwinFixtureEnv(
		"AO_DARWIN_PROVIDER_FIXTURE=root-with-tracked-child-fork",
		"AO_DARWIN_PROVIDER_TRACKED_PID_FILE="+trackedPIDFile,
		"AO_DARWIN_PROVIDER_ESCAPED_PID_FILE="+escapedPIDFile,
		"AO_DARWIN_PROVIDER_READY_FILE="+rootReadyFile,
		"AO_DARWIN_PROVIDER_FORK_RELEASE_FILE="+forkReleaseFile,
		"AO_DARWIN_PROVIDER_CHILD_DONE_FILE="+childDoneFile,
		"AO_DARWIN_PROVIDER_CHILD_EXIT_FILE="+childExitFile,
		"AO_DARWIN_PROVIDER_ROOT_EXIT_FILE="+rootExitFile,
	)
	configureProviderProcess(cmd)
	closeTree, tree, err := startProviderProcessWithPollInterval(cmd, time.Hour)
	if err != nil {
		t.Fatalf("start provider fixture: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(forkReleaseFile, []byte("cleanup"), 0o600)
		_ = os.WriteFile(childExitFile, []byte("cleanup"), 0o600)
		_ = os.WriteFile(rootExitFile, []byte("cleanup"), 0o600)
		_ = closeTree()
		if cmd.ProcessState == nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		killDarwinFixtureIdentityFile(trackedPIDFile)
		killDarwinFixtureIdentityFile(escapedPIDFile)
	})

	waitForFile(t, rootReadyFile)
	trackedPID, trackedIdentity := readEscapedChildIdentity(t, trackedPIDFile)
	if err := tree.observe(); err != nil {
		t.Fatalf("observe tracked child before its fork: %v", err)
	}
	tree.forkMu.Lock()
	watchIdentity, trackedChildWatched := tree.forkWatchers[trackedPID]
	tree.forkMu.Unlock()
	if !trackedChildWatched || watchIdentity != trackedIdentity {
		t.Fatalf("tracked child watcher = (%v, %t), want exact identity %v", watchIdentity, trackedChildWatched, trackedIdentity)
	}

	if err := os.WriteFile(forkReleaseFile, []byte("fork"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, childDoneFile)
	waitForFile(t, childExitFile)
	escapedPID, escapedIdentity := readEscapedChildIdentity(t, escapedPIDFile)
	t.Cleanup(func() {
		if inspectProcessIdentity(escapedPID, escapedIdentity) == processidentity.Exact {
			_ = syscall.Kill(escapedPID, syscall.SIGKILL)
		}
	})

	if err := tree.observe(); err != nil {
		t.Fatalf("observe after tracked child exited: %v", err)
	}
	tree.mu.Lock()
	forkEvidenceErr := tree.forkEvidenceErr
	tree.mu.Unlock()
	if forkEvidenceErr == nil || !strings.Contains(forkEvidenceErr.Error(), "may still be running") {
		t.Fatalf("tracked child fork evidence = %v, want sticky unresolved ownership", forkEvidenceErr)
	}

	if err := os.WriteFile(rootExitFile, []byte("exit"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for provider root: %v", err)
	}
	if err := closeTree(); !errors.Is(err, ErrOwnershipInconclusive) || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("close provider tree = %v, want inconclusive tracked-child fork evidence", err)
	}
}

func TestDarwinProviderTreeKeepsWatcherInstallGapInconclusiveWhenSourceExits(t *testing.T) {
	identity := processidentity.Identity{BootID: "fixture-boot", StartTime: "1:2"}
	tree := &darwinProviderTree{
		pendingForkWatchers: map[int]processidentity.Identity{4242: identity},
	}

	err := tree.reconcilePendingForkWatchers(map[int]darwinProcessSnapshot{}, nil)
	if err == nil || !strings.Contains(err.Error(), "before its new fork watcher could be reconciled") {
		t.Fatalf("reconcile exited watcher source = %v, want inconclusive fork coverage", err)
	}
	if tree.forkEvidenceErr == nil || !strings.Contains(tree.forkEvidenceErr.Error(), "escaped descendants may still be running") {
		t.Fatalf("sticky fork evidence = %v, want unresolved escaped descendants", tree.forkEvidenceErr)
	}
}

func TestDarwinProviderTreeClearsWatcherInstallGapAfterExactSnapshot(t *testing.T) {
	identity := processidentity.Identity{BootID: "fixture-boot", StartTime: "1:2"}
	tree := &darwinProviderTree{
		pendingForkWatchers: map[int]processidentity.Identity{4242: identity},
	}

	if err := tree.reconcilePendingForkWatchers(map[int]darwinProcessSnapshot{4242: {startTime: identity.StartTime}}, nil); err != nil {
		t.Fatalf("reconcile live watcher source: %v", err)
	}
	if tree.hasPendingForkWatcherReconciliation() {
		t.Fatal("exact post-watch snapshot left fork coverage pending")
	}
}

func TestDarwinProviderTreeKeepsWatcherInstallGapInconclusiveWhenSourceWasZombieBeforeWatcherRegistration(t *testing.T) {
	identity := processidentity.Identity{BootID: "fixture-boot", StartTime: "1:2"}
	tree := &darwinProviderTree{
		pendingForkWatchers: map[int]processidentity.Identity{4242: identity},
	}

	// A zombie may remain in kern.proc.all with the same PID and start time.
	// The watcher was installed too late to receive NOTE_EXIT, so the process
	// state in the post-registration snapshot must keep the gap inconclusive.
	snapshots := map[int]darwinProcessSnapshot{4242: {startTime: identity.StartTime, zombie: true}}
	err := tree.reconcilePendingForkWatchers(snapshots, nil)
	if err == nil || tree.forkEvidenceErr == nil {
		t.Fatalf("reconcile exited zombie watcher source = %v, fork evidence = %v; want sticky inconclusive evidence", err, tree.forkEvidenceErr)
	}
}

func TestDarwinProviderTreeKeepsWatcherInstallGapInconclusiveWhenWatchedSourceExits(t *testing.T) {
	identity := processidentity.Identity{BootID: "fixture-boot", StartTime: "1:2"}
	tree := &darwinProviderTree{
		pendingForkWatchers: map[int]processidentity.Identity{4242: identity},
	}
	events := []darwinForkEvent{{pid: 4242, identity: identity, watched: true, exited: true}}
	err := tree.reconcilePendingForkWatchers(map[int]darwinProcessSnapshot{4242: {startTime: identity.StartTime}}, events)
	if err == nil || tree.forkEvidenceErr == nil {
		t.Fatalf("reconcile exited watched source = %v, fork evidence = %v; want sticky inconclusive evidence", err, tree.forkEvidenceErr)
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

func killDarwinFixtureIdentityFile(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	fields := strings.Fields(string(data))
	if len(fields) != 3 {
		return
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return
	}
	identity := processidentity.Identity{BootID: fields[1], StartTime: fields[2]}
	if inspectProcessIdentity(pid, identity) == processidentity.Exact {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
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
	case "root-with-coalesced-forks":
		if err := os.WriteFile(os.Getenv("AO_DARWIN_PROVIDER_READY_FILE"), []byte("ready"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForFixtureFile(os.Getenv("AO_DARWIN_PROVIDER_FORK_RELEASE_FILE"))
		surviving := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
		surviving.Env = darwinFixtureEnv("AO_DARWIN_PROVIDER_FIXTURE=child", "AO_DARWIN_PROVIDER_PID_FILE="+os.Getenv("AO_DARWIN_PROVIDER_SURVIVING_PID_FILE"))
		if err := surviving.Start(); err != nil {
			t.Fatal(err)
		}
		waitForFixtureFile(os.Getenv("AO_DARWIN_PROVIDER_SURVIVING_PID_FILE"))
		shortChild := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
		shortChild.Env = darwinFixtureEnv(
			"AO_DARWIN_PROVIDER_FIXTURE=short-lived",
			"AO_DARWIN_PROVIDER_ESCAPED_PID_FILE="+os.Getenv("AO_DARWIN_PROVIDER_ESCAPED_PID_FILE"),
		)
		if err := shortChild.Run(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv("AO_DARWIN_PROVIDER_SHORT_DONE_FILE"), []byte("done"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForFixtureFile(os.Getenv("AO_DARWIN_PROVIDER_ROOT_EXIT_FILE"))
	case "root-with-tracked-child-fork":
		tracked := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
		tracked.Env = darwinFixtureEnv(
			"AO_DARWIN_PROVIDER_FIXTURE=tracked-child",
			"AO_DARWIN_PROVIDER_TRACKED_PID_FILE="+os.Getenv("AO_DARWIN_PROVIDER_TRACKED_PID_FILE"),
			"AO_DARWIN_PROVIDER_ESCAPED_PID_FILE="+os.Getenv("AO_DARWIN_PROVIDER_ESCAPED_PID_FILE"),
			"AO_DARWIN_PROVIDER_FORK_RELEASE_FILE="+os.Getenv("AO_DARWIN_PROVIDER_FORK_RELEASE_FILE"),
			"AO_DARWIN_PROVIDER_CHILD_DONE_FILE="+os.Getenv("AO_DARWIN_PROVIDER_CHILD_DONE_FILE"),
		)
		if err := tracked.Start(); err != nil {
			t.Fatal(err)
		}
		waitForFixtureFile(os.Getenv("AO_DARWIN_PROVIDER_TRACKED_PID_FILE"))
		if err := os.WriteFile(os.Getenv("AO_DARWIN_PROVIDER_READY_FILE"), []byte("ready"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForFixtureFile(os.Getenv("AO_DARWIN_PROVIDER_CHILD_DONE_FILE"))
		if err := tracked.Wait(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv("AO_DARWIN_PROVIDER_CHILD_EXIT_FILE"), []byte("exited"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForFixtureFile(os.Getenv("AO_DARWIN_PROVIDER_ROOT_EXIT_FILE"))
	case "tracked-child":
		writeDarwinFixtureIdentity(os.Getenv("AO_DARWIN_PROVIDER_TRACKED_PID_FILE"))
		waitForFixtureFile(os.Getenv("AO_DARWIN_PROVIDER_FORK_RELEASE_FILE"))
		escaped := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
		escaped.Env = darwinFixtureEnv("AO_DARWIN_PROVIDER_FIXTURE=child", "AO_DARWIN_PROVIDER_PID_FILE="+os.Getenv("AO_DARWIN_PROVIDER_ESCAPED_PID_FILE"))
		escaped.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := escaped.Start(); err != nil {
			t.Fatal(err)
		}
		waitForFixtureFile(os.Getenv("AO_DARWIN_PROVIDER_ESCAPED_PID_FILE"))
		if err := os.WriteFile(os.Getenv("AO_DARWIN_PROVIDER_CHILD_DONE_FILE"), []byte("forked"), 0o600); err != nil {
			t.Fatal(err)
		}
	case "short-lived":
		escaped := exec.Command(os.Args[0], "-test.run=^TestDarwinProviderTreeFixture$")
		escaped.Env = darwinFixtureEnv("AO_DARWIN_PROVIDER_FIXTURE=child", "AO_DARWIN_PROVIDER_PID_FILE="+os.Getenv("AO_DARWIN_PROVIDER_ESCAPED_PID_FILE"))
		escaped.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := escaped.Start(); err != nil {
			t.Fatal(err)
		}
		waitForFixtureFile(os.Getenv("AO_DARWIN_PROVIDER_ESCAPED_PID_FILE"))
	case "child":
		pidFile := os.Getenv("AO_DARWIN_PROVIDER_PID_FILE")
		writeDarwinFixtureIdentity(pidFile)
		// Keep the fixture alive long enough to be observed after its parent
		// exits, while still self-cleaning if the test fails before teardown.
		time.Sleep(5 * time.Second)
	}
}

func writeDarwinFixtureIdentity(pidFile string) {
	identity, err := processidentity.Capture(os.Getpid())
	if err != nil {
		panic(err)
	}
	record := fmt.Sprintf("%d\n%s\n%s\n", os.Getpid(), identity.BootID, identity.StartTime)
	if err := os.WriteFile(pidFile, []byte(record), 0o600); err != nil {
		panic(err)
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
