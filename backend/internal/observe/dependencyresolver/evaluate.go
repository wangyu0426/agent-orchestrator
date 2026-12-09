package dependencyresolver

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Release dispositions are what the scheduler would do with an issue whose
// classification and current ownership are known. They are the single source of
// truth shared by the live release path and the read-only migration audit.
const (
	// DispositionRelease: READY, open and unassigned; the release assignee
	// would be added.
	DispositionRelease = releaseOutcomeReleased
	// DispositionAlreadyAssigned: READY and the release assignee already owns it.
	DispositionAlreadyAssigned = releaseOutcomeAlreadyAssigned
	// DispositionConflict: READY but another assignee owns it; nothing is added.
	DispositionConflict = releaseOutcomeConflict
	// DispositionNotReady: not READY (BLOCKED, RUNNING, DONE or ERROR).
	DispositionNotReady = releaseOutcomeNotReady
)

// releaseDisposition decides what release does with an issue. It is used by
// the live release path after a fresh revalidation and by Evaluate. A READY
// result for an issue that is not open is an inconsistency, returned as an
// error so callers fail closed instead of releasing.
func releaseDisposition(result Result, current ports.GitHubDependencyIssue, login string) (string, error) {
	if result.State != StateReady {
		return DispositionNotReady, nil
	}
	if !strings.EqualFold(current.State, "open") {
		return "", fmt.Errorf("issue state changed to %q before assignment", current.State)
	}
	if containsLogin(current.Assignees, login) {
		return DispositionAlreadyAssigned, nil
	}
	if len(current.Assignees) > 0 {
		return DispositionConflict, nil
	}
	return DispositionRelease, nil
}

// Eligibility is the scheduler's verdict on one manifest member.
type Eligibility struct {
	State       State
	Reason      string
	Disposition string
}

// EvaluateInput is everything the scheduler would consider, supplied
// explicitly so two graphs can be judged under identical conditions.
type EvaluateInput struct {
	Repo domain.TrackerRepo
	// Roots maps each configured root to the manifest being judged.
	Roots map[int]dagmanifest.Manifest
	// Evidence is one fresh observation per issue (members and every
	// prerequisite). A missing issue is an error: incomplete evidence must not
	// pass as a verdict.
	Evidence map[int]ports.GitHubDependencyObservation
	// NoPRPolicy is the project's explicit completion policy.
	NoPRPolicy domain.TrackerNoPRCompletionPolicy
	// Active marks issues with a live AO session (repository#issue keys, see
	// ActiveIssueKeys).
	Active map[string]bool
	// ReleaseAssignee is the root release login. Per-root logins may be given in
	// ReleaseAssignees; the single value is the fallback.
	ReleaseAssignee  string
	ReleaseAssignees map[int]string
}

// Evaluate classifies every member of every root with the production
// classifier (completion policy, merge evidence, transitive and cross-root
// prerequisites, shared-ownership conflicts, active sessions) and applies the
// production release disposition to the current assignees. It performs no
// I/O and is deterministic.
func Evaluate(ctx context.Context, in EvaluateInput) (map[int]Eligibility, error) {
	set := newManifestSet()
	for root, manifest := range in.Roots {
		set.valid[root] = rootManifest{root: root, manifest: manifest, hash: manifest.Hash()}
	}
	observe := func(_ context.Context, issue int) (ports.GitHubDependencyObservation, error) {
		observation, ok := in.Evidence[issue]
		if !ok {
			return ports.GitHubDependencyObservation{}, fmt.Errorf("no evidence for #%d", issue)
		}
		return observation, nil
	}
	roots := make([]int, 0, len(in.Roots))
	for root := range in.Roots {
		roots = append(roots, root)
	}
	sort.Ints(roots)
	out := map[int]Eligibility{}
	for _, root := range roots {
		attached := set.attach(root, in.Repo.Native, observe)
		for _, member := range in.Roots[root].Members() {
			if _, done := out[member]; done {
				continue // shared members are classified ERROR identically under every owner
			}
			graph, err := loadGraph(ctx, attached, in.Repo, []int{member})
			if err != nil {
				return nil, fmt.Errorf("evaluate #%d: %w", member, err)
			}
			result := classify(member, in.Repo.Native, in.NoPRPolicy, graph, in.Active, map[int]bool{}, map[int]Result{})
			login := in.ReleaseAssignee
			if specific := in.ReleaseAssignees[root]; specific != "" {
				login = specific
			}
			disposition, err := releaseDisposition(result, graph[member].Issue, login)
			if err != nil {
				result = Result{State: StateError, Reason: err.Error()}
				disposition = DispositionNotReady
			}
			if _, configuredRoot := in.Roots[member]; configuredRoot {
				// The scheduler never releases an issue that is itself a configured
				// root (releasePhase skips rootIDs): roots are discovery-only.
				disposition = DispositionNotReady
			}
			out[member] = Eligibility{State: result.State, Reason: result.Reason, Disposition: disposition}
		}
	}
	return out, nil
}
