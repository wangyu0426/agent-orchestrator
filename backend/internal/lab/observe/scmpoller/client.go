package scmpoller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/observe/scmjobs"
)

// Client is an scmjobs.Executor that sends jobs to a poller process. It is
// bound to exactly one source generation, bounds its own queue, backs off
// while the provider is rate limited, validates every result and can be
// revoked, after which it answers nothing.
type Client struct {
	// Path is the poller's job socket.
	Path string
	// Generation is the only source generation this client speaks for.
	Generation string
	// PeerUID is the uid the poller process must run as.
	PeerUID uint32
	// Timeout bounds one job round trip; zero means 60s.
	Timeout time.Duration
	// MaxInFlight caps concurrent jobs (zero means 4); MaxQueued caps jobs
	// waiting for a slot (zero means 16). A job beyond both fails with
	// ErrQueueFull instead of waiting without bound.
	MaxInFlight int
	MaxQueued   int
	// MaxCooldown clamps a provider's retry hint; zero means 15 minutes.
	MaxCooldown time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	once     sync.Once
	slots    chan struct{}
	queued   atomic.Int64
	revoked  atomic.Bool
	mu       sync.Mutex
	cooldown time.Time
	hint     *RateLimitError
}

func (c *Client) init() {
	c.once.Do(func() {
		n := c.MaxInFlight
		if n <= 0 {
			n = 4
		}
		c.slots = make(chan struct{}, n)
	})
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Revoke permanently disables the client. Jobs in flight finish on the wire
// but their results are discarded.
func (c *Client) Revoke() { c.revoked.Store(true) }

// GenerationID returns the generation this client is bound to.
func (c *Client) GenerationID() string { return c.Generation }

// Execute sends one job and returns its validated result. A non-nil error
// means the job was not answered (transport, rejection, malformed or
// revoked); a provider failure is in Result.Err as for every executor.
func (c *Client) Execute(ctx context.Context, job scmjobs.Job) (scmjobs.Result, error) {
	c.init()
	if err := job.Validate(); err != nil {
		return scmjobs.Result{}, err
	}
	if c.revoked.Load() {
		return scmjobs.Result{}, ErrRevoked
	}
	if job.SourceGeneration != c.Generation {
		return scmjobs.Result{}, fmt.Errorf("%w: %q", scmjobs.ErrUnknownSource, job.SourceGeneration)
	}
	if res, ok := c.cooldownResult(job); ok {
		return res, nil
	}
	maxQ := c.MaxQueued
	if maxQ <= 0 {
		maxQ = 16
	}
	if c.queued.Add(1) > int64(maxQ)+int64(cap(c.slots)) {
		c.queued.Add(-1)
		return scmjobs.Result{}, ErrQueueFull
	}
	defer c.queued.Add(-1)
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return scmjobs.Result{}, ctx.Err()
	}

	if c.revoked.Load() {
		return scmjobs.Result{}, ErrRevoked // revoked while queued: never dial the old poller
	}
	// A request ahead of this one may have started a cooldown while it waited.
	if res, ok := c.cooldownResult(job); ok {
		return res, nil
	}
	res, err := c.roundTrip(ctx, job)
	if err != nil {
		return scmjobs.Result{}, err
	}
	if c.revoked.Load() {
		return scmjobs.Result{}, ErrRevoked // the generation was revoked mid-flight
	}
	res, err = scmjobs.CheckResult(job, res)
	if err != nil {
		return scmjobs.Result{}, err
	}
	c.noteRateLimit(res.Err)
	return res, nil
}

func (c *Client) cooldownResult(job scmjobs.Job) (scmjobs.Result, bool) {
	rl := c.activeCooldown()
	if rl == nil {
		return scmjobs.Result{}, false
	}
	return scmjobs.Result{JobID: job.ID, Operation: job.Operation, SourceGeneration: job.SourceGeneration, Err: rl}, true
}

func (c *Client) roundTrip(ctx context.Context, job scmjobs.Job) (scmjobs.Result, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	var d net.Dialer
	dialCtx, cancelDial := context.WithTimeout(ctx, timeout)
	conn, err := d.DialContext(dialCtx, "unix", c.Path)
	cancelDial()
	if err != nil {
		return scmjobs.Result{}, fmt.Errorf("%w: %w", ErrTransport, err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	if uid, err := peerUID(conn); err != nil {
		return scmjobs.Result{}, fmt.Errorf("%w: %w", ErrInvalidPeer, err)
	} else if uid != c.PeerUID {
		return scmjobs.Result{}, fmt.Errorf("%w: poller runs as uid %d", ErrInvalidPeer, uid)
	}
	if err := writeFrame(conn, request{Job: job}); err != nil {
		return scmjobs.Result{}, wrapIO(err)
	}
	var resp response
	if err := readFrame(conn, &resp); err != nil {
		return scmjobs.Result{}, wrapIO(err)
	}
	if resp.Result == nil {
		if resp.Reject == "" {
			return scmjobs.Result{}, fmt.Errorf("%w: empty response", ErrMalformed)
		}
		if s, ok := rejectSentinels[resp.RejectCode]; ok {
			return scmjobs.Result{}, fmt.Errorf("%w: %s", s, resp.Reject)
		}
		return scmjobs.Result{}, fmt.Errorf("%w: %s", ErrRemote, resp.Reject)
	}
	if resp.Reject != "" {
		return scmjobs.Result{}, fmt.Errorf("%w: result and rejection", ErrMalformed)
	}
	return resp.Result.decode(), nil
}

func wrapIO(err error) error {
	if errors.Is(err, ErrMalformed) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrTransport, err)
}

const defaultCooldown = 30 * time.Second

func (c *Client) activeCooldown() *RateLimitError {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.hint == nil || !now.Before(c.cooldown) {
		return nil
	}
	return &RateLimitError{Message: "poller cooling down: " + c.hint.Message, RetryAfter: c.cooldown.Sub(now), ResetAt: c.cooldown}
}

// noteRateLimit starts a cooldown from a provider rate-limit outcome, using
// its retry hint (clamped) or a default, so the poller is not asked again
// before the provider says it may be.
func (c *Client) noteRateLimit(err error) {
	var rl rateLimitHints
	if !errors.As(err, &rl) {
		return
	}
	now := c.now()
	wait := rl.GetRetryAfter()
	if wait <= 0 {
		if reset := rl.GetResetAt(); reset.After(now) {
			wait = reset.Sub(now)
		}
	}
	if wait <= 0 {
		wait = defaultCooldown
	}
	limit := c.MaxCooldown
	if limit <= 0 {
		limit = 15 * time.Minute
	}
	if wait > limit {
		wait = limit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if until := now.Add(wait); until.After(c.cooldown) {
		c.cooldown, c.hint = until, &RateLimitError{Message: err.Error()}
	}
}
