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

	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// darwinPTYConn is a native macOS pseudoterminal owned by the detached host.
// The child starts in its own session/process group (creack/pty's StartWithSize
// does this). Teardown also tracks descendant identities before their ancestry
// can be lost to setsid or an exiting parent.
type darwinPTYConn struct {
	pty             *os.File
	cmd             *exec.Cmd
	processGroup    darwinPTYGroupIdentity
	processGroupErr error
	processTree     *darwinPTYProcessTree

	closeMu       sync.Mutex
	closeComplete bool
	ptyClosed     bool
	ptyCloseErr   error
	doneC         chan struct{}
	exitMu        sync.Mutex
	exitCode      int
	exited        bool
}

const (
	darwinPTYCloseGrace       = 500 * time.Millisecond
	darwinPTYTreePollInterval = 50 * time.Millisecond
	darwinPTYTreeKillAttempts = 3
)

type darwinPTYProcessKey struct {
	pid       int
	startTime string
}

type darwinPTYGroupIdentity struct {
	pgid   int
	leader processidentity.Identity
}

type darwinPTYProcessTree struct {
	rootPID      int
	rootIdentity processidentity.Identity

	observeMu      sync.Mutex
	mu             sync.Mutex
	descendants    map[darwinPTYProcessKey]processidentity.Identity
	observationErr error
	stopping       bool
	stopOnce       sync.Once
	stop           chan struct{}
	done           chan struct{}
}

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
		// Capture the group identity before doing the process-tree snapshot. A
		// short-lived command can exit or launch job-control children while that
		// snapshot is being collected.
		c.processGroup, c.processGroupErr = darwinProcessGroupIdentity(cmd.Process.Pid)
		c.processTree = newDarwinPTYProcessTree(cmd.Process.Pid, c.processGroup.leader)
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
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closeComplete {
		return nil
	}

	var closeErr error
	if c.processTree != nil {
		closeErr = c.teardownDarwinPTYProcessTree()
	} else {
		closeErr = errors.New("darwin PTY process tree identity is unavailable")
	}
	if !c.ptyClosed {
		c.ptyCloseErr = c.pty.Close()
		c.ptyClosed = true
	}
	closeErr = errors.Join(closeErr, c.ptyCloseErr)
	if closeErr == nil {
		c.closeComplete = true
	}
	return closeErr
}

func (c *darwinPTYConn) teardownDarwinPTYProcessTree() error {
	tree := c.processTree
	group := c.processGroup
	pgid := group.pgid
	var errs []error
	if !group.valid() {
		errs = append(errs, errors.Join(errors.New("darwin PTY process-group identity is unavailable"), c.processGroupErr))
	}
	tree.beginTeardown()
	if group.valid() {
		if alive, err := tree.ownedProcessGroupAlive(group); err == nil && alive {
			// The launch leader's boot/start identity or a tracked descendant
			// proves that this numeric PGID still belongs to this PTY generation.
			_ = syscall.Kill(-pgid, syscall.SIGHUP)
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
		}
	}
	_ = tree.signalLiveDescendants(syscall.SIGHUP)
	_ = tree.signalLiveDescendants(syscall.SIGTERM)

	deadline := time.Now().Add(darwinPTYCloseGrace)
	for time.Now().Before(deadline) {
		if err := tree.observe(); err != nil {
			tree.recordObservationError(err)
		}
		groupAlive, groupErr := tree.ownedProcessGroupAlive(group)
		live, liveErr := tree.liveDescendants()
		if groupErr == nil && !groupAlive && liveErr == nil && len(live) == 0 {
			break
		}
		time.Sleep(darwinPTYTreePollInterval)
	}

	for attempt := 0; attempt < darwinPTYTreeKillAttempts; attempt++ {
		if err := tree.observe(); err != nil {
			tree.recordObservationError(err)
		}
		groupAlive := false
		var groupErr error
		if group.valid() {
			groupAlive, groupErr = tree.ownedProcessGroupAlive(group)
			if groupErr == nil && groupAlive {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		}
		live, liveErr := tree.liveDescendants()
		if liveErr == nil && len(live) == 0 && groupErr == nil && !groupAlive {
			break
		} else {
			_ = tree.signalProcesses(live, syscall.SIGKILL)
		}
		if group.valid() {
			_ = waitForDarwinOwnedProcessGroupExit(tree, group, darwinPTYCloseGrace)
		}
		tree.waitForDescendantsExit(live, darwinPTYCloseGrace)
	}

	if err := tree.observe(); err != nil {
		tree.recordObservationError(err)
	}
	var groupAlive bool
	if group.valid() {
		stillOwned, err := tree.ownedProcessGroupAlive(group)
		if err != nil {
			errs = append(errs, fmt.Errorf("confirm owned PTY process group %d teardown: %w", pgid, err))
		} else if stillOwned {
			errs = append(errs, fmt.Errorf("owned PTY process group %d remains after teardown", pgid))
		}
		groupAlive = stillOwned
	}
	live, liveErr := tree.liveDescendants()
	if liveErr != nil {
		errs = append(errs, fmt.Errorf("confirm owned PTY descendant identities: %w", liveErr))
	} else {
		for _, descendant := range live {
			errs = append(errs, fmt.Errorf("owned PTY descendant pid %d (started %s) remains after teardown", descendant.pid, descendant.startTime))
		}
	}
	if observationErr := tree.observationError(); observationErr != nil {
		errs = append(errs, observationErr)
	}
	if len(errs) == 0 && !groupAlive && len(live) == 0 {
		if err := tree.stopAndVerify(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func newDarwinPTYProcessTree(rootPID int, rootIdentity processidentity.Identity) *darwinPTYProcessTree {
	tree := &darwinPTYProcessTree{
		rootPID:     rootPID,
		descendants: make(map[darwinPTYProcessKey]processidentity.Identity),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
	if rootIdentity.Empty() {
		identity, err := processidentity.Capture(rootPID)
		if err != nil {
			tree.recordObservationError(fmt.Errorf("capture Darwin PTY leader identity: %w", err))
		} else {
			rootIdentity = identity
		}
	}
	if !rootIdentity.Empty() {
		tree.rootIdentity = rootIdentity
		if err := tree.observe(); err != nil {
			tree.recordObservationError(fmt.Errorf("capture initial Darwin PTY process tree: %w", err))
		}
	}
	go tree.monitor()
	return tree
}

func (tree *darwinPTYProcessTree) monitor() {
	defer close(tree.done)
	ticker := time.NewTicker(darwinPTYTreePollInterval)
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

func (tree *darwinPTYProcessTree) observe() error {
	tree.observeMu.Lock()
	defer tree.observeMu.Unlock()
	return tree.observeLocked(false)
}

func (tree *darwinPTYProcessTree) observeLocked(requireRoot bool) error {
	if tree.rootIdentity.Empty() {
		return errors.New("PTY leader identity is unavailable")
	}
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return fmt.Errorf("enumerate Darwin process table: %w", err)
	}
	return tree.observeProcessSnapshot(processes, requireRoot)
}

// beginTeardown serializes the final preflight snapshot with the background
// monitor. If the root has already disappeared, a detached child may have been
// reparented between samples and the adapter cannot positively release this
// generation. Mark teardown as started before scanning so subsequent root exit
// is part of this controlled cleanup, while the preflight itself still requires
// an exact root identity.
func (tree *darwinPTYProcessTree) beginTeardown() {
	tree.observeMu.Lock()
	defer tree.observeMu.Unlock()
	tree.mu.Lock()
	tree.stopping = true
	tree.mu.Unlock()
	if err := tree.observeLocked(true); err != nil {
		tree.recordObservationError(err)
	}
}

func (tree *darwinPTYProcessTree) observeProcessSnapshot(processes []unix.KinfoProc, requireRoot bool) error {
	children := make(map[int][]int, len(processes))
	byPID := make(map[int]*unix.KinfoProc, len(processes))
	for i := range processes {
		process := &processes[i]
		pid := int(process.Proc.P_pid)
		if pid <= 0 {
			continue
		}
		byPID[pid] = process
		if parentPID := int(process.Eproc.Ppid); parentPID > 0 {
			children[parentPID] = append(children[parentPID], pid)
		}
	}
	root, ok := byPID[tree.rootPID]
	if !ok || darwinPTYProcessStartTime(root) != tree.rootIdentity.StartTime {
		// Before teardown begins, a child may have forked and detached between
		// process-table snapshots. Once reparented, it cannot be recovered from
		// ancestry, regardless of whether another descendant was observed.
		tree.mu.Lock()
		stopping := tree.stopping
		tree.mu.Unlock()
		if requireRoot || !stopping {
			return errors.New("PTY leader exited before teardown preflight; escaped descendants may still be running")
		}
		return nil
	}

	queue := []int{tree.rootPID}
	seen := map[int]struct{}{tree.rootPID: {}}
	observed := make(map[darwinPTYProcessKey]processidentity.Identity)
	for len(queue) > 0 {
		parentPID := queue[0]
		queue = queue[1:]
		for _, childPID := range children[parentPID] {
			if _, alreadySeen := seen[childPID]; alreadySeen {
				continue
			}
			seen[childPID] = struct{}{}
			queue = append(queue, childPID)
			child := byPID[childPID]
			startTime := darwinPTYProcessStartTime(child)
			if startTime == "" {
				return fmt.Errorf("Darwin PTY descendant %d has no kernel start time", childPID)
			}
			key := darwinPTYProcessKey{pid: childPID, startTime: startTime}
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

func darwinPTYProcessStartTime(process *unix.KinfoProc) string {
	if process == nil || process.Proc.P_starttime.Sec <= 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d", process.Proc.P_starttime.Sec, process.Proc.P_starttime.Usec)
}

func (tree *darwinPTYProcessTree) recordObservationError(err error) {
	tree.mu.Lock()
	defer tree.mu.Unlock()
	if tree.observationErr == nil {
		tree.observationErr = err
	}
}

func (tree *darwinPTYProcessTree) observationError() error {
	tree.mu.Lock()
	defer tree.mu.Unlock()
	return tree.observationErr
}

func (tree *darwinPTYProcessTree) trackedDescendants() map[darwinPTYProcessKey]processidentity.Identity {
	tree.mu.Lock()
	defer tree.mu.Unlock()
	tracked := make(map[darwinPTYProcessKey]processidentity.Identity, len(tree.descendants))
	for key, identity := range tree.descendants {
		tracked[key] = identity
	}
	return tracked
}

func (tree *darwinPTYProcessTree) liveDescendants() ([]darwinPTYProcessKey, error) {
	tracked := tree.trackedDescendants()
	evidence, err := tree.descendantEvidence(tracked)
	if err != nil {
		return nil, err
	}
	var live []darwinPTYProcessKey
	var errs []error
	for key := range tracked {
		switch evidence := evidence[key]; evidence {
		case processidentity.Missing, processidentity.PIDReused, processidentity.PreviousBoot:
			// These identities are confirmed absent or belong to another generation.
		case processidentity.Exact:
			live = append(live, key)
		default:
			errs = append(errs, fmt.Errorf("PTY descendant pid %d (started %s) has %s identity evidence", key.pid, key.startTime, evidence))
		}
	}
	return live, errors.Join(errs...)
}

// descendantEvidence compares every saved identity against one successful
// kern.proc.all snapshot. Darwin's per-PID sysctl can report errors other than
// ESRCH for a process that exited between enumeration and inspection. A full
// process-table snapshot gives us positive absence evidence without weakening
// unknown/error handling when enumeration itself is unavailable.
func (tree *darwinPTYProcessTree) descendantEvidence(tracked map[darwinPTYProcessKey]processidentity.Identity) (map[darwinPTYProcessKey]processidentity.Evidence, error) {
	if len(tracked) == 0 {
		return map[darwinPTYProcessKey]processidentity.Evidence{}, nil
	}
	hostIdentity, err := processidentity.Capture(os.Getpid())
	if err != nil {
		return nil, fmt.Errorf("capture current Darwin host identity: %w", err)
	}
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("enumerate Darwin process table for PTY descendants: %w", err)
	}
	currentByPID := make(map[int]string, len(processes))
	for i := range processes {
		process := &processes[i]
		pid := int(process.Proc.P_pid)
		if pid > 0 {
			currentByPID[pid] = darwinPTYProcessStartTime(process)
		}
	}

	evidenceByKey := make(map[darwinPTYProcessKey]processidentity.Evidence, len(tracked))
	for key, identity := range tracked {
		switch {
		case identity.Empty():
			evidenceByKey[key] = processidentity.Unknown
		case identity.BootID != hostIdentity.BootID:
			evidenceByKey[key] = processidentity.PreviousBoot
		default:
			startTime, found := currentByPID[key.pid]
			switch {
			case !found:
				evidenceByKey[key] = processidentity.Missing
			case startTime == "":
				evidenceByKey[key] = processidentity.Unknown
			case startTime != key.startTime:
				evidenceByKey[key] = processidentity.PIDReused
			default:
				evidenceByKey[key] = processidentity.Exact
			}
		}
	}
	return evidenceByKey, nil
}

func (tree *darwinPTYProcessTree) signalProcesses(processes []darwinPTYProcessKey, signal syscall.Signal) error {
	tracked := tree.trackedDescendants()
	evidence, err := tree.descendantEvidence(tracked)
	if err != nil {
		return err
	}
	var errs []error
	for _, process := range processes {
		if _, ok := tracked[process]; !ok || evidence[process] != processidentity.Exact {
			continue
		}
		if err := syscall.Kill(process.pid, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
			errs = append(errs, fmt.Errorf("signal PTY descendant %d: %w", process.pid, err))
		}
	}
	return errors.Join(errs...)
}

func (tree *darwinPTYProcessTree) signalLiveDescendants(signal syscall.Signal) error {
	live, err := tree.liveDescendants()
	return errors.Join(err, tree.signalProcesses(live, signal))
}

func (tree *darwinPTYProcessTree) waitForDescendantsExit(processes []darwinPTYProcessKey, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(darwinPTYTreePollInterval)
	defer ticker.Stop()
	for {
		tracked := tree.trackedDescendants()
		evidence, err := tree.descendantEvidence(tracked)
		if err != nil {
			return
		}
		live := false
		for _, process := range processes {
			if _, ok := tracked[process]; ok && evidence[process] == processidentity.Exact {
				live = true
				break
			}
		}
		if !live || time.Now().After(deadline) {
			return
		}
		select {
		case <-ticker.C:
		case <-time.After(time.Until(deadline)):
			return
		}
	}
}

func (tree *darwinPTYProcessTree) stopAndVerify() error {
	tree.stopOnce.Do(func() { close(tree.stop) })
	<-tree.done
	if err := tree.observe(); err != nil {
		tree.recordObservationError(err)
	}
	tracked := tree.trackedDescendants()
	evidence, evidenceErr := tree.descendantEvidence(tracked)
	tree.mu.Lock()
	observationErr := tree.observationErr
	tree.mu.Unlock()
	var errs []error
	if evidenceErr != nil {
		errs = append(errs, evidenceErr)
	}
	if observationErr != nil {
		errs = append(errs, observationErr)
	}
	for key := range tracked {
		switch evidence := evidence[key]; evidence {
		case processidentity.Missing, processidentity.PIDReused, processidentity.PreviousBoot:
			// The recorded identity is positively absent.
		case processidentity.Exact:
			errs = append(errs, fmt.Errorf("PTY descendant pid %d (started %s) remains live", key.pid, key.startTime))
		default:
			errs = append(errs, fmt.Errorf("PTY descendant pid %d (started %s) has %s identity evidence", key.pid, key.startTime, evidence))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	tree.mu.Lock()
	tree.stop = make(chan struct{})
	tree.done = make(chan struct{})
	tree.stopOnce = sync.Once{}
	tree.mu.Unlock()
	go tree.monitor()
	return errors.Join(errs...)
}

func (group darwinPTYGroupIdentity) valid() bool {
	return group.pgid > 0 && !group.leader.Empty()
}

func darwinProcessGroupIdentity(pid int) (darwinPTYGroupIdentity, error) {
	if pid <= 0 {
		return darwinPTYGroupIdentity{}, errors.New("PTY process-group identity requires a positive pid")
	}
	bootID, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil || bootID == "" {
		return darwinPTYGroupIdentity{}, errors.Join(errors.New("read host boot identity"), err)
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return darwinPTYGroupIdentity{}, err
	}
	if int(info.Proc.P_pid) != pid || int(info.Eproc.Pgid) != pid {
		return darwinPTYGroupIdentity{}, fmt.Errorf("process %d is not the expected PTY session leader (reported pid=%d pgid=%d)", pid, info.Proc.P_pid, info.Eproc.Pgid)
	}
	startTime := darwinPTYProcessStartTime(info)
	if startTime == "" {
		return darwinPTYGroupIdentity{}, fmt.Errorf("PTY session leader %d has no kernel start time", pid)
	}
	return darwinPTYGroupIdentity{pgid: pid, leader: processidentity.Identity{BootID: bootID, StartTime: startTime}}, nil
}

func (tree *darwinPTYProcessTree) ownedProcessGroupAlive(group darwinPTYGroupIdentity) (bool, error) {
	if !group.valid() {
		return false, errors.New("invalid PTY process-group identity")
	}
	hostIdentity, err := processidentity.Capture(os.Getpid())
	if err != nil {
		return false, fmt.Errorf("capture current Darwin host identity: %w", err)
	}
	if hostIdentity.BootID != group.leader.BootID {
		return false, nil
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return false, fmt.Errorf("enumerate Darwin process table for PTY process group: %w", err)
	}
	tracked := tree.trackedDescendants()
	groupMembers := 0
	for _, info := range procs {
		pid := int(info.Proc.P_pid)
		if pid <= 0 {
			continue
		}
		startTime := darwinPTYProcessStartTime(&info)
		if pid == group.pgid && startTime == group.leader.StartTime {
			if int(info.Eproc.Pgid) != group.pgid {
				return false, errors.New("PTY launch leader no longer belongs to its recorded process group")
			}
			return true, nil
		}
		if int(info.Eproc.Pgid) != group.pgid {
			continue
		}
		groupMembers++
		if pid == group.pgid {
			// A new process with the original numeric PGID is its new session
			// leader; the old process group generation no longer exists.
			return false, nil
		}
		if key := (darwinPTYProcessKey{pid: pid, startTime: startTime}); startTime != "" {
			if identity, ok := tracked[key]; ok && identity.BootID == group.leader.BootID {
				return true, nil
			}
		}
	}
	if groupMembers == 0 {
		return false, nil
	}
	return false, fmt.Errorf("PTY process group %d has members but no member matches the recorded launch generation", group.pgid)
}

func waitForDarwinOwnedProcessGroupExit(tree *darwinPTYProcessTree, group darwinPTYGroupIdentity, timeout time.Duration) bool {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		alive, err := tree.ownedProcessGroupAlive(group)
		if err != nil || !alive {
			return err == nil
		}
		select {
		case <-deadline.C:
			alive, err := tree.ownedProcessGroupAlive(group)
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
