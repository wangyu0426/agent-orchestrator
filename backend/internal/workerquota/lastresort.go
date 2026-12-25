package workerquota

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// DefaultLastResortCooldown bounds how long a rate-limited free route is
// skipped when the provider did not report a reset time.
const DefaultLastResortCooldown = 15 * time.Minute

// MaxLastResortCooldown caps provider-reported resets so one bad value cannot
// disable a route indefinitely.
const MaxLastResortCooldown = 24 * time.Hour

// LastResort is the opt-in emergency worker pool (OpenCode free models). It is
// consulted only after every normal route has been rejected, and only when the
// strict exhaustion gate in Eligible holds.
type LastResort struct {
	// Routes is the operator-configured allowlist of free routes, in order.
	Routes []Target
	// Projects lists the project IDs approved for third-party processing.
	Projects map[string]bool
	// Cooldowns tracks per-route rate limits. Never nil after NewLastResort.
	Cooldowns *RouteCooldowns
}

// NewLastResort validates and builds a last-resort pool.
func NewLastResort(routes []Target, projects []string) (*LastResort, error) {
	if len(routes) == 0 || len(routes) > 8 {
		return nil, errors.New("last-resort pool requires one to eight free routes")
	}
	if len(projects) == 0 {
		return nil, errors.New("last-resort pool requires at least one opted-in project")
	}
	lr := &LastResort{Projects: make(map[string]bool, len(projects)), Cooldowns: NewRouteCooldowns()}
	seen := map[Target]bool{}
	for _, r := range routes {
		if err := ValidateFreeRoute(r); err != nil {
			return nil, err
		}
		if !seen[r] {
			seen[r] = true
			lr.Routes = append(lr.Routes, r)
		}
	}
	for _, p := range projects {
		p = strings.TrimSpace(p)
		if p == "" || p == "*" {
			return nil, errors.New("last-resort projects must be explicit project IDs")
		}
		lr.Projects[p] = true
	}
	return lr, nil
}

// ValidateFreeRoute fails closed: a route is accepted only when it names an
// OpenCode model with an explicit "-free" suffix, so paid models can never be
// allowlisted by accident. Free status is not otherwise assumed.
func ValidateFreeRoute(t Target) error {
	if t.Harness != domain.HarnessOpenCode {
		return fmt.Errorf("last-resort route harness must be %q, got %q", domain.HarnessOpenCode, t.Harness)
	}
	if t.Account != "" {
		return errors.New("last-resort routes do not support account overrides")
	}
	if t.Model == "" || t.Model != strings.TrimSpace(t.Model) || !strings.HasSuffix(t.Model, "-free") {
		return fmt.Errorf("last-resort route model %q must be an explicit free model ID (suffix -free)", t.Model)
	}
	return nil
}

// ProjectAllowed reports whether the project opted in to third-party processing.
func (l *LastResort) ProjectAllowed(id string) bool {
	return l != nil && l.Projects[id]
}

// Eligible implements the gate: both an AGY and a Codex route must be
// configured, and every configured normal route must be backed by fresh,
// confirmed quota exhaustion. A single exhausted model, a busy or unready
// route, a reserve floor, or missing/stale evidence never satisfies it.
func (l *LastResort) Eligible(targets []Target, exhausted map[Target]bool) bool {
	if l == nil {
		return false
	}
	var agy, codex bool
	for _, t := range targets {
		if !exhausted[t] {
			return false
		}
		switch t.Harness {
		case domain.HarnessAgy:
			agy = true
		case domain.HarnessCodex:
			codex = true
		}
	}
	return agy && codex
}

// RouteCooldowns records model-specific cooldowns after rate limits.
type RouteCooldowns struct {
	mu    sync.Mutex
	until map[Target]time.Time
}

// NewRouteCooldowns returns an empty tracker.
func NewRouteCooldowns() *RouteCooldowns {
	return &RouteCooldowns{until: map[Target]time.Time{}}
}

// Block cools a route down until resetAt, or the default when resetAt is not
// in the future. The cooldown is bounded by MaxLastResortCooldown.
func (c *RouteCooldowns) Block(t Target, resetAt, now time.Time) {
	if c == nil {
		return
	}
	until := resetAt
	if !until.After(now) {
		until = now.Add(DefaultLastResortCooldown)
	}
	if limit := now.Add(MaxLastResortCooldown); until.After(limit) {
		until = limit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if until.After(c.until[t]) {
		c.until[t] = until
	}
}

// Blocked reports whether the route is cooling down at now.
func (c *RouteCooldowns) Blocked(t Target, now time.Time) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return now.Before(c.until[t])
}
