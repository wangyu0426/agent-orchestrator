package reviewauthority

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

const strictNoReceiptQualificationNote = "no authenticated trusted receipt producer is wired; submitted strict assessments fail closed into a hold without verdict or round debit"

// StrictCohortEntry binds one explicit owner-selected project (and optionally
// one canonical GitHub PR) to one owner-authorized policy source ID.
type StrictCohortEntry struct {
	ProjectID string
	PRURL     string
	PRKey     string
	SourceID  string
}

// StrictPilotConfig configures bounded, default-off Strict Full Review pilot
// enrollment. Wildcards and global implicit enrollment are forbidden.
type StrictPilotConfig struct {
	Enabled              bool
	Cohort               []StrictCohortEntry
	QualificationProfile reviewcontract.QualificationProfile
	IncrementalEnabled   bool
}

// StrictPilotControl persists owner-controlled enrollment pause/rollback state
// independently of active policy authority and in-flight strict runs.
type StrictPilotControl struct {
	EnrollmentPaused bool       `json:"enrollmentPaused"`
	Reason           string     `json:"reason,omitempty"`
	Actor            string     `json:"actor,omitempty"`
	UpdatedAt        *time.Time `json:"updatedAt,omitempty"`
}

// StrictPilotControlStore persists and retrieves the owner stop/rollback state.
type StrictPilotControlStore interface {
	GetStrictPilotControl(context.Context) (StrictPilotControl, error)
	SetStrictPilotEnrollmentPaused(ctx context.Context, paused bool, actor, reason string, now time.Time) (StrictPilotControl, error)
}

// ParseStrictCohort parses comma-separated cohort entries of the form
// "<project-id>@<github-pr-url>=<source-id>" or "<project-id>=<source-id>".
func ParseStrictCohort(raw string) ([]StrictCohortEntry, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	entries := make([]StrictCohortEntry, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for i, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			return nil, fmt.Errorf("strict review cohort entry %d must not be empty", i+1)
		}
		scope, sourceID, ok := strings.Cut(item, "=")
		scope = strings.TrimSpace(scope)
		sourceID = strings.TrimSpace(sourceID)
		if !ok || scope == "" || sourceID == "" || strings.ContainsAny(sourceID, " \t\r\n*") {
			return nil, fmt.Errorf("strict review cohort entry %d must be <project-id>[@<github-pr-url>]=<source-id> without wildcards", i+1)
		}
		projectID := scope
		var prURL, prKey string
		if at := strings.IndexByte(scope, '@'); at >= 0 {
			projectID = strings.TrimSpace(scope[:at])
			rawPR := strings.TrimSpace(scope[at+1:])
			if projectID == "" || rawPR == "" || strings.ContainsAny(rawPR, " \t\r\n*") {
				return nil, fmt.Errorf("strict review cohort entry %d has invalid project@pr scope", i+1)
			}
			ref, err := domain.ParseChangeRequestURL(rawPR)
			if err != nil || ref.Provider != "github" || ref.Number <= 0 {
				return nil, fmt.Errorf("strict review cohort entry %d PR URL %q must be a canonical GitHub pull request URL", i+1, rawPR)
			}
			prURL = ref.URL
			prKey = ref.Key()
		}
		if strings.ContainsAny(projectID, " \t\r\n*") {
			return nil, fmt.Errorf("strict review cohort entry %d project id %q must not contain whitespace or wildcards", i+1, projectID)
		}
		dedupeKey := projectID + "\x00" + prKey
		if _, dup := seen[dedupeKey]; dup {
			return nil, fmt.Errorf("duplicate strict review cohort scope for project %q", projectID)
		}
		seen[dedupeKey] = struct{}{}
		entries = append(entries, StrictCohortEntry{
			ProjectID: projectID,
			PRURL:     prURL,
			PRKey:     prKey,
			SourceID:  sourceID,
		})
	}
	return entries, nil
}

// Match returns the narrowest configured cohort entry for (projectID, prURL).
// Exact (project, PR) matches take precedence over explicit project-level entries.
func (c StrictPilotConfig) Match(projectID, prURL string) (StrictCohortEntry, bool, error) {
	if !c.Enabled || len(c.Cohort) == 0 || strings.TrimSpace(projectID) == "" {
		return StrictCohortEntry{}, false, nil
	}
	prKey := ""
	var parseErr error
	if strings.TrimSpace(prURL) != "" {
		ref, err := domain.ParseChangeRequestURL(prURL)
		if err != nil || ref.Provider != "github" || ref.Number <= 0 {
			parseErr = fmt.Errorf("%w: strict review supports only canonical GitHub pull requests", ErrInvalid)
		} else {
			prKey = ref.Key()
		}
	}
	var projectEntry *StrictCohortEntry
	for i := range c.Cohort {
		entry := c.Cohort[i]
		if entry.ProjectID != projectID {
			continue
		}
		entryPRKey := entry.PRKey
		if entryPRKey == "" && strings.TrimSpace(entry.PRURL) != "" {
			ref, err := domain.ParseChangeRequestURL(entry.PRURL)
			if err != nil || ref.Provider != "github" || ref.Number <= 0 {
				return StrictCohortEntry{}, true, fmt.Errorf("%w: strict cohort entry has invalid PR URL %q", ErrInvalid, entry.PRURL)
			}
			entryPRKey = ref.Key()
			entry.PRKey = entryPRKey
		}
		if entryPRKey != "" {
			if prKey != "" && entryPRKey == prKey {
				return entry, true, nil
			}
			continue
		}
		if projectEntry == nil {
			copyEntry := entry
			projectEntry = &copyEntry
		}
	}
	if projectEntry != nil {
		if parseErr != nil {
			return StrictCohortEntry{}, true, parseErr
		}
		return *projectEntry, true, nil
	}
	return StrictCohortEntry{}, false, nil
}

// Pilot coordinates daemon-owned bounded cohort selection, runtime inspection,
// and durable owner stop/rollback for Strict Full Review.
type Pilot struct {
	Owner                 *Provider
	Config                StrictPilotConfig
	Control               StrictPilotControlStore
	NativeTransportReady  bool
	TrustedReceiptReady   bool
	ReceiptReadinessError string
	ReceiptProducers      []domain.StrictReceiptProducerStatus
	now                   func() time.Time
}

// NewPilot constructs a strict full-review pilot coordinator.
func NewPilot(owner *Provider, cfg StrictPilotConfig, control StrictPilotControlStore, nativeReady, receiptReady bool) *Pilot {
	return &Pilot{
		Owner:                owner,
		Config:               cfg,
		Control:              control,
		NativeTransportReady: nativeReady,
		TrustedReceiptReady:  receiptReady,
		now:                  time.Now,
	}
}

// WithReceiptReadiness attaches daemon receipt-producer readiness diagnostics to
// the strict pilot coordinator so enrollment and summaries fail closed cleanly
// when configured receipt dependencies are unavailable.
func (p *Pilot) WithReceiptReadiness(ready bool, errMsg string, producers []domain.StrictReceiptProducerStatus) *Pilot {
	if p == nil {
		return nil
	}
	p.TrustedReceiptReady = ready
	p.ReceiptReadinessError = strings.TrimSpace(errMsg)
	if len(producers) > 0 {
		p.ReceiptProducers = append([]domain.StrictReceiptProducerStatus(nil), producers...)
	} else {
		p.ReceiptProducers = nil
	}
	return p
}

// ValidateLaunchReadiness verifies that configured trusted receipt dependencies
// are ready before launching a strict full review.
func (p *Pilot) ValidateLaunchReadiness() error {
	if p == nil {
		return nil
	}
	profile := reviewcontract.EffectiveQualificationProfile(p.Config.QualificationProfile)
	if !reviewcontract.ValidQualificationProfile(profile) {
		return fmt.Errorf("%w: unsupported strict qualification profile %q", ErrInvalid, p.Config.QualificationProfile)
	}
	if msg := strings.TrimSpace(p.ReceiptReadinessError); msg != "" {
		return fmt.Errorf("%w: trusted receipt source is not ready: %s", ErrInvalid, msg)
	}
	if profile == reviewcontract.QualificationProfileStructuralOnly {
		if err := p.structuralReceiptRequirementsError(); err != nil {
			return err
		}
	}
	return nil
}

// Selector returns the daemon-owned FullReviewSourceSelector wired into
// NewFullReviewPlanProvider. When disabled or paused, it selects nothing for
// new runs while leaving in-flight Pin/Revalidate authority untouched.
func (p *Pilot) Selector() FullReviewSourceSelector {
	if p == nil || !p.Config.Enabled || len(p.Config.Cohort) == 0 {
		return nil
	}
	return func(ctx context.Context, projectID, prURL string) (FullReviewSelection, bool, error) {
		entry, matched, err := p.Config.Match(projectID, prURL)
		if err != nil {
			return FullReviewSelection{}, true, err
		}
		if !matched {
			return FullReviewSelection{}, false, nil
		}
		if p.Control != nil {
			ctrl, ctrlErr := p.Control.GetStrictPilotControl(ctx)
			if ctrlErr != nil {
				return FullReviewSelection{}, false, fmt.Errorf("read strict review pilot control: %w", ctrlErr)
			}
			if ctrl.EnrollmentPaused {
				return FullReviewSelection{}, false, nil
			}
		}
		profile := reviewcontract.EffectiveQualificationProfile(p.Config.QualificationProfile)
		if !reviewcontract.ValidQualificationProfile(profile) {
			return FullReviewSelection{}, true, fmt.Errorf("%w: unsupported strict qualification profile %q", ErrInvalid, profile)
		}
		selection := FullReviewSelection{SourceID: entry.SourceID, QualificationProfile: profile}
		if profile == reviewcontract.QualificationProfileStructuralOnly {
			selection.RequiredReceiptRequirements = p.deterministicReceiptRequirements()
		}
		return selection, true, nil
	}
}

func (p *Pilot) deterministicReceiptRequirements() []reviewcontract.DeterministicReceiptRequirement {
	if p == nil {
		return nil
	}
	var out []reviewcontract.DeterministicReceiptRequirement
	for _, producer := range p.ReceiptProducers {
		if producer.Mode != "github_checks" || len(producer.CoverageUnits) == 0 {
			continue
		}
		coverage := append([]string(nil), producer.CoverageUnits...)
		sort.Strings(coverage)
		out = append(out, reviewcontract.DeterministicReceiptRequirement{
			ProducerID: producer.ID, ProducerKind: producer.Kind, Coverage: coverage,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProducerID < out[j].ProducerID })
	return out
}

func (p *Pilot) structuralReceiptRequirementsError() error {
	requirements := p.deterministicReceiptRequirements()
	if len(requirements) == 0 {
		return fmt.Errorf("%w: structural-only qualification requires a configured github_checks producer with required checks and coverage units", ErrInvalid)
	}
	for _, producer := range p.ReceiptProducers {
		if producer.Mode == "github_checks" && (!producer.Ready || len(producer.RequiredChecks) == 0 || len(producer.CoverageUnits) == 0) {
			return fmt.Errorf("%w: required github_checks producer %q is not ready", ErrInvalid, producer.ID)
		}
	}
	return nil
}

// Stop disables new strict pilot enrollment immediately and across restarts
// while preserving active owner policies, in-flight strict runs, finding ledgers,
// holds, allowances, and receipts.
func (p *Pilot) Stop(ctx context.Context, reason string) (StrictPilotControl, error) {
	return p.setPaused(ctx, true, reason)
}

// Resume re-enables strict pilot enrollment for configured cohort entries.
func (p *Pilot) Resume(ctx context.Context, reason string) (StrictPilotControl, error) {
	return p.setPaused(ctx, false, reason)
}

func (p *Pilot) setPaused(ctx context.Context, paused bool, reason string) (StrictPilotControl, error) {
	if p == nil || p.Control == nil {
		return StrictPilotControl{}, ErrMissing
	}
	trimmed := strings.TrimSpace(reason)
	if trimmed == "" || len(trimmed) > 4096 {
		return StrictPilotControl{}, fmt.Errorf("%w: authorization reason is required", ErrInvalid)
	}
	return p.Control.SetStrictPilotEnrollmentPaused(ctx, paused, "owner_capability", trimmed, p.now().UTC())
}

// Summary reports daemon-level strict pilot state and policy readiness for each
// configured cohort entry.
func (p *Pilot) Summary(ctx context.Context) (domain.StrictPilotSummary, error) {
	out := domain.StrictPilotSummary{
		IncrementalConfigured: func() bool { return p != nil && p.Config.IncrementalEnabled }(),
		QualificationProfile: reviewcontract.EffectiveQualificationProfile(func() reviewcontract.QualificationProfile {
			if p == nil {
				return ""
			}
			return p.Config.QualificationProfile
		}()),
		Cohort: []domain.StrictPilotCohortStatus{},
	}
	if p == nil {
		return out, nil
	}
	out.Enabled = p.Config.Enabled
	out.QualificationProfile = reviewcontract.EffectiveQualificationProfile(p.Config.QualificationProfile)
	out.NativeTransportReady = p.NativeTransportReady
	out.TrustedReceiptReady = p.TrustedReceiptReady
	out.ReceiptReadinessError = p.ReceiptReadinessError
	if len(p.ReceiptProducers) > 0 {
		out.ReceiptProducers = append([]domain.StrictReceiptProducerStatus(nil), p.ReceiptProducers...)
	}
	switch {
	case p.ReceiptReadinessError != "":
		out.QualificationNote = "configured trusted receipt producer is not ready: " + p.ReceiptReadinessError
	case !p.TrustedReceiptReady:
		out.QualificationNote = strictNoReceiptQualificationNote
	case out.QualificationProfile == reviewcontract.QualificationProfileStructuralOnly:
		out.QualificationNote = "structural_only accepts structurally validated reviewer findings without independent semantic adjudication; checked coverage is declared, and only configured deterministic receipt units are independently verified"
	}
	if out.QualificationProfile == reviewcontract.QualificationProfileStructuralOnly {
		for _, requirement := range p.deterministicReceiptRequirements() {
			out.RequiredReceiptCoverage = append(out.RequiredReceiptCoverage, requirement.Coverage...)
		}
		out.RequiredReceiptCoverage = sortedUniqueStrings(out.RequiredReceiptCoverage)
	}
	if p.Control != nil {
		ctrl, err := p.Control.GetStrictPilotControl(ctx)
		if err != nil {
			return domain.StrictPilotSummary{}, err
		}
		out.EnrollmentPaused = ctrl.EnrollmentPaused
		out.PauseReason = ctrl.Reason
		out.PauseActor = ctrl.Actor
		out.UpdatedAt = ctrl.UpdatedAt
	}
	out.IncrementalEnabled = p.incrementalSelectionEffective() && !out.EnrollmentPaused
	for _, entry := range p.Config.Cohort {
		item := domain.StrictPilotCohortStatus{
			ProjectID:            entry.ProjectID,
			PRURL:                entry.PRURL,
			SourceID:             entry.SourceID,
			QualificationProfile: reviewcontract.EffectiveQualificationProfile(p.Config.QualificationProfile),
		}
		if p.Owner == nil {
			item.AuthorityState = "missing"
			item.Error = ErrMissing.Error()
		} else {
			rev, err := p.Owner.Inspect(ctx, entry.ProjectID, entry.SourceID)
			switch {
			case err == nil && rev.Active:
				item.AuthorityState = "active"
				item.PolicyRevision = rev.Policy.Revision
				item.PolicyDigest = rev.PolicyPin.Digest
			case err == nil && !rev.Active:
				item.AuthorityState = "revoked"
				item.PolicyRevision = rev.Policy.Revision
				item.PolicyDigest = rev.PolicyPin.Digest
			case errors.Is(err, ErrMissing):
				item.AuthorityState = "missing"
				item.Error = err.Error()
			case errors.Is(err, ErrInvalid):
				item.AuthorityState = "invalid"
				item.Error = err.Error()
			default:
				item.AuthorityState = "error"
				item.Error = err.Error()
			}
		}
		out.Cohort = append(out.Cohort, item)
	}
	return out, nil
}

func sortedUniqueStrings(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	sort.Strings(values)
	out := values[:1]
	for _, value := range values[1:] {
		if value != out[len(out)-1] {
			out = append(out, value)
		}
	}
	return out
}

// InspectPR computes the read-only effective mode, enrollment state, and
// actionable refusal or hold reason for one pull request.
func (p *Pilot) InspectPR(
	ctx context.Context,
	projectID string,
	prURL string,
	holdActive bool,
	holdReason string,
	hasContinuity bool,
	transportErr error,
) domain.StrictReviewStatus {
	status := domain.StrictReviewStatus{
		EnrollmentState:       "disabled",
		EffectiveMode:         "legacy",
		QualificationProfile:  reviewcontract.QualificationProfileReceiptQualified,
		HoldActive:            holdActive,
		HoldReason:            holdReason,
		IncrementalConfigured: p != nil && p.Config.IncrementalEnabled,
	}
	if p != nil {
		status.QualificationProfile = reviewcontract.EffectiveQualificationProfile(p.Config.QualificationProfile)
		status.TrustedReceiptSourceReady = p.TrustedReceiptReady
		switch {
		case p.ReceiptReadinessError != "":
			status.QualificationNote = "configured trusted receipt producer is not ready: " + p.ReceiptReadinessError
		case !p.TrustedReceiptReady:
			status.QualificationNote = strictNoReceiptQualificationNote
		case status.QualificationProfile == reviewcontract.QualificationProfileStructuralOnly:
			status.QualificationNote = "structural_only: checked coverage is declared; only listed deterministic receipt units are independently verified"
		}
	}

	var matchedEntry StrictCohortEntry
	var matched bool
	var matchErr error
	if p != nil {
		matchedEntry, matched, matchErr = p.Config.Match(projectID, prURL)
	}

	paused := false
	var ctrlErr error
	if p != nil && p.Control != nil {
		var ctrl StrictPilotControl
		ctrl, ctrlErr = p.Control.GetStrictPilotControl(ctx)
		paused = ctrl.EnrollmentPaused
	}

	if !matched && matchErr == nil {
		if holdActive {
			status.EnrollmentState = "blocked"
			status.EffectiveMode = "blocked"
			status.RefusalReason = "strict review held: " + holdReason
			return status
		}
		if hasContinuity {
			status.EnrollmentState = "continuity_locked"
			status.EffectiveMode = "blocked"
			status.RefusalReason = "PR retains prior strict review obligations while strict enrollment is disabled; legacy bypass is blocked"
			return status
		}
		return status
	}

	status.SourceID = matchedEntry.SourceID
	if matchErr != nil {
		status.Enrolled = true
		status.EnrollmentState = "blocked"
		status.EffectiveMode = "blocked"
		status.RefusalReason = matchErr.Error()
		return status
	}
	if ctrlErr != nil {
		status.Enrolled = true
		status.EnrollmentState = "blocked"
		status.EffectiveMode = "blocked"
		status.RefusalReason = ctrlErr.Error()
		return status
	}
	if paused {
		if holdActive {
			status.EnrollmentState = "blocked"
			status.EffectiveMode = "blocked"
			status.RefusalReason = "strict review held: " + holdReason
			return status
		}
		if hasContinuity {
			status.EnrollmentState = "continuity_locked"
			status.EffectiveMode = "blocked"
			status.RefusalReason = "strict pilot enrollment is paused while PR retains prior strict review obligations; legacy bypass is blocked"
			return status
		}
		status.EnrollmentState = "paused"
		status.EffectiveMode = "legacy"
		status.RefusalReason = "strict pilot enrollment is paused by owner"
		return status
	}

	status.Enrolled = true
	if !p.NativeTransportReady {
		status.EnrollmentState = "blocked"
		status.EffectiveMode = "blocked"
		status.RefusalReason = "daemon-owned GitHub App native review transport is required for strict full review"
		return status
	}
	if transportErr != nil {
		status.EnrollmentState = "blocked"
		status.EffectiveMode = "blocked"
		status.RefusalReason = transportErr.Error()
		return status
	}
	if msg := strings.TrimSpace(p.ReceiptReadinessError); msg != "" {
		status.EnrollmentState = "blocked"
		status.EffectiveMode = "blocked"
		status.RefusalReason = "trusted receipt source is not ready: " + msg
		return status
	}
	if p.Owner == nil {
		status.EnrollmentState = "blocked"
		status.EffectiveMode = "blocked"
		status.RefusalReason = ErrMissing.Error()
		return status
	}
	rev, err := p.Owner.Resolve(ctx, projectID, matchedEntry.SourceID)
	if err != nil {
		status.EnrollmentState = "blocked"
		status.EffectiveMode = "blocked"
		status.RefusalReason = err.Error()
		return status
	}
	status.PolicyRevision = rev.Policy.Revision
	status.PolicyDigest = rev.PolicyPin.Digest
	if holdActive {
		status.EnrollmentState = "blocked"
		status.EffectiveMode = "blocked"
		status.RefusalReason = "strict review held: " + holdReason
		return status
	}
	status.EnrollmentState = "enrolled"
	status.EffectiveMode = "strict_full"
	status.IncrementalEnabled = p.incrementalSelectionEffective()
	return status
}

func (p *Pilot) incrementalSelectionEffective() bool {
	return p != nil && p.Config.Enabled && len(p.Config.Cohort) > 0 && p.Config.IncrementalEnabled &&
		reviewcontract.EffectiveQualificationProfile(p.Config.QualificationProfile) == reviewcontract.QualificationProfileStructuralOnly &&
		p.TrustedReceiptReady && p.ReceiptReadinessError == "" && p.structuralReceiptRequirementsError() == nil
}
