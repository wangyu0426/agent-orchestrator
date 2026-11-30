//go:build darwin

package persistenthost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"

	"golang.org/x/sys/unix"
)

const darwinProviderTreePollInterval = 50 * time.Millisecond
const darwinForkWatcherReconciliationPasses = 16

// Darwin's kern.proc.all reports exited processes that have not yet been
// reaped as SZOMB (5). Such a process cannot be watched retroactively for
// forks that happened before watcher registration.
const darwinProcessZombieState int8 = 5

type darwinProcessSnapshot struct {
	startTime string
	zombie    bool
}

type darwinProcessKey struct {
	pid       int
	startTime string
}

type darwinForkEvent struct {
	pid      int
	identity processidentity.Identity
	watched  bool
	forked   bool
	exited   bool
}

type darwinProviderTree struct {
	rootPID      int
	rootIdentity processidentity.Identity
	pollInterval time.Duration
	forkQueue    int
	forkWatchErr error

	observeMu           sync.Mutex
	mu                  sync.Mutex
	forkMu              sync.Mutex
	forkWatchers        map[int]processidentity.Identity
	pendingForkWatchers map[int]processidentity.Identity
	descendants         map[darwinProcessKey]processidentity.Identity
	observationErr      error
	forkEvidenceErr     error
	providerReleased    bool
	stop                chan struct{}
	done                chan struct{}
}

func configureProviderProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func startProviderProcess(cmd *exec.Cmd) (func() error, error) {
	closeTree, _, err := startProviderProcessWithPollInterval(cmd, darwinProviderTreePollInterval)
	return closeTree, err
}

func startProviderProcessWithPollInterval(cmd *exec.Cmd, pollInterval time.Duration) (func() error, *darwinProviderTree, error) {
	gateWriter, err := startDarwinProviderBehindGate(cmd)
	if err != nil {
		return nil, nil, err
	}

	tree := &darwinProviderTree{
		rootPID:             cmd.Process.Pid,
		pollInterval:        pollInterval,
		forkQueue:           -1,
		forkWatchers:        make(map[int]processidentity.Identity),
		pendingForkWatchers: make(map[int]processidentity.Identity),
		descendants:         make(map[darwinProcessKey]processidentity.Identity),
		stop:                make(chan struct{}),
		done:                make(chan struct{}),
	}
	if fd, err := watchDarwinProcessForks(cmd.Process.Pid); err != nil {
		tree.forkWatchErr = fmt.Errorf("watch Darwin provider forks: %w", err)
	} else {
		tree.forkQueue = fd
	}
	identity, identityErr := processidentity.Capture(cmd.Process.Pid)
	if identityErr != nil {
		tree.recordObservationError(fmt.Errorf("capture Darwin provider process identity: %w", identityErr))
	} else {
		tree.rootIdentity = identity
		tree.forkMu.Lock()
		tree.forkWatchers[cmd.Process.Pid] = identity
		tree.forkMu.Unlock()
		if err := tree.observe(); err != nil {
			tree.recordObservationError(fmt.Errorf("capture initial Darwin provider process tree: %w", err))
		}
	}
	go tree.monitor()

	var closeOnce sync.Once
	var closeErr error
	closeTree := func() error {
		closeOnce.Do(func() {
			// Take a final ancestry snapshot before teardown. If the provider
			// root already exited, detached children may have been reparented
			// between monitor samples and can no longer be discovered safely.
			if err := tree.observe(); err != nil {
				tree.recordObservationError(err)
			}
			var groupErr error
			if processidentity.Inspect(tree.rootPID, tree.rootIdentity) == processidentity.Exact || tree.rootIdentity.Empty() {
				groupErr = aoprocess.TerminateGroup(cmd.Process.Pid, 2*time.Second)
			}
			treeErr := tree.stopAndVerify()
			closeErr = errors.Join(groupErr, treeErr)
			if closeErr != nil {
				closeErr = fmt.Errorf("%w: %w", ErrOwnershipInconclusive, closeErr)
			}
		})
		return closeErr
	}
	if tree.forkWatchErr != nil || identityErr != nil {
		_ = gateWriter.Close()
		var identityCaptureErr error
		if identityErr != nil {
			identityCaptureErr = fmt.Errorf("capture Darwin provider process identity: %w", identityErr)
		}
		return closeTree, tree, errors.Join(tree.forkWatchErr, identityCaptureErr)
	}
	tree.mu.Lock()
	tree.providerReleased = true
	tree.mu.Unlock()
	if _, err := gateWriter.Write([]byte("start\n")); err != nil {
		tree.mu.Lock()
		tree.providerReleased = false
		tree.mu.Unlock()
		_ = gateWriter.Close()
		return closeTree, tree, fmt.Errorf("release Darwin provider start gate: %w", err)
	}
	_ = gateWriter.Close()
	return closeTree, tree, nil
}

func startDarwinProviderBehindGate(cmd *exec.Cmd) (*os.File, error) {
	// Keep provider code from running until its root has a NOTE_FORK watcher.
	// The temporary Bash process execs the original command in-place after the
	// host captures the root identity and registers the watcher. exec -a keeps
	// the provider's configured argv[0] intact.
	if cmd.Path == "" || len(cmd.Args) == 0 {
		return nil, errors.New("Darwin provider command requires a path and argv")
	}
	gateReader, gateWriter, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create Darwin provider start gate: %w", err)
	}
	originalPath, originalArgs, originalExtraFiles := cmd.Path, cmd.Args, cmd.ExtraFiles
	gateFD := 3 + len(originalExtraFiles)
	script := fmt.Sprintf("if ! IFS= read -r _ <&%d; then exit 127; fi; exec %d<&-; provider_path=$1; provider_argv0=$2; shift 2; exec -a \"$provider_argv0\" \"$provider_path\" \"$@\"", gateFD, gateFD)
	cmd.Path = "/bin/bash"
	cmd.Args = []string{"/bin/bash", "-c", script, "ao-provider", originalPath}
	cmd.Args = append(cmd.Args, originalArgs...)
	cmd.ExtraFiles = append(append([]*os.File(nil), originalExtraFiles...), gateReader)
	startErr := cmd.Start()
	cmd.Path, cmd.Args, cmd.ExtraFiles = originalPath, originalArgs, originalExtraFiles
	_ = gateReader.Close()
	if startErr != nil {
		_ = gateWriter.Close()
		return nil, startErr
	}
	return gateWriter, nil
}

// monitor records descendants while their ancestry still connects them to the
// provider. A child that changes process group/session and outlives its parent
// remains in the recorded set, identified by its kernel start time so a reused
// PID cannot be mistaken for the original child.
func (tree *darwinProviderTree) monitor() {
	defer close(tree.done)
	interval := tree.pollInterval
	if interval <= 0 {
		interval = darwinProviderTreePollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-tree.stop:
			return
		case <-ticker.C:
			if err := tree.observe(); err != nil {
				tree.recordObservationError(err)
			}
		}
	}
}

func (tree *darwinProviderTree) observe() error {
	tree.observeMu.Lock()
	defer tree.observeMu.Unlock()
	for pass := 0; pass < darwinForkWatcherReconciliationPasses; pass++ {
		if err := tree.observeOnce(); err != nil {
			return err
		}
		if !tree.hasPendingForkWatcherReconciliation() {
			return nil
		}
	}
	err := errors.New("Darwin provider descendant fork watchers did not stabilize; escaped descendants may still be running")
	tree.mu.Lock()
	tree.recordForkEvidenceErrorLocked(err)
	tree.mu.Unlock()
	return err
}

func (tree *darwinProviderTree) observeOnce() error {
	if tree.rootIdentity.Empty() {
		return errors.New("provider root process identity is unavailable")
	}
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return fmt.Errorf("enumerate Darwin process table: %w", err)
	}
	children := make(map[int][]int, len(processes))
	byPID := make(map[int]*unix.KinfoProc, len(processes))
	for i := range processes {
		process := &processes[i]
		pid := int(process.Proc.P_pid)
		if pid <= 0 {
			continue
		}
		byPID[pid] = process
		parentPID := int(process.Eproc.Ppid)
		if parentPID > 0 {
			children[parentPID] = append(children[parentPID], pid)
		}
	}
	processSnapshots := make(map[int]darwinProcessSnapshot, len(byPID))
	for pid, process := range byPID {
		processSnapshots[pid] = darwinProcessSnapshot{
			startTime: darwinProcessStartTime(process),
			zombie:    process.Proc.P_stat == darwinProcessZombieState,
		}
	}
	forkEvents, err := tree.drainForkEvents()
	if err != nil {
		return err
	}
	if err := tree.reconcilePendingForkWatchers(processSnapshots, forkEvents); err != nil {
		return err
	}
	for _, event := range forkEvents {
		if !event.forked {
			continue
		}
		var evidenceErr error
		if !event.watched || event.identity.Empty() {
			evidenceErr = fmt.Errorf("Darwin process pid %d produced a fork event without a saved process identity; detached descendants may still be running", event.pid)
		} else if source, sourcePresent := byPID[event.pid]; !sourcePresent || darwinProcessStartTime(source) != event.identity.StartTime || source.Proc.P_stat == darwinProcessZombieState {
			evidenceErr = fmt.Errorf("Darwin process pid %d exited or changed identity before its fork could be reconciled; detached descendants may still be running", event.pid)
		} else {
			// EVFILT_PROC coalesces repeated NOTE_FORK triggers and does not
			// report child PIDs or a fork count. A visible child cannot prove
			// that every fork represented by this event is still inventoried.
			evidenceErr = fmt.Errorf("Darwin process pid %d reported NOTE_FORK, but kqueue coalesces fork notifications without child identities or a count; detached descendants may still be running", event.pid)
		}
		tree.mu.Lock()
		tree.recordForkEvidenceErrorLocked(evidenceErr)
		tree.mu.Unlock()
	}
	root, ok := byPID[tree.rootPID]
	if !ok || darwinProcessStartTime(root) != tree.rootIdentity.StartTime || root.Proc.P_stat == darwinProcessZombieState {
		// The original root exited or its PID was reused. After that transition,
		// a fork notification that was still pending means a detached child may
		// have been reparented before the ancestry scan could record it.
		tree.mu.Lock()
		defer tree.mu.Unlock()
		if tree.providerReleased && (hasDarwinForkEvent(forkEvents) || tree.forkWatchErr != nil) {
			tree.recordForkEvidenceErrorLocked(fmt.Errorf("Darwin provider root pid %d exited before pending fork events could be reconciled; detached descendants may still be running", tree.rootPID))
		}
		return nil
	}

	queue := []int{tree.rootPID}
	seen := map[int]struct{}{tree.rootPID: {}}
	observed := make(map[darwinProcessKey]processidentity.Identity)
	for len(queue) > 0 {
		parentPID := queue[0]
		queue = queue[1:]
		for _, childPID := range children[parentPID] {
			pid := childPID
			if _, alreadySeen := seen[pid]; alreadySeen {
				continue
			}
			seen[pid] = struct{}{}
			queue = append(queue, pid)
			child := byPID[pid]
			startTime := darwinProcessStartTime(child)
			if startTime == "" {
				return fmt.Errorf("darwin provider descendant %d has no kernel start time", pid)
			}
			key := darwinProcessKey{pid: pid, startTime: startTime}
			observed[key] = processidentity.Identity{BootID: tree.rootIdentity.BootID, StartTime: startTime}
		}
	}

	tree.mu.Lock()
	for key, identity := range observed {
		tree.descendants[key] = identity
	}
	tree.mu.Unlock()

	for key, identity := range observed {
		if err := tree.watchDescendantForks(key.pid, identity); err != nil {
			return fmt.Errorf("watch Darwin provider descendant pid %d forks: %w", key.pid, err)
		}
	}
	return nil
}

func watchDarwinProcessForks(pid int) (int, error) {
	fd, err := unix.Kqueue()
	if err != nil {
		return -1, err
	}
	unix.CloseOnExec(fd)
	if err := registerDarwinProcessForks(fd, pid); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func registerDarwinProcessForks(fd int, pid int) error {
	change := unix.Kevent_t{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_CLEAR,
		Fflags: unix.NOTE_FORK | unix.NOTE_EXIT,
	}
	registered := make([]unix.Kevent_t, 1)
	noWait := unix.Timespec{}
	n, err := retryDarwinProviderKeventOnInterrupt(unix.Kevent, fd, []unix.Kevent_t{change}, registered, &noWait)
	if err != nil {
		return err
	}
	if n > 0 && registered[0].Flags&unix.EV_ERROR != 0 {
		return syscall.Errno(registered[0].Data)
	}
	return nil
}

func retryDarwinProviderKeventOnInterrupt(call func(int, []unix.Kevent_t, []unix.Kevent_t, *unix.Timespec) (int, error), fd int, changes, events []unix.Kevent_t, timeout *unix.Timespec) (int, error) {
	for {
		n, err := call(fd, changes, events, timeout)
		if !errors.Is(err, syscall.EINTR) {
			return n, err
		}
		if n > 0 {
			return n, nil
		}
	}
}

func (tree *darwinProviderTree) watchDescendantForks(pid int, identity processidentity.Identity) error {
	if tree.forkQueue < 0 {
		return errors.New("provider fork watcher is unavailable")
	}
	tree.forkMu.Lock()
	defer tree.forkMu.Unlock()
	if existing, ok := tree.forkWatchers[pid]; ok {
		if existing != identity {
			return errors.New("process PID was already registered with a different identity")
		}
		return nil
	}
	if err := registerDarwinProcessForks(tree.forkQueue, pid); err != nil {
		return err
	}
	tree.forkWatchers[pid] = identity
	if tree.pendingForkWatchers == nil {
		tree.pendingForkWatchers = make(map[int]processidentity.Identity)
	}
	tree.pendingForkWatchers[pid] = identity
	return nil
}

func (tree *darwinProviderTree) hasPendingForkWatcherReconciliation() bool {
	tree.forkMu.Lock()
	defer tree.forkMu.Unlock()
	return len(tree.pendingForkWatchers) > 0
}

func (tree *darwinProviderTree) reconcilePendingForkWatchers(processSnapshots map[int]darwinProcessSnapshot, forkEvents []darwinForkEvent) error {
	tree.forkMu.Lock()
	var missing []int
	for pid, identity := range tree.pendingForkWatchers {
		snapshot := processSnapshots[pid]
		if snapshot.startTime != identity.StartTime || snapshot.zombie || darwinProcessExitedDuringWatcherGap(pid, identity, forkEvents) {
			missing = append(missing, pid)
		}
		delete(tree.pendingForkWatchers, pid)
	}
	tree.forkMu.Unlock()
	if len(missing) == 0 {
		return nil
	}
	err := fmt.Errorf("Darwin provider descendant pid %d exited or changed identity before its new fork watcher could be reconciled; escaped descendants may still be running", missing[0])
	tree.mu.Lock()
	tree.recordForkEvidenceErrorLocked(err)
	tree.mu.Unlock()
	return err
}

func darwinProcessExitedDuringWatcherGap(pid int, identity processidentity.Identity, events []darwinForkEvent) bool {
	for _, event := range events {
		if event.pid == pid && event.watched && event.exited && event.identity == identity {
			return true
		}
	}
	return false
}

func hasDarwinForkEvent(events []darwinForkEvent) bool {
	for _, event := range events {
		if event.forked {
			return true
		}
	}
	return false
}

func (tree *darwinProviderTree) drainForkEvents() ([]darwinForkEvent, error) {
	if tree.forkWatchErr != nil {
		return nil, nil
	}
	tree.forkMu.Lock()
	defer tree.forkMu.Unlock()
	var forkEvents []darwinForkEvent
	events := make([]unix.Kevent_t, 8)
	noWait := unix.Timespec{}
	for {
		n, err := retryDarwinProviderKeventOnInterrupt(unix.Kevent, tree.forkQueue, nil, events, &noWait)
		if err != nil {
			return forkEvents, fmt.Errorf("read Darwin provider fork notifications: %w", err)
		}
		if n == 0 {
			return forkEvents, nil
		}
		for _, event := range events[:n] {
			if event.Flags&unix.EV_ERROR != 0 {
				return forkEvents, fmt.Errorf("read Darwin provider fork notification: %w", syscall.Errno(event.Data))
			}
			if event.Filter == unix.EVFILT_PROC && event.Fflags&(unix.NOTE_FORK|unix.NOTE_EXIT) != 0 {
				pid := int(event.Ident)
				identity, watched := tree.forkWatchers[pid]
				forkEvents = append(forkEvents, darwinForkEvent{
					pid: pid, identity: identity, watched: watched,
					forked: event.Fflags&unix.NOTE_FORK != 0, exited: event.Fflags&unix.NOTE_EXIT != 0,
				})
			}
		}
	}
}

func darwinProcessStartTime(process *unix.KinfoProc) string {
	start := process.Proc.P_starttime
	if start.Sec <= 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d", start.Sec, start.Usec)
}

func (tree *darwinProviderTree) recordObservationError(err error) {
	tree.mu.Lock()
	defer tree.mu.Unlock()
	if tree.observationErr == nil {
		tree.observationErr = err
	}
}

func (tree *darwinProviderTree) recordForkEvidenceErrorLocked(err error) {
	if tree.forkEvidenceErr == nil {
		tree.forkEvidenceErr = err
	}
}

func (tree *darwinProviderTree) stopAndVerify() error {
	close(tree.stop)
	<-tree.done
	if err := tree.observe(); err != nil {
		tree.recordObservationError(err)
	}
	if tree.forkQueue >= 0 {
		if err := unix.Close(tree.forkQueue); err != nil {
			tree.recordObservationError(fmt.Errorf("close Darwin provider fork watcher: %w", err))
		}
	}

	tree.mu.Lock()
	defer tree.mu.Unlock()
	if !tree.providerReleased {
		return nil
	}
	var errs []error
	if tree.observationErr != nil {
		errs = append(errs, tree.observationErr)
	}
	if tree.forkEvidenceErr != nil {
		errs = append(errs, tree.forkEvidenceErr)
	}
	if tree.providerReleased && tree.forkWatchErr != nil {
		errs = append(errs, tree.forkWatchErr)
	}
	for key, identity := range tree.descendants {
		switch evidence := inspectProcessIdentity(key.pid, identity); evidence {
		case processidentity.Missing, processidentity.PIDReused, processidentity.PreviousBoot:
			// The recorded child is confirmed absent. PID reuse is distinct from
			// the owned generation and is never signaled by this cleanup path.
		case processidentity.Exact:
			errs = append(errs, fmt.Errorf("darwin provider descendant pid %d (started %s) remains live", key.pid, key.startTime))
		default:
			errs = append(errs, fmt.Errorf("darwin provider descendant pid %d (started %s) has %s identity evidence", key.pid, key.startTime, evidence))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}

// killProviderProcess asks the provider's process group to exit before it
// kills it, so the agent can stop the commands it runs in groups of their own.
func killProviderProcess(_ context.Context, cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return aoprocess.TerminateGroup(cmd.Process.Pid, 2*time.Second)
}

// terminateProviderProcess asks the hosted process group to exit.
func terminateProviderProcess(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func openHostFile(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // AO-owned path derived from validated session id.
}

func hostFileBusy(error) bool { return false }
