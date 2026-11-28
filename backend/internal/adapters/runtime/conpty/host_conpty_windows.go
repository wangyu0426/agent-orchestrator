//go:build windows

package conpty

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"

	gopty "github.com/aymanbagabas/go-pty"
	"golang.org/x/sys/windows"
)

// conptyConn is the real ptyConn implementation backed by go-pty's ConPty
// (Windows ConPTY API). Only compiled on Windows.
type conptyConn struct {
	pty gopty.ConPty
	cmd *gopty.Cmd
	job windows.Handle

	doneOnce      sync.Once
	doneC         chan struct{}
	consoleMu     sync.RWMutex
	consoleClosed bool
	disposeOnce   sync.Once
	disposeErr    error
	closeMu       sync.Mutex
	exitCode      int
	exited        bool
	exitMu        sync.Mutex
}

const (
	windowsPTYJobTeardownTimeout = 5 * time.Second
	windowsPTYJobPollInterval    = 20 * time.Millisecond
)

type jobObjectBasicAccountingInformation struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaults           uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// newConPTY creates a ConPTY session running shellCmd in cwd with shellArgs.
// It starts the process and returns a ptyConn ready for use.
func newConPTY(cwd, shellCmd string, shellArgs []string, cols, rows uint16) (ptyConn, error) {
	// go-pty's New() returns a ConPty on Windows.
	p, err := gopty.New()
	if err != nil {
		return nil, fmt.Errorf("conpty: create pty: %w", err)
	}
	cp, ok := p.(gopty.ConPty)
	if !ok {
		_ = p.Close()
		return nil, fmt.Errorf("conpty: expected ConPty on windows, got %T", p)
	}

	if err := cp.Resize(int(cols), int(rows)); err != nil {
		_ = cp.Close()
		return nil, fmt.Errorf("conpty: initial resize: %w", err)
	}
	job, err := newWindowsPTYJob()
	if err != nil {
		_ = cp.Close()
		return nil, fmt.Errorf("conpty: create process job: %w", err)
	}

	cmd := cp.Command(shellCmd, shellArgs...)
	cmd.Dir = cwd
	// Inherit parent env so PATH, HOME, etc. are available.
	cmd.Env = os.Environ()
	// The child must not run before the job owns it. Otherwise it can create a
	// descendant in the interval between CreateProcess and job assignment.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}

	if err := cmd.Start(); err != nil {
		_ = windows.CloseHandle(job)
		_ = cp.Close()
		return nil, fmt.Errorf("conpty: start command: %w", err)
	}
	if err := assignSuspendedWindowsPTYProcess(job, cmd.Process.Pid); err != nil {
		cleanupErr := cleanupSuspendedWindowsPTYProcess(cmd, job)
		_ = cp.Close()
		return nil, errors.Join(fmt.Errorf("conpty: assign PTY process tree to job: %w", err), cleanupErr)
	}

	c := &conptyConn{
		pty:   cp,
		cmd:   cmd,
		job:   job,
		doneC: make(chan struct{}),
	}

	go c.wait()
	return c, nil
}

func (c *conptyConn) wait() {
	_ = c.cmd.Wait()
	code := 0
	if c.cmd.ProcessState != nil {
		code = c.cmd.ProcessState.ExitCode()
	}
	c.exitMu.Lock()
	c.exitCode = code
	c.exited = true
	c.exitMu.Unlock()
	c.doneOnce.Do(func() { close(c.doneC) })

	// Unlike Unix PTYs, ConPTY can keep its output pipe open after the child
	// exits. Close only the pseudoconsole handle here so buffered output can
	// still drain before Read returns EOF. The shared host then follows the
	// same exit path as macOS and Linux and broadcasts the completed status.
	c.closeConsole()
}

func (c *conptyConn) Read(b []byte) (int, error)  { return c.pty.Read(b) }
func (c *conptyConn) Write(b []byte) (int, error) { return c.pty.Write(b) }
func (c *conptyConn) Close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()

	var errs []error
	if c.job != 0 {
		if err := terminateAndWaitWindowsPTYJob(c.job, windowsPTYJobTeardownTimeout); err != nil {
			// Keep the job handle so a later Close can retry verification. Closing
			// it here would trigger KILL_ON_JOB_CLOSE but discard the only evidence
			// that every descendant has exited.
			errs = append(errs, err)
		} else if err := windows.CloseHandle(c.job); err != nil {
			// The process count was positively verified as zero. Retain the handle
			// to allow a retry to release it without losing that evidence.
			errs = append(errs, fmt.Errorf("close windows ConPTY process job: %w", err))
		} else {
			c.job = 0
		}
	}
	c.closeConsole()
	c.disposeOnce.Do(func() {
		c.disposeErr = errors.Join(
			c.pty.InputPipe().Close(),
			c.pty.OutputPipe().Close(),
		)
	})
	if c.disposeErr != nil {
		errs = append(errs, c.disposeErr)
	}
	return errors.Join(errs...)
}

func (c *conptyConn) closeConsole() {
	c.consoleMu.Lock()
	defer c.consoleMu.Unlock()
	if c.consoleClosed {
		return
	}
	windows.ClosePseudoConsole(windows.Handle(c.pty.Fd()))
	c.consoleClosed = true
}
func (c *conptyConn) Resize(cols, rows int) error {
	c.consoleMu.RLock()
	defer c.consoleMu.RUnlock()
	if c.consoleClosed {
		return fmt.Errorf("conpty: resize: %w", os.ErrClosed)
	}
	return c.pty.Resize(cols, rows)
}
func (c *conptyConn) Done() <-chan struct{} { return c.doneC }
func (c *conptyConn) PID() int {
	if c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}
func (c *conptyConn) ExitCode() (int, bool) {
	c.exitMu.Lock()
	defer c.exitMu.Unlock()
	return c.exitCode, c.exited
}

func newWindowsPTYJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)),
		uint32(unsafe.Sizeof(limits)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func assignSuspendedWindowsPTYProcess(job windows.Handle, pid int) error {
	if job == 0 || pid <= 0 {
		return errors.New("invalid PTY process job or pid")
	}
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("open suspended PTY process %d: %w", pid, err)
	}
	defer windows.CloseHandle(process)
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		return fmt.Errorf("assign suspended PTY process %d: %w", pid, err)
	}
	threadID, err := suspendedWindowsPTYPrimaryThreadID(uint32(pid))
	if err != nil {
		return fmt.Errorf("find suspended PTY process %d primary thread: %w", pid, err)
	}
	thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, threadID)
	if err != nil {
		return fmt.Errorf("open suspended PTY process %d primary thread: %w", pid, err)
	}
	defer windows.CloseHandle(thread)
	previous, err := windows.ResumeThread(thread)
	if err != nil {
		return fmt.Errorf("resume PTY process %d primary thread: %w", pid, err)
	}
	if previous != 1 {
		return fmt.Errorf("resume PTY process %d primary thread: unexpected suspend count %d", pid, previous)
	}
	return nil
}

func suspendedWindowsPTYPrimaryThreadID(pid uint32) (uint32, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	if err := windows.Thread32First(snapshot, &entry); err != nil {
		return 0, err
	}
	var primaryThreadID uint32
	for {
		if entry.OwnerProcessID == pid {
			if primaryThreadID != 0 {
				return 0, fmt.Errorf("suspended process %d has multiple threads", pid)
			}
			primaryThreadID = entry.ThreadID
		}
		if err := windows.Thread32Next(snapshot, &entry); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}
			return 0, err
		}
	}
	if primaryThreadID == 0 {
		return 0, fmt.Errorf("suspended process %d has no primary thread", pid)
	}
	return primaryThreadID, nil
}

func cleanupSuspendedWindowsPTYProcess(cmd *gopty.Cmd, job windows.Handle) error {
	var errs []error
	if job != 0 {
		// This succeeds when the process was assigned to the job, and is harmless
		// when setup failed before assignment.
		_ = windows.TerminateJobObject(job, 1)
	}
	if cmd != nil && cmd.Process != nil {
		killErr := cmd.Process.Kill()
		if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			errs = append(errs, fmt.Errorf("terminate suspended PTY process: %w", killErr))
		} else if cmd.ProcessState == nil {
			if waitErr := cmd.Wait(); waitErr != nil && cmd.ProcessState == nil {
				errs = append(errs, fmt.Errorf("wait for suspended PTY process: %w", waitErr))
			}
		}
	}
	if job != 0 {
		if err := windows.CloseHandle(job); err != nil {
			errs = append(errs, fmt.Errorf("close failed-start PTY process job: %w", err))
		}
	}
	return errors.Join(errs...)
}

func windowsPTYJobActiveProcessCount(job windows.Handle) (uint32, error) {
	if job == 0 {
		return 0, errors.New("windows ConPTY process job is unavailable")
	}
	var accounting jobObjectBasicAccountingInformation
	if err := windows.QueryInformationJobObject(
		job,
		windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&accounting)),
		uint32(unsafe.Sizeof(accounting)),
		nil,
	); err != nil {
		return 0, err
	}
	return accounting.ActiveProcesses, nil
}

func terminateAndWaitWindowsPTYJob(job windows.Handle, timeout time.Duration) error {
	active, err := windowsPTYJobActiveProcessCount(job)
	if err != nil {
		return fmt.Errorf("inspect windows ConPTY process job: %w", err)
	}
	if active == 0 {
		return nil
	}
	terminateErr := windows.TerminateJobObject(job, 1)
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(windowsPTYJobPollInterval)
	defer ticker.Stop()
	for {
		active, inspectErr := windowsPTYJobActiveProcessCount(job)
		if inspectErr != nil {
			return errors.Join(terminateErr, fmt.Errorf("verify windows ConPTY process job teardown: %w", inspectErr))
		}
		if active == 0 {
			return nil
		}
		select {
		case <-deadline.C:
			return errors.Join(terminateErr, fmt.Errorf("windows ConPTY process job still has %d active processes", active))
		case <-ticker.C:
		}
	}
}
