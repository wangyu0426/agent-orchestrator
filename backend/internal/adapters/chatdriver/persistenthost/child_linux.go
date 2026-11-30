//go:build linux

package persistenthost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
)

const providerStopGrace = 2 * time.Second

const adoptedChildReapInterval = 100 * time.Millisecond

// A detached chat host owns exactly one provider tree. Linux subreaper state is
// process-wide, so reject overlapping providers in one process instead of
// risking that one cleanup signals another session's adopted descendants.
var providerSubreaperMu sync.Mutex

type linuxProcessKey struct {
	pid       int
	startTime string
}

type adoptedProviderProcess struct {
	pidfd    int
	termAt   time.Time
	killedAt time.Time
}

func configureProviderProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func startProviderProcess(cmd *exec.Cmd) (func() error, error) {
	if !providerSubreaperMu.TryLock() {
		return nil, errors.New("chat provider process tree is already active in this host process")
	}

	wasSubreaper, err := getChildSubreaper()
	if err != nil {
		providerSubreaperMu.Unlock()
		return nil, fmt.Errorf("read Linux child-subreaper state: %w", err)
	}
	if wasSubreaper == 0 {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			providerSubreaperMu.Unlock()
			return nil, fmt.Errorf("enable Linux child subreaper: %w", err)
		}
	}

	baseline, err := directChildIdentities(os.Getpid())
	if err != nil {
		restoreSubreaper(wasSubreaper)
		providerSubreaperMu.Unlock()
		return nil, fmt.Errorf("capture Linux host child baseline: %w", err)
	}
	if err := cmd.Start(); err != nil {
		restoreSubreaper(wasSubreaper)
		providerSubreaperMu.Unlock()
		return nil, err
	}
	reaper := startAdoptedProviderZombieReaper(os.Getpid(), cmd.Process.Pid, baseline)

	var cleanupOnce sync.Once
	var cleanupErr error
	return func() error {
		cleanupOnce.Do(func() {
			// Keep Waitid(P_PIDFD) runtime reaping separate from teardown's
			// signaling and Wait4 loop. Waiting for the goroutine here prevents two
			// owners from consuming the same adopted child's status.
			reaper.stopAndWait()
			groupErr := aoprocess.TerminateGroup(cmd.Process.Pid, providerStopGrace)
			descendantsErr := terminateAdoptedProviderProcesses(os.Getpid(), cmd.Process.Pid, baseline, providerStopGrace)
			if groupErr != nil && descendantsErr == nil {
				// TerminateGroup can time out on zombies that were adopted by this
				// host after their provider parent exited. The adopted-child reaper
				// may have removed them, so only retain the old error if a fresh
				// group probe still finds members (or cannot prove the group empty).
				if err := syscall.Kill(-cmd.Process.Pid, 0); errors.Is(err, syscall.ESRCH) {
					groupErr = nil
				} else if err != nil && !errors.Is(err, syscall.EPERM) {
					groupErr = errors.Join(groupErr, fmt.Errorf("recheck Linux provider group %d after reaping: %w", cmd.Process.Pid, err))
				}
			}
			cleanupErr = errors.Join(groupErr, descendantsErr)
			if cleanupErr != nil {
				cleanupErr = fmt.Errorf("%w: %w", ErrOwnershipInconclusive, cleanupErr)
			}
			restoreSubreaper(wasSubreaper)
			providerSubreaperMu.Unlock()
		})
		return cleanupErr
	}, nil
}

// adoptedProviderZombieReaper only collects exited children that were adopted
// after the provider started. It never signals live descendants; shutdown
// remains the only path that terminates the provider tree.
type adoptedProviderZombieReaper struct {
	hostPID     int
	providerPID int
	baseline    map[linuxProcessKey]struct{}
	stop        chan struct{}
	done        chan struct{}
	stopOnce    sync.Once
	warnOnce    sync.Once
}

func startAdoptedProviderZombieReaper(hostPID, providerPID int, baseline map[linuxProcessKey]struct{}) *adoptedProviderZombieReaper {
	r := &adoptedProviderZombieReaper{
		hostPID: hostPID, providerPID: providerPID, baseline: baseline,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	go r.run()
	return r
}

func (r *adoptedProviderZombieReaper) run() {
	ticker := time.NewTicker(adoptedChildReapInterval)
	defer ticker.Stop()
	defer close(r.done)
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			if err := reapExitedAdoptedProviderChildren(r.hostPID, r.providerPID, r.baseline); err != nil {
				r.warnOnce.Do(func() {
					slog.Warn("could not reap exited adopted Linux chat-provider children; will retry", "error", err)
				})
			}
		}
	}
}

func (r *adoptedProviderZombieReaper) stopAndWait() {
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.done
}

func reapExitedAdoptedProviderChildren(hostPID, providerPID int, baseline map[linuxProcessKey]struct{}) error {
	pids, err := directChildPIDs(hostPID)
	if err != nil {
		return fmt.Errorf("enumerate Linux chat-host children: %w", err)
	}
	var firstFailure error
	recordFailure := func(err error) {
		if firstFailure == nil {
			firstFailure = err
		}
	}
	for _, pid := range pids {
		if pid == providerPID {
			// exec.Cmd.Wait owns the provider leader's wait status.
			continue
		}
		ppid, processGroup, state, startTime, statErr := linuxProcessSnapshot(pid)
		if linuxProcEntryDisappeared(statErr) {
			continue
		}
		if statErr != nil {
			recordFailure(fmt.Errorf("inspect adopted Linux chat child %d: %w", pid, statErr))
			continue
		}
		if ppid != hostPID || processGroup != providerPID || state != 'Z' {
			// The provider has its own process group. Requiring that group keeps
			// runtime Waitid calls away from unrelated host children whose status is
			// owned by their exec.Cmd.Wait callers. Escaped provider descendants
			// remain covered by the existing teardown scan.
			continue
		}
		key := linuxProcessKey{pid: pid, startTime: startTime}
		if _, existedBeforeProvider := baseline[key]; existedBeforeProvider {
			continue
		}

		// Pin the exact process before waiting. waitid(P_PIDFD) cannot consume
		// the status of a new process if this numeric PID is reused.
		pidfd, openErr := unix.PidfdOpen(pid, 0)
		if errors.Is(openErr, unix.ESRCH) {
			continue
		}
		if openErr != nil {
			recordFailure(fmt.Errorf("open pidfd for adopted Linux chat child %d: %w", pid, openErr))
			continue
		}
		checkPPID, checkProcessGroup, checkState, checkStart, checkErr := linuxProcessSnapshot(pid)
		if linuxProcEntryDisappeared(checkErr) {
			_ = unix.Close(pidfd)
			continue
		}
		if checkErr != nil {
			_ = unix.Close(pidfd)
			recordFailure(fmt.Errorf("recheck adopted Linux chat child %d: %w", pid, checkErr))
			continue
		}
		if checkPPID != hostPID || checkProcessGroup != providerPID || checkState != 'Z' || checkStart != startTime {
			_ = unix.Close(pidfd)
			continue
		}
		if _, existedBeforeProvider := baseline[linuxProcessKey{pid: pid, startTime: checkStart}]; existedBeforeProvider {
			_ = unix.Close(pidfd)
			continue
		}

		var info unix.Siginfo
		for {
			err = unix.Waitid(unix.P_PIDFD, pidfd, &info, unix.WEXITED|unix.WNOHANG, nil)
			if !errors.Is(err, unix.EINTR) {
				break
			}
		}
		if errors.Is(err, unix.ECHILD) {
			// Another registered waiter may have completed between inspection and
			// this call. Treat it as done only if the pinned process is gone.
			signalErr := signalAdoptedProviderChild(pidfd, 0)
			_ = unix.Close(pidfd)
			if errors.Is(signalErr, unix.ESRCH) {
				continue
			}
			recordFailure(fmt.Errorf("adopted Linux chat child %d has no wait status", pid))
			continue
		}
		if err == nil {
			signalErr := signalAdoptedProviderChild(pidfd, 0)
			_ = unix.Close(pidfd)
			if errors.Is(signalErr, unix.ESRCH) {
				continue
			}
			if signalErr != nil {
				recordFailure(fmt.Errorf("verify adopted Linux chat child %d after wait: %w", pid, signalErr))
			} else {
				recordFailure(fmt.Errorf("adopted Linux chat child %d remains after wait", pid))
			}
			continue
		}
		_ = unix.Close(pidfd)
		recordFailure(fmt.Errorf("wait for adopted Linux chat child %d: %w", pid, err))
	}
	return firstFailure
}

func getChildSubreaper() (int, error) {
	var value int32
	// #nosec G103 -- PR_GET_CHILD_SUBREAPER requires an output pointer in arg2; the syscall is synchronous and value stays live through it.
	_, _, errno := unix.Syscall6(unix.SYS_PRCTL, uintptr(unix.PR_GET_CHILD_SUBREAPER), uintptr(unsafe.Pointer(&value)), 0, 0, 0, 0)
	runtime.KeepAlive(&value)
	if errno != 0 {
		return 0, errno
	}
	return int(value), nil
}

func restoreSubreaper(wasSubreaper int) {
	if wasSubreaper == 0 {
		_ = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0)
	}
}

func terminateAdoptedProviderProcesses(hostPID, providerPID int, baseline map[linuxProcessKey]struct{}, grace time.Duration) error {
	tracked := make(map[int]*adoptedProviderProcess)
	defer func() {
		for _, child := range tracked {
			_ = unix.Close(child.pidfd)
		}
	}()
	for {
		pids, err := directChildPIDs(hostPID)
		if err != nil {
			return fmt.Errorf("enumerate Linux chat-host children: %w", err)
		}
		for _, pid := range pids {
			if pid == providerPID || tracked[pid] != nil {
				continue
			}
			ppid, startTime, statErr := linuxProcessStat(pid)
			if linuxProcEntryDisappeared(statErr) {
				continue
			}
			if statErr != nil {
				return fmt.Errorf("inspect adopted Linux chat child %d: %w", pid, statErr)
			}
			if ppid != hostPID {
				// The children file can briefly outlive a child that exited and had
				// its PID reused. Never signal an entry that is no longer ours.
				continue
			}
			key := linuxProcessKey{pid: pid, startTime: startTime}
			if _, existedBeforeProvider := baseline[key]; existedBeforeProvider {
				continue
			}
			pidfd, err := unix.PidfdOpen(pid, 0)
			if errors.Is(err, unix.ESRCH) {
				continue
			}
			if err != nil {
				return fmt.Errorf("open pidfd for adopted Linux chat child %d: %w", pid, err)
			}
			// Recheck through the pinned pid before signaling. PidfdSendSignal
			// cannot be redirected to an unrelated process by PID reuse.
			checkPPID, checkStart, checkErr := linuxProcessStat(pid)
			if linuxProcEntryDisappeared(checkErr) {
				_ = unix.Close(pidfd)
				continue
			}
			if checkErr != nil {
				_ = unix.Close(pidfd)
				return fmt.Errorf("recheck adopted Linux chat child %d: %w", pid, checkErr)
			}
			if checkPPID != hostPID || checkStart != startTime {
				_ = unix.Close(pidfd)
				continue
			}
			child := &adoptedProviderProcess{pidfd: pidfd, termAt: time.Now()}
			if err := signalAdoptedProviderChild(pidfd, unix.SIGTERM); err != nil && !errors.Is(err, unix.ESRCH) {
				_ = unix.Close(pidfd)
				return fmt.Errorf("terminate adopted Linux chat child %d: %w", pid, err)
			}
			tracked[pid] = child
		}

		for pid, child := range tracked {
			var status unix.WaitStatus
			var waited int
			var err error
			for {
				waited, err = unix.Wait4(pid, &status, unix.WNOHANG, nil)
				if !errors.Is(err, unix.EINTR) {
					break
				}
			}
			if errors.Is(err, unix.ECHILD) {
				// A pidfd pinned to an exited process is also safe evidence; this
				// can occur if another host-owned waiter reaped it first.
				if err := signalAdoptedProviderChild(child.pidfd, 0); errors.Is(err, unix.ESRCH) {
					_ = unix.Close(child.pidfd)
					delete(tracked, pid)
					continue
				} else if err != nil {
					_ = unix.Close(child.pidfd)
					return fmt.Errorf("verify adopted Linux chat child %d after wait: %w", pid, err)
				}
			} else if err != nil {
				_ = unix.Close(child.pidfd)
				return fmt.Errorf("wait for adopted Linux chat child %d: %w", pid, err)
			} else if waited == pid {
				_ = unix.Close(child.pidfd)
				delete(tracked, pid)
				continue
			}

			now := time.Now()
			if child.killedAt.IsZero() && now.Sub(child.termAt) >= grace {
				if err := signalAdoptedProviderChild(child.pidfd, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
					_ = unix.Close(child.pidfd)
					return fmt.Errorf("kill adopted Linux chat child %d: %w", pid, err)
				}
				child.killedAt = now
			} else if !child.killedAt.IsZero() && now.Sub(child.killedAt) >= grace {
				_ = unix.Close(child.pidfd)
				return fmt.Errorf("adopted Linux chat child %d remains after SIGKILL", pid)
			}
		}

		if len(tracked) == 0 {
			// Recheck after reaping: an exited provider descendant may just have
			// orphaned another generation that is now adopted by this host.
			remaining, err := directChildPIDs(hostPID)
			if err != nil {
				return fmt.Errorf("verify Linux chat-host children after teardown: %w", err)
			}
			foundOwnedCandidate := false
			for _, pid := range remaining {
				if pid == providerPID {
					continue
				}
				ppid, startTime, statErr := linuxProcessStat(pid)
				if linuxProcEntryDisappeared(statErr) {
					continue
				}
				if statErr != nil {
					return fmt.Errorf("verify Linux chat child %d after teardown: %w", pid, statErr)
				}
				if ppid == hostPID {
					if _, wasPresent := baseline[linuxProcessKey{pid: pid, startTime: startTime}]; !wasPresent {
						foundOwnedCandidate = true
						break
					}
				}
			}
			if !foundOwnedCandidate {
				return nil
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func signalAdoptedProviderChild(pidfd int, signal unix.Signal) error {
	return unix.PidfdSendSignal(pidfd, signal, nil, 0)
}

func directChildIdentities(pid int) (map[linuxProcessKey]struct{}, error) {
	pids, err := directChildPIDs(pid)
	if err != nil {
		return nil, err
	}
	identities := make(map[linuxProcessKey]struct{}, len(pids))
	for _, childPID := range pids {
		ppid, start, err := linuxProcessStat(childPID)
		if linuxProcEntryDisappeared(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if ppid == pid {
			identities[linuxProcessKey{pid: childPID, startTime: start}] = struct{}{}
		}
	}
	return identities, nil
}

func directChildPIDs(pid int) ([]int, error) {
	tasks, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return nil, err
	}
	pids := make(map[int]struct{})
	for _, task := range tasks {
		if !task.IsDir() {
			continue
		}
		childrenPath := fmt.Sprintf("/proc/%d/task/%s/children", pid, task.Name())
		data, err := os.ReadFile(childrenPath)
		if linuxProcEntryDisappeared(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, field := range strings.Fields(string(data)) {
			childPID, err := strconv.Atoi(field)
			if err != nil || childPID <= 0 {
				return nil, fmt.Errorf("parse Linux child PID %q", field)
			}
			pids[childPID] = struct{}{}
		}
	}
	result := make([]int, 0, len(pids))
	for childPID := range pids {
		result = append(result, childPID)
	}
	return result, nil
}

func linuxProcessStat(pid int) (ppid int, startTime string, err error) {
	ppid, _, _, startTime, err = linuxProcessSnapshot(pid)
	return ppid, startTime, err
}

func linuxProcessState(pid int) (byte, error) {
	_, _, state, _, err := linuxProcessSnapshot(pid)
	return state, err
}

// linuxProcEntryDisappeared reports the expected races when a process or task
// vanishes after it was enumerated from procfs. Other errors remain actionable.
func linuxProcEntryDisappeared(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func linuxProcessSnapshot(pid int) (ppid, processGroup int, state byte, startTime string, err error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, 0, "", err
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return 0, 0, 0, "", errors.New("malformed Linux process stat record")
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) <= 19 || len(fields[0]) != 1 {
		return 0, 0, 0, "", errors.New("malformed Linux process stat fields")
	}
	parentPID, err := strconv.Atoi(fields[1])
	if err != nil || parentPID < 0 {
		return 0, 0, 0, "", fmt.Errorf("parse Linux process parent PID %q", fields[1])
	}
	processGroupID, err := strconv.Atoi(fields[2])
	if err != nil || processGroupID < 0 {
		return 0, 0, 0, "", fmt.Errorf("parse Linux process group ID %q", fields[2])
	}
	if _, err := strconv.ParseUint(fields[19], 10, 64); err != nil {
		return 0, 0, 0, "", fmt.Errorf("parse Linux process start time %q: %w", fields[19], err)
	}
	return parentPID, processGroupID, fields[0][0], fields[19], nil
}

func killProviderProcess(_ context.Context, cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return aoprocess.TerminateGroup(cmd.Process.Pid, providerStopGrace)
}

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
