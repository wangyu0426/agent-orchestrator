package scmpoller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/observe/scmjobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Mode is how one scope's reads are answered.
type Mode string

// The migration ladder: embedded by default, then shadow (embedded answers,
// the poller is compared and discarded), then isolated (the poller answers).
const (
	ModeEmbedded Mode = "embedded"
	ModeShadow   Mode = "shadow"
	ModeIsolated Mode = "isolated"
)

// Scope is the unit of opt-in: a provider and host, such as "github/github.com".
type Scope string

// ScopeOf returns the scope a repository's reads belong to.
func ScopeOf(r ports.SCMRepo) Scope { return Scope(r.Provider + "/" + r.Host) }

// Errors returned by Controller.
var (
	ErrSimultaneousSources = errors.New("scmpoller: another source generation is active")
	ErrNoSource            = errors.New("scmpoller: no source attached")
	ErrUnsupportedScope    = errors.New("scmpoller: scope not supported for isolation")
	ErrNoShadowEvidence    = errors.New("scmpoller: scope lacks clean shadow evidence")
	ErrUnhealthy           = errors.New("scmpoller: source unhealthy")
)

// Source is a revocable poller executor bound to one generation.
type Source interface {
	scmjobs.Executor
	GenerationID() string
	Revoke()
}

// RefreshRequest asks the daemon to re-read subjects whose last answer came
// from a poller generation that is no longer trusted. All is set when the
// affected set outgrew tracking, meaning every subject in the scope.
type RefreshRequest struct {
	Scope Scope
	Repos []ports.SCMRepo
	All   bool
}

// Config configures a Controller.
type Config struct {
	// Embedded is the authoritative in-process executor and the fallback.
	Embedded scmjobs.Executor
	// EmbeddedGeneration is the generation callers stamp on their jobs; the
	// controller rewrites it per route and restores it in the result.
	EmbeddedGeneration string
	// Supported reports whether a scope may be isolated; nil allows only
	// GitHub. GitLab and anything else stay embedded.
	Supported func(Scope) bool
	// MinShadowMatches is the number of matching shadow comparisons, with no
	// mismatch, a scope needs before it may be isolated; zero means 3.
	MinShadowMatches int
	// FailureThreshold is the consecutive transport or validation failures
	// that make the source unhealthy; zero means 3.
	FailureThreshold int
	// AutoFallback makes an unhealthy source revert on its own. Off by
	// default: fallback is then an explicit Fallback call.
	AutoFallback bool
	// MaxTracked bounds the subjects remembered per scope for refresh; zero
	// means 1024.
	MaxTracked int
	// ShadowTimeout bounds one shadow comparison; zero means 5s.
	ShadowTimeout time.Duration
	// Refresh receives the affected subjects after a revoke. It runs after the
	// scope is already reading embedded.
	Refresh func(context.Context, RefreshRequest)
}

// Health is the poller's observed state.
type Health struct {
	Attached            bool
	Generation          string
	Healthy             bool
	ConsecutiveFailures int
	LastError           string
}

// ScopeStatus is one scope's mode and shadow evidence.
type ScopeStatus struct {
	Mode       Mode
	Matches    int
	Mismatches int
}

type scopeState struct {
	mode       Mode
	epoch      uint64 // bumped on every revocation; a stale-epoch answer is dropped
	matches    int
	mismatches int
	shadow     *scmjobs.Shadow
	touched    map[string]ports.SCMRepo
	overflow   bool
}

// Controller routes jobs per scope and owns the source lifecycle. It is an
// scmjobs.Executor that answers jobs stamped with EmbeddedGeneration.
type Controller struct {
	cfg Config

	mu       sync.Mutex
	src      Source
	failures int
	lastErr  string
	scopes   map[Scope]*scopeState
}

// NewController returns a controller in the default, all-embedded state.
func NewController(cfg Config) (*Controller, error) {
	if cfg.Embedded == nil || cfg.EmbeddedGeneration == "" {
		return nil, fmt.Errorf("%w: embedded executor and generation are required", scmjobs.ErrInvalidJob)
	}
	if cfg.MinShadowMatches <= 0 {
		cfg.MinShadowMatches = 3
	}
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = 3
	}
	if cfg.MaxTracked <= 0 {
		cfg.MaxTracked = 1024
	}
	if cfg.ShadowTimeout <= 0 {
		cfg.ShadowTimeout = 5 * time.Second
	}
	if cfg.Supported == nil {
		cfg.Supported = func(s Scope) bool { return len(s) >= 7 && s[:7] == "github/" }
	}
	return &Controller{cfg: cfg, scopes: map[Scope]*scopeState{}}, nil
}

func (c *Controller) scope(s Scope) *scopeState {
	st := c.scopes[s]
	if st == nil {
		st = &scopeState{mode: ModeEmbedded, touched: map[string]ports.SCMRepo{}}
		c.scopes[s] = st
	}
	return st
}

// Attach makes src the one active source generation. A second attach while one
// is active is refused: replacing a source goes through Upgrade, which revokes
// the old generation first.
func (c *Controller) Attach(src Source) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.src != nil {
		return fmt.Errorf("%w: %q", ErrSimultaneousSources, c.src.GenerationID())
	}
	if src == nil || src.GenerationID() == "" || src.GenerationID() == c.cfg.EmbeddedGeneration {
		return fmt.Errorf("%w: source generation must be distinct and non-empty", scmjobs.ErrInvalidJob)
	}
	c.src, c.failures, c.lastErr = src, 0, ""
	return nil
}

// SetMode moves one scope along the ladder. Shadow and isolated need an
// attached source and a supported scope; isolated also needs a healthy source
// and clean shadow evidence for the scope. Going back to embedded is always
// allowed and refreshes the scope's subjects.
func (c *Controller) SetMode(ctx context.Context, scope Scope, mode Mode) error {
	c.mu.Lock()
	st := c.scope(scope)
	switch mode {
	case ModeEmbedded:
		req, ok := c.revertScopeLocked(scope, st)
		c.mu.Unlock()
		if ok {
			c.refresh(ctx, req)
		}
		return nil
	case ModeShadow, ModeIsolated:
	default:
		c.mu.Unlock()
		return fmt.Errorf("%w: mode %q", scmjobs.ErrInvalidJob, mode)
	}
	defer c.mu.Unlock()
	if c.src == nil {
		return ErrNoSource
	}
	if !c.cfg.Supported(scope) {
		return fmt.Errorf("%w: %s", ErrUnsupportedScope, scope)
	}
	if mode == ModeIsolated {
		if c.failures >= c.cfg.FailureThreshold {
			return ErrUnhealthy
		}
		if st.matches < c.cfg.MinShadowMatches || st.mismatches > 0 {
			return fmt.Errorf("%w: %s has %d matches, %d mismatches", ErrNoShadowEvidence, scope, st.matches, st.mismatches)
		}
	}
	if mode == ModeShadow && st.mode != ModeShadow {
		st.matches, st.mismatches = 0, 0
		st.shadow = c.newShadow(scope)
	}
	st.mode = mode
	return nil
}

func (c *Controller) newShadow(scope Scope) *scmjobs.Shadow {
	sh := &scmjobs.Shadow{
		Primary:   c.cfg.Embedded,
		Candidate: &stamped{exec: c.src, gen: c.src.GenerationID()},
		Timeout:   c.cfg.ShadowTimeout,
	}
	sh.Record = func(cmp scmjobs.Comparison) {
		c.mu.Lock()
		defer c.mu.Unlock()
		st := c.scope(scope)
		if st.shadow != sh {
			return // from a shadow run that has since been reverted or replaced
		}
		if cmp.Match {
			st.matches++
		} else {
			st.mismatches++
		}
	}
	return sh
}

// revertScopeLocked sets the scope embedded, invalidates answers still in
// flight and collects what must be refreshed. It reports whether anything was
// answered by the poller.
func (c *Controller) revertScopeLocked(scope Scope, st *scopeState) (RefreshRequest, bool) {
	was := st.mode
	st.mode, st.shadow = ModeEmbedded, nil
	st.matches, st.mismatches = 0, 0
	st.epoch++
	if was != ModeIsolated && len(st.touched) == 0 && !st.overflow {
		return RefreshRequest{}, false
	}
	req := RefreshRequest{Scope: scope, All: st.overflow}
	for _, r := range st.touched {
		req.Repos = append(req.Repos, r)
	}
	st.touched, st.overflow = map[string]ports.SCMRepo{}, false
	return req, len(req.Repos) > 0 || req.All
}

func (c *Controller) refresh(ctx context.Context, req RefreshRequest) {
	if c.cfg.Refresh != nil {
		c.cfg.Refresh(ctx, req)
	}
}

// Fallback is the explicit revert: the active generation is revoked first, so
// nothing it still holds can answer, every scope then reads embedded, and the
// affected subjects are refreshed. It is safe with no source attached.
func (c *Controller) Fallback(ctx context.Context, reason string) {
	c.mu.Lock()
	src := c.src
	c.src = nil
	var reqs []RefreshRequest
	if src != nil {
		src.Revoke() // before any scope changes mode
	}
	for scope, st := range c.scopes {
		if req, ok := c.revertScopeLocked(scope, st); ok {
			reqs = append(reqs, req)
		}
	}
	c.lastErr = reason
	c.mu.Unlock()
	for _, r := range reqs {
		c.refresh(ctx, r)
	}
}

// Upgrade replaces the source: the old generation is revoked and its scopes
// read embedded and are refreshed, then next becomes the active source. Scopes
// must earn shadow evidence again before they are isolated on the new one.
func (c *Controller) Upgrade(ctx context.Context, next Source) error {
	c.Fallback(ctx, "upgrade")
	return c.Attach(next)
}

// Health reports the source's observed state.
func (c *Controller) Health() Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := Health{Attached: c.src != nil, ConsecutiveFailures: c.failures, LastError: c.lastErr}
	if c.src != nil {
		h.Generation = c.src.GenerationID()
		h.Healthy = c.failures < c.cfg.FailureThreshold
	}
	return h
}

// Status reports one scope.
func (c *Controller) Status(scope Scope) ScopeStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.scope(scope)
	return ScopeStatus{Mode: st.mode, Matches: st.matches, Mismatches: st.mismatches}
}

// stamped runs a job as another generation and restores the caller's stamp in
// the answer, so the poller's generation never leaks into the observer.
type stamped struct {
	exec scmjobs.Executor
	gen  string
}

func (s *stamped) Execute(ctx context.Context, job scmjobs.Job) (scmjobs.Result, error) {
	caller := job.SourceGeneration
	job.SourceGeneration = s.gen
	res, err := s.exec.Execute(ctx, job)
	if err == nil {
		res.SourceGeneration = caller
	}
	return res, err
}

// Execute answers a job from the route its scope selects.
func (c *Controller) Execute(ctx context.Context, job scmjobs.Job) (scmjobs.Result, error) {
	if job.SourceGeneration != c.cfg.EmbeddedGeneration {
		if err := job.Validate(); err != nil {
			return scmjobs.Result{}, err
		}
		return scmjobs.Result{}, fmt.Errorf("%w: %q", scmjobs.ErrUnknownSource, job.SourceGeneration)
	}
	scope := ScopeOf(job.Repo)
	c.mu.Lock()
	st := c.scope(scope)
	mode, epoch, src, shadow := st.mode, st.epoch, c.src, st.shadow
	c.mu.Unlock()

	switch {
	case mode == ModeShadow && shadow != nil:
		return shadow.Execute(ctx, job)
	case mode == ModeIsolated && src != nil:
		return c.isolated(ctx, scope, epoch, src, job)
	}
	return c.cfg.Embedded.Execute(ctx, job)
}

func (c *Controller) isolated(ctx context.Context, scope Scope, epoch uint64, src Source, job scmjobs.Job) (scmjobs.Result, error) {
	callerGen := job.SourceGeneration
	job.SourceGeneration = src.GenerationID()
	res, err := src.Execute(ctx, job)

	c.mu.Lock()
	st := c.scope(scope)
	if c.src != src || st.epoch != epoch || st.mode != ModeIsolated {
		c.mu.Unlock()
		return scmjobs.Result{}, ErrRevoked // revoked while the job ran: discard
	}
	fallback := false
	if err != nil && peerFault(err) {
		c.failures++
		c.lastErr = err.Error()
		fallback = c.cfg.AutoFallback && c.failures >= c.cfg.FailureThreshold
	} else if err == nil {
		c.failures = 0
		c.track(st, job.Repo)
	}
	c.mu.Unlock()
	if fallback {
		c.Fallback(ctx, "unhealthy: "+err.Error())
	}
	if err != nil {
		return scmjobs.Result{}, err
	}
	res.SourceGeneration = callerGen
	return res, nil
}

// peerFault is a failure of the poller process or its answer, as opposed to a
// rejection of the job itself or a provider outcome.
func peerFault(err error) bool {
	return errors.Is(err, ErrTransport) || errors.Is(err, ErrMalformed) || errors.Is(err, ErrInvalidPeer) ||
		errors.Is(err, scmjobs.ErrResultMismatch) || errors.Is(err, scmjobs.ErrCrossRepo) || errors.Is(err, ErrRemote) ||
		errors.Is(err, scmjobs.ErrUnknownSource)
}

func (c *Controller) track(st *scopeState, repo ports.SCMRepo) {
	if st.overflow {
		return
	}
	if _, ok := st.touched[repo.Repo]; ok {
		return
	}
	if len(st.touched) >= c.cfg.MaxTracked {
		st.overflow = true
		st.touched = map[string]ports.SCMRepo{}
		return
	}
	st.touched[repo.Repo] = repo
}
