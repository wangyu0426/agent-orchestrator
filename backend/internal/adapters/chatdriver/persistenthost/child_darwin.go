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

type darwinProcessKey struct {
	pid       int
	startTime string
}

type darwinProviderTree struct {
	rootPID      int
	rootIdentity processidentity.Identity
	pollInterval time.Duration

	mu             sync.Mutex
	descendants    map[darwinProcessKey]processidentity.Identity
	observationErr error
	rootExitErr    error
	stopping       bool
	stop           chan struct{}
	done           chan struct{}
}

func configureProviderProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func startProviderProcess(cmd *exec.Cmd) (func() error, error) {
	closeTree, _, err := startProviderProcessWithPollInterval(cmd, darwinProviderTreePollInterval)
	return closeTree, err
}

func startProviderProcessWithPollInterval(cmd *exec.Cmd, pollInterval time.Duration) (func() error, *darwinProviderTree, error) {
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}

	tree := &darwinProviderTree{
		rootPID:      cmd.Process.Pid,
		pollInterval: pollInterval,
		descendants:  make(map[darwinProcessKey]processidentity.Identity),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
	identity, err := processidentity.Capture(cmd.Process.Pid)
	if err != nil {
		tree.recordObservationError(fmt.Errorf("capture Darwin provider process identity: %w", err))
	} else {
		tree.rootIdentity = identity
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
			tree.mu.Lock()
			tree.stopping = true
			tree.mu.Unlock()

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
	if err != nil {
		return closeTree, tree, fmt.Errorf("capture Darwin provider process identity: %w", err)
	}
	return closeTree, tree, nil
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
	root, ok := byPID[tree.rootPID]
	if !ok || darwinProcessStartTime(root) != tree.rootIdentity.StartTime {
		// The original root exited or its PID was reused. After that transition,
		// a detached child can be reparented before the next process-table sample,
		// so the recorded descendants are no longer a complete inventory.
		tree.mu.Lock()
		defer tree.mu.Unlock()
		if !tree.stopping {
			if tree.rootExitErr == nil {
				tree.rootExitErr = fmt.Errorf("Darwin provider root pid %d exited before a complete descendant inventory was captured", tree.rootPID)
			}
			return nil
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
	return nil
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

func (tree *darwinProviderTree) stopAndVerify() error {
	close(tree.stop)
	<-tree.done
	if err := tree.observe(); err != nil {
		tree.recordObservationError(err)
	}

	tree.mu.Lock()
	defer tree.mu.Unlock()
	var errs []error
	if tree.observationErr != nil {
		errs = append(errs, tree.observationErr)
	}
	if tree.rootExitErr != nil {
		errs = append(errs, tree.rootExitErr)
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
