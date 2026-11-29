// runtime.go - conpty Runtime adapter. Implements ports.Runtime and
// ports.Attacher (see attach.go). Drives sessions via the B3 pty-host over
// loopback TCP, using the B1 protocol and the B2 registry for restart recovery.
package conpty

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
	"github.com/aoagents/agent-orchestrator/backend/internal/procmem"
)

const (
	runtimeLaunchIDEnv    = "AO_RUNTIME_LAUNCH_ID"
	unresolvedHostAddress = ptyregistry.UnresolvedPipePath
)

// Ensure Runtime satisfies the port at compile time (Attach in attach.go).
var _ ports.Runtime = (*Runtime)(nil)
var _ ports.FencedRuntimeProber = (*Runtime)(nil)
var _ ports.FencedRuntimeTreeDestroyer = (*Runtime)(nil)
var _ ports.RuntimeTreeReleaseVerifier = (*Runtime)(nil)
var _ ports.RuntimeTreeReleaseCommitter = (*Runtime)(nil)
var _ ports.StyledTerminalOutputReader = (*Runtime)(nil)

type runtimeEffectFailure struct {
	err     error
	handle  ports.RuntimeHandle
	effect  ports.RuntimeEffectOutcome
	cleanup ports.RuntimeCleanupOutcome
}

func (e runtimeEffectFailure) Error() string                               { return e.err.Error() }
func (e runtimeEffectFailure) Unwrap() error                               { return e.err }
func (e runtimeEffectFailure) PossibleHandle() ports.RuntimeHandle         { return e.handle }
func (e runtimeEffectFailure) EffectOutcome() ports.RuntimeEffectOutcome   { return e.effect }
func (e runtimeEffectFailure) CleanupOutcome() ports.RuntimeCleanupOutcome { return e.cleanup }

func conptyCreateFailure(err error) error {
	return runtimeEffectFailure{err: err, effect: ports.RuntimeEffectNone, cleanup: ports.RuntimeCleanupNotAttempted}
}

func conptyPartialCreateFailure(err error, handle ports.RuntimeHandle, cleanup ports.RuntimeCleanupOutcome) error {
	return runtimeEffectFailure{err: err, handle: handle, effect: ports.RuntimeEffectPossible, cleanup: cleanup}
}

// validSessionID matches agent-orchestrator's assertValidSessionId.
var validSessionID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// hostSession is the in-memory state for a live pty-host connection.
type hostSession struct {
	addr             string
	pid              int
	processIdentity  processidentity.Identity
	launchID         string
	currentOwner     bool
	treeReleased     bool
	protocolVersion  int
	protocolResolved bool
}

var (
	captureHostProcessIdentity = processidentity.Capture
	inspectHostProcessIdentity = processidentity.Inspect
)

// Options configures the Runtime. All fields are optional; zero values use
// sensible defaults. The Spawner field is injectable for tests.
type Options struct {
	// Spawner overrides the default OS-level process spawner. If nil,
	// defaultSpawnHost is used (Windows-only; returns an error on other OSes).
	Spawner hostSpawner

	// RunFilePath is this daemon instance's running.json path (config.Config.
	// RunFilePath). It scopes the B2 pty-host registry to the same directory,
	// so two AO instances on one machine with different AO_RUN_FILE/
	// AO_DATA_DIR overrides never share one registry -- see
	// ptyregistry.SetRunFilePath. Empty uses the ~/.ao default.
	RunFilePath string

	// UnregisterHost overrides durable reservation cleanup. It exists for
	// manager-level fault-contract tests; nil uses the registry adapter.
	UnregisterHost func(context.Context, string) error
	// UnregisterMatchingHost removes only the exact prior-boot generation that
	// Create observed. It exists for ownership-race tests.
	UnregisterMatchingHost func(context.Context, ptyregistry.Entry) (bool, error)
}

// Runtime is the conpty runtime adapter.
type Runtime struct {
	spawner                hostSpawner
	killHost               func(string) (bool, error)
	pidIsAlive             func(int) bool
	registerHost           func(context.Context, ptyregistry.Entry) error
	unregisterHost         func(context.Context, string) error
	unregisterMatchingHost func(context.Context, ptyregistry.Entry) (bool, error)
	destroyWait            time.Duration
	destroyPoll            time.Duration
	// processTable reads every process, for RunningWorkloadCommands.
	processTable func(context.Context) ([]procmem.Process, error)

	mu          sync.Mutex
	sessions    map[string]*hostSession // sessionID -> live session
	operationMu sync.Mutex
	operations  map[string]*sync.Mutex
}

// New creates a Runtime with the given options.
func New(opts Options) *Runtime {
	ptyregistry.SetRunFilePath(opts.RunFilePath)
	sp := opts.Spawner
	if sp == nil {
		sp = defaultSpawnHost
	}
	unregisterHost := ptyregistry.Unregister
	if opts.UnregisterHost != nil {
		unregisterHost = opts.UnregisterHost
	}
	unregisterMatchingHost := ptyregistry.UnregisterMatching
	if opts.UnregisterMatchingHost != nil {
		unregisterMatchingHost = opts.UnregisterMatchingHost
	}
	return &Runtime{
		spawner:                sp,
		killHost:               clientKillWithAck,
		pidIsAlive:             pidAlive,
		registerHost:           ptyregistry.Register,
		unregisterHost:         unregisterHost,
		unregisterMatchingHost: unregisterMatchingHost,
		// The PTY host acknowledges after its child tree is closed, then still
		// needs a short interval to close its listener and exit. Leave room for
		// loaded and race-instrumented hosts before declaring its identity stuck.
		destroyWait:  3 * time.Second,
		destroyPoll:  25 * time.Millisecond,
		processTable: snapshotProcesses,
		sessions:     make(map[string]*hostSession),
		operations:   make(map[string]*sync.Mutex),
	}
}

func (r *Runtime) lockOperation(sessionID string) func() {
	r.operationMu.Lock()
	lock := r.operations[sessionID]
	if lock == nil {
		lock = &sync.Mutex{}
		r.operations[sessionID] = lock
	}
	r.operationMu.Unlock()
	lock.Lock()
	return lock.Unlock
}

// Create spawns a detached pty-host for the session, waits for READY, stores
// the addr+pid in-memory and in the B2 registry, and returns the handle.
// Returns an error if sessionID is invalid, already exists, or spawn fails.
func (r *Runtime) Create(ctx context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	id := string(cfg.SessionID)
	if !validSessionID.MatchString(id) {
		return ports.RuntimeHandle{}, conptyCreateFailure(fmt.Errorf("conpty: invalid session id %q: must match ^[a-zA-Z0-9_-]+$", id))
	}
	if cfg.WorkspacePath == "" {
		return ports.RuntimeHandle{}, conptyCreateFailure(fmt.Errorf("conpty: workspace path required"))
	}
	if len(cfg.Argv) == 0 {
		return ports.RuntimeHandle{}, conptyCreateFailure(fmt.Errorf("conpty: argv required"))
	}
	unlock := r.lockOperation(id)
	defer unlock()

	r.mu.Lock()
	if _, dup := r.sessions[id]; dup {
		r.mu.Unlock()
		return ports.RuntimeHandle{}, conptyCreateFailure(fmt.Errorf("conpty: session %q already exists; destroy before re-creating", id))
	}
	r.mu.Unlock()
	existing, resolveErr := r.resolveWithEvidence(ctx, id)
	if resolveErr != nil {
		return ports.RuntimeHandle{}, conptyCreateFailure(fmt.Errorf("conpty: inspect existing ownership for %q: %w", id, resolveErr))
	}
	if existing != nil {
		if inspectHostProcessIdentity(existing.pid, existing.processIdentity) != processidentity.PreviousBoot {
			return ports.RuntimeHandle{}, conptyCreateFailure(fmt.Errorf("conpty: existing session %q ownership is not confirmed absent: %w", id, ports.ErrRuntimeProbeInconclusive))
		}
		removed, err := r.unregisterMatchingHost(ctx, registryEntry(id, existing))
		if err != nil {
			return ports.RuntimeHandle{}, conptyCreateFailure(fmt.Errorf("conpty: remove prior-boot ownership for %q: %w", id, err))
		}
		if !removed {
			return ports.RuntimeHandle{}, conptyCreateFailure(fmt.Errorf("conpty: ownership for %q changed during prior-boot reconciliation: %w", id, ports.ErrRuntimeProbeInconclusive))
		}
		r.mu.Lock()
		if r.sessions[id] == existing {
			delete(r.sessions, id)
		}
		r.mu.Unlock()
	}

	r.mu.Lock()
	if _, dup := r.sessions[id]; dup {
		r.mu.Unlock()
		return ports.RuntimeHandle{}, conptyCreateFailure(fmt.Errorf("conpty: session %q already exists; destroy before re-creating", id))
	}
	// Reserve both the in-memory slot and the restart registry before spawning.
	// If the daemon crashes after the child starts but before its PID/address
	// update is durable, a fresh daemon must still see unknown ownership rather
	// than exact absence.
	reservation := &hostSession{
		addr: unresolvedHostAddress, launchID: cfg.Env[runtimeLaunchIDEnv], currentOwner: true,
	}
	r.sessions[id] = reservation
	r.mu.Unlock()
	if err := r.registerHost(ctx, ptyregistry.Entry{
		SessionID: id, PtyHostPID: 0, PipePath: unresolvedHostAddress,
		LaunchID: reservation.launchID, RegisteredAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		r.mu.Lock()
		delete(r.sessions, id)
		r.mu.Unlock()
		return ports.RuntimeHandle{}, conptyCreateFailure(fmt.Errorf("conpty: reserve pty-host ownership for %q: %w", id, err))
	}

	addr, pid, err := r.spawner(ctx, id, cfg.WorkspacePath, cfg.Argv, cfg.Env,
		HostOptions{StartOnAttach: cfg.StartOnAttach, LazySurface: cfg.LazyStyledOutput, Cols: cfg.InitialCols, Rows: cfg.InitialRows})
	processIdentity := processidentity.Identity{}
	var identityErr error
	if pid > 0 {
		processIdentity, identityErr = captureHostProcessIdentity(pid)
		if identityErr == nil && processIdentity.Empty() {
			identityErr = errors.New("captured process identity is empty")
		}
		if identityErr != nil {
			identityErr = fmt.Errorf("conpty: capture pty-host process identity for %q: %w", id, identityErr)
		}
	}
	if err != nil || identityErr != nil {
		var cause error
		if err != nil {
			cause = fmt.Errorf("conpty: spawn pty-host for %q: %w", id, err)
		}
		cause = errors.Join(cause, identityErr)
		handle := ports.RuntimeHandle{ID: id}
		if addr == "" && pid == 0 {
			if unregisterErr := r.unregisterHost(ctx, id); unregisterErr != nil {
				cause = errors.Join(cause, fmt.Errorf("remove unused pty-host reservation for %q: %w", id, unregisterErr))
				// Keep the current-owner reservation in memory when durable
				// cleanup fails. A later Destroy can safely retry unregistering
				// it without spawning or killing any process.
				return ports.RuntimeHandle{}, conptyPartialCreateFailure(cause, handle, ports.RuntimeCleanupFailed)
			}
			r.mu.Lock()
			delete(r.sessions, id)
			r.mu.Unlock()
			return ports.RuntimeHandle{}, conptyCreateFailure(cause)
		}
		if addr == "" && pid > 0 {
			// The child started but its READY address was never observed and the
			// spawner could not prove cleanup. Retain its PID and launch fence in
			// both memory and the restart registry. The sentinel address prevents
			// ordinary client traffic while keeping the possible handle probeable.
			sess := &hostSession{addr: unresolvedHostAddress, pid: pid, processIdentity: processIdentity, launchID: cfg.Env[runtimeLaunchIDEnv], currentOwner: true}
			r.mu.Lock()
			r.sessions[id] = sess
			r.mu.Unlock()
			registryErr := r.registerHost(ctx, ptyregistry.Entry{
				SessionID: id, PtyHostPID: pid, PipePath: unresolvedHostAddress,
				LaunchID: sess.launchID, HostIdentity: sess.processIdentity, RegisteredAt: time.Now().UTC().Format(time.RFC3339),
			})
			if registryErr != nil {
				cause = errors.Join(cause, fmt.Errorf("retain unresolved pty-host ownership for %q: %w", id, registryErr))
			}
			return ports.RuntimeHandle{}, conptyPartialCreateFailure(cause, handle, ports.RuntimeCleanupFailed)
		}
		if addr == "" || pid <= 0 {
			// Some effect was reported but cannot be safely addressed and fenced.
			// Keep the prelaunch reservation rather than converting ambiguity to
			// absence; a later exact owner may replace or explicitly clear it.
			return ports.RuntimeHandle{}, conptyPartialCreateFailure(cause, handle, ports.RuntimeCleanupFailed)
		}
		sess := &hostSession{addr: addr, pid: pid, processIdentity: processIdentity, launchID: cfg.Env[runtimeLaunchIDEnv], currentOwner: true}
		r.mu.Lock()
		r.sessions[id] = sess
		r.mu.Unlock()
		if registryErr := r.registerHost(ctx, registryEntry(id, sess)); registryErr != nil {
			cause = errors.Join(cause, fmt.Errorf("retain pty-host ownership for %q before cleanup: %w", id, registryErr))
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		cleanupErr := r.destroy(cleanupCtx, handle)
		cancel()
		if cleanupErr != nil {
			return ports.RuntimeHandle{}, conptyPartialCreateFailure(errors.Join(cause, cleanupErr), handle, ports.RuntimeCleanupFailed)
		}
		return ports.RuntimeHandle{}, conptyPartialCreateFailure(cause, handle, ports.RuntimeCleanupSucceeded)
	}

	sess := &hostSession{
		addr: addr, pid: pid, processIdentity: processIdentity, launchID: cfg.Env[runtimeLaunchIDEnv], currentOwner: true,
		protocolVersion: conPTYHostProtocolVersion, protocolResolved: true,
	}

	r.mu.Lock()
	r.sessions[id] = sess
	r.mu.Unlock()

	if err := r.registerHost(ctx, ptyregistry.Entry{
		SessionID:    id,
		PtyHostPID:   pid,
		PipePath:     addr, // ponytail: reuse PipePath field for loopback addr
		LaunchID:     sess.launchID,
		HostIdentity: sess.processIdentity,
		RegisteredAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		handle := ports.RuntimeHandle{ID: id}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		cleanupErr := r.destroy(cleanupCtx, handle)
		cancel()
		cause := fmt.Errorf("conpty: register pty-host for %q: %w", id, err)
		if cleanupErr != nil {
			return ports.RuntimeHandle{}, conptyPartialCreateFailure(errors.Join(cause, cleanupErr), handle, ports.RuntimeCleanupFailed)
		}
		return ports.RuntimeHandle{}, conptyPartialCreateFailure(cause, handle, ports.RuntimeCleanupSucceeded)
	}

	return ports.RuntimeHandle{ID: id}, nil
}

// Destroy asks the pty-host to close its process tree and requires an
// acknowledgement before releasing same-boot ownership. It never kills the
// detached host by PID because that would not prove its PTY descendants ended.
func (r *Runtime) Destroy(ctx context.Context, handle ports.RuntimeHandle) error {
	unlock := r.lockOperation(handle.ID)
	defer unlock()
	_, err := r.destroyWithEvidence(ctx, handle, false)
	return err
}

// destroy is used by create-failure cleanup while Create already owns the
// per-session operation lock.
func (r *Runtime) destroy(ctx context.Context, handle ports.RuntimeHandle) error {
	_, err := r.destroyWithEvidence(ctx, handle, false)
	return err
}

// DestroyFencedRuntime stops the exact launch and keeps its positive release
// evidence in the registry until the session store commits the matching marker.
func (r *Runtime) DestroyFencedRuntime(ctx context.Context, ref ports.FencedRuntimeRef) (bool, error) {
	if ref.Handle.ID == "" || ref.SessionID == "" || ref.Generation == "" || ref.Handle.ID != string(ref.SessionID) {
		return false, ports.ErrRuntimeProbeInconclusive
	}
	unlock := r.lockOperation(ref.Handle.ID)
	defer unlock()
	sess, err := r.resolveWithEvidence(ctx, ref.Handle.ID)
	if err != nil {
		return false, errors.Join(ports.ErrRuntimeProbeInconclusive, err)
	}
	if sess == nil {
		// Without an entry there is no evidence tying the absent registry
		// record to this generation. A host may still be running after its
		// ownership record was lost, so callers must keep the session live and
		// retry reconciliation instead of recording a successful stop.
		return false, ports.ErrRuntimeProbeInconclusive
	}
	if sess.launchID != ref.Generation {
		return false, fmt.Errorf("conpty: runtime %q generation changed: %w", ref.Handle.ID, ports.ErrRuntimeProbeInconclusive)
	}
	return r.destroyWithEvidence(ctx, ref.Handle, true)
}

// ConfirmRuntimeTreeReleased reports matching prior-boot or previously
// acknowledged teardown evidence without consuming it. The manager commits
// the SQLite marker before calling CommitRuntimeTreeReleased.
func (r *Runtime) ConfirmRuntimeTreeReleased(ctx context.Context, ref ports.FencedRuntimeRef) (bool, error) {
	if ref.Handle.ID == "" || ref.SessionID == "" || ref.Generation == "" || ref.Handle.ID != string(ref.SessionID) {
		return false, ports.ErrRuntimeProbeInconclusive
	}
	unlock := r.lockOperation(ref.Handle.ID)
	defer unlock()
	sess, err := r.resolveWithEvidence(ctx, ref.Handle.ID)
	if err != nil {
		return false, errors.Join(ports.ErrRuntimeProbeInconclusive, err)
	}
	if sess == nil || sess.launchID != ref.Generation {
		return false, ports.ErrRuntimeProbeInconclusive
	}
	if sess.treeReleased {
		return true, nil
	}
	if sess.pid <= 0 || sess.processIdentity.Empty() ||
		inspectHostProcessIdentity(sess.pid, sess.processIdentity) != processidentity.PreviousBoot {
		return false, ports.ErrRuntimeProbeInconclusive
	}
	return true, nil
}

// CommitRuntimeTreeReleased removes matching adapter evidence after the
// durable session marker has been written. It is safe to retry after restart.
func (r *Runtime) CommitRuntimeTreeReleased(ctx context.Context, ref ports.FencedRuntimeRef) error {
	if ref.Handle.ID == "" || ref.SessionID == "" || ref.Generation == "" || ref.Handle.ID != string(ref.SessionID) {
		return ports.ErrRuntimeProbeInconclusive
	}
	unlock := r.lockOperation(ref.Handle.ID)
	defer unlock()
	sess, err := r.resolveWithEvidence(ctx, ref.Handle.ID)
	if err != nil {
		return errors.Join(ports.ErrRuntimeProbeInconclusive, err)
	}
	if sess == nil {
		return nil // already committed or no adapter evidence was present
	}
	if sess.launchID != ref.Generation {
		return fmt.Errorf("conpty: runtime %q generation changed before release commit: %w", ref.Handle.ID, ports.ErrRuntimeProbeInconclusive)
	}
	confirmed := sess.treeReleased || (sess.pid > 0 && !sess.processIdentity.Empty() &&
		inspectHostProcessIdentity(sess.pid, sess.processIdentity) == processidentity.PreviousBoot)
	if !confirmed {
		return fmt.Errorf("conpty: runtime %q release evidence is not confirmed: %w", ref.Handle.ID, ports.ErrRuntimeProbeInconclusive)
	}
	removed, err := r.unregisterMatchingHost(ctx, registryEntry(ref.Handle.ID, sess))
	if err != nil {
		return err
	}
	if !removed {
		return ports.ErrRuntimeProbeInconclusive
	}
	r.mu.Lock()
	if r.sessions[ref.Handle.ID] == sess {
		delete(r.sessions, ref.Handle.ID)
	}
	r.mu.Unlock()
	return nil
}

func (r *Runtime) destroyWithEvidence(ctx context.Context, handle ports.RuntimeHandle, retainEvidence bool) (bool, error) {
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return false, errors.Join(ports.ErrRuntimeProbeInconclusive, fmt.Errorf("conpty: resolve runtime %q for destroy: %w", handle.ID, err))
	}
	if sess == nil {
		return false, nil // absence is not tied to a known launch generation
	}
	if sess.treeReleased {
		if retainEvidence {
			return true, nil
		}
		return r.finishTreeRelease(ctx, handle.ID, sess, false)
	}
	if sess.pid == 0 && sess.addr == unresolvedHostAddress && sess.currentOwner {
		// This is a local prelaunch reservation whose spawner confirmed that no
		// host process was created. Create/Destroy share a session operation lock,
		// so a concurrent launch cannot still be filling in this reservation.
		return r.finishTreeRelease(ctx, handle.ID, sess, retainEvidence)
	}
	if sess.processIdentity.Empty() {
		if !sess.currentOwner || sess.pid <= 0 || sess.addr == unresolvedHostAddress {
			return false, fmt.Errorf("conpty: pty-host process identity is missing: %w", ports.ErrRuntimeProbeInconclusive)
		}
		// Create just received this address from its own spawner. When process
		// identity capture failed, the only safe cleanup available is the host's
		// process-tree acknowledgement over that exact endpoint; never signal its
		// PID. If the host cannot confirm teardown and exit, retain ownership.
		treeStopped, killErr := r.killHost(sess.addr)
		r.mu.Lock()
		if r.sessions[handle.ID] == sess {
			// The endpoint was used for one cleanup attempt. Without process
			// identity, do not retry against an address that could later be reused.
			sess.currentOwner = false
		}
		r.mu.Unlock()
		if !treeStopped {
			return false, errors.Join(killErr, fmt.Errorf("conpty: pty-host %q did not confirm process-tree teardown without a process identity: %w", handle.ID, ports.ErrRuntimeProbeInconclusive))
		}
		if err := r.waitForHostUnavailable(ctx, sess.addr); err != nil {
			return false, errors.Join(killErr, fmt.Errorf("conpty: wait for identity-less pty-host %q to exit: %w", handle.ID, err))
		}
		return r.finishTreeRelease(ctx, handle.ID, sess, retainEvidence)
	}
	if sess.pid > 0 {
		identityState := inspectHostProcessIdentity(sess.pid, sess.processIdentity)
		if identityState == processidentity.PreviousBoot {
			return r.finishTreeRelease(ctx, handle.ID, sess, retainEvidence)
		}
		if sess.processIdentity.Empty() || identityState != processidentity.Exact {
			return false, fmt.Errorf("conpty: pty-host pid %d ownership is %s: %w", sess.pid, identityState, ports.ErrRuntimeProbeInconclusive)
		}
	} else {
		return false, fmt.Errorf("conpty: pty-host process identity is missing: %w", ports.ErrRuntimeProbeInconclusive)
	}

	// Ask a READY host to close the PTY. The acknowledgement is sent only after
	// the adapter's process-tree teardown completes. An absent or unresponsive
	// host remains unresolved unless a boot change proves the old tree cannot
	// still exist.
	var gracefulErr error
	treeStopped := false
	if sess.addr != unresolvedHostAddress {
		treeStopped, gracefulErr = r.killHost(sess.addr)
	}
	if !treeStopped {
		return false, errors.Join(gracefulErr, fmt.Errorf("conpty: pty-host %q did not confirm process-tree teardown: %w", handle.ID, ports.ErrRuntimeProbeInconclusive))
	}
	state := inspectHostProcessIdentity(sess.pid, sess.processIdentity)
	if state == processidentity.Exact {
		var waitErr error
		_, waitErr = r.waitForPIDExit(ctx, sess.pid)
		if waitErr != nil {
			return false, errors.Join(gracefulErr, waitErr)
		}
		state = inspectHostProcessIdentity(sess.pid, sess.processIdentity)
	}
	if state == processidentity.Exact || state == processidentity.Unknown {
		return false, errors.Join(gracefulErr, fmt.Errorf("conpty: acknowledged PTY teardown has unresolved host identity (%s): %w", state, ports.ErrRuntimeProbeInconclusive))
	}
	if state != processidentity.Missing && state != processidentity.PIDReused && state != processidentity.PreviousBoot {
		return false, errors.Join(gracefulErr, fmt.Errorf("conpty: pty-host pid %d exit remains unresolved (%s): %w", sess.pid, state, ports.ErrRuntimeProbeInconclusive))
	}
	return r.finishTreeRelease(ctx, handle.ID, sess, retainEvidence)
}

func (r *Runtime) finishTreeRelease(ctx context.Context, id string, sess *hostSession, retainEvidence bool) (bool, error) {
	if retainEvidence {
		marked, err := ptyregistry.MarkTreeReleasedMatching(ctx, registryEntry(id, sess))
		if err != nil {
			return false, fmt.Errorf("conpty: persist process-tree release for %q: %w", id, err)
		}
		if !marked {
			return false, fmt.Errorf("conpty: ownership for %q changed during tree release: %w", id, ports.ErrRuntimeProbeInconclusive)
		}
		r.mu.Lock()
		if r.sessions[id] == sess {
			sess.treeReleased = true
		}
		r.mu.Unlock()
		return true, nil
	}
	removed, err := r.unregisterMatchingHost(ctx, registryEntry(id, sess))
	if err != nil {
		return false, fmt.Errorf("conpty: unregister released session %q: %w", id, err)
	}
	if !removed {
		return false, fmt.Errorf("conpty: ownership for %q changed during teardown: %w", id, ports.ErrRuntimeProbeInconclusive)
	}
	r.mu.Lock()
	if r.sessions[id] == sess {
		delete(r.sessions, id)
	}
	r.mu.Unlock()
	return true, nil
}

func (r *Runtime) waitForPIDExit(ctx context.Context, pid int) (bool, error) {
	if pid <= 0 {
		return true, nil
	}
	if !r.pidIsAlive(pid) {
		return true, nil
	}
	wait := r.destroyWait
	if wait <= 0 {
		return false, nil
	}
	poll := r.destroyPoll
	if poll <= 0 {
		poll = 25 * time.Millisecond
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
			return !r.pidIsAlive(pid), nil
		case <-ticker.C:
			if !r.pidIsAlive(pid) {
				return true, nil
			}
		}
	}
}

func (r *Runtime) waitForHostUnavailable(ctx context.Context, addr string) error {
	poll := r.destroyPoll
	if poll <= 0 {
		poll = 25 * time.Millisecond
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	var lastErr error
	for {
		_, hostAlive, err := clientStatusContext(ctx, addr)
		if err == nil && !hostAlive {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), lastErr)
		case <-ticker.C:
		}
	}
}

// IsAlive distinguishes three outcomes so the reaper never spuriously reaps a
// live session on a transient probe failure:
//
//   - (true, nil):  the exact registered pty-host process still exists.
//   - (false, nil): the persisted process identity proves it belongs to a
//     previous host boot.
//   - (false, err): a TRANSIENT probe failure (loopback timeout, connected-
//     then-failed I/O). The reaper records ProbeFailed and retries rather than
//     treating it as a death conclusion.
//
// tmux returns a non-nil error for transient failures for the same
// reason; conpty matches that contract here.
func (r *Runtime) IsAlive(ctx context.Context, handle ports.RuntimeHandle) (bool, error) {
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return false, err
	}
	if sess == nil {
		return false, fmt.Errorf("conpty: runtime ownership record is missing: %w", ports.ErrRuntimeProbeInconclusive)
	}
	if sess.treeReleased {
		return false, nil
	}
	identityState := inspectHostProcessIdentity(sess.pid, sess.processIdentity)
	if identityState == processidentity.PreviousBoot {
		return false, nil
	}
	if identityState != processidentity.Exact {
		return false, fmt.Errorf("conpty: pty-host pid %d ownership is %s: %w", sess.pid, identityState, ports.ErrRuntimeProbeInconclusive)
	}
	if sess.addr == unresolvedHostAddress {
		return false, fmt.Errorf("conpty: pty-host pid %d started without a READY address and ownership is unresolved: %w", sess.pid, ports.ErrRuntimeProbeInconclusive)
	}
	if alive, probeErr := clientIsAlive(sess.addr); probeErr == nil && alive {
		return true, nil
	}
	// The exact persisted process identity is stronger than a listener probe:
	// if its endpoint is temporarily unavailable, the owned host is still live.
	return true, nil
}

// IsChildAlive reads the child status, unlike IsAlive which also returns true
// for a host retaining scrollback after exit. Unresolved hosts remain unknown.
func (r *Runtime) IsChildAlive(ctx context.Context, handle ports.RuntimeHandle) (bool, error) {
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return false, err
	}
	if sess == nil {
		return false, fmt.Errorf("conpty: child ownership record is missing: %w", ports.ErrRuntimeProbeInconclusive)
	}
	if sess.treeReleased {
		return false, nil
	}
	if sess.addr == unresolvedHostAddress {
		if sess.pid > 0 && inspectHostProcessIdentity(sess.pid, sess.processIdentity) == processidentity.PreviousBoot {
			return false, nil
		}
		return false, fmt.Errorf("conpty: child status unavailable for unresolved pty-host pid %d: %w", sess.pid, ports.ErrRuntimeProbeInconclusive)
	}
	identityState := inspectHostProcessIdentity(sess.pid, sess.processIdentity)
	if identityState == processidentity.PreviousBoot {
		return false, nil
	}
	if identityState != processidentity.Exact {
		return false, fmt.Errorf("conpty: child status ownership is %s: %w", identityState, ports.ErrRuntimeProbeInconclusive)
	}
	status, hostAlive, err := clientStatusContext(ctx, sess.addr)
	if err != nil {
		return false, err
	}
	if !hostAlive {
		return false, fmt.Errorf("conpty: pty-host status is unavailable: %w", ports.ErrRuntimeProbeInconclusive)
	}
	if !status.Alive && status.ExitCode == nil {
		return false, fmt.Errorf("conpty: child status lacks exit evidence: %w", ports.ErrRuntimeProbeInconclusive)
	}
	return status.Alive, nil
}

// IsUnsupervisedReviewerAlive uses the PTY host's child status for legacy
// reviewers that predate the AO supervisor wrapper.
func (r *Runtime) IsUnsupervisedReviewerAlive(ctx context.Context, handle ports.RuntimeHandle) (bool, error) {
	return r.IsChildAlive(ctx, handle)
}

// ProbeFencedRuntime returns liveness evidence for the exact fenced runtime identity.
func (r *Runtime) ProbeFencedRuntime(ctx context.Context, ref ports.FencedRuntimeRef) ports.FencedProbeResult {
	if ref.Handle.ID == "" || ref.SessionID == "" || ref.Generation == "" || ref.Handle.ID != string(ref.SessionID) {
		return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonIdentityMissing}
	}
	sess, err := r.resolveWithEvidence(ctx, ref.Handle.ID)
	if err != nil {
		reason := ports.FencedReasonRegistryUnreadable
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			reason = ports.FencedReasonProbeFailed
		} else if errors.Is(err, ptyregistry.ErrRegistryMalformed) {
			reason = ports.FencedReasonRegistryMalformed
		}
		return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: reason}
	}
	if sess == nil {
		return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonIdentityMissing}
	}
	if sess.treeReleased {
		if sess.launchID != ref.Generation {
			return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonGenerationMismatch}
		}
		return ports.FencedProbeResult{Liveness: ports.FencedDead, Reason: ports.FencedReasonExactAbsent}
	}
	if sess.launchID == "" {
		return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonIdentityMissing}
	}
	if sess.launchID != ref.Generation {
		return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonGenerationMismatch}
	}
	if sess.processIdentity.Empty() {
		return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonIdentityMissing}
	}
	identityState := inspectHostProcessIdentity(sess.pid, sess.processIdentity)
	if identityState == processidentity.PreviousBoot {
		return ports.FencedProbeResult{Liveness: ports.FencedDead, Reason: ports.FencedReasonExactAbsent}
	}
	if identityState != processidentity.Exact {
		return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonProbeFailed}
	}
	if sess.addr == unresolvedHostAddress {
		return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonProbeFailed}
	}
	status, hostAlive, err := clientStatusContext(ctx, sess.addr)
	if err != nil || !hostAlive {
		return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonProbeFailed}
	}
	if status.Alive {
		return ports.FencedProbeResult{Liveness: ports.FencedAlive, Reason: ports.FencedReasonExactMatch}
	}
	return ports.FencedProbeResult{Liveness: ports.FencedDead, Reason: ports.FencedReasonExactAbsent}
}

// IsSupervisedProcessAlive uses the pty-host's child status. For a supervised
// launch that child is the AO supervisor, whose lifetime matches the managed
// agent process. When a generation ref is supplied, the launch id captured at
// Create (and persisted in the recovery registry) must match exactly.
func (r *Runtime) IsSupervisedProcessAlive(ctx context.Context, handle ports.RuntimeHandle, ref ports.SupervisedProcessRef) (bool, error) {
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return false, fmt.Errorf("conpty: resolve supervised runtime %q: %w", handle.ID, err)
	}
	if sess == nil {
		return false, fmt.Errorf("conpty: supervised ownership record is missing: %w", ports.ErrRuntimeProbeInconclusive)
	}
	if ref.SessionID != "" && string(ref.SessionID) != handle.ID {
		return false, nil
	}
	if ref.LaunchID != "" && (sess.launchID == "" || sess.launchID != ref.LaunchID) {
		return false, nil
	}
	identityState := inspectHostProcessIdentity(sess.pid, sess.processIdentity)
	if identityState == processidentity.PreviousBoot {
		return false, nil
	}
	if identityState != processidentity.Exact {
		return false, fmt.Errorf("conpty: supervisor ownership is %s: %w", identityState, ports.ErrRuntimeProbeInconclusive)
	}
	status, hostAlive, err := clientStatus(sess.addr)
	if err != nil {
		return false, err
	}
	if !hostAlive {
		return false, fmt.Errorf("conpty: supervisor status is unavailable: %w", ports.ErrRuntimeProbeInconclusive)
	}
	return status.Alive, nil
}

// IsExactSupervisedProcessAlive has the same implementation on ConPTY because
// the pty-host registry already fences its one child by the exact launch id.
func (r *Runtime) IsExactSupervisedProcessAlive(ctx context.Context, handle ports.RuntimeHandle, ref ports.SupervisedProcessRef) (bool, error) {
	if ref.SessionID == "" || ref.LaunchID == "" {
		return false, errors.New("conpty: exact supervisor session and launch are required")
	}
	return r.IsSupervisedProcessAlive(ctx, handle, ref)
}

// ProcessRootPIDs returns the PTY host pid so memory accounting can walk the
// agent process tree it supervises. An unregistered session yields no pids.
func (r *Runtime) ProcessRootPIDs(ctx context.Context, handle ports.RuntimeHandle) ([]int, error) {
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return nil, fmt.Errorf("conpty: resolve runtime %q: %w", handle.ID, err)
	}
	if sess == nil {
		return nil, fmt.Errorf("conpty: process ownership record is missing: %w", ports.ErrRuntimeProbeInconclusive)
	}
	if sess.pid <= 0 {
		return nil, fmt.Errorf("conpty: process root pid is unresolved: %w", ports.ErrRuntimeProbeInconclusive)
	}
	identityState := inspectHostProcessIdentity(sess.pid, sess.processIdentity)
	if identityState != processidentity.Exact {
		return nil, fmt.Errorf("conpty: pty-host process identity is %s: %w", identityState, ports.ErrRuntimeProbeInconclusive)
	}
	return []int{sess.pid}, nil
}

// ServerPID has no equivalent here: ConPTY hosts one pty per session rather
// than sharing a detached server the way tmux does.
func (r *Runtime) ServerPID(ctx context.Context) (int, bool) {
	return 0, false
}

// HasSupervisedProcessRecord reports whether this handle was created with an
// AO-managed launch generation. An empty generation identifies pre-supervisor
// sessions that still need the legacy child-liveness probe.
func (r *Runtime) HasSupervisedProcessRecord(ctx context.Context, handle ports.RuntimeHandle) (bool, error) {
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return false, fmt.Errorf("conpty: resolve supervised runtime %q: %w", handle.ID, err)
	}
	if sess == nil {
		return false, fmt.Errorf("conpty: supervised ownership record is missing: %w", ports.ErrRuntimeProbeInconclusive)
	}
	return strings.TrimSpace(sess.launchID) != "", nil
}

// SendMessage chunks message and writes it to the pty-host followed by Enter.
func (r *Runtime) SendMessage(ctx context.Context, handle ports.RuntimeHandle, message string) error {
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return fmt.Errorf("conpty: resolve runtime %q for message: %w", handle.ID, err)
	}
	if sess == nil {
		return fmt.Errorf("conpty: session %q not found", handle.ID)
	}
	return clientSendMessage(sess.addr, message)
}

// Interrupt sends Ctrl-C to the PTY without tearing down the terminal host.
func (r *Runtime) Interrupt(ctx context.Context, handle ports.RuntimeHandle) error {
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return fmt.Errorf("conpty: resolve runtime %q for interrupt: %w", handle.ID, err)
	}
	if sess == nil {
		return fmt.Errorf("conpty: session %q not found", handle.ID)
	}
	return clientSendInput(sess.addr, "\x03")
}

// SendInput writes raw terminal input without appending Enter. It is intended
// for TUI keybindings such as Escape rather than prompt text.
func (r *Runtime) SendInput(ctx context.Context, handle ports.RuntimeHandle, input string) error {
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return fmt.Errorf("conpty: resolve runtime %q for input: %w", handle.ID, err)
	}
	if sess == nil {
		return fmt.Errorf("conpty: session %q not found", handle.ID)
	}
	return clientSendInput(sess.addr, input)
}

// GetOutput returns the last lines lines from the pty-host ring buffer.
func (r *Runtime) GetOutput(ctx context.Context, handle ports.RuntimeHandle, lines int) (string, error) {
	if lines <= 0 {
		return "", fmt.Errorf("conpty: lines must be > 0")
	}
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return "", fmt.Errorf("conpty: resolve runtime %q for output: %w", handle.ID, err)
	}
	if sess == nil {
		return "", fmt.Errorf("conpty: session %q not found", handle.ID)
	}
	return clientGetOutput(ctx, sess.addr, lines)
}

// GetStyledOutput returns the current rendered ConPTY viewport with ANSI cell
// styles preserved. The pty-host owns the screen model so this remains valid
// across daemon restarts and never substitutes the raw scrollback ring.
func (r *Runtime) GetStyledOutput(ctx context.Context, handle ports.RuntimeHandle, lines int) (string, error) {
	if lines <= 0 {
		return "", fmt.Errorf("conpty: lines must be > 0")
	}
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return "", fmt.Errorf("conpty: resolve runtime %q for styled output: %w", handle.ID, err)
	}
	if sess == nil {
		return "", fmt.Errorf("conpty: session %q not found", handle.ID)
	}
	protocolVersion, err := r.resolveHostProtocol(ctx, sess)
	if err != nil {
		return "", err
	}
	if protocolVersion < conPTYStyledOutputProtocolVersion {
		return "", fmt.Errorf("conpty: pty-host protocol version %d: %w",
			protocolVersion, ports.ErrStyledTerminalOutputUnavailable)
	}
	return clientGetStyledOutput(ctx, sess.addr, lines)
}

// resolveHostProtocol negotiates capabilities when a daemon adopts a detached
// pty-host from the recovery registry. Hosts created by this Runtime already
// have a known version. Older hosts omit protocolVersion from MsgStatusRes, so
// they resolve to version zero without receiving an unsupported styled-output
// request or incurring that request's timeout on every drain poll.
func (r *Runtime) resolveHostProtocol(ctx context.Context, sess *hostSession) (int, error) {
	r.mu.Lock()
	if sess.protocolResolved {
		version := sess.protocolVersion
		r.mu.Unlock()
		return version, nil
	}
	r.mu.Unlock()

	status, hostAlive, err := clientStatusContext(ctx, sess.addr)
	if err != nil {
		return 0, fmt.Errorf("conpty: negotiate pty-host protocol: %w", err)
	}
	if !hostAlive {
		return 0, errors.New("conpty: negotiate pty-host protocol: host is not reachable")
	}

	r.mu.Lock()
	if !sess.protocolResolved {
		sess.protocolVersion = status.ProtocolVersion
		sess.protocolResolved = true
	}
	version := sess.protocolVersion
	r.mu.Unlock()
	return version, nil
}

// resolveWithEvidence looks up a session by id: first the in-memory map, then
// the B2 registry (for daemon-restart recovery). It returns nil only when a
// complete, uncancelled registry scan proves the session is absent.
func (r *Runtime) resolveWithEvidence(ctx context.Context, id string) (*hostSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	sess, exists := r.sessions[id]
	r.mu.Unlock()
	if sess != nil {
		return sess, nil
	}
	if exists {
		return nil, errors.New("conpty: runtime creation is still unresolved")
	}

	// Registry fallback: scan for the entry by session id.
	entries, complete, err := ptyregistry.Scan(ctx)
	if err != nil {
		return nil, err
	}
	if !complete {
		return nil, errors.New("conpty: pty registry scan incomplete")
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.SessionID != id {
			continue
		}
		// Re-populate the map so subsequent calls skip the file scan.
		recovered := &hostSession{
			addr: e.PipePath, pid: e.PtyHostPID, processIdentity: e.HostIdentity,
			launchID: e.LaunchID, treeReleased: e.TreeReleased,
		}
		r.mu.Lock()
		// Only store if another goroutine hasn't beaten us.
		if r.sessions[id] == nil {
			r.sessions[id] = recovered
		} else {
			recovered = r.sessions[id]
		}
		r.mu.Unlock()
		return recovered, nil
	}
	return nil, nil
}

func registryEntry(sessionID string, sess *hostSession) ptyregistry.Entry {
	return ptyregistry.Entry{
		SessionID: sessionID, PtyHostPID: sess.pid, PipePath: sess.addr,
		LaunchID: sess.launchID, HostIdentity: sess.processIdentity, TreeReleased: sess.treeReleased,
		RegisteredAt: time.Now().UTC().Format(time.RFC3339),
	}
}

var _ ports.TerminalForegroundWatcher = (*Runtime)(nil)

// WatchTerminalForeground streams the host's foreground program and activity.
func (r *Runtime) WatchTerminalForeground(ctx context.Context, handle ports.RuntimeHandle, fn func(ports.TerminalForeground)) error {
	// ConPTY has no process groups, so its host would hold the watch open
	// without ever sending a reading.
	if goruntime.GOOS == "windows" {
		return fmt.Errorf("conpty: no foreground process group on windows: %w", ports.ErrTerminalForegroundUnavailable)
	}
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return fmt.Errorf("conpty: resolve runtime %q for foreground: %w", handle.ID, err)
	}
	if sess == nil {
		return fmt.Errorf("conpty: session %q not found: %w", handle.ID, ports.ErrTerminalForegroundUnavailable)
	}
	protocolVersion, err := r.resolveHostProtocol(ctx, sess)
	if err != nil {
		return err
	}
	if protocolVersion < conPTYForegroundProtocolVersion {
		return fmt.Errorf("conpty: pty-host protocol version %d: %w", protocolVersion, ports.ErrTerminalForegroundUnavailable)
	}
	return clientWatchForeground(ctx, sess.addr, func(state ForegroundPayload) {
		fn(ports.TerminalForeground{PGID: state.PGID, Argv: state.Argv, Busy: state.Busy, EchoOnly: state.EchoOnly})
	})
}

var _ ports.TerminalTitleWatcher = (*Runtime)(nil)

// WatchTerminalTitle streams the title the host's program last set.
func (r *Runtime) WatchTerminalTitle(ctx context.Context, handle ports.RuntimeHandle, fn func(string)) error {
	sess, err := r.resolveWithEvidence(ctx, handle.ID)
	if err != nil {
		return fmt.Errorf("conpty: resolve runtime %q for title: %w", handle.ID, err)
	}
	if sess == nil {
		return fmt.Errorf("conpty: session %q not found: %w", handle.ID, ports.ErrTerminalTitleUnavailable)
	}
	protocolVersion, err := r.resolveHostProtocol(ctx, sess)
	if err != nil {
		return err
	}
	if protocolVersion < conPTYTitleProtocolVersion {
		return fmt.Errorf("conpty: pty-host protocol version %d: %w", protocolVersion, ports.ErrTerminalTitleUnavailable)
	}
	return clientWatchTitle(ctx, sess.addr, func(state TitlePayload) { fn(state.Title) })
}
