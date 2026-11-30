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
	darwinPTYCloseGrace                      = 500 * time.Millisecond
	darwinPTYTreePollInterval                = 50 * time.Millisecond
	darwinPTYTreeKillAttempts                = 3
	darwinPTYForkWatcherReconciliationPasses = 16
)

// Darwin's kern.proc.all reports exited processes that have not yet been
// reaped as SZOMB (5). Such a process cannot be watched retroactively for
// forks that happened before watcher registration.
const darwinPTYProcessZombieState int8 = 5

type darwinPTYProcessSnapshot struct {
	startTime string
	zombie    bool
}

type darwinPTYProcessKey struct {
	pid       int
	startTime string
}

type darwinPTYForkEvent struct {
	pid      int
	identity processidentity.Identity
	watched  bool
	forked   bool
	exited   bool
}

type darwinPTYGroupIdentity struct {
	pgid   int
	leader processidentity.Identity
}

type darwinPTYProcessTree struct {
	rootPID      int
	rootIdentity processidentity.Identity
	forkQueue    int
	forkWatchErr error

	observeMu           sync.Mutex
	mu                  sync.Mutex
	forkMu              sync.Mutex
	forkWatchers        map[int]processidentity.Identity
	pendingForkWatchers map[int]processidentity.Identity
	descendants         map[darwinPTYProcessKey]processidentity.Identity
	observationErr      error
	forkEvidenceErr     error
	stopping            bool
	stopOnce            sync.Once
	stop                chan struct{}
	done                chan struct{}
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
		rootPID:             rootPID,
		forkQueue:           -1,
		forkWatchers:        make(map[int]processidentity.Identity),
		pendingForkWatchers: make(map[int]processidentity.Identity),
		descendants:         make(map[darwinPTYProcessKey]processidentity.Identity),
		stop:                make(chan struct{}),
		done:                make(chan struct{}),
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
		if fd, err := watchDarwinPTYProcessForks(rootPID); err != nil {
			tree.forkWatchErr = fmt.Errorf("watch Darwin PTY leader forks: %w", err)
			tree.recordObservationError(tree.forkWatchErr)
		} else {
			tree.forkQueue = fd
			tree.forkWatchers[rootPID] = rootIdentity
		}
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
	for pass := 0; pass < darwinPTYForkWatcherReconciliationPasses; pass++ {
		if err := tree.observeSnapshotLocked(requireRoot); err != nil {
			return err
		}
		if !tree.hasPendingForkWatcherReconciliation() {
			return nil
		}
	}
	err := errors.New("Darwin PTY descendant fork watchers did not stabilize; escaped descendants may still be running")
	tree.recordForkEvidenceError(err)
	return err
}

func (tree *darwinPTYProcessTree) observeSnapshotLocked(requireRoot bool) error {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return fmt.Errorf("enumerate Darwin process table: %w", err)
	}
	forkEvents, err := tree.drainForkEvents()
	if err != nil {
		return err
	}
	return tree.observeProcessSnapshotWithForkEvents(processes, requireRoot, forkEvents, true)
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
	return tree.observeProcessSnapshotWithForkEvents(processes, requireRoot, nil, false)
}

func (tree *darwinPTYProcessTree) observeProcessSnapshotWithForkEvents(processes []unix.KinfoProc, requireRoot bool, forkEvents []darwinPTYForkEvent, watchDescendants bool) error {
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
	processSnapshots := make(map[int]darwinPTYProcessSnapshot, len(byPID))
	for pid, process := range byPID {
		processSnapshots[pid] = darwinPTYProcessSnapshot{
			startTime: darwinPTYProcessStartTime(process),
			zombie:    process.Proc.P_stat == darwinPTYProcessZombieState,
		}
	}
	if err := tree.reconcilePendingForkWatchers(processSnapshots, forkEvents); err != nil {
		return err
	}
	for _, event := range forkEvents {
		if !event.forked {
			continue
		}
		if !event.watched || event.identity.Empty() {
			tree.recordForkEvidenceError(fmt.Errorf("Darwin PTY process pid %d produced a fork event without a saved process identity; escaped descendants may still be running", event.pid))
			continue
		}
		source, sourcePresent := byPID[event.pid]
		if !sourcePresent || darwinPTYProcessStartTime(source) != event.identity.StartTime || source.Proc.P_stat == darwinPTYProcessZombieState {
			tree.recordForkEvidenceError(fmt.Errorf("Darwin PTY process pid %d exited or changed identity before its fork could be reconciled; escaped descendants may still be running", event.pid))
			continue
		}
		// EVFILT_PROC coalesces repeated NOTE_FORK triggers and does not report
		// child PIDs or a fork count. A visible child cannot prove that every
		// fork represented by this event is still inventoried.
		tree.recordForkEvidenceError(fmt.Errorf("Darwin PTY process pid %d reported NOTE_FORK, but kqueue coalesces fork notifications without child identities or a count; escaped descendants may still be running", event.pid))
	}
	root, ok := byPID[tree.rootPID]
	if !ok || darwinPTYProcessStartTime(root) != tree.rootIdentity.StartTime || root.Proc.P_stat == darwinPTYProcessZombieState {
		// Before teardown begins, a child may have forked and detached between
		// process-table snapshots. Once reparented, it cannot be recovered from
		// ancestry. A queued fork event makes this transition unresolved even
		// during controlled teardown: the new child may have escaped the PTY group.
		tree.mu.Lock()
		stopping := tree.stopping
		tree.mu.Unlock()
		if hasDarwinPTYForkEvent(forkEvents) || tree.forkWatchErr != nil {
			tree.recordForkEvidenceError(fmt.Errorf("PTY leader pid %d exited with unreconciled fork events; escaped descendants may still be running", tree.rootPID))
		}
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
	if watchDescendants {
		for key, identity := range observed {
			if err := tree.watchDescendantForks(key.pid, identity); err != nil {
				return fmt.Errorf("watch Darwin PTY descendant pid %d forks: %w", key.pid, err)
			}
		}
	}
	return nil
}

func watchDarwinPTYProcessForks(pid int) (int, error) {
	fd, err := unix.Kqueue()
	if err != nil {
		return -1, err
	}
	unix.CloseOnExec(fd)
	if err := registerDarwinPTYProcessForks(fd, pid); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func registerDarwinPTYProcessForks(fd, pid int) error {
	change := unix.Kevent_t{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_CLEAR,
		Fflags: unix.NOTE_FORK | unix.NOTE_EXIT,
	}
	registered := make([]unix.Kevent_t, 1)
	noWait := unix.Timespec{}
	n, err := retryDarwinPTYKeventOnInterrupt(unix.Kevent, fd, []unix.Kevent_t{change}, registered, &noWait)
	if err != nil {
		return err
	}
	if n > 0 && registered[0].Flags&unix.EV_ERROR != 0 {
		return syscall.Errno(registered[0].Data)
	}
	return nil
}

func retryDarwinPTYKeventOnInterrupt(call func(int, []unix.Kevent_t, []unix.Kevent_t, *unix.Timespec) (int, error), fd int, changes, events []unix.Kevent_t, timeout *unix.Timespec) (int, error) {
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

func (tree *darwinPTYProcessTree) watchDescendantForks(pid int, identity processidentity.Identity) error {
	if tree.forkQueue < 0 {
		return errors.New("PTY process fork watcher is unavailable")
	}
	tree.forkMu.Lock()
	defer tree.forkMu.Unlock()
	if existing, ok := tree.forkWatchers[pid]; ok {
		if existing != identity {
			return errors.New("process PID was already registered with a different identity")
		}
		return nil
	}
	if err := registerDarwinPTYProcessForks(tree.forkQueue, pid); err != nil {
		return err
	}
	tree.forkWatchers[pid] = identity
	if tree.pendingForkWatchers == nil {
		tree.pendingForkWatchers = make(map[int]processidentity.Identity)
	}
	tree.pendingForkWatchers[pid] = identity
	return nil
}

func (tree *darwinPTYProcessTree) hasPendingForkWatcherReconciliation() bool {
	tree.forkMu.Lock()
	defer tree.forkMu.Unlock()
	return len(tree.pendingForkWatchers) > 0
}

func (tree *darwinPTYProcessTree) reconcilePendingForkWatchers(processSnapshots map[int]darwinPTYProcessSnapshot, forkEvents []darwinPTYForkEvent) error {
	tree.forkMu.Lock()
	var missing []int
	for pid, identity := range tree.pendingForkWatchers {
		snapshot := processSnapshots[pid]
		if snapshot.startTime != identity.StartTime || snapshot.zombie || darwinPTYProcessExitedDuringWatcherGap(pid, identity, forkEvents) {
			missing = append(missing, pid)
		}
		delete(tree.pendingForkWatchers, pid)
	}
	tree.forkMu.Unlock()
	if len(missing) == 0 {
		return nil
	}
	err := fmt.Errorf("Darwin PTY descendant pid %d exited or changed identity before its new fork watcher could be reconciled; escaped descendants may still be running", missing[0])
	tree.recordForkEvidenceError(err)
	return err
}

func darwinPTYProcessExitedDuringWatcherGap(pid int, identity processidentity.Identity, events []darwinPTYForkEvent) bool {
	for _, event := range events {
		if event.pid == pid && event.watched && event.exited && event.identity == identity {
			return true
		}
	}
	return false
}

func hasDarwinPTYForkEvent(events []darwinPTYForkEvent) bool {
	for _, event := range events {
		if event.forked {
			return true
		}
	}
	return false
}

func (tree *darwinPTYProcessTree) drainForkEvents() ([]darwinPTYForkEvent, error) {
	if tree.forkWatchErr != nil || tree.forkQueue < 0 {
		return nil, nil
	}
	tree.forkMu.Lock()
	defer tree.forkMu.Unlock()
	var forkEvents []darwinPTYForkEvent
	events := make([]unix.Kevent_t, 8)
	noWait := unix.Timespec{}
	for {
		n, err := retryDarwinPTYKeventOnInterrupt(unix.Kevent, tree.forkQueue, nil, events, &noWait)
		if err != nil {
			return forkEvents, fmt.Errorf("read Darwin PTY fork notifications: %w", err)
		}
		if n == 0 {
			return forkEvents, nil
		}
		for _, event := range events[:n] {
			if event.Flags&unix.EV_ERROR != 0 {
				return forkEvents, fmt.Errorf("read Darwin PTY fork notification: %w", syscall.Errno(event.Data))
			}
			if event.Filter == unix.EVFILT_PROC && event.Fflags&(unix.NOTE_FORK|unix.NOTE_EXIT) != 0 {
				pid := int(event.Ident)
				identity, watched := tree.forkWatchers[pid]
				forkEvents = append(forkEvents, darwinPTYForkEvent{
					pid: pid, identity: identity, watched: watched,
					forked: event.Fflags&unix.NOTE_FORK != 0, exited: event.Fflags&unix.NOTE_EXIT != 0,
				})
			}
		}
	}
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

func (tree *darwinPTYProcessTree) recordForkEvidenceError(err error) {
	tree.mu.Lock()
	defer tree.mu.Unlock()
	if tree.forkEvidenceErr == nil {
		tree.forkEvidenceErr = err
	}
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
	if len(errs) == 0 && tree.forkQueue >= 0 {
		tree.forkMu.Lock()
		if err := unix.Close(tree.forkQueue); err != nil {
			errs = append(errs, fmt.Errorf("close Darwin PTY fork watcher: %w", err))
		} else {
			tree.forkQueue = -1
			tree.forkWatchers = nil
		}
		tree.forkMu.Unlock()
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
