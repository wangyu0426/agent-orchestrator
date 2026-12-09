package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"time"
)

// schedulerStatusResponse mirrors domain.TrackerDependencySchedulerStatus, the
// `scheduler` block of GET /api/v1/projects/{id}/dependency-graph.
type schedulerStatusResponse struct {
	Health               string                   `json:"health"`
	Reasons              []schedulerReason        `json:"reasons"`
	Running              bool                     `json:"running"`
	StartedAt            time.Time                `json:"startedAt"`
	LastCycle            *schedulerCycle          `json:"lastCycle,omitempty"`
	ProviderBackoffUntil *time.Time               `json:"providerBackoffUntil,omitempty"`
	Candidates           []schedulerCandidate     `json:"candidates"`
	SuppressedRoots      []schedulerRootBackoff   `json:"suppressedRoots"`
	Budgets              schedulerBudgetsResponse `json:"budgets"`
}

type schedulerReason struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Issue   int    `json:"issue,omitempty"`
}

type schedulerCycle struct {
	StartedAt        time.Time           `json:"startedAt"`
	FinishedAt       time.Time           `json:"finishedAt"`
	Outcome          string              `json:"outcome"`
	Error            string              `json:"error,omitempty"`
	ObserveMillis    int64               `json:"observeMillis"`
	ReleaseMillis    int64               `json:"releaseMillis"`
	ObserveRequests  int64               `json:"observeRequests"`
	ReleaseRequests  int64               `json:"releaseRequests"`
	Ready            int                 `json:"ready"`
	Attempted        int                 `json:"attempted"`
	Released         int                 `json:"released"`
	Failed           int                 `json:"failed"`
	Deferred         int                 `json:"deferred"`
	StalledCycles    int                 `json:"stalledCycles"`
	ObservationCache schedulerCacheStats `json:"observationCache"`
	Frontier         *schedulerFrontier  `json:"frontier,omitempty"`
	Manifests        []schedulerManifest `json:"manifests"`
}

type schedulerFrontier struct {
	TotalNodes     int                     `json:"totalNodes"`
	FrontierNodes  int                     `json:"frontierNodes"`
	Ready          int                     `json:"ready"`
	Running        int                     `json:"running"`
	Blocked        int                     `json:"blocked"`
	Done           int                     `json:"done"`
	Error          int                     `json:"error"`
	RootsActive    int                     `json:"rootsActive"`
	RootsQuiescent int                     `json:"rootsQuiescent"`
	RootsRetired   int                     `json:"rootsRetired"`
	RetainedRoots  int                     `json:"retainedRoots"`
	Reactivated    int                     `json:"reactivated"`
	Refreshed      int                     `json:"refreshed"`
	Roots          []schedulerFrontierRoot `json:"roots"`
}

type schedulerFrontierRoot struct {
	Root               int        `json:"root"`
	Lifecycle          string     `json:"lifecycle"`
	Children           int        `json:"children"`
	Ready              int        `json:"ready"`
	Running            int        `json:"running"`
	Blocked            int        `json:"blocked"`
	Done               int        `json:"done"`
	Error              int        `json:"error"`
	LastVerifiedAt     time.Time  `json:"lastVerifiedAt"`
	NextAuditAt        *time.Time `json:"nextAuditAt,omitempty"`
	ReactivationReason string     `json:"reactivationReason,omitempty"`
	ReactivatedAt      *time.Time `json:"reactivatedAt,omitempty"`
}

// schedulerManifest is one root's ao-dag manifest as read in the last cycle.
type schedulerManifest struct {
	Root  int    `json:"root"`
	Hash  string `json:"hash,omitempty"`
	Nodes int    `json:"nodes"`
	Edges int    `json:"edges"`
	Error string `json:"error,omitempty"`
	// ApprovedHash is the owner-approved revision; Hash differing from it means
	// the root issue was edited without approval and the root schedules nothing.
	ApprovedHash string `json:"approvedHash,omitempty"`
}

type schedulerCacheStats struct {
	Entries          int    `json:"entries"`
	Hits             int    `json:"hits"`
	Misses           int    `json:"misses"`
	RollingRechecked int    `json:"rollingRechecked"`
	FeedEvicted      int    `json:"feedEvicted"`
	ReleaseEvicted   int    `json:"releaseEvicted"`
	FeedStatus       string `json:"feedStatus"`
	StructureRetry   bool   `json:"structureRetry"`
	Flushed          bool   `json:"flushed"`
}

type schedulerCandidate struct {
	Issue         int        `json:"issue"`
	Root          int        `json:"root"`
	ReadySince    time.Time  `json:"readySince"`
	Failures      int        `json:"failures"`
	LastAttemptAt *time.Time `json:"lastAttemptAt,omitempty"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	LastOutcome   string     `json:"lastOutcome,omitempty"`
	LastError     string     `json:"lastError,omitempty"`
}

type schedulerRootBackoff struct {
	Root  int       `json:"root"`
	Until time.Time `json:"until"`
}

type schedulerBudgetsResponse struct {
	TickIntervalMillis        int64 `json:"tickIntervalMillis"`
	ObservationTimeoutMillis  int64 `json:"observationTimeoutMillis"`
	CandidateTimeoutMillis    int64 `json:"candidateTimeoutMillis"`
	MaxReleasesPerCycle       int   `json:"maxReleasesPerCycle"`
	CandidateBackoffMinMillis int64 `json:"candidateBackoffMinMillis"`
	CandidateBackoffMaxMillis int64 `json:"candidateBackoffMaxMillis"`
	RollingRechecks           int   `json:"rollingRechecks"`
	RootRetireAfterMillis     int64 `json:"rootRetireAfterMillis"`
	RootAuditIntervalMillis   int64 `json:"rootAuditIntervalMillis"`
}

// projectSchedulerSummary is one project's line in `ao status` and the input
// to its doctor check.
type projectSchedulerSummary struct {
	Project string            `json:"project"`
	Health  string            `json:"health,omitempty"`
	Summary string            `json:"summary,omitempty"`
	Reasons []schedulerReason `json:"reasons,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// schedulerReadTimeout bounds the whole scheduler read for `ao status` and
// doctor. The reads are local and never reach GitHub.
const schedulerReadTimeout = 5 * time.Second

// trackerSchedulerSummaries reads scheduler status for every project that has
// one, using the read-only project list and dependency graph routes. Projects
// without dependency roots, or with tracker intake gated off, have none.
func (c *commandContext) trackerSchedulerSummaries(ctx context.Context) ([]projectSchedulerSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, schedulerReadTimeout)
	defer cancel()
	var projects projectListResult
	if err := c.getJSON(ctx, "projects", &projects); err != nil {
		return nil, err
	}
	sort.Slice(projects.Projects, func(i, j int) bool { return projects.Projects[i].ID < projects.Projects[j].ID })
	summaries := make([]projectSchedulerSummary, 0)
	for _, project := range projects.Projects {
		if project.ResolveError != "" {
			continue
		}
		var graph dependencyGraphResponse
		if err := c.getJSON(ctx, "projects/"+url.PathEscape(project.ID)+"/dependency-graph", &graph); err != nil {
			summaries = append(summaries, projectSchedulerSummary{Project: project.ID, Error: err.Error()})
			continue
		}
		if graph.Scheduler == nil {
			continue
		}
		summaries = append(summaries, projectSchedulerSummary{
			Project: project.ID,
			Health:  graph.Scheduler.Health,
			Summary: schedulerCycleLine(graph.Scheduler, c.deps.Now()),
			Reasons: graph.Scheduler.Reasons,
		})
	}
	return summaries, nil
}

func millis(ms int64) time.Duration {
	return (time.Duration(ms) * time.Millisecond).Round(100 * time.Millisecond)
}

// schedulerCycleLine is a one-line summary of the last cycle.
func schedulerCycleLine(status *schedulerStatusResponse, now time.Time) string {
	cycle := status.LastCycle
	if cycle == nil {
		if status.Running {
			return "first cycle running"
		}
		return "no cycle completed yet"
	}
	line := fmt.Sprintf("last cycle %s ago (%s): observe %s/%d req, release %s/%d req; ready %d, released %d, failed %d, deferred %d",
		now.Sub(cycle.FinishedAt).Round(time.Second), cycle.Outcome,
		millis(cycle.ObserveMillis), cycle.ObserveRequests, millis(cycle.ReleaseMillis), cycle.ReleaseRequests,
		cycle.Ready, cycle.Released, cycle.Failed, cycle.Deferred)
	if status.Running {
		line += "; cycle running"
	}
	return line
}

func writeSchedulerSummaries(out io.Writer, summaries []projectSchedulerSummary, readErr string) error {
	if readErr == "" && len(summaries) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(out, "  tracker scheduler:"); err != nil {
		return err
	}
	if readErr != "" {
		_, err := fmt.Fprintf(out, "    unavailable: %s\n", readErr)
		return err
	}
	for _, summary := range summaries {
		if summary.Error != "" {
			if _, err := fmt.Fprintf(out, "    %s: unavailable (%s)\n", summary.Project, summary.Error); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(out, "    %s: %s, %s\n", summary.Project, summary.Health, summary.Summary); err != nil {
			return err
		}
		if len(summary.Reasons) > 0 {
			more := ""
			if len(summary.Reasons) > 1 {
				more = fmt.Sprintf(" (+%d more; see ao doctor)", len(summary.Reasons)-1)
			}
			if _, err := fmt.Fprintf(out, "      %s: %s%s\n", summary.Reasons[0].Code, summary.Reasons[0].Message, more); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeSchedulerDetail prints the scheduler block of `ao project dependency-graph`.
func writeSchedulerDetail(out io.Writer, status *schedulerStatusResponse, now time.Time) error {
	if status == nil {
		return nil
	}
	b := &strings.Builder{}
	fmt.Fprintf(b, "Scheduler: %s, %s\n", status.Health, schedulerCycleLine(status, now))
	for _, reason := range status.Reasons {
		fmt.Fprintf(b, "  %s: %s\n", reason.Code, reason.Message)
	}
	if cycle := status.LastCycle; cycle != nil {
		cache := cycle.ObservationCache
		fmt.Fprintf(b, "  observation cache: %d entries, %d hits, %d misses, %d rechecked, feed %s\n",
			cache.Entries, cache.Hits, cache.Misses, cache.RollingRechecked, cache.FeedStatus)
		for _, manifest := range cycle.Manifests {
			if manifest.Error != "" {
				if manifest.Hash != "" {
					fmt.Fprintf(b, "  manifest root #%d: UNAPPROVED revision %s (approved %s): %s\n", manifest.Root, shortHash(manifest.Hash), shortHash(manifest.ApprovedHash), manifest.Error)
					continue
				}
				fmt.Fprintf(b, "  manifest root #%d: INVALID (%s)\n", manifest.Root, manifest.Error)
				continue
			}
			fmt.Fprintf(b, "  manifest root #%d: %d nodes, %d edges, revision %s (root issue body)\n", manifest.Root, manifest.Nodes, manifest.Edges, shortHash(manifest.Hash))
		}
	}
	if cycle := status.LastCycle; cycle != nil && cycle.Frontier != nil {
		f := cycle.Frontier
		fmt.Fprintf(b, "  frontier: %d of %d nodes unresolved (ready %d, running %d, blocked %d, error %d); roots: %d active, %d quiescent, %d retired\n",
			f.FrontierNodes, f.TotalNodes, f.Ready, f.Running, f.Blocked, f.Error, f.RootsActive, f.RootsQuiescent, f.RootsRetired)
		for _, root := range f.Roots {
			if root.Lifecycle == "retired" || root.ReactivationReason != "" {
				fmt.Fprintf(b, "    root #%d %s, %d/%d done", root.Root, root.Lifecycle, root.Done, root.Children)
				if root.NextAuditAt != nil {
					fmt.Fprintf(b, ", next audit %s", root.NextAuditAt.Format(time.RFC3339))
				}
				if root.ReactivationReason != "" {
					fmt.Fprintf(b, ", last reactivation: %s", root.ReactivationReason)
				}
				b.WriteString("\n")
			}
		}
	}
	for _, candidate := range status.Candidates {
		fmt.Fprintf(b, "  pending #%d (root #%d) ready since %s, failures %d", candidate.Issue, candidate.Root, candidate.ReadySince.Format(time.RFC3339), candidate.Failures)
		if candidate.NextAttemptAt != nil {
			fmt.Fprintf(b, ", next attempt %s", candidate.NextAttemptAt.Format(time.RFC3339))
		}
		b.WriteString("\n")
	}
	budgets := status.Budgets
	fmt.Fprintf(b, "  budgets: tick %s, observation %s, %d releases/cycle at %s each, backoff %s-%s, %d rechecks/cycle\n",
		millis(budgets.TickIntervalMillis), millis(budgets.ObservationTimeoutMillis), budgets.MaxReleasesPerCycle,
		millis(budgets.CandidateTimeoutMillis), millis(budgets.CandidateBackoffMinMillis), millis(budgets.CandidateBackoffMaxMillis),
		budgets.RollingRechecks)
	_, err := io.WriteString(out, b.String())
	return err
}

const doctorSectionTrackerScheduler = "Tracker scheduler"

// schedulerHints maps a health reason to the operator's next step.
var schedulerHints = map[string]string{
	"observation_failed":      "nothing is released until observation succeeds; check GitHub reachability and token scopes, then `ao project dependency-graph <id>` for the scan error",
	"cycle_overdue":           "the scheduler is not completing cycles; check the daemon log for `tracker dependency resolver` errors",
	"release_stalled":         "READY issues are not being released; inspect each pending candidate's last error with `ao project dependency-graph <id>`",
	"release_failures":        "release attempts failed in the last cycle and will be retried with backoff",
	"candidate_backoff":       "this issue is retried automatically with exponential backoff; other READY issues are unaffected",
	"root_suppressed":         "verify the root's release assignee can be assigned in the repository",
	"provider_rate_limited":   "GitHub rate limit; reconciliation resumes automatically at the reset time",
	"ready_waiting":           "a READY issue has waited several cycles; check per-cycle release capacity and candidate errors",
	"observation_near_budget": "observation is close to its time budget; check GitHub latency and the cycle summary in the daemon log",
	"snapshot_incomplete":     "a root overlaps a fenced graph publication; the snapshot resumes once the publication completes or is recovered (`ao project dependency-graph <id>`)",
	"manifest_invalid":        "a root's ao-dag manifest is missing, malformed, conflicting or not the owner-approved revision; only that root's work is held. Fix the block in the root issue body, or have the owner review and approve the revision with `ao project dependency-graph approve-manifest` (see docs/dependency-manifest-cutover.md); healthy roots keep progressing",
	"change_feed_failed":      "cached history falls back to rolling rechecks; releases still revalidate freshly",
}

// schedulerDoctorChecks turns scheduler summaries into doctor checks.
func schedulerDoctorChecks(summaries []projectSchedulerSummary, readErr error) []doctorCheck {
	if readErr != nil {
		return []doctorCheck{{Level: doctorWarn, Section: doctorSectionTrackerScheduler, Name: "status", Message: "could not read scheduler status: " + readErr.Error()}}
	}
	checks := make([]doctorCheck, 0, len(summaries))
	for _, summary := range summaries {
		check := doctorCheck{Section: doctorSectionTrackerScheduler, Name: summary.Project}
		switch {
		case summary.Error != "":
			check.Level, check.Message = doctorWarn, "scheduler status unavailable: "+summary.Error
		case summary.Health == "failing":
			check.Level = doctorFail
		case summary.Health == "degraded":
			check.Level = doctorWarn
		default:
			check.Level = doctorPass
		}
		if summary.Error == "" {
			parts := []string{summary.Health + ", " + summary.Summary}
			for _, reason := range summary.Reasons {
				part := reason.Code + ": " + reason.Message
				if hint := schedulerHints[reason.Code]; hint != "" {
					part += " -> " + hint
				}
				parts = append(parts, part)
			}
			check.Message = strings.Join(parts, "; ")
		}
		checks = append(checks, check)
	}
	return checks
}

func shortHash(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}
