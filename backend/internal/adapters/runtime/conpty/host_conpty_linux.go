//go:build linux

package conpty

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// linuxPTYConn is a native Linux pseudoterminal owned by the detached host.
// The child starts in its own session/process group (creack/pty's StartWithSize
// sets Setsid: true), so teardown can reap the whole launched process tree
// and session rather than leaving background jobs or altered process groups behind.
type linuxPTYConn struct {
	pty *os.File
	cmd *exec.Cmd

	closeOnce sync.Once
	doneC     chan struct{}
	exitMu    sync.Mutex
	exitCode  int
	exited    bool

	leaderPID       int
	leaderStartTime uint64
}

const linuxPTYCloseGrace = 250 * time.Millisecond

var linuxPTYHostSubreaper atomic.Bool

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
		return nil, fmt.Errorf("linux pty: start command: %w", err)
	}

	leaderPID := 0
	var leaderStartTime uint64
	if cmd.Process != nil {
		leaderPID = cmd.Process.Pid
		if info, err := readLinuxProcInfo(leaderPID); err == nil {
			leaderStartTime = info.startTime
		}
	}

	c := &linuxPTYConn{
		pty:             f,
		cmd:             cmd,
		doneC:           make(chan struct{}),
		leaderPID:       leaderPID,
		leaderStartTime: leaderStartTime,
	}
	go c.wait()
	return c, nil
}

// preparePTYHostProcess makes the dedicated pty-host a child subreaper. When
// the shell's descendants call setsid and their immediate parents exit, Linux
// reparents them here instead of PID 1, so teardown can still identify and
// verify every live descendant for this single-session host.
func preparePTYHostProcess() error {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("enable child subreaper: %w", err)
	}
	linuxPTYHostSubreaper.Store(true)
	return nil
}

func (c *linuxPTYConn) wait() {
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

func (c *linuxPTYConn) Read(b []byte) (int, error)  { return c.pty.Read(b) }
func (c *linuxPTYConn) Write(b []byte) (int, error) { return c.pty.Write(b) }

func (c *linuxPTYConn) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 || cols > math.MaxUint16 || rows > math.MaxUint16 {
		return fmt.Errorf("linux pty: invalid size %dx%d", cols, rows)
	}
	return pty.Setsize(c.pty, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
}

func (c *linuxPTYConn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		var teardownErr error
		if c.leaderPID > 0 && c.leaderStartTime > 0 {
			// Phase 1: Discover session members and ask them to exit. SIGHUP
			// first, as a closing terminal would: an interactive shell ignores
			// SIGTERM, so without it every close waited out the grace.
			procs, _ := linuxFindSessionProcessesChecked(c.leaderPID, c.leaderStartTime)
			if len(procs) > 0 {
				signalValidatedSessionProcs(procs, syscall.SIGHUP)
				signalValidatedSessionProcs(procs, syscall.SIGTERM)
				_ = waitForProcIdentitiesExit(procs, linuxPTYCloseGrace)
			}

			// Phase 2: Unconditionally rediscover validated session members.
			// This catches:
			// (a) Processes that ignored or were slow to handle SIGTERM.
			// (b) Late children spawned by a SIGTERM trap/exit handler before the parent exited.
			// A bounded loop ensures repeated sweeps with SIGKILL until the session is empty.
			for attempt := 0; attempt < 3; attempt++ {
				remaining, scanErr := linuxFindSessionProcessesChecked(c.leaderPID, c.leaderStartTime)
				if scanErr != nil {
					teardownErr = errors.Join(teardownErr, fmt.Errorf("inspect PTY session %d during teardown: %w", c.leaderPID, scanErr))
					break
				}
				if len(remaining) == 0 {
					break
				}
				signalValidatedSessionProcs(remaining, syscall.SIGKILL)
				_ = waitForProcIdentitiesExit(remaining, linuxPTYCloseGrace)
			}
			remaining, scanErr := linuxFindSessionProcessesChecked(c.leaderPID, c.leaderStartTime)
			if scanErr != nil {
				teardownErr = errors.Join(teardownErr, fmt.Errorf("confirm PTY session %d teardown: %w", c.leaderPID, scanErr))
			} else if len(remaining) > 0 {
				teardownErr = errors.Join(teardownErr, fmt.Errorf("PTY session %d still has %d process(es) after teardown", c.leaderPID, len(remaining)))
			}
		} else {
			teardownErr = errors.New("PTY leader identity is unavailable; process tree teardown is unconfirmed")
		}
		if c.pty != nil {
			closeErr = c.pty.Close()
		}
		closeErr = errors.Join(teardownErr, closeErr)
	})
	return closeErr
}

type linuxProcInfo struct {
	pid       int
	ppid      int
	pgrp      int
	sid       int
	startTime uint64
	zombie    bool
}

func readLinuxProcInfo(pid int) (linuxProcInfo, error) {
	if pid <= 0 {
		return linuxProcInfo{}, errors.New("invalid pid")
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return linuxProcInfo{}, err
	}
	// /proc/[pid]/stat format: pid (comm) state ppid pgrp session ...
	// The comm field is enclosed in parentheses and may contain spaces or ')'.
	closeIdx := bytes.LastIndexByte(data, ')')
	if closeIdx == -1 || closeIdx+2 >= len(data) {
		return linuxProcInfo{}, errors.New("malformed /proc stat")
	}
	fields := strings.Fields(string(data[closeIdx+2:]))
	if len(fields) < 20 {
		return linuxProcInfo{}, errors.New("truncated /proc stat")
	}
	state := fields[0]
	ppid, err1 := strconv.Atoi(fields[1])
	pgrp, err2 := strconv.Atoi(fields[2])
	sid, err3 := strconv.Atoi(fields[3])
	startTime, err4 := strconv.ParseUint(fields[19], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return linuxProcInfo{}, errors.New("invalid /proc stat numeric fields")
	}
	return linuxProcInfo{
		pid:       pid,
		ppid:      ppid,
		pgrp:      pgrp,
		sid:       sid,
		startTime: startTime,
		zombie:    state == "Z",
	}, nil
}

func linuxFindSessionProcesses(sid int, leaderStartTime uint64) []linuxProcInfo {
	procs, _ := linuxFindSessionProcessesChecked(sid, leaderStartTime)
	return procs
}

// linuxFindSessionProcessesChecked returns an error when the process table
// could not be inspected completely. Teardown may signal the identities it did
// observe, but it may acknowledge completion only after a complete empty scan.
func linuxFindSessionProcessesChecked(sid int, leaderStartTime uint64) ([]linuxProcInfo, error) {
	if sid <= 0 || leaderStartTime == 0 {
		return nil, errors.New("invalid PTY session identity")
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	selfPID := os.Getpid()
	isSubreaper := linuxPTYHostSubreaper.Load()
	procMap := make(map[int]linuxProcInfo)
	var allProcs []linuxProcInfo
	var scanErr error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		info, err := readLinuxProcInfo(pid)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			scanErr = errors.Join(scanErr, fmt.Errorf("read process %d: %w", pid, err))
			continue
		}
		procMap[pid] = info
		allProcs = append(allProcs, info)
	}

	// Validate the session leader identity if a process with PID sid is currently in /proc.
	if leaderProc, ok := procMap[sid]; ok {
		// If PID sid is occupied by a process with a different start time than our recorded
		// leader start time, the PID has been recycled for an unrelated process or session.
		if leaderProc.startTime != leaderStartTime {
			return nil, fmt.Errorf("PTY session leader pid %d has a different start identity", sid)
		}
	}

	inSession := make(map[int]bool)
	for _, p := range allProcs {
		if p.sid == sid {
			if p.startTime >= leaderStartTime {
				inSession[p.pid] = true
			}
		}
		// The pty-host runs one PTY launch and is its child subreaper. Any
		// descendant that escaped the original SID and was reparented after an
		// ancestor exited is therefore a direct child of this host. The start
		// time fence excludes processes that predate this PTY generation.
		if isSubreaper && p.pid != sid && p.ppid == selfPID && p.startTime >= leaderStartTime {
			inSession[p.pid] = true
		}
	}

	for {
		added := false
		for _, p := range allProcs {
			if !inSession[p.pid] && inSession[p.ppid] {
				if p.startTime >= leaderStartTime {
					inSession[p.pid] = true
					added = true
				}
			}
		}
		if !added {
			break
		}
	}

	var sessionProcs []linuxProcInfo
	for _, p := range allProcs {
		if inSession[p.pid] && !p.zombie {
			sessionProcs = append(sessionProcs, p)
		}
	}
	return sessionProcs, scanErr
}

// processAliveWithIdentity verifies that the process at pid is currently alive,
// is not a zombie, and has the exact expected startTime.
func processAliveWithIdentity(pid int, expectedStartTime uint64) bool {
	if pid <= 0 || expectedStartTime == 0 {
		return false
	}
	info, err := readLinuxProcInfo(pid)
	if err != nil || info.zombie {
		return false
	}
	return info.startTime == expectedStartTime
}

// signalProcessIfIdentityMatches verifies the process's current startTime immediately
// before dispatching the signal to prevent killing a recycled PID (TOCTOU guard).
func signalProcessIfIdentityMatches(pid int, expectedStartTime uint64, sig syscall.Signal) bool {
	if !processAliveWithIdentity(pid, expectedStartTime) {
		return false
	}
	_ = syscall.Kill(pid, sig)
	return true
}

// signalProcessGroupIfIdentityMatches verifies the group leader's current startTime
// immediately before dispatching the signal to the process group.
func signalProcessGroupIfIdentityMatches(pgid int, expectedStartTime uint64, sig syscall.Signal) bool {
	if !processAliveWithIdentity(pgid, expectedStartTime) {
		return false
	}
	_ = syscall.Kill(-pgid, sig)
	return true
}

func signalValidatedSessionProcs(procs []linuxProcInfo, sig syscall.Signal) {
	validPIDs := make(map[int]uint64, len(procs))
	for _, p := range procs {
		validPIDs[p.pid] = p.startTime
	}

	// 1. Signal each individual process directly with pre-signal start-time validation
	for _, p := range procs {
		signalProcessIfIdentityMatches(p.pid, p.startTime, sig)
	}

	// 2. Only signal process groups whose group leader identity is verified right now
	signaledPGRPs := make(map[int]bool)
	for _, p := range procs {
		if p.pgrp > 1 && !signaledPGRPs[p.pgrp] {
			if leaderStartTime, ok := validPIDs[p.pgrp]; ok {
				signaledPGRPs[p.pgrp] = true
				signalProcessGroupIfIdentityMatches(p.pgrp, leaderStartTime, sig)
			}
		}
	}
}

func waitForProcIdentitiesExit(procs []linuxProcInfo, timeout time.Duration) bool {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		alive := false
		for _, p := range procs {
			if processAliveWithIdentity(p.pid, p.startTime) {
				alive = true
				break
			}
		}
		if !alive {
			return true
		}
		select {
		case <-deadline.C:
			for _, p := range procs {
				if processAliveWithIdentity(p.pid, p.startTime) {
					return false
				}
			}
			return true
		case <-ticker.C:
		}
	}
}

func linuxSessionAlive(sid int, leaderStartTime uint64) bool {
	if sid <= 0 || leaderStartTime == 0 {
		return false
	}
	procs := linuxFindSessionProcesses(sid, leaderStartTime)
	return len(procs) > 0
}

func (c *linuxPTYConn) Done() <-chan struct{} { return c.doneC }

func (c *linuxPTYConn) PID() int {
	return c.leaderPID
}

func (c *linuxPTYConn) ExitCode() (int, bool) {
	c.exitMu.Lock()
	defer c.exitMu.Unlock()
	return c.exitCode, c.exited
}
