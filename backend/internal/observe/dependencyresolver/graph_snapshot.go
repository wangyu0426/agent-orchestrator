package dependencyresolver

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const (
	maxGraphTextBytes       = 1024
	maxGraphTitleBytes      = 512
	maxSessionsPerIssue     = 20
	maxPublicScanErrorBytes = 512
)

var (
	authorizationValuePattern = regexp.MustCompile(`(?i)(["']?authorization["']?\s*[:=]\s*["']?)([^"'\r\n,;}]+)`)
	secretAssignmentPattern   = regexp.MustCompile(`(?i)(["']?(?:authorization|access[_ -]?token|token|password|secret)["']?\s*[:=]\s*["']?)([^"'\s,;}]+)`)
	bearerPattern             = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/-]+=*`)
	githubTokenPattern        = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`)
	urlCredentialPattern      = regexp.MustCompile(`(?i)(https?://)[^/@\s]+@`)
)

func makeGraphSnapshot(projectID, snapshotID string, observedAt time.Time, configuredRoots []domain.TrackerDependencyRoot, snapshots []rootSnapshot, owners map[int][]rootSnapshot, rootIDs map[int]bool, active map[string]bool, sessions []domain.SessionRecord, resolverInputs domain.TrackerDependencyGraphResolverInputs) domain.TrackerDependencyGraphSnapshot {
	roots := make([]domain.TrackerDependencyGraphRoot, 0, len(configuredRoots))
	issues := make(map[int]domain.TrackerDependencyGraphIssue)
	edges := make(map[string]domain.TrackerDependencyGraphEdge)
	for _, root := range configuredRoots {
		entry := domain.TrackerDependencyGraphRoot{Issue: root.Issue, ReleaseAssignee: root.ReleaseAssignee}
		for _, snapshot := range snapshots {
			if snapshot.root == root.Issue {
				entry.Title = limitedText(snapshot.rootIssue.Title, maxGraphTitleBytes)
				entry.IssueState = limitedText(snapshot.rootIssue.State, maxGraphTextBytes)
				entry.ManifestHash = snapshot.manifestHash
				break
			}
		}
		roots = append(roots, entry)
	}

	for _, snapshot := range snapshots {
		classified := classifyGraphSnapshot(snapshot.graph, active, resolverInputs.Repository, resolverInputs.NoPRCompletionPolicy)
		for child, parent := range snapshot.parentByChild {
			addGraphEdge(edges, parent, child, domain.TrackerDependencyGraphParentEdge)
		}
		for number, observation := range snapshot.graph {
			result := classified[number]
			if len(owners[number]) > 1 && !rootIDs[number] {
				result = Result{State: StateError, Reason: "issue belongs to more than one configured root"}
			}
			scope := domain.TrackerDependencyGraphPrerequisite
			if rootIDs[number] {
				scope = domain.TrackerDependencyGraphRootScope
			} else if snapshot.children[number] {
				scope = domain.TrackerDependencyGraphChild
			}
			releaseEligible := scope == domain.TrackerDependencyGraphChild && !rootIDs[number] && len(owners[number]) == 1 && result.State == StateReady
			issue := domain.TrackerDependencyGraphIssue{
				Number:               number,
				Title:                limitedText(observation.Issue.Title, maxGraphTitleBytes),
				IssueState:           limitedText(observation.Issue.State, maxGraphTextBytes),
				StateReason:          limitedText(observation.Issue.StateReason, maxGraphTextBytes),
				Scope:                scope,
				ResolverState:        domain.TrackerDependencyGraphState(result.State),
				ReleaseEligible:      releaseEligible,
				Reason:               limitedText(result.Reason, maxGraphTextBytes),
				Blockers:             limitedStrings(result.Blockers, maxGraphTextBytes),
				RequiredMergeCommits: append([]string{}, result.RequiredMergeCommits...),
				BlockedBy:            make([]int, 0, len(observation.BlockedBy)),
				Completion: domain.TrackerDependencyGraphCompletion{
					Completed:      observation.Completion.Completed,
					Running:        observation.Completion.Running,
					Error:          limitedText(observation.Completion.Error, maxGraphTextBytes),
					Reason:         limitedText(observation.Completion.Reason, maxGraphTextBytes),
					PRNumber:       observation.Completion.PRNumber,
					MergeCommitSHA: observation.Completion.MergeCommitSHA,
				},
			}
			for _, blocker := range observation.BlockedBy {
				issue.BlockedBy = append(issue.BlockedBy, blocker.Number)
				addGraphEdge(edges, number, blocker.Number, domain.TrackerDependencyGraphBlockedByEdge)
			}
			sort.Ints(issue.BlockedBy)
			issue.BlockedBy = compactInts(issue.BlockedBy)
			issue.SessionIDs, issue.SessionIDsTruncated = linkedSessionIDs(projectID, resolverInputs.Repository, number, sessions)
			if existing, exists := issues[number]; exists {
				if existing.Scope == domain.TrackerDependencyGraphChild || scope != domain.TrackerDependencyGraphChild {
					continue
				}
			}
			issues[number] = issue
		}
	}

	issueNumbers := make([]int, 0, len(issues))
	for number := range issues {
		issueNumbers = append(issueNumbers, number)
	}
	sort.Ints(issueNumbers)
	issueList := make([]domain.TrackerDependencyGraphIssue, 0, len(issueNumbers))
	for _, number := range issueNumbers {
		issue := issues[number]
		for _, snapshot := range snapshots {
			if parent, ok := snapshot.parentByChild[number]; ok {
				issue.ParentIssue = parent
				break
			}
		}
		issueList = append(issueList, issue)
	}

	edgeList := make([]domain.TrackerDependencyGraphEdge, 0, len(edges))
	for _, edge := range edges {
		edgeList = append(edgeList, edge)
	}
	sort.Slice(edgeList, func(i, j int) bool {
		if edgeList[i].FromIssue != edgeList[j].FromIssue {
			return edgeList[i].FromIssue < edgeList[j].FromIssue
		}
		if edgeList[i].Kind != edgeList[j].Kind {
			return edgeList[i].Kind < edgeList[j].Kind
		}
		return edgeList[i].ToIssue < edgeList[j].ToIssue
	})
	sort.Slice(roots, func(i, j int) bool { return roots[i].Issue < roots[j].Issue })
	return domain.TrackerDependencyGraphSnapshot{
		SnapshotID:     snapshotID,
		ObservedAt:     observedAt,
		ResolverInputs: resolverInputs,
		Roots:          roots,
		Issues:         issueList,
		Edges:          edgeList,
	}
}

// classifyGraphSnapshot uses the resolver's classifier over the unmodified
// observations. Discovery-root and ownership gates are represented separately
// by scope and ReleaseEligible, preserving completion semantics when a root is
// used as a prerequisite.
func classifyGraphSnapshot(graph map[int]ports.GitHubDependencyObservation, active map[string]bool, repository string, noPRPolicy domain.TrackerNoPRCompletionPolicy) map[int]Result {
	results := make(map[int]Result, len(graph))
	for number := range graph {
		results[number] = classify(number, repository, noPRPolicy, graph, active, map[int]bool{}, map[int]Result{})
	}
	return results
}

func (o *Observer) recordScanFailure(ctx context.Context, projectID string, attemptedAt time.Time, err error) {
	store, ok := o.store.(SnapshotStore)
	if !ok {
		return
	}
	if persistErr := store.RecordTrackerDependencyGraphFailure(ctx, projectID, attemptedAt, safeScanError(err)); persistErr != nil {
		o.logger.Error("tracker dependency resolver: could not persist scan failure", "project", projectID, "err", persistErr)
	}
}

func safeScanError(err error) string {
	if err == nil {
		return ""
	}
	value := strings.TrimSpace(err.Error())
	value = urlCredentialPattern.ReplaceAllString(value, `${1}[redacted]@`)
	value = authorizationValuePattern.ReplaceAllString(value, `${1}[redacted]`)
	value = bearerPattern.ReplaceAllString(value, "Bearer [redacted]")
	value = secretAssignmentPattern.ReplaceAllString(value, `${1}[redacted]`)
	value = githubTokenPattern.ReplaceAllString(value, "[redacted]")
	return limitedText(value, maxPublicScanErrorBytes)
}

func limitedStrings(values []string, limit int) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, limitedText(value, limit))
	}
	return out
}

func limitedText(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) <= limit {
		return value
	}
	value = value[:limit-3]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value + "..."
}

func addGraphEdge(edges map[string]domain.TrackerDependencyGraphEdge, from, to int, kind domain.TrackerDependencyGraphEdgeKind) {
	edge := domain.TrackerDependencyGraphEdge{FromIssue: from, ToIssue: to, Kind: kind}
	key := string(kind) + ":" + strconv.Itoa(from) + ":" + strconv.Itoa(to)
	edges[key] = edge
}

func linkedSessionIDs(projectID, repository string, issue int, sessions []domain.SessionRecord) ([]domain.SessionID, bool) {
	ids := make([]domain.SessionID, 0)
	for _, session := range sessions {
		if string(session.ProjectID) != projectID {
			continue
		}
		repo, linkedIssue, ok := parseGitHubIssueID(string(session.IssueID))
		if ok && strings.EqualFold(repo, repository) && linkedIssue == issue {
			ids = append(ids, session.ID)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if len(ids) <= maxSessionsPerIssue {
		return ids, false
	}
	return ids[:maxSessionsPerIssue], true
}

func compactInts(values []int) []int {
	if len(values) < 2 {
		return values
	}
	out := values[:1]
	for _, value := range values[1:] {
		if value != out[len(out)-1] {
			out = append(out, value)
		}
	}
	return out
}
