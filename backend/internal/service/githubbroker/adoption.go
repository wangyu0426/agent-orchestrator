package githubbroker

import (
	"context"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
)

// AuthRejectReasonAdoptionHeld indicates the grant could not be proven valid
// during daemon replacement adoption. Unknown means hold: the grant is neither
// honored nor destroyed until a later adoption pass proves or revokes it.
const AuthRejectReasonAdoptionHeld = "adoption_held"

// AdoptionFacts are the durable facts a replacement daemon uses to decide
// whether a persisted grant may be honored. A resolver must derive them from
// durable state only, never from the worker or its environment.
type AdoptionFacts struct {
	// Found is false when the session no longer exists.
	Found bool
	// Authority is true when the session kind may hold a broker grant.
	Authority bool
	// Active is true while the session is not terminated or confirmed exited.
	Active bool
	// ProjectID is the session's current project.
	ProjectID domain.ProjectID
	// ProjectActive is true when the registered project still exists, unarchived.
	ProjectActive bool
	// Repos are "owner/repo" values the project binds exactly once.
	Repos []string
	// Branches are the session's registered worktree branch bindings.
	Branches map[string]RepositoryBranch
}

// AdoptionResolver reads AdoptionFacts for one session. A returned error means
// the facts are unknown and the grant is held.
type AdoptionResolver func(ctx context.Context, id domain.SessionID) (AdoptionFacts, error)

// AdoptionReport lists the outcome of one adoption pass. It never carries
// verifiers or tokens.
type AdoptionReport struct {
	Retained []domain.SessionID
	Revoked  []domain.SessionID
	Held     []domain.SessionID
}

// SetAdoptionResolver installs the durable lookup AdoptGrants uses.
func (b *Broker) SetAdoptionResolver(fn AdoptionResolver) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.adoptionResolver = fn
	b.mu.Unlock()
}

// AdoptGrants revalidates every persisted grant against durable facts after a
// replacement. A grant is only ever narrowed or revoked here, never widened,
// and the capability is never rotated or re-issued, so no second launch or new
// credential is needed. Without a resolver every grant is held.
func (b *Broker) AdoptGrants(ctx context.Context) AdoptionReport {
	var report AdoptionReport
	if b == nil {
		return report
	}
	b.mu.RLock()
	ids := make([]domain.SessionID, 0, len(b.grants))
	for id := range b.grants {
		ids = append(ids, id)
	}
	b.mu.RUnlock()
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	for _, id := range ids {
		switch b.adoptSession(ctx, id) {
		case adoptRevoked:
			report.Revoked = append(report.Revoked, id)
		case adoptHeld:
			report.Held = append(report.Held, id)
		default:
			report.Retained = append(report.Retained, id)
		}
	}
	return report
}

// adoptSession resolves facts for one grant and applies the outcome. Without a
// resolver, or when facts are unknown, the grant is held.
func (b *Broker) adoptSession(ctx context.Context, id domain.SessionID) adoptOutcome {
	b.mu.RLock()
	resolver := b.adoptionResolver
	b.mu.RUnlock()
	if resolver == nil {
		b.setHeld(id, true)
		return adoptHeld
	}
	facts, err := resolver(ctx, id)
	if err != nil {
		b.logger.Warn("githubbroker: holding grant, adoption facts unavailable", "session", id, "error", githubapp.Redact(err.Error()))
		b.setHeld(id, true)
		return adoptHeld
	}
	return b.adoptOne(id, facts)
}

// retryHeld re-runs adoption for a held grant so a transient lookup or persist
// failure heals without a restart. It never lifts a hold without fresh proof.
func (b *Broker) retryHeld(ctx context.Context, id domain.SessionID) {
	b.mu.RLock()
	g := b.grants[id]
	held := g != nil && g.held
	b.mu.RUnlock()
	if held {
		b.adoptSession(ctx, id)
	}
}

type adoptOutcome int

const (
	adoptRetained adoptOutcome = iota
	adoptRevoked
	adoptHeld
)

func (b *Broker) setHeld(id domain.SessionID, held bool) {
	b.mu.Lock()
	if g := b.grants[id]; g != nil {
		g.held = held
	}
	b.mu.Unlock()
}

func (b *Broker) adoptOne(id domain.SessionID, facts AdoptionFacts) adoptOutcome {
	if !facts.Found || !facts.Authority || !facts.Active || !facts.ProjectActive {
		b.RevokeSession(id)
		return adoptRevoked
	}
	bound := make(map[string]bool, len(facts.Repos))
	for _, raw := range facts.Repos {
		if full, _, err := parseOwnerRepo(raw); err == nil {
			bound[strings.ToLower(full)] = true
		}
	}
	durable := make(map[string]RepositoryBranch, len(facts.Branches))
	for raw, binding := range facts.Branches {
		if full, _, err := parseOwnerRepo(raw); err == nil && validBranchName(binding.Head) && (binding.Base == "" || validBranchName(binding.Base)) {
			durable[strings.ToLower(full)] = binding
		}
	}

	b.mu.Lock()
	grant := b.grants[id]
	if grant == nil {
		b.mu.Unlock()
		return adoptRevoked
	}
	if grant.projectID != facts.ProjectID {
		// Transferred to another project: the claim no longer belongs here.
		b.mu.Unlock()
		b.RevokeSession(id)
		return adoptRevoked
	}
	for key := range grant.allowedRepos {
		keep := bound[key]
		if keep {
			if prior, had := grant.branches[key]; had {
				// A different durable worktree branch means the claim was
				// transferred or points at the wrong worktree.
				cur, ok := durable[key]
				keep = ok && cur.Head == prior.Head
			}
		}
		if !keep {
			delete(grant.allowedRepos, key)
			delete(grant.canonicalFull, key)
			delete(grant.branches, key)
		}
	}
	if len(grant.allowedRepos) == 0 {
		b.mu.Unlock()
		b.RevokeSession(id)
		return adoptRevoked
	}
	branches := make(map[string]RepositoryBranch, len(grant.allowedRepos))
	for key := range grant.allowedRepos {
		if cur, ok := durable[key]; ok {
			branches[key] = cur
		}
	}
	grant.branches = branches
	if err := b.persistGrantsLocked(); err != nil {
		// In-memory state is already narrower; hold rather than trust a file
		// that may still carry the wider grant.
		grant.held = true
		b.mu.Unlock()
		b.logger.Warn("githubbroker: holding grant, adoption could not persist", "session", id, "error", githubapp.Redact(err.Error()))
		return adoptHeld
	}
	grant.held = false
	b.mu.Unlock()
	return adoptRetained
}
