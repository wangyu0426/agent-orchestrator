package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

// AutoSpawnAdmitter checks and reserves automatic-launch breaker state for
// the resolved launch configuration.
type AutoSpawnAdmitter interface {
	TryAdmit(harness domain.AgentHarness, model, effort string, mode domain.SessionMode) (admitted bool, pauseErr error)
	RebindMode(harness domain.AgentHarness, model, effort string, mode domain.SessionMode) error
}

type autoSpawnAdmitterKey struct{}

// WithAutoSpawnAdmitter attaches an admission breaker hook to ctx.
func WithAutoSpawnAdmitter(ctx context.Context, admitter AutoSpawnAdmitter) context.Context {
	if admitter == nil {
		return ctx
	}
	return context.WithValue(ctx, autoSpawnAdmitterKey{}, admitter)
}

func autoSpawnAdmitterFrom(ctx context.Context) AutoSpawnAdmitter {
	admitter, _ := ctx.Value(autoSpawnAdmitterKey{}).(AutoSpawnAdmitter)
	return admitter
}

func automaticQuotaSpawn(cfg ports.SpawnConfig) (workerquota.Role, bool) {
	if cfg.ProjectID == "" {
		return "", false
	}
	if cfg.EnforceWorkerQuota && cfg.Kind == domain.KindWorker {
		return workerquota.RoleWorker, true
	}
	if (!cfg.AllowQuotaFailover && cfg.CreatedBy != domain.SessionCreatedByAutomation && cfg.AutomationRunID == nil && cfg.ParentSessionID == "") ||
		cfg.Harness != "" || cfg.AgentAccountID != "" || cfg.AgentConfig.Model != "" ||
		cfg.AgentConfig.Mode != "" || cfg.AgentConfig.Effort != "" || cfg.EffortOverride || cfg.AgentConfigResolved ||
		cfg.RequestedMode != "" {
		return "", false
	}
	switch cfg.Kind {
	case domain.KindWorker:
		return workerquota.RoleWorker, true
	case domain.KindOrchestrator:
		return workerquota.RoleOrchestrator, true
	default:
		return "", false
	}
}

func (m *Manager) quotaPolicyForRole(role workerquota.Role) *workerquota.Policy {
	switch role {
	case workerquota.RoleWorker:
		return m.workerQuota
	case workerquota.RoleOrchestrator:
		return m.orchestratorQuota
	default:
		return nil
	}
}

type quotaSelection struct {
	active           bool
	remaining        []workerquota.Target
	mode             domain.SessionMode
	chatPreflighted  bool
	chatPreflightErr error
}

func (m *Manager) selectWorkerQuotaTarget(ctx context.Context, cfg *ports.SpawnConfig, project *domain.ProjectRecord) ([]workerquota.Target, error) {
	sel, err := m.selectWorkerQuota(ctx, cfg, project)
	if err != nil {
		return nil, err
	}
	return sel.remaining, nil
}

func (m *Manager) selectWorkerQuota(ctx context.Context, cfg *ports.SpawnConfig, project *domain.ProjectRecord) (quotaSelection, error) {
	role, ok := automaticQuotaSpawn(*cfg)
	if !ok {
		return quotaSelection{}, nil
	}
	policy := m.quotaPolicyForRole(role)
	harness := cfg.Harness
	if harness == "" {
		harness = effectiveHarnessWithDefaults("", cfg.Kind, project.Config, m.projectDefaults)
	}
	base := effectiveAgentConfigWithDefaults(harness, cfg.Kind, project.Config, m.projectDefaults)
	model := cfg.AgentConfig.Model
	if model == "" {
		model = base.Model
	}
	effort := cfg.AgentConfig.Effort
	if effort == "" && !cfg.EffortOverride {
		effort = base.Effort
	}
	primary := workerquota.Target{Harness: harness, Model: model, Effort: effort}
	configuredPrimary := primary
	if cfg.EnforceWorkerQuota && cfg.Harness == "" && policy != nil && policy.Primary != nil {
		configuredPrimary = *policy.Primary
		if cfg.AgentConfig.Model != "" {
			configuredPrimary.Model = cfg.AgentConfig.Model
		}
		if cfg.AgentConfig.Effort != "" {
			configuredPrimary.Effort = cfg.AgentConfig.Effort
		}
	}
	var targets []workerquota.Target
	if cfg.EnforceWorkerQuota && cfg.AllowQuotaFallback != nil && !*cfg.AllowQuotaFallback {
		if policy != nil && policy.Primary != nil && cfg.Harness == "" {
			targets = []workerquota.Target{configuredPrimary}
		} else if primary.Harness != "" {
			targets = []workerquota.Target{primary}
		}
	} else if policy != nil {
		if cfg.EnforceWorkerQuota && (cfg.Harness != "" || cfg.AgentConfig.Model != "" || cfg.AgentConfig.Effort != "") {
			routePrimary := primary
			if cfg.Harness == "" && policy.Primary != nil {
				routePrimary = configuredPrimary
			}
			seen := map[workerquota.Target]bool{routePrimary: true}
			targets = append(targets, routePrimary)
			for _, fb := range policy.Fallbacks {
				if fb.Harness != "" && !seen[fb] {
					seen[fb] = true
					targets = append(targets, fb)
				}
			}
		} else {
			targets = policy.Targets(primary)
		}
	}
	if policy == nil {
		if cfg.RequireFreshQuota {
			return quotaSelection{}, &workerquota.DeferredError{
				Role:             role,
				Decision:         workerquota.DecisionEvidenceUnknown,
				Reason:           "quota observation is stale or unavailable",
				RouteConstraints: append([]workerquota.Target(nil), targets...),
			}
		}
		return quotaSelection{}, nil
	}
	if len(targets) == 0 {
		if cfg.RequireFreshQuota {
			return quotaSelection{}, &workerquota.DeferredError{
				Role: role, Decision: workerquota.DecisionEvidenceUnknown,
				Reason: "quota observation is stale or unavailable",
			}
		}
		return quotaSelection{}, nil
	}
	defaults := policy.DefaultModels(ctx, *project, targets)
	windows := m.roleQuotaWindows(ctx, policy, targets, defaults)
	admitter := autoSpawnAdmitterFrom(ctx)
	var selected workerquota.Target
	var selectedMode domain.SessionMode
	var selectedPreflighted bool
	var selectedPreflightErr error
	var remaining []workerquota.Target
	var blocked bool
	var staleOnly bool
	var reserved bool
	var unready bool
	var firstPauseErr error
	var firstSandboxErr error
	exhaustedRoutes := make(map[workerquota.Target]bool, len(targets))
	compatibleTargets := make([]workerquota.Target, 0, len(targets))
	decisionWindows := make(map[workerquota.Target][]workerquota.Window, len(targets))
	now := m.clock()
	for i, route := range targets {
		effectiveSandbox := applySpawnAgentConfig(effectiveAgentConfigWithDefaults(route.Harness, cfg.Kind, project.Config, m.projectDefaults), cfg.AgentConfig).Sandbox
		if err := validateSpawnSandbox(route.Harness, effectiveSandbox); err != nil {
			if firstSandboxErr == nil {
				firstSandboxErr = err
			}
			continue
		}
		compatibleTargets = append(compatibleTargets, route)
		routeWindows := windows[route]
		if role != workerquota.RoleWorker {
			routeWindows = append([]workerquota.Window(nil), routeWindows...)
			for j := range routeWindows {
				routeWindows[j].ReserveFloor = 0
				routeWindows[j].HasReserveFloor = false
			}
		}
		assessment := workerquota.Assess(routeWindows, now, cfg.RequireFreshQuota)
		decisionWindows[route] = assessment.Windows
		if assessment.Decision == workerquota.DecisionQuotaExhausted {
			// Confirmed exhaustion only opens the last-resort gate for a route
			// that is otherwise launchable; unready routes keep it closed.
			exhaustedRoutes[route] = policy.LastResort != nil && !hasReservedWindow(assessment.Windows) && m.quotaTargetReady(ctx, route, project.Config, *cfg).ready
		}
		if assessment.Decision != workerquota.DecisionAllowed {
			blocked = true
			reserved = reserved || assessment.Decision == workerquota.DecisionQuotaReserved
			staleOnly = staleOnly || assessment.Decision == workerquota.DecisionEvidenceUnknown
			continue
		}
		bypassReady := policy.Primary == nil && route == primary
		readiness := quotaTargetReadiness{ready: true}
		if !bypassReady {
			readiness = m.quotaTargetReady(ctx, route, project.Config, *cfg)
		}
		if !readiness.ready {
			unready = true
			if readiness.sandboxErr != nil && firstSandboxErr == nil {
				firstSandboxErr = readiness.sandboxErr
			}
			continue
		}
		preflighted := readiness.chatPreflighted
		routeModel := route.Model
		if routeModel == "" {
			routeModel = defaults[route.Harness]
		}
		var routeMode domain.SessionMode
		var preflightErr error
		if preflighted {
			routeMode = domain.SessionModeChat
		} else {
			routeMode, preflighted, preflightErr = m.resolveQuotaRouteMode(ctx, route, project.Config, *cfg)
		}
		if admitter != nil {
			admitted, pauseErr := admitter.TryAdmit(route.Harness, routeModel, route.Effort, routeMode)
			if !admitted {
				if firstPauseErr == nil {
					firstPauseErr = pauseErr
				}
				continue
			}
		}
		selected, selectedMode, selectedPreflighted, selectedPreflightErr, remaining = route, routeMode, preflighted, preflightErr, targets[i+1:]
		break
	}
	if err := ctx.Err(); err != nil {
		return quotaSelection{}, err
	}
	if selected.Harness == "" && role == workerquota.RoleWorker && firstPauseErr == nil && !unready && firstSandboxErr == nil &&
		len(compatibleTargets) == len(targets) {
		if route, mode, ok := m.selectLastResort(ctx, policy, cfg, project, targets, exhaustedRoutes, now); ok {
			selected, selectedMode, selectedPreflighted = route, mode, true
			remaining = []workerquota.Target{}
		}
	}
	if selected.Harness == "" {
		if firstPauseErr != nil {
			return quotaSelection{}, firstPauseErr
		}
		if blocked && !unready {
			retryAt, _ := workerquota.NextResetAt(compatibleTargets, decisionWindows, now)
			decision := workerquota.DecisionQuotaExhausted
			reason := "all otherwise-compatible worker routes are quota-exhausted"
			if reserved {
				decision = workerquota.DecisionQuotaReserved
				reason = "no otherwise-compatible worker route is admissible; at least one route is at or below its configured quota reserve floor"
			}
			if staleOnly && !reserved && retryAt.IsZero() {
				decision = workerquota.DecisionEvidenceUnknown
				reason = "quota observation is stale or unavailable"
			}
			return quotaSelection{}, &workerquota.DeferredError{
				Role:             role,
				Decision:         decision,
				RetryAt:          retryAt,
				Reason:           reason,
				RouteConstraints: append([]workerquota.Target(nil), targets...),
				Windows:          decisionWindows,
				ObservedAt:       latestQuotaObservation(decisionWindows),
			}
		}
		if firstSandboxErr != nil {
			return quotaSelection{}, fmt.Errorf("%w: %w", workerquota.ErrNoReadyRoute, firstSandboxErr)
		}
		return quotaSelection{}, workerquota.ErrNoReadyRoute
	}
	if selected != primary {
		cfg.Harness = selected.Harness
		cfg.AgentConfig.Model, cfg.AgentConfig.Effort = selected.Model, selected.Effort
		cfg.EffortOverride = selected.Effort != ""
		// Remove provider-specific inherited tuning from this copy of the
		// project while preserving role permissions and other project rules.
		project.Config.AgentConfig.Model, project.Config.AgentConfig.Effort, project.Config.AgentConfig.Mode = "", "", ""
		if cfg.Kind == domain.KindOrchestrator {
			project.Config.Orchestrator.AgentConfig.Model, project.Config.Orchestrator.AgentConfig.Effort, project.Config.Orchestrator.AgentConfig.Mode = "", "", ""
		} else {
			project.Config.Worker.AgentConfig.Model, project.Config.Worker.AgentConfig.Effort, project.Config.Worker.AgentConfig.Mode = "", "", ""
		}
	}
	if selected.Account != "" {
		cfg.AgentAccountID = selected.Account
	}
	if selected.Mode != "" {
		cfg.RequestedMode = selected.Mode
	}
	if selected.Model == "" && defaults[selected.Harness] != "" {
		cfg.AgentConfig.Model = defaults[selected.Harness]
		cfg.AgentConfig.Effort = selected.Effort
	}
	if selected != primary || selected.Mode != "" || selected.Account != "" {
		m.logger.Info("worker quota selected configured route",
			"role", role, "project", cfg.ProjectID, "harness", selected.Harness,
			"model", cfg.AgentConfig.Model, "effort", selected.Effort, "mode", selectedMode, "account", selected.Account)
	}
	if role == workerquota.RoleWorker && hasReserveFloor(windows) {
		for _, route := range targets {
			if _, assessed := decisionWindows[route]; !assessed {
				decisionWindows[route] = workerquota.Assess(windows[route], now, cfg.RequireFreshQuota).Windows
			}
		}
		m.logger.Info("worker quota admission evaluated",
			"project", cfg.ProjectID, "admission_decision", workerquota.DecisionAllowed,
			"selected_route", selected, "quota_windows", decisionWindows)
	}
	// A scheduled admission authorizes the selected fresh route. Do not
	// persist an unchecked runtime fallback budget for a later provider switch.
	if cfg.RequireFreshQuota {
		remaining = []workerquota.Target{}
	}
	return quotaSelection{
		active:           true,
		remaining:        remaining,
		mode:             selectedMode,
		chatPreflighted:  selectedPreflighted,
		chatPreflightErr: selectedPreflightErr,
	}, nil
}

func latestQuotaObservation(windows map[workerquota.Target][]workerquota.Window) time.Time {
	var latest time.Time
	for _, targetWindows := range windows {
		for _, window := range targetWindows {
			if window.ObservedAt.After(latest) {
				latest = window.ObservedAt
			}
		}
	}
	return latest
}

func hasReserveFloor(windows map[workerquota.Target][]workerquota.Window) bool {
	for _, targetWindows := range windows {
		for _, window := range targetWindows {
			if window.HasReserveFloor {
				return true
			}
		}
	}
	return false
}

func (m *Manager) roleQuotaWindows(ctx context.Context, policy *workerquota.Policy, targets []workerquota.Target, defaults map[domain.AgentHarness]string) map[workerquota.Target][]workerquota.Window {
	now := m.clock()
	var failures []workerquota.Failure
	if store, ok := m.store.(interface {
		WorkerQuotaFailures(context.Context, time.Time) ([]workerquota.Failure, error)
	}); ok {
		var err error
		failures, err = store.WorkerQuotaFailures(ctx, now)
		if err != nil {
			m.logger.Warn("worker quota failure records unavailable", "error", err)
		}
	}
	windows, err := policy.Windows(ctx, targets, failures, now, defaults)
	if err != nil {
		m.logger.Debug("worker quota source unavailable", "error", err)
	}
	return windows
}

type quotaTargetReadiness struct {
	ready           bool
	chatPreflighted bool
	sandboxErr      error
}

func (m *Manager) quotaTargetReady(ctx context.Context, target workerquota.Target, project domain.ProjectConfig, cfg ports.SpawnConfig) quotaTargetReadiness {
	if _, ok := m.agents.Agent(target.Harness); !ok || validateSpawnModel(target.Harness, target.Model) != nil {
		return quotaTargetReadiness{}
	}
	effectiveSandbox := applySpawnAgentConfig(effectiveAgentConfigWithDefaults(target.Harness, cfg.Kind, project, m.projectDefaults), cfg.AgentConfig).Sandbox
	if validateSpawnSandbox(target.Harness, effectiveSandbox) != nil {
		return quotaTargetReadiness{}
	}
	if !target.Harness.SupportsMode(target.Mode) {
		return quotaTargetReadiness{}
	}
	if target.Mode == domain.SessionModeTUI && m.validateRuntimePrerequisites() != nil {
		return quotaTargetReadiness{}
	}
	if m.agentReadiness != nil {
		readiness, err := m.agentReadiness.EnsureAgentReadiness(ctx, string(target.Harness), domain.AgentReadinessPurposeLaunch)
		if err != nil || readiness.Installation.State == domain.AgentInstallationNotInstalled {
			return quotaTargetReadiness{}
		}
		if readiness.Authentication.State == domain.AgentAuthenticationUnauthorized && readiness.Authentication.Freshness == domain.AgentReadinessFresh {
			if target.Harness != domain.HarnessAgy || target.Mode != domain.SessionModeTUI {
				return quotaTargetReadiness{}
			}
		}
	}
	if target.Mode == domain.SessionModeChat || (target.Mode == "" && (cfg.RequestedMode == domain.SessionModeChat || target.Harness.ChatOnly())) {
		if m.chat == nil || !m.chat.SupportsChat(target.Harness) {
			return quotaTargetReadiness{}
		}
		targetCfg := cfg
		targetCfg.Harness = target.Harness
		permissions := m.quotaTargetPermissions(ctx, target, project, targetCfg)
		if err := m.preflightChat(ctx, target.Harness, permissions, m.chatPreflightEnv(targetCfg, project.Env)); err != nil {
			return quotaTargetReadiness{chatPreflighted: true}
		}
		if err := m.preflightChatSandbox(ctx, target.Harness, effectiveSandbox); err != nil {
			return quotaTargetReadiness{chatPreflighted: true, sandboxErr: err}
		}
		return quotaTargetReadiness{ready: true, chatPreflighted: true}
	}
	return quotaTargetReadiness{ready: true}
}

func (m *Manager) resolveQuotaRouteMode(ctx context.Context, target workerquota.Target, project domain.ProjectConfig, cfg ports.SpawnConfig) (mode domain.SessionMode, chatPreflighted bool, preflightErr error) {
	if target.Mode != "" {
		return target.Mode, false, nil
	}
	if target.Harness.ChatOnly() {
		return domain.SessionModeChat, false, nil
	}
	mode = m.resolveSessionMode(ctx, cfg.Kind, cfg.RequestedMode)
	if mode != domain.SessionModeChat {
		return mode, false, nil
	}
	if m.chat == nil {
		return domain.SessionModeTUI, true, nil
	}
	targetCfg := cfg
	targetCfg.Harness = target.Harness
	permissions := m.quotaTargetPermissions(ctx, target, project, targetCfg)
	if err := func() error {
		if err := m.preflightChat(ctx, target.Harness, permissions, m.chatPreflightEnv(targetCfg, project.Env)); err != nil {
			return err
		}
		effectiveSandbox := applySpawnAgentConfig(effectiveAgentConfigWithDefaults(target.Harness, cfg.Kind, project, m.projectDefaults), cfg.AgentConfig).Sandbox
		return m.preflightChatSandbox(ctx, target.Harness, effectiveSandbox)
	}(); err != nil {
		fallbackAllowed := errors.Is(err, ports.ErrChatUnsupported) ||
			errors.Is(err, ports.ErrChatDriverUnavailable) ||
			errors.Is(err, ports.ErrChatDriverIncompatible) ||
			errors.Is(err, ports.ErrChatAuthRequired)
		if fallbackAllowed {
			return domain.SessionModeTUI, true, nil
		}
		return domain.SessionModeChat, true, err
	}
	return domain.SessionModeChat, true, nil
}

func (m *Manager) quotaTargetPermissions(ctx context.Context, target workerquota.Target, project domain.ProjectConfig, cfg ports.SpawnConfig) ports.PermissionMode {
	base := effectiveAgentConfigWithDefaults(target.Harness, cfg.Kind, project, m.projectDefaults)
	permissions := applySpawnAgentConfig(base, cfg.AgentConfig).Permissions
	if target.Harness == domain.HarnessUnreal && cfg.AgentConfig.Permissions == "" &&
		base.Permissions == "" {
		return ports.PermissionModeBypassPermissions
	}
	if cfg.AgentConfig.Permissions == "" && base.Permissions == "" && m.chat != nil {
		if catalog, ok := m.chat.(interface {
			PermissionModes(context.Context, domain.AgentHarness) ([]ports.PermissionMode, error)
		}); ok {
			if modes, err := catalog.PermissionModes(ctx, target.Harness); err == nil && len(modes) == 1 && modes[0] == ports.PermissionModeDefault {
				return ports.PermissionModeDefault
			}
		}
	}
	return permissions
}

// selectLastResort applies the opt-in emergency pool after normal routing has
// found nothing. It returns false unless the strict exhaustion gate holds, the
// project is opted in, and an allowlisted free route is ready and not cooling.
func (m *Manager) selectLastResort(ctx context.Context, policy *workerquota.Policy, cfg *ports.SpawnConfig, project *domain.ProjectRecord,
	targets []workerquota.Target, exhausted map[workerquota.Target]bool, now time.Time) (workerquota.Target, domain.SessionMode, bool) {
	lr := policy.LastResort
	if lr == nil {
		return workerquota.Target{}, "", false
	}
	if !lr.ProjectAllowed(string(cfg.ProjectID)) {
		return workerquota.Target{}, "", false
	}
	if !lr.Eligible(targets, exhausted) {
		m.logger.Debug("worker quota last resort gate closed", "project", cfg.ProjectID)
		return workerquota.Target{}, "", false
	}
	admitter := autoSpawnAdmitterFrom(ctx)
	for _, route := range lr.Routes {
		if workerquota.ValidateFreeRoute(route) != nil || lr.Cooldowns.Blocked(route, now) {
			continue
		}
		if !m.quotaTargetReady(ctx, route, project.Config, *cfg).ready {
			continue
		}
		mode, _, err := m.resolveQuotaRouteMode(ctx, route, project.Config, *cfg)
		if err != nil {
			continue
		}
		if admitter != nil {
			if ok, _ := admitter.TryAdmit(route.Harness, route.Model, route.Effort, mode); !ok {
				continue
			}
		}
		m.logger.Warn("worker quota last resort selected free route",
			"project", cfg.ProjectID, "harness", route.Harness, "model", route.Model,
			"reason", "agy and codex pools confirmed quota-exhausted")
		return route, mode, true
	}
	m.logger.Info("worker quota last resort has no available free route", "project", cfg.ProjectID)
	return workerquota.Target{}, "", false
}

// hasReservedWindow reports whether any assessed window is blocked only by a
// reserve floor, which is a policy choice rather than confirmed exhaustion.
func hasReservedWindow(windows []workerquota.Window) bool {
	for _, w := range windows {
		if w.Decision == workerquota.DecisionQuotaReserved {
			return true
		}
	}
	return false
}
