package usage

import (
	"cmp"
	"context"
	"slices"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func (r *CodexEfficiencyReader) taskDeliveries(
	ctx context.Context,
	window []domain.CodexEfficiencySample,
	owners []domain.CodexEfficiencyOwner,
	byNative map[string]domain.CodexEfficiencyOwner,
	project domain.ProjectID,
) ([]domain.CodexEfficiencyDelivery, error) {
	windowNatives := map[string]bool{}
	for _, sample := range window {
		if sample.Usage > 0 {
			windowNatives[sample.NativeID] = true
		}
	}
	nativesBySession := map[domain.SessionID]map[string]bool{}
	tasks := map[codexTaskKey]bool{}
	for _, owner := range owners {
		if owner.Role != "worker" || owner.ProjectID == "" || owner.IssueID == "" ||
			(project != "" && owner.ProjectID != project) {
			continue
		}
		if nativesBySession[owner.SessionID] == nil {
			nativesBySession[owner.SessionID] = map[string]bool{}
		}
		nativesBySession[owner.SessionID][owner.NativeID] = true
		if windowNatives[owner.NativeID] {
			tasks[codexTaskKey{owner.ProjectID, owner.IssueID}] = true
		}
	}

	deliveries := make([]domain.CodexEfficiencyDelivery, 0, len(tasks))
	for task := range tasks {
		delivery, delivered, err := r.taskDelivery(ctx, task, nativesBySession, byNative)
		if err != nil {
			return nil, err
		}
		if delivered {
			deliveries = append(deliveries, delivery)
		}
	}
	slices.SortFunc(deliveries, func(a, b domain.CodexEfficiencyDelivery) int {
		return cmp.Or(cmp.Compare(a.ProjectID, b.ProjectID), cmp.Compare(a.IssueID, b.IssueID))
	})
	return deliveries, nil
}

func (r *CodexEfficiencyReader) taskDelivery(
	ctx context.Context,
	task codexTaskKey,
	nativesBySession map[domain.SessionID]map[string]bool,
	byNative map[string]domain.CodexEfficiencyOwner,
) (domain.CodexEfficiencyDelivery, bool, error) {
	delivery := domain.CodexEfficiencyDelivery{ProjectID: task.project, IssueID: task.issue}
	sessions, err := r.store.ListCodexEfficiencyTaskSessions(ctx, task.project, task.issue)
	if err != nil || !slices.ContainsFunc(sessions, func(s domain.CodexEfficiencyTaskSession) bool { return s.Delivered }) {
		return delivery, false, err
	}

	var partial, ambiguous, unsupported bool
	var nativeIDs []string
	for _, session := range sessions {
		natives := nativesBySession[session.SessionID]
		unsupported = unsupported || session.Unsupported
		partial = partial || session.MissingTurn || len(natives) == 0
		for nativeID := range natives {
			if byNative[nativeID].SessionID != session.SessionID {
				ambiguous = true
				continue
			}
			nativeIDs = append(nativeIDs, nativeID)
		}
	}

	switch {
	case ambiguous:
		delivery.Attribution = "ambiguous"
	case unsupported:
		delivery.Attribution = "unsupported"
	default:
		turns, err := r.store.ListCodexEfficiencyLifecycleTurns(ctx, nativeIDs)
		if err != nil {
			return delivery, false, err
		}
		attributeCodexDelivery(&delivery, nativeIDs, turns, partial)
	}
	return delivery, true, nil
}

func attributeCodexDelivery(
	delivery *domain.CodexEfficiencyDelivery,
	nativeIDs []string,
	turns []domain.CodexEfficiencyLifecycleTurn,
	partial bool,
) {
	var model, effort string
	var mixed, unknown bool
	seen := map[string]bool{}
	for _, turn := range turns {
		seen[turn.NativeID] = true
		partial = partial || turn.TurnID == "" || turn.UsageEvents == 0 ||
			turn.Starts != 1 || turn.Ends != 1 || turn.Gaps > 0
		unknown = unknown || turn.UnknownConfigs > 0 || turn.Configurations == 0
		mixed = mixed || turn.Configurations > 1
		if turn.Configurations == 1 {
			mixed = mixed || (model != "" && (turn.Model != model || turn.Effort != effort))
			model, effort = turn.Model, turn.Effort
		}
	}
	switch {
	case mixed:
		delivery.Attribution = "mixed"
	case partial || len(seen) != len(nativeIDs) || len(turns) == 0:
		delivery.Attribution = "partial"
	case unknown:
		delivery.Attribution = "unknown"
	default:
		delivery.Attribution = "verified"
		delivery.Model, delivery.Effort = model, effort
	}
}
