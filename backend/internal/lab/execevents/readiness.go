package execevents

import (
	"sort"
	"sync"
	"time"
)

// Scope names what readiness is measured for. Liveness (the process answers
// HTTP) is tracked separately and never implies any of these.
type Scope string

// Readiness scopes.
const (
	ScopeWrite   Scope = "write"
	ScopeAdopt   Scope = "adopt"
	ScopeAdmit   Scope = "admit"
	ScopeObserve Scope = "observe"
	ScopeDeliver Scope = "deliver"
	ScopeRelease Scope = "release"
)

// State of one scope.
type State string

// Readiness states.
const (
	StateReady   State = "ready"
	StateIdle    State = "idle"    // no eligible work, nothing to progress
	StateStale   State = "stale"   // eligible work, no progress for two intervals
	StateUnknown State = "unknown" // never reported: treat as hold
)

// Alert codes.
const (
	AlertStalledRelease   = "stalled_release"
	AlertStaleObserver    = "stale_observer"
	AlertDroppedTelemetry = "dropped_telemetry"
	AlertQuotaAbsent      = "quota_absent"
	AlertQuotaStale       = "quota_stale"
	AlertScopeStale       = "scope_stale"
	AlertScopeUnknown     = "scope_unknown"
	AlertConflictingOwner = "conflicting_ownership"
	AlertMissingReceipt   = "missing_receipt"
	AlertUnknownMigration = "unknown_migration"
	AlertVersionMismatch  = "capability_mismatch"
)

// Alert is a finding. Immediate alerts fire without waiting two intervals.
// Alerts never clear holds; they tell an operator which scope to inspect.
type Alert struct {
	Code      string
	Scope     Scope
	Immediate bool
}

type scopeState struct {
	interval      time.Duration
	lastSuccess   time.Time
	release       string
	eligible      int
	oldestPending time.Duration
	reported      bool
}

// Monitor tracks scoped readiness, quota freshness and sink health.
type Monitor struct {
	mu                         sync.Mutex
	now                        func() time.Time
	scopes                     map[Scope]*scopeState
	liveness                   time.Time
	quotaSource                string
	quotaAt                    time.Time
	quotaMaxAge                time.Duration
	lastDropped                uint64
	droppedNow                 bool
	installed, expected        string
	conflict, unknownMigration bool
	missingReceipts            int
}

// NewMonitor registers scopes with their expected progress interval. A scope
// not registered is reported unknown.
func NewMonitor(now func() time.Time, intervals map[Scope]time.Duration, quotaMaxAge time.Duration) *Monitor {
	m := &Monitor{now: now, scopes: map[Scope]*scopeState{}, quotaMaxAge: quotaMaxAge}
	for s, d := range intervals {
		m.scopes[s] = &scopeState{interval: d}
	}
	return m
}

// Alive records an HTTP/process liveness probe success. It affects no scope.
func (m *Monitor) Alive() { m.mu.Lock(); m.liveness = m.now(); m.mu.Unlock() }

// Progress records a successful scan/action in scope, the release it ran
// under, and the current eligible-work depth and oldest pending age.
func (m *Monitor) Progress(s Scope, release string, eligible int, oldestPending time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.scopes[s]
	if st == nil {
		return
	}
	st.lastSuccess, st.release, st.eligible, st.oldestPending, st.reported = m.now(), release, eligible, oldestPending, true
}

// Pending updates the eligible depth without claiming progress.
func (m *Monitor) Pending(s Scope, eligible int, oldestPending time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st := m.scopes[s]; st != nil {
		st.eligible, st.oldestPending, st.reported = eligible, oldestPending, true
	}
}

// Quota records the quota source and when it was last refreshed. An empty
// source means quota is absent.
func (m *Monitor) Quota(source string, refreshed time.Time) {
	m.mu.Lock()
	m.quotaSource, m.quotaAt = source, refreshed
	m.mu.Unlock()
}

// Versions records installed and expected component versions.
func (m *Monitor) Versions(installed, expected string) {
	m.mu.Lock()
	m.installed, m.expected = installed, expected
	m.mu.Unlock()
}

// Flag records immediate conditions raised by other components.
func (m *Monitor) Flag(conflictingOwner, unknownMigration bool, missingReceipts int) {
	m.mu.Lock()
	m.conflict, m.unknownMigration, m.missingReceipts = conflictingOwner, unknownMigration, missingReceipts
	m.mu.Unlock()
}

// ObserveSink folds sink stats in; any new drop since the last call raises the
// dropped_telemetry alert for this evaluation.
func (m *Monitor) ObserveSink(st Stats) {
	m.mu.Lock()
	m.droppedNow = st.Dropped > m.lastDropped
	m.lastDropped = st.Dropped
	m.mu.Unlock()
}

// Readiness is one scope's evaluated state.
type Readiness struct {
	Scope         Scope
	State         State
	LastSuccess   time.Time
	Release       string
	Eligible      int
	OldestPending time.Duration
}

// Evaluate returns per-scope readiness and all alerts, sorted for stable output.
func (m *Monitor) Evaluate() ([]Readiness, []Alert) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	rs := make([]Readiness, 0, len(m.scopes))
	var as []Alert
	for s, st := range m.scopes {
		r := Readiness{Scope: s, LastSuccess: st.lastSuccess, Release: st.release,
			Eligible: st.eligible, OldestPending: st.oldestPending}
		switch {
		case !st.reported && st.lastSuccess.IsZero():
			r.State = StateUnknown
			as = append(as, Alert{Code: AlertScopeUnknown, Scope: s})
		case st.eligible == 0:
			r.State = StateIdle
		case st.lastSuccess.IsZero() || now.Sub(st.lastSuccess) > 2*st.interval:
			r.State = StateStale
			code := AlertScopeStale
			switch s {
			case ScopeRelease:
				code = AlertStalledRelease
			case ScopeObserve:
				code = AlertStaleObserver
			}
			as = append(as, Alert{Code: code, Scope: s})
		default:
			r.State = StateReady
		}
		rs = append(rs, r)
	}
	if m.quotaSource == "" {
		as = append(as, Alert{Code: AlertQuotaAbsent})
	} else if m.quotaMaxAge > 0 && now.Sub(m.quotaAt) > m.quotaMaxAge {
		as = append(as, Alert{Code: AlertQuotaStale})
	}
	if m.droppedNow {
		as = append(as, Alert{Code: AlertDroppedTelemetry})
	}
	if m.installed != "" && m.expected != "" && m.installed != m.expected {
		as = append(as, Alert{Code: AlertVersionMismatch})
	}
	if m.conflict {
		as = append(as, Alert{Code: AlertConflictingOwner, Immediate: true})
	}
	if m.unknownMigration {
		as = append(as, Alert{Code: AlertUnknownMigration, Immediate: true})
	}
	if m.missingReceipts > 0 {
		as = append(as, Alert{Code: AlertMissingReceipt, Immediate: true})
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].Scope < rs[j].Scope })
	sort.SliceStable(as, func(i, j int) bool {
		if as[i].Code != as[j].Code {
			return as[i].Code < as[j].Code
		}
		return as[i].Scope < as[j].Scope
	})
	return rs, as
}

// Live reports whether a liveness probe has ever succeeded and how long ago.
// It is deliberately not part of Evaluate: healthy HTTP proves nothing about
// readiness.
func (m *Monitor) Live() (bool, time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.liveness.IsZero() {
		return false, 0
	}
	return true, m.now().Sub(m.liveness)
}
