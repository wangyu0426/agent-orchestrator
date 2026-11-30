//go:build linux

package persistenthost

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

type linuxProviderFixtureRequest struct {
	ID       int    `json:"id"`
	Method   string `json:"method"`
	Count    int    `json:"count,omitempty"`
	DelayMS  int    `json:"delayMs,omitempty"`
	Escaped  bool   `json:"escaped,omitempty"`
	Nested   bool   `json:"nested,omitempty"`
	Path     string `json:"path,omitempty"`
	ExitCode int    `json:"exitCode,omitempty"`
}

// TestLinuxProviderRuntimeFixture is run as the provider by the Linux process
// ownership tests below. Each wave asks it to spawn short-lived grandchildren
// through a bounded number of intermediary shells; those grandchildren become
// adopted children of the host when each shell exits.
func TestLinuxProviderRuntimeFixture(t *testing.T) {
	if os.Getenv("AO_PERSISTENTHOST_RUNTIME_FIXTURE") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var request linuxProviderFixtureRequest
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			continue
		}
		switch request.Method {
		case "pid":
			_, _ = fmt.Fprintf(os.Stdout, "{\"id\":%d,\"result\":{\"pid\":%d}}\n", request.ID, os.Getpid())
		case "wave":
			delay := time.Duration(request.DelayMS) * time.Millisecond
			if delay <= 0 {
				delay = 20 * time.Millisecond
			}
			if err := spawnLinuxProviderOrphans(request.Count, delay, request.Escaped, request.Nested); err != nil {
				_, _ = fmt.Fprintf(os.Stdout, "{\"id\":%d,\"error\":%q}\n", request.ID, err.Error())
				continue
			}
			_, _ = fmt.Fprintf(os.Stdout, "{\"id\":%d,\"result\":{\"spawned\":%d}}\n", request.ID, request.Count)
		case "live-escaped":
			cmd := exec.Command("/bin/sh", "-c", `setsid /bin/sleep 60 >/dev/null 2>&1 & echo $! > "$1"`, "provider", request.Path)
			if err := cmd.Run(); err != nil {
				_, _ = fmt.Fprintf(os.Stdout, "{\"id\":%d,\"error\":%q}\n", request.ID, err.Error())
				continue
			}
			_, _ = fmt.Fprintf(os.Stdout, "{\"id\":%d,\"result\":{\"started\":true}}\n", request.ID)
		case "exit":
			if request.ExitCode != 0 {
				os.Exit(request.ExitCode)
			}
			return
		}
	}
}

func spawnLinuxProviderOrphans(count int, delay time.Duration, escaped, nested bool) error {
	const maxConcurrent = 24
	semaphore := make(chan struct{}, maxConcurrent)
	var wait sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex
	shellCommand := `/bin/sleep "$1" &`
	if escaped {
		shellCommand = `setsid /bin/sleep "$1" >/dev/null 2>&1 &`
	}
	delaySeconds := strconv.FormatFloat(delay.Seconds(), 'f', 3, 64)
	for range count {
		semaphore <- struct{}{}
		wait.Add(1)
		go func() {
			defer wait.Done()
			defer func() { <-semaphore }()
			// The shell exits immediately after starting sleep. The provider waits
			// for the shell and holds the slot through the descendant's lifetime,
			// bounding both live process and zombie concurrency.
			var cmd *exec.Cmd
			if nested {
				// The outer shell exits after spawning an intermediary shell. That
				// adopted shell exits after spawning the final descendant, creating
				// a second adoption generation for the host to observe.
				cmd = exec.Command("/bin/sh", "-c", `(/bin/sh -c "$1" nested "$2") &`, "provider", shellCommand, delaySeconds)
			} else {
				cmd = exec.Command("/bin/sh", "-c", shellCommand, "provider", delaySeconds)
			}
			if err := cmd.Run(); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
			}
			time.Sleep(delay)
		}()
	}
	wait.Wait()
	return firstErr
}

func TestLinuxPersistentHostReapsAdoptedZombiesDuringProviderRuntime(t *testing.T) {
	baseline := exec.Command("/bin/sh", "-c", "exit 17")
	if err := baseline.Start(); err != nil {
		t.Fatalf("start baseline child: %v", err)
	}
	baselinePID := baseline.Process.Pid
	t.Cleanup(func() { _ = baseline.Wait() })
	if err := waitForLinuxProcessState(baselinePID, 'Z', 5*time.Second); err != nil {
		t.Fatalf("wait for baseline child to become a zombie: %v", err)
	}
	baselineChildren, err := directChildIdentities(os.Getpid())
	if err != nil {
		t.Fatalf("capture test-process child baseline: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestLinuxProviderRuntimeFixture$")
	cmd.Env = append(os.Environ(), "AO_PERSISTENTHOST_RUNTIME_FIXTURE=1")
	configureProviderProcess(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("open provider stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("open provider stdout: %v", err)
	}
	closeTree, err := startProviderProcess(cmd)
	if err != nil {
		t.Fatalf("start provider fixture: %v", err)
	}
	providerWait := make(chan error, 1)
	go func() { providerWait <- cmd.Wait() }()
	cleanupComplete := false
	providerWaited := false
	t.Cleanup(func() {
		_ = stdin.Close()
		if !cleanupComplete {
			_ = closeTree()
		}
		if !providerWaited {
			select {
			case <-providerWait:
			case <-time.After(5 * time.Second):
				t.Error("provider fixture did not exit after cleanup")
			}
		}
	})

	reader := bufio.NewReader(stdout)
	send := func(request linuxProviderFixtureRequest) {
		t.Helper()
		if err := json.NewEncoder(stdin).Encode(request); err != nil {
			t.Fatalf("send provider fixture request: %v", err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read provider fixture response: %v", err)
		}
		var response struct {
			ID     int             `json:"id"`
			Error  string          `json:"error"`
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(line, &response); err != nil {
			t.Fatalf("decode provider fixture response %q: %v", line, err)
		}
		if response.ID != request.ID || response.Error != "" {
			t.Fatalf("provider fixture response = %+v for request %+v", response, request)
		}
	}

	// A host-created child started after the provider is not part of the
	// provider's dedicated process group. Keep it unreaped for multiple runtime
	// scans so its registered exec.Cmd.Wait remains the only owner of its status.
	unrelated := exec.Command("/bin/sh", "-c", "exit 19")
	if err := unrelated.Start(); err != nil {
		t.Fatalf("start unrelated host child: %v", err)
	}
	if err := waitForLinuxProcessState(unrelated.Process.Pid, 'Z', 5*time.Second); err != nil {
		t.Fatalf("wait for unrelated host child to become a zombie: %v", err)
	}
	time.Sleep(3 * adoptedChildReapInterval)
	if state, stateErr := linuxProcessState(unrelated.Process.Pid); stateErr != nil || state != 'Z' {
		t.Fatalf("runtime reaper consumed unrelated host child status: state=%q err=%v", state, stateErr)
	}
	if err := unrelated.Wait(); err == nil {
		t.Fatal("unrelated host child unexpectedly exited successfully")
	} else {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 19 {
			t.Fatalf("unrelated host child wait result = %v; want exit status 19", err)
		}
	}

	var maxZombieCount int
	for wave := 0; wave < 8; wave++ {
		send(linuxProviderFixtureRequest{ID: wave + 1, Method: "wave", Count: 300, DelayMS: 20})
		count, countErr := countAdoptedZombieChildren(os.Getpid(), cmd.Process.Pid, baselineChildren)
		if countErr != nil {
			t.Fatalf("count adopted zombies after wave %d: %v", wave+1, countErr)
		}
		if count > maxZombieCount {
			maxZombieCount = count
		}
	}

	livePath := filepath.Join(t.TempDir(), "live-escaped.pid")
	send(linuxProviderFixtureRequest{ID: 9, Method: "live-escaped", Path: livePath})
	var livePID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, readErr := os.ReadFile(livePath)
		if readErr == nil {
			livePID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			if livePID > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if livePID <= 0 {
		t.Fatal("provider fixture did not start its escaped live descendant")
	}
	livePPID, _, err := linuxProcessStat(livePID)
	if err != nil || livePPID != os.Getpid() {
		t.Fatalf("escaped descendant parent = %d, err=%v; want adopted by host %d", livePPID, err, os.Getpid())
	}
	if state, stateErr := linuxProcessState(livePID); stateErr != nil || state == 'Z' {
		t.Fatalf("escaped descendant state = %q, err=%v; want live", state, stateErr)
	}
	if err := waitForAdoptedZombieCount(os.Getpid(), cmd.Process.Pid, baselineChildren, 0, 2*time.Second); err != nil {
		count, _ := countAdoptedZombieChildren(os.Getpid(), cmd.Process.Pid, baselineChildren)
		t.Errorf("provider-runtime zombie count did not drain; current=%d max-observed=%d: %v", count, maxZombieCount, err)
	}
	runtimeZombieCount, _ := countAdoptedZombieChildren(os.Getpid(), cmd.Process.Pid, baselineChildren)
	t.Logf("provider-runtime adopted zombies while provider live: current=%d max-sampled=%d after 2,400 descendants", runtimeZombieCount, maxZombieCount)
	if maxZombieCount > 256 {
		t.Errorf("bounded runtime workload accumulated %d zombies at a wave boundary", maxZombieCount)
	}
	if err := syscall.Kill(cmd.Process.Pid, 0); err != nil {
		t.Fatalf("provider exited while runtime reaping was being checked: %v", err)
	}
	if err := syscall.Kill(livePID, 0); err != nil {
		t.Fatalf("steady-state reaper terminated live adopted descendant %d: %v", livePID, err)
	}
	if state, stateErr := linuxProcessState(baselinePID); stateErr != nil || state != 'Z' {
		t.Fatalf("baseline child state = %q, err=%v; want its exit status preserved as a zombie", state, stateErr)
	}

	if err := closeTree(); err != nil {
		t.Fatalf("close provider tree: %v", err)
	}
	cleanupComplete = true
	select {
	case waitErr := <-providerWait:
		providerWaited = true
		if waitErr == nil || errors.Is(waitErr, syscall.ECHILD) {
			t.Fatalf("provider wait result = %v; want its own signal exit status", waitErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("provider wait did not complete after tree teardown")
	}
	if err := waitForLinuxProcessAbsent(livePID, 5*time.Second); err != nil {
		t.Fatalf("explicit teardown did not remove live escaped descendant: %v", err)
	}
	if count, countErr := countAdoptedZombieChildren(os.Getpid(), cmd.Process.Pid, baselineChildren); countErr != nil || count != 0 {
		t.Fatalf("adopted zombie count after teardown = %d, err=%v; want 0", count, countErr)
	}
	if err := baseline.Wait(); err == nil {
		t.Fatal("baseline child's exit status was not preserved")
	} else {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 17 {
			t.Fatalf("baseline child wait result = %v; want exit status 17", err)
		}
	}
	t.Log("adopted zombies after explicit teardown: 0")
	cleanupComplete = true
}

func TestLinuxProcEntryDisappeared(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "missing proc entry", err: &os.PathError{Op: "read", Path: "/proc/1/stat", Err: os.ErrNotExist}, want: true},
		{name: "process exited during scan", err: &os.PathError{Op: "read", Path: "/proc/1/stat", Err: syscall.ESRCH}, want: true},
		{name: "permission error", err: &os.PathError{Op: "read", Path: "/proc/1/stat", Err: syscall.EACCES}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := linuxProcEntryDisappeared(tt.err); got != tt.want {
				t.Fatalf("linuxProcEntryDisappeared(%v) = %t, want %t", tt.err, got, tt.want)
			}
		})
	}
}

func countAdoptedZombieChildren(hostPID, providerPID int, baseline map[linuxProcessKey]struct{}) (int, error) {
	pids, err := directChildPIDs(hostPID)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, pid := range pids {
		if pid == providerPID {
			continue
		}
		ppid, startTime, statErr := linuxProcessStat(pid)
		if linuxProcEntryDisappeared(statErr) {
			continue
		}
		if statErr != nil {
			return 0, statErr
		}
		if ppid != hostPID {
			continue
		}
		if _, existedBeforeProvider := baseline[linuxProcessKey{pid: pid, startTime: startTime}]; existedBeforeProvider {
			continue
		}
		state, stateErr := linuxProcessState(pid)
		if linuxProcEntryDisappeared(stateErr) {
			continue
		}
		if stateErr != nil {
			return 0, stateErr
		}
		if state == 'Z' {
			count++
		}
	}
	return count, nil
}

func waitForLinuxProcessState(pid int, want byte, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		state, err := linuxProcessState(pid)
		if err == nil && state == want {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("process %d did not reach state %q", pid, want)
}

func waitForLinuxProcessAbsent(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); linuxProcEntryDisappeared(err) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("process %d still exists", pid)
}

func waitForAdoptedZombieCount(hostPID, providerPID int, baseline map[linuxProcessKey]struct{}, want int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		count, err := countAdoptedZombieChildren(hostPID, providerPID, baseline)
		if err == nil && count == want {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("adopted zombie count did not reach %d", want)
}

func TestLinuxPersistentHostReaperShutdownDuringAdoption(t *testing.T) {
	baseline, err := directChildIdentities(os.Getpid())
	if err != nil {
		t.Fatalf("capture test-process child baseline: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestLinuxProviderRuntimeFixture$")
	cmd.Env = append(os.Environ(), "AO_PERSISTENTHOST_RUNTIME_FIXTURE=1")
	configureProviderProcess(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("open provider stdin: %v", err)
	}
	closeTree, err := startProviderProcess(cmd)
	if err != nil {
		t.Fatalf("start provider fixture: %v", err)
	}
	providerWait := make(chan error, 1)
	go func() { providerWait <- cmd.Wait() }()
	cleanupComplete := false
	providerWaited := false
	t.Cleanup(func() {
		_ = stdin.Close()
		if !cleanupComplete {
			_ = closeTree()
		}
		if !providerWaited {
			select {
			case <-providerWait:
			case <-time.After(5 * time.Second):
				t.Error("provider fixture did not exit after racing shutdown")
			}
		}
	})

	if err := json.NewEncoder(stdin).Encode(linuxProviderFixtureRequest{
		ID: 1, Method: "wave", Count: 1200, DelayMS: 1000, Escaped: true, Nested: true,
	}); err != nil {
		t.Fatalf("start concurrent adopted-child wave: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		count, countErr := countAdoptedProviderChildren(os.Getpid(), cmd.Process.Pid, baseline)
		if countErr == nil && count > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	count, err := countAdoptedProviderChildren(os.Getpid(), cmd.Process.Pid, baseline)
	if err != nil || count == 0 {
		t.Fatalf("provider did not adopt descendants before shutdown: count=%d err=%v", count, err)
	}
	if err := closeTree(); err != nil {
		t.Fatalf("shutdown while adoption/reaping was active: %v", err)
	}
	cleanupComplete = true
	select {
	case waitErr := <-providerWait:
		providerWaited = true
		if waitErr == nil || errors.Is(waitErr, syscall.ECHILD) {
			t.Fatalf("provider wait result after shutdown race = %v", waitErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("provider wait did not complete after shutdown race")
	}
	if count, err := countAdoptedProviderChildren(os.Getpid(), cmd.Process.Pid, baseline); err != nil || count != 0 {
		t.Fatalf("adopted descendants after racing shutdown = %d, err=%v; want 0", count, err)
	}
	t.Log("adopted zombie count after concurrent shutdown: 0")
}

func TestLinuxPersistentHostRuntimeReaperPreservesProviderExitStatus(t *testing.T) {
	for _, exitCode := range []int{0, 23} {
		t.Run(fmt.Sprintf("exit-%d", exitCode), func(t *testing.T) {
			baseline, err := directChildIdentities(os.Getpid())
			if err != nil {
				t.Fatalf("capture test-process child baseline: %v", err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestLinuxProviderRuntimeFixture$")
			cmd.Env = append(os.Environ(), "AO_PERSISTENTHOST_RUNTIME_FIXTURE=1")
			configureProviderProcess(cmd)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatalf("open provider stdin: %v", err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatalf("open provider stdout: %v", err)
			}
			closeTree, err := startProviderProcess(cmd)
			if err != nil {
				t.Fatalf("start provider fixture: %v", err)
			}
			cleanupComplete := false
			t.Cleanup(func() {
				_ = stdin.Close()
				if !cleanupComplete {
					_ = closeTree()
					_ = cmd.Wait()
				}
			})
			if err := json.NewEncoder(stdin).Encode(linuxProviderFixtureRequest{ID: 1, Method: "wave", Count: 48, DelayMS: 20}); err != nil {
				t.Fatalf("send orphan wave: %v", err)
			}
			line, err := bufio.NewReader(stdout).ReadBytes('\n')
			if err != nil {
				t.Fatalf("read orphan-wave response: %v", err)
			}
			var response struct {
				ID    int    `json:"id"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal(line, &response); err != nil || response.ID != 1 || response.Error != "" {
				t.Fatalf("orphan-wave response = %q, err=%v", line, err)
			}
			if err := waitForAdoptedZombieCount(os.Getpid(), cmd.Process.Pid, baseline, 0, 2*time.Second); err != nil {
				t.Fatalf("runtime reaper did not drain before provider exit: %v", err)
			}
			if err := json.NewEncoder(stdin).Encode(linuxProviderFixtureRequest{ID: 2, Method: "exit", ExitCode: exitCode}); err != nil {
				t.Fatalf("send provider exit: %v", err)
			}
			_ = stdin.Close()
			waitErr := cmd.Wait()
			if exitCode == 0 {
				if waitErr != nil {
					t.Fatalf("provider wait = %v; want normal exit", waitErr)
				}
			} else {
				var exitErr *exec.ExitError
				if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != exitCode {
					t.Fatalf("provider wait = %v; want exit status %d", waitErr, exitCode)
				}
			}
			if err := closeTree(); err != nil {
				t.Fatalf("cleanup provider tree after exit %d: %v", exitCode, err)
			}
			cleanupComplete = true
		})
	}
}

func countAdoptedProviderChildren(hostPID, providerPID int, baseline map[linuxProcessKey]struct{}) (int, error) {
	pids, err := directChildPIDs(hostPID)
	if linuxProcEntryDisappeared(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	count := 0
	for _, pid := range pids {
		if pid == providerPID {
			continue
		}
		ppid, startTime, statErr := linuxProcessStat(pid)
		if linuxProcEntryDisappeared(statErr) {
			continue
		}
		if statErr != nil {
			return 0, statErr
		}
		if ppid != hostPID {
			continue
		}
		if _, existedBeforeProvider := baseline[linuxProcessKey{pid: pid, startTime: startTime}]; existedBeforeProvider {
			continue
		}
		count++
	}
	return count, nil
}

func TestLinuxDetachedHostReapsProviderZombiesAcrossReconnect(t *testing.T) {
	cfg := Config{
		SessionID: "linux-runtime-reaper-reconnect", DataDir: t.TempDir(), Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_PERSISTENTHOST_RUNTIME_FIXTURE=1"),
		Argv: []string{os.Args[0], "-test.run=^TestLinuxProviderRuntimeFixture$"},
	}
	first, err := ConnectOrStart(context.Background(), cfg)
	if err != nil {
		t.Fatalf("start detached provider host: %v", err)
	}
	var second *Transport
	shutdownComplete := false
	t.Cleanup(func() {
		if first != nil && first.Stdin != nil {
			_ = first.Stdin.Close()
		}
		if second != nil && second.Stdin != nil {
			_ = second.Stdin.Close()
		}
		if !shutdownComplete {
			_ = Shutdown(context.Background(), cfg.DataDir, cfg.SessionID)
		}
	})
	d, err := readDescriptor(cfg.DataDir, cfg.SessionID)
	if err != nil {
		t.Fatalf("read detached host descriptor: %v", err)
	}
	hostPID := d.PID
	firstReader := bufio.NewReader(first.Stdout)
	providerPID := requestLinuxFixturePID(t, first, firstReader, 1)

	firstWave := linuxProviderFixtureRequest{ID: 2, Method: "wave", Count: 600, DelayMS: 20}
	requestLinuxFixture(t, first, firstReader, firstWave)
	firstSample, err := countAdoptedZombieChildren(hostPID, providerPID, nil)
	if err != nil {
		t.Fatalf("count adopted zombies after first attachment wave: %v", err)
	}
	if err := waitForAdoptedZombieCount(hostPID, providerPID, nil, 0, 3*time.Second); err != nil {
		t.Fatalf("first attachment zombie drain: %v", err)
	}
	firstDrained, err := countAdoptedZombieChildren(hostPID, providerPID, nil)
	if err != nil {
		t.Fatalf("count zombies after first attachment drain: %v", err)
	}
	if err := syscall.Kill(providerPID, 0); err != nil {
		t.Fatalf("provider exited before reconnect: %v", err)
	}
	if err := first.Stdin.Close(); err != nil {
		t.Fatalf("detach first controller: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		second, err = attach(context.Background(), d, true)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrAttached) {
			t.Fatalf("reattach to detached host: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if second == nil {
		t.Fatal("detached host did not accept a replacement controller")
	}
	if !second.Reconnected {
		t.Fatal("replacement controller did not report a live-host reconnect")
	}
	secondReader := bufio.NewReader(second.Stdout)
	if got := requestLinuxFixturePID(t, second, secondReader, 3); got != providerPID {
		t.Fatalf("provider PID changed across reconnect: %d -> %d", providerPID, got)
	}
	secondWave := linuxProviderFixtureRequest{ID: 4, Method: "wave", Count: 600, DelayMS: 20}
	requestLinuxFixture(t, second, secondReader, secondWave)
	secondSample, err := countAdoptedZombieChildren(hostPID, providerPID, nil)
	if err != nil {
		t.Fatalf("count adopted zombies after reconnect wave: %v", err)
	}
	if err := waitForAdoptedZombieCount(hostPID, providerPID, nil, 0, 3*time.Second); err != nil {
		t.Fatalf("reconnected attachment zombie drain: %v", err)
	}
	secondDrained, err := countAdoptedZombieChildren(hostPID, providerPID, nil)
	if err != nil {
		t.Fatalf("count zombies after reconnect drain: %v", err)
	}
	if err := syscall.Kill(providerPID, 0); err != nil {
		t.Fatalf("provider exited while replacement controller was attached: %v", err)
	}
	t.Logf("detached host zombie counts while provider live: first attachment=%d then %d, after reconnect=%d then %d", firstSample, firstDrained, secondSample, secondDrained)

	if err := second.Stdin.Close(); err != nil {
		t.Fatalf("detach replacement controller: %v", err)
	}
	if err := Shutdown(context.Background(), cfg.DataDir, cfg.SessionID); err != nil {
		t.Fatalf("shutdown detached host: %v", err)
	}
	shutdownComplete = true
	if err := waitForLinuxProcessAbsent(hostPID, 5*time.Second); err != nil {
		t.Fatalf("detached host survived explicit shutdown: %v", err)
	}
}

func requestLinuxFixturePID(t *testing.T, transport *Transport, reader *bufio.Reader, id int) int {
	t.Helper()
	result := requestLinuxFixture(t, transport, reader, linuxProviderFixtureRequest{ID: id, Method: "pid"})
	var value struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(result, &value); err != nil || value.PID <= 0 {
		t.Fatalf("decode provider PID response %q: pid=%d err=%v", result, value.PID, err)
	}
	return value.PID
}

func requestLinuxFixture(t *testing.T, transport *Transport, reader *bufio.Reader, request linuxProviderFixtureRequest) json.RawMessage {
	t.Helper()
	if err := json.NewEncoder(transport.Stdin).Encode(request); err != nil {
		t.Fatalf("send provider fixture request: %v", err)
	}
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read provider fixture response: %v", err)
	}
	var response struct {
		ID     int             `json:"id"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(line, &response); err != nil {
		t.Fatalf("decode provider fixture response %q: %v", line, err)
	}
	if response.ID != request.ID || response.Error != "" {
		t.Fatalf("provider fixture response = %+v for request %+v", response, request)
	}
	return response.Result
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
