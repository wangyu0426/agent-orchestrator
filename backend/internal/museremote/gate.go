package museremote

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// Snapshot is an immutable value copy of one dispatch record. Callers
// never receive a mutable pointer into pool state, so state and its
// observation are always published atomically together.
type Snapshot struct {
	Envelope   Envelope
	Turn       TurnState
	Milestone  Milestone
	Observed   *ObservedPR
	Resolution *OwnerResolution
}

// Occupied reports whether this dispatch still holds the external pool
// slot. Only verified merge or audited owner resolution releases it.
func (s Snapshot) Occupied() bool {
	return !s.Milestone.ReleasesOccupancy()
}

type record struct {
	envelope   Envelope
	turn       TurnState
	milestone  Milestone
	observed   *ObservedPR
	resolution *OwnerResolution
}

func (r *record) snapshot() Snapshot {
	snap := Snapshot{Envelope: r.envelope, Turn: r.turn, Milestone: r.milestone}
	if r.observed != nil {
		observed := *r.observed
		snap.Observed = &observed
	}
	if r.resolution != nil {
		resolution := *r.resolution
		snap.Resolution = &resolution
	}
	return snap
}

// Pool enforces concurrency one for the single remote worker account
// and owns every dispatch transition under one mutex. Ownership,
// transition validation, and evidence publication are atomic: a
// snapshot can never observe a terminal milestone without the
// observation or resolution that produced it.
//
// This in-memory pool defines semantics only. Live dispatch must back
// occupancy and ownership with the durable delegated journal (#153) so
// daemon restart still sees the in-flight or held dispatch, refuses a
// second one, and cannot replay previously bound PR evidence.
type Pool struct {
	mu      sync.Mutex
	cfg     Config
	records map[string]*record
	active  string
	// branchOwners binds repository+branch ownership to one dispatch
	// identity for the life of the pool, including after occupancy
	// release, so a later dispatch cannot reuse a branch whose PR
	// evidence could be replayed against it.
	branchOwners map[string]string
	// prOwners binds repository+PR number to the first dispatch it was
	// successfully observed for. The same dispatch may reconcile/rework
	// on its original PR; no other dispatch may bind that PR.
	prOwners map[string]string
}

// NewPool returns an empty pool for the contract configuration.
func NewPool(cfg Config) *Pool {
	return &Pool{
		cfg:          cfg,
		records:      make(map[string]*record),
		branchOwners: make(map[string]string),
		prOwners:     make(map[string]string),
	}
}

func branchOwnershipKey(repository, branch string) string {
	return strings.ToLower(repository) + "\x00" + branch
}

func prOwnershipKey(repository string, number int) string {
	return fmt.Sprintf("%s\x00#%d", strings.ToLower(repository), number)
}

// Begin validates the envelope, claims occupancy, and records dispatch
// intent atomically. It fails while another dispatch occupies the pool,
// including turn-ended, awaiting-approval, unknown, draft-ACK,
// reviewable, approved, and closed-unmerged dispatches. Duplicate
// idempotency keys and reuse of a previously owned repository/branch
// are rejected rather than dispatched: branch ownership is unique per
// dispatch identity, so stale PR evidence from an earlier dispatch
// cannot complete a later one.
func (p *Pool) Begin(env Envelope) (Snapshot, error) {
	if err := env.Validate(p.cfg); err != nil {
		return Snapshot{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.records[env.IdempotencyKey]; exists {
		return Snapshot{}, fmt.Errorf("muse remote dispatch %q already recorded; reconcile instead of redispatching", env.IdempotencyKey)
	}
	if owner, exists := p.branchOwners[branchOwnershipKey(env.Repository, env.Branch)]; exists {
		return Snapshot{}, fmt.Errorf(
			"muse remote branch %q in %s already owned by dispatch %s; branch ownership cannot be reused by a different dispatch",
			env.Branch, env.Repository, p.records[owner].envelope.TaskID)
	}
	if p.active != "" {
		holder := p.records[p.active]
		return Snapshot{}, fmt.Errorf(
			"muse remote worker occupied by dispatch %s (turn %s, milestone %s); occupancy releases only on verified merge or audited owner resolution",
			holder.envelope.TaskID, holder.turn, holder.milestone)
	}
	rec := &record{envelope: env, turn: TurnSubmitted, milestone: MilestoneNone}
	p.records[env.IdempotencyKey] = rec
	p.branchOwners[branchOwnershipKey(env.Repository, env.Branch)] = env.IdempotencyKey
	p.active = env.IdempotencyKey
	return rec.snapshot(), nil
}

// Snapshot returns a value copy of one dispatch record.
func (p *Pool) Snapshot(idempotencyKey string) (Snapshot, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.records[idempotencyKey]
	if !ok {
		return Snapshot{}, false
	}
	return rec.snapshot(), true
}

// OutcomeKind classifies one ACP transport prompt result. Transport
// outcomes carry no delivery evidence by construction: evidence comes
// only from independently observed SCM facts via Observe.
type OutcomeKind string

const (
	// OutcomeTurnEnded: ACP end_turn. Asynchronous background messages
	// or human decision widgets may still follow; this is not delivery,
	// liveness, completion, or occupancy release.
	OutcomeTurnEnded OutcomeKind = "turn_ended"
	// OutcomeAwaitingApproval: blocked on human approval remotely.
	OutcomeAwaitingApproval OutcomeKind = "awaiting_approval"
	// OutcomeNotSubmitted: proof the prompt never reached the worker.
	OutcomeNotSubmitted OutcomeKind = "not_submitted"
	// OutcomeUnknown: anything ambiguous after possible submission.
	OutcomeUnknown OutcomeKind = "unknown"
)

// Outcome is one transport result. There is deliberately no evidence
// field: the ACP transport must not supply authoritative delivery
// evidence.
type Outcome struct {
	Kind OutcomeKind
}

// Transport is the communication-only ACP seam. Implementations speak
// ACP to the local adapter process; they execute nothing locally, hold
// no repository credentials, and never auto-approve remote requests.
type Transport interface {
	Prompt(ctx context.Context, env Envelope) (Outcome, error)
}

// FakeTransport is a deterministic Transport for contract tests. It is
// not a Muse session and must never be registered as a live worker.
type FakeTransport struct {
	Outcome Outcome
	Err     error

	mu    sync.Mutex
	calls int
}

// Prompt returns the configured outcome.
func (f *FakeTransport) Prompt(_ context.Context, _ Envelope) (Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.Outcome, f.Err
}

// Calls reports how many prompts were attempted.
func (f *FakeTransport) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// Dispatch begins a dispatch, prompts through the transport outside the
// pool lock, then records the outcome atomically. It never retries and
// never releases occupancy: every outcome, including turn-ended and
// proven-not-submitted, retains the slot until verified merge or
// audited owner resolution reconciles the dispatch.
func (p *Pool) Dispatch(ctx context.Context, transport Transport, env Envelope) (Snapshot, error) {
	if _, err := p.Begin(env); err != nil {
		return Snapshot{}, err
	}
	outcome, err := transport.Prompt(ctx, env)
	if err != nil {
		snap, recordErr := p.recordOutcome(env.IdempotencyKey, Outcome{Kind: OutcomeUnknown})
		if recordErr != nil {
			return snap, recordErr
		}
		return snap, fmt.Errorf("muse remote transport outcome unknown, held for reconciliation: %w", err)
	}
	return p.recordOutcome(env.IdempotencyKey, outcome)
}

func (p *Pool) recordOutcome(idempotencyKey string, outcome Outcome) (Snapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.records[idempotencyKey]
	if !ok {
		return Snapshot{}, fmt.Errorf("muse remote dispatch %q not recorded", idempotencyKey)
	}
	var next TurnState
	switch outcome.Kind {
	case OutcomeTurnEnded:
		next = TurnEnded
	case OutcomeAwaitingApproval:
		next = TurnAwaitingApproval
	case OutcomeNotSubmitted:
		next = TurnNotSubmitted
	case OutcomeUnknown:
		next = TurnUnknown
	default:
		return rec.snapshot(), fmt.Errorf("unknown muse remote outcome kind %q", outcome.Kind)
	}
	if rec.turn != TurnSubmitted && rec.turn != TurnAwaitingApproval {
		return rec.snapshot(), fmt.Errorf(
			"muse remote dispatch %s: invalid turn transition %s -> %s",
			rec.envelope.TaskID, rec.turn, next)
	}
	rec.turn = next
	if next == TurnUnknown && !rec.milestone.ReleasesOccupancy() {
		rec.milestone = MilestoneUnknownHeld
	}
	return rec.snapshot(), nil
}

// Observe reconciles one dispatch against independently observed SCM
// facts. Classification, milestone, and observation are published in
// one critical section. A mismatched observation holds the dispatch as
// unknown and returns an error; it never completes or releases it.
// A PR binds to the first dispatch it is successfully observed for:
// replaying that PR against a different dispatch is rejected and held,
// while the owning dispatch may keep reconciling/reworking on its
// original PR. Approval is pinned to the observed head: a later
// observation at a different head without fresh approval downgrades
// back to reviewable.
func (p *Pool) Observe(idempotencyKey string, obs ObservedPR) (Snapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.records[idempotencyKey]
	if !ok {
		return Snapshot{}, fmt.Errorf("muse remote dispatch %q not recorded", idempotencyKey)
	}
	if rec.milestone.ReleasesOccupancy() {
		return rec.snapshot(), fmt.Errorf(
			"muse remote dispatch %s already %s; observation cannot reopen it",
			rec.envelope.TaskID, rec.milestone)
	}
	milestone, err := ClassifyObservation(p.cfg, rec.envelope, obs)
	if err != nil {
		rec.milestone = MilestoneUnknownHeld
		return rec.snapshot(), err
	}
	prKey := prOwnershipKey(obs.Repository, obs.Number)
	if owner, exists := p.prOwners[prKey]; exists && owner != idempotencyKey {
		rec.milestone = MilestoneUnknownHeld
		return rec.snapshot(), fmt.Errorf(
			"observed PR #%d in %s already bound to dispatch %s; stale evidence cannot complete dispatch %s",
			obs.Number, obs.Repository, p.records[owner].envelope.TaskID, rec.envelope.TaskID)
	}
	p.prOwners[prKey] = idempotencyKey
	observed := obs
	rec.observed = &observed
	rec.milestone = milestone
	if milestone.ReleasesOccupancy() && p.active == idempotencyKey {
		p.active = ""
	}
	return rec.snapshot(), nil
}

// ObserveCandidates reconciles against every candidate PR the observer
// found. Zero candidates leaves the dispatch held with no milestone
// change; more than one matching candidate is ambiguous and holds it.
// Ambiguity never binds a PR by guessing.
func (p *Pool) ObserveCandidates(idempotencyKey string, candidates []ObservedPR) (Snapshot, error) {
	p.mu.Lock()
	rec, ok := p.records[idempotencyKey]
	if !ok {
		p.mu.Unlock()
		return Snapshot{}, fmt.Errorf("muse remote dispatch %q not recorded", idempotencyKey)
	}
	env := rec.envelope
	p.mu.Unlock()

	var matching []ObservedPR
	for _, candidate := range candidates {
		if _, err := ClassifyObservation(p.cfg, env, candidate); err == nil {
			matching = append(matching, candidate)
		}
	}
	switch len(matching) {
	case 0:
		snap, _ := p.Snapshot(idempotencyKey)
		return snap, fmt.Errorf("no observed PR matches dispatch %s; held for reconciliation", env.TaskID)
	case 1:
		return p.Observe(idempotencyKey, matching[0])
	default:
		p.mu.Lock()
		defer p.mu.Unlock()
		rec = p.records[idempotencyKey]
		if !rec.milestone.ReleasesOccupancy() {
			rec.milestone = MilestoneUnknownHeld
		}
		return rec.snapshot(), fmt.Errorf(
			"%d observed PRs match dispatch %s; ambiguous, held for operator decision",
			len(matching), env.TaskID)
	}
}

// ResolveByOwner ends occupancy by explicit audited owner resolution.
// It is the only non-merge release path.
func (p *Pool) ResolveByOwner(idempotencyKey string, resolution OwnerResolution) (Snapshot, error) {
	if err := resolution.validate(); err != nil {
		return Snapshot{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.records[idempotencyKey]
	if !ok {
		return Snapshot{}, fmt.Errorf("muse remote dispatch %q not recorded", idempotencyKey)
	}
	if rec.milestone.ReleasesOccupancy() {
		return rec.snapshot(), fmt.Errorf(
			"muse remote dispatch %s already %s", rec.envelope.TaskID, rec.milestone)
	}
	resolved := resolution
	rec.resolution = &resolved
	rec.milestone = MilestoneOwnerResolved
	if p.active == idempotencyKey {
		p.active = ""
	}
	return rec.snapshot(), nil
}
