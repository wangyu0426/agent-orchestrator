//go:build darwin

package conpty

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// darwinPTYConn is a native macOS pseudoterminal owned by the detached host.
// The child starts in its own session/process group (creack/pty's StartWithSize
// does this), so teardown can reap the whole launched process tree rather than
// leaving dev servers or other descendants behind.
type darwinPTYConn struct {
	pty               *os.File
	cmd               *exec.Cmd
	processGroupToken uintptr
	processGroupErr   error

	closeOnce sync.Once
	doneC     chan struct{}
	exitMu    sync.Mutex
	exitCode  int
	exited    bool
}

const darwinPTYCloseGrace = 500 * time.Millisecond

func newConPTY(cwd, shellCmd string, shellArgs []string, cols, rows uint16) (ptyConn, error) {
	// shellCmd and shellArgs are the runtime launch argv assembled by AO's
	// trusted agent adapter, not input interpreted by a shell.
	//nolint:forbidigo // Interactive ConPTY children require direct process control.
	cmd := exec.Command(shellCmd, shellArgs...) // #nosec G702 -- intentional direct argv execution
	cmd.Dir = cwd
	cmd.Env = os.Environ()

	f, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: cols,
		Rows: rows,
	})
	if err != nil {
		return nil, fmt.Errorf("darwin pty: start command: %w", err)
	}

	c := &darwinPTYConn{pty: f, cmd: cmd, doneC: make(chan struct{})}
	if cmd.Process != nil {
		c.processGroupToken, c.processGroupErr = darwinProcessGroupToken(cmd.Process.Pid)
	}
	go c.wait()
	return c, nil
}

func (c *darwinPTYConn) wait() {
	err := c.cmd.Wait()
	code := 0
	if c.cmd.ProcessState != nil {
		code = c.cmd.ProcessState.ExitCode()
	} else if err != nil {
		code = -1
	}
	c.exitMu.Lock()
	c.exitCode = code
	c.exited = true
	c.exitMu.Unlock()
	close(c.doneC)
}

func (c *darwinPTYConn) Read(b []byte) (int, error)  { return c.pty.Read(b) }
func (c *darwinPTYConn) Write(b []byte) (int, error) { return c.pty.Write(b) }

func (c *darwinPTYConn) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 || cols > math.MaxUint16 || rows > math.MaxUint16 {
		return fmt.Errorf("darwin pty: invalid size %dx%d", cols, rows)
	}
	return pty.Setsize(c.pty, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
}

func (c *darwinPTYConn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		if c.cmd.Process == nil || c.processGroupToken == 0 {
			closeErr = errors.Join(errors.New("darwin PTY process-group identity is unavailable"), c.processGroupErr)
		} else {
			pgid := c.cmd.Process.Pid
			alive, err := darwinOwnedProcessGroupAlive(pgid, c.processGroupToken)
			if err != nil {
				closeErr = fmt.Errorf("inspect owned PTY process group %d: %w", pgid, err)
			} else if alive {
				// The PTY child is a session leader. Its kernel process-group token
				// distinguishes this group from an unrelated group that later reuses
				// the numeric pgid after the shell exits.
				_ = syscall.Kill(-pgid, syscall.SIGHUP)
				_ = syscall.Kill(-pgid, syscall.SIGTERM)
				if !waitForDarwinOwnedProcessGroupExit(pgid, c.processGroupToken, darwinPTYCloseGrace) {
					stillOwned, inspectErr := darwinOwnedProcessGroupAlive(pgid, c.processGroupToken)
					if inspectErr != nil {
						closeErr = errors.Join(closeErr, fmt.Errorf("recheck owned PTY process group %d: %w", pgid, inspectErr))
					} else if stillOwned {
						_ = syscall.Kill(-pgid, syscall.SIGKILL)
						_ = waitForDarwinOwnedProcessGroupExit(pgid, c.processGroupToken, darwinPTYCloseGrace)
					}
				}
				stillOwned, inspectErr := darwinOwnedProcessGroupAlive(pgid, c.processGroupToken)
				if inspectErr != nil {
					closeErr = errors.Join(closeErr, fmt.Errorf("confirm owned PTY process group %d teardown: %w", pgid, inspectErr))
				} else if stillOwned {
					closeErr = errors.Join(closeErr, fmt.Errorf("owned PTY process group %d remains after teardown", pgid))
				}
			}
		}
		closeErr = errors.Join(closeErr, c.pty.Close())
	})
	return closeErr
}

func darwinProcessGroupToken(pid int) (uintptr, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	if int(info.Proc.P_pid) != pid || int(info.Eproc.Pgid) != pid || info.Proc.P_pgrp == 0 {
		return 0, fmt.Errorf("process %d is not the expected PTY session leader", pid)
	}
	return info.Proc.P_pgrp, nil
}

func darwinOwnedProcessGroupAlive(pgid int, token uintptr) (bool, error) {
	if pgid <= 0 || token == 0 {
		return false, errors.New("invalid PTY process-group identity")
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return false, err
	}
	for _, info := range procs {
		if int(info.Eproc.Pgid) == pgid && info.Proc.P_pgrp == token {
			return true, nil
		}
	}
	return false, nil
}

func waitForDarwinOwnedProcessGroupExit(pgid int, token uintptr, timeout time.Duration) bool {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		alive, err := darwinOwnedProcessGroupAlive(pgid, token)
		if err != nil || !alive {
			return err == nil
		}
		select {
		case <-deadline.C:
			alive, err := darwinOwnedProcessGroupAlive(pgid, token)
			return err == nil && !alive
		case <-ticker.C:
		}
	}
}

func waitForDarwinProcessGroupExit(pgid int, timeout time.Duration) bool {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !darwinProcessGroupAlive(pgid) {
			return true
		}
		select {
		case <-deadline.C:
			return !darwinProcessGroupAlive(pgid)
		case <-ticker.C:
		}
	}
}

func darwinProcessGroupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (c *darwinPTYConn) Done() <-chan struct{} { return c.doneC }

func (c *darwinPTYConn) PID() int {
	if c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

func (c *darwinPTYConn) ExitCode() (int, bool) {
	c.exitMu.Lock()
	defer c.exitMu.Unlock()
	return c.exitCode, c.exited
}
