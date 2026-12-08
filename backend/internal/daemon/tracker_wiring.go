package daemon

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	scmgitlab "github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/gitlab"
	trackergithub "github.com/aoagents/agent-orchestrator/backend/internal/adapters/tracker/github"
	trackergitlab "github.com/aoagents/agent-orchestrator/backend/internal/adapters/tracker/gitlab"
	trackermulti "github.com/aoagents/agent-orchestrator/backend/internal/adapters/tracker/multi"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
)

func newGitHubTracker() (ports.Tracker, error) {
	return newGitHubTrackerWithAuth(githubAuthWiring{})
}

func newGitHubTrackerWithAuth(ghAuth githubAuthWiring) (ports.Tracker, error) {
	if ghAuth.appEnabled {
		if ghAuth.appTokens == nil {
			return nil, errors.New("github app auth enabled but token source unavailable")
		}
		return trackergithub.New(trackergithub.Options{
			Token:   ghAuth.appTokens,
			BaseURL: ghAuth.apiBaseURL,
		})
	}
	return trackergithub.New(trackergithub.Options{Token: &ghTokenSource{}})
}

// ghTokenSource mirrors the SCM credential precedence: AO_GITHUB_TOKEN →
// GITHUB_TOKEN (via EnvTokenSource) → `gh auth token` CLI fallback with
// short-lived caching. This matches the old lazyGitHubTracker's token chain
// and the GitLab tracker's DefaultTokenSource (env → glab CLI).
type ghTokenSource struct {
	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

const (
	ghTokenCacheTTL       = 5 * time.Minute
	ghTokenCommandTimeout = 5 * time.Second
)

func (s *ghTokenSource) Token(ctx context.Context) (string, error) {
	env := trackergithub.EnvTokenSource{EnvVars: []string{"AO_GITHUB_TOKEN"}}
	if tok, err := env.Token(ctx); err == nil {
		return tok, nil
	} else if !errors.Is(err, trackergithub.ErrNoToken) {
		return "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.token != "" && now.Before(s.expiresAt) {
		return s.token, nil
	}
	cmdCtx, cancel := context.WithTimeout(ctx, ghTokenCommandTimeout)
	defer cancel()
	out, err := aoprocess.CommandContext(cmdCtx, "gh", "auth", "token").Output()
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		return "", trackergithub.ErrNoToken
	}
	s.token = token
	s.expiresAt = now.Add(ghTokenCacheTTL)
	return token, nil
}

// newGitLabTracker constructs a host-aware GitLab tracker. AllowedHosts and
// HostTokens from GitLabConfig are passed through so the tracker can route
// self-managed GitLab issue lookups to the correct host with the correct
// token. This mirrors the SCM provider's wiring in newGitLabSCMProvider.
func newGitLabTracker(gitlabCfg config.GitLabConfig) (ports.Tracker, error) {
	hostTokens := make(map[string]scmgitlab.TokenSource, len(gitlabCfg.HostTokens))
	for host, token := range gitlabCfg.HostTokens {
		host = strings.ToLower(strings.TrimSpace(host))
		if host != "" {
			hostTokens[host] = scmgitlab.StaticTokenSource(token)
		}
	}
	return trackergitlab.New(trackergitlab.Options{
		Token:        trackergitlab.DefaultTokenSource(),
		AllowedHosts: gitlabCfg.AllowedHosts,
		HostTokens:   hostTokens,
	})
}

// newMultiTracker builds a multi-tracker dispatching to both GitHub and
// GitLab sub-trackers. The daemon builds it once (in Run) and shares the
// instance between the session service and the intake observer. A GitHub
// token from the environment is validated eagerly at boot; without one, the
// GitHub adapter stays lazy so the `gh auth token` CLI probe never blocks
// daemon readiness — no CLI token is resolved until a session spawn or an
// intake poll actually needs GitHub issue data (see lazyTracker). When one
// tracker's token is missing, the other still serves issue lookups — the
// same degrade-gracefully pattern used by newMultiSCMProvider. Callers must
// tolerate a nil ports.Tracker (the session service's nil-guard handles
// this).
func newMultiTracker(gitlabCfg config.GitLabConfig, logger *slog.Logger) ports.Tracker {
	return newMultiTrackerWithAuth(githubAuthWiring{}, gitlabCfg, logger)
}

func newMultiTrackerWithAuth(ghAuth githubAuthWiring, gitlabCfg config.GitLabConfig, logger *slog.Logger) ports.Tracker {
	var named []trackermulti.NamedTracker

	if ghAuth.appEnabled {
		if ghAuth.appTokens == nil {
			logTrackerDisabled(logger, "github", errors.New("github app auth enabled but token source unavailable"))
		} else {
			named = append(named, trackermulti.NamedTracker{
				Key: "github",
				Tracker: &lazyTracker{
					name:   "github",
					logger: logger,
					build:  func() (ports.Tracker, error) { return newGitHubTrackerWithAuth(ghAuth) },
				},
			})
		}
	} else {
		// Probing the environment is a cheap read — no subprocess. Only when no
		// env token exists do we defer to the gh CLI fallback, lazily.
		env := trackergithub.EnvTokenSource{EnvVars: []string{"AO_GITHUB_TOKEN"}}
		if _, err := env.Token(context.Background()); err == nil {
			if t, err := newGitHubTracker(); err != nil {
				logTrackerDisabled(logger, "github", err)
			} else {
				named = append(named, trackermulti.NamedTracker{Key: "github", Tracker: t})
			}
		} else {
			named = append(named, trackermulti.NamedTracker{Key: "github", Tracker: &lazyTracker{name: "github", logger: logger, build: newGitHubTracker}})
		}
	}

	if t, err := newGitLabTracker(gitlabCfg); err != nil {
		logTrackerDisabled(logger, "gitlab", err)
	} else {
		named = append(named, trackermulti.NamedTracker{Key: "gitlab", Tracker: t})
	}

	if len(named) == 0 {
		return nil
	}
	return trackermulti.New(named...)
}

// lazyTracker defers adapter construction until the first tracker call, so
// daemon readiness is not blocked by credential probing or a gh CLI call: no
// token is resolved until a session spawn or an enabled project poll actually
// needs issue data. Construction succeeds at most once; failures are not
// cached, so a user who authenticates later (e.g. `gh auth login`) is picked
// up without a daemon restart — the same retry semantics the old intake-only
// lazyGitHubTracker had.
type lazyTracker struct {
	name   string
	logger *slog.Logger
	build  func() (ports.Tracker, error)

	mu      sync.Mutex
	tracker ports.Tracker
}

func (t *lazyTracker) Get(ctx context.Context, id domain.TrackerID) (domain.Issue, error) {
	tracker, err := t.resolve()
	if err != nil {
		return domain.Issue{}, err
	}
	return tracker.Get(ctx, id)
}

func (t *lazyTracker) List(ctx context.Context, repo domain.TrackerRepo, filter domain.ListFilter) ([]domain.Issue, error) {
	tracker, err := t.resolve()
	if err != nil {
		return nil, err
	}
	return tracker.List(ctx, repo, filter)
}

func (t *lazyTracker) Preflight(ctx context.Context) error {
	tracker, err := t.resolve()
	if err != nil {
		return err
	}
	return tracker.Preflight(ctx)
}

func (t *lazyTracker) dependencyAdapter() (ports.GitHubDependencyTracker, error) {
	tracker, err := t.resolve()
	if err != nil {
		return nil, err
	}
	dependencies, ok := tracker.(ports.GitHubDependencyTracker)
	if !ok {
		return nil, errors.New("tracker: GitHub dependency capability is unavailable")
	}
	return dependencies, nil
}

func (t *lazyTracker) dependencyGraphWriter() (ports.GitHubDependencyGraphWriter, error) {
	tracker, err := t.resolve()
	if err != nil {
		return nil, err
	}
	writer, ok := tracker.(ports.GitHubDependencyGraphWriter)
	if !ok {
		return nil, errors.New("tracker: GitHub dependency graph publication capability is unavailable")
	}
	return writer, nil
}

func (t *lazyTracker) AuthenticatedLogin(ctx context.Context) (string, error) {
	writer, err := t.dependencyGraphWriter()
	if err != nil {
		return "", err
	}
	return writer.AuthenticatedLogin(ctx)
}

func (t *lazyTracker) HasRepositoryWriteAccess(ctx context.Context, repo domain.TrackerRepo, login string) (bool, error) {
	writer, err := t.dependencyGraphWriter()
	if err != nil {
		return false, err
	}
	return writer.HasRepositoryWriteAccess(ctx, repo, login)
}

func (t *lazyTracker) CreateDependencyIssue(ctx context.Context, repo domain.TrackerRepo, title, body string) (ports.GitHubDependencyIssue, error) {
	writer, err := t.dependencyGraphWriter()
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	return writer.CreateDependencyIssue(ctx, repo, title, body)
}

func (t *lazyTracker) FindDependencyIssuesByMarker(ctx context.Context, repo domain.TrackerRepo, marker string) ([]ports.GitHubDependencyIssue, error) {
	writer, err := t.dependencyGraphWriter()
	if err != nil {
		return nil, err
	}
	return writer.FindDependencyIssuesByMarker(ctx, repo, marker)
}

func (t *lazyTracker) GetParentIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (*ports.GitHubIssueReference, error) {
	writer, err := t.dependencyGraphWriter()
	if err != nil {
		return nil, err
	}
	return writer.GetParentIssue(ctx, repo, issue)
}

func (t *lazyTracker) ListNativeBlockedBy(ctx context.Context, repo domain.TrackerRepo, issue int) ([]ports.GitHubIssueReference, error) {
	writer, err := t.dependencyGraphWriter()
	if err != nil {
		return nil, err
	}
	return writer.ListNativeBlockedBy(ctx, repo, issue)
}

func (t *lazyTracker) AddSubIssue(ctx context.Context, repo domain.TrackerRepo, parentIssue int, subIssueDatabaseID int64) error {
	writer, err := t.dependencyGraphWriter()
	if err != nil {
		return err
	}
	return writer.AddSubIssue(ctx, repo, parentIssue, subIssueDatabaseID)
}

func (t *lazyTracker) AddBlockedBy(ctx context.Context, repo domain.TrackerRepo, issue int, blockerDatabaseID int64) error {
	writer, err := t.dependencyGraphWriter()
	if err != nil {
		return err
	}
	return writer.AddBlockedBy(ctx, repo, issue, blockerDatabaseID)
}

func (t *lazyTracker) ListSubIssues(ctx context.Context, repo domain.TrackerRepo, parentIssue int) ([]ports.GitHubIssueReference, error) {
	dependencies, err := t.dependencyAdapter()
	if err != nil {
		return nil, err
	}
	return dependencies.ListSubIssues(ctx, repo, parentIssue)
}

func (t *lazyTracker) GetDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (ports.GitHubDependencyIssue, error) {
	dependencies, err := t.dependencyAdapter()
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	return dependencies.GetDependencyIssue(ctx, repo, issue)
}

func (t *lazyTracker) ObserveDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int, expectedBase string) (ports.GitHubDependencyObservation, error) {
	dependencies, err := t.dependencyAdapter()
	if err != nil {
		return ports.GitHubDependencyObservation{}, err
	}
	return dependencies.ObserveDependencyIssue(ctx, repo, issue, expectedBase)
}

func (t *lazyTracker) DefaultBranch(ctx context.Context, repo domain.TrackerRepo) (string, error) {
	dependencies, err := t.dependencyAdapter()
	if err != nil {
		return "", err
	}
	return dependencies.DefaultBranch(ctx, repo)
}

func (t *lazyTracker) ValidateAssignee(ctx context.Context, repo domain.TrackerRepo, login string) error {
	dependencies, err := t.dependencyAdapter()
	if err != nil {
		return err
	}
	return dependencies.ValidateAssignee(ctx, repo, login)
}

func (t *lazyTracker) AddAssignee(ctx context.Context, repo domain.TrackerRepo, issue int, login string) (ports.GitHubDependencyIssue, error) {
	dependencies, err := t.dependencyAdapter()
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	return dependencies.AddAssignee(ctx, repo, issue, login)
}

func (t *lazyTracker) ListIssueChangesSince(ctx context.Context, repo domain.TrackerRepo, since time.Time) ([]ports.GitHubIssueChange, error) {
	tracker, err := t.resolve()
	if err != nil {
		return nil, err
	}
	feed, ok := tracker.(ports.GitHubIssueChangeFeed)
	if !ok {
		return nil, ports.ErrIssueChangeFeedUnsupported
	}
	return feed.ListIssueChangesSince(ctx, repo, since)
}

func (t *lazyTracker) resolve() (ports.Tracker, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tracker != nil {
		return t.tracker, nil
	}
	tracker, err := t.build()
	if err != nil {
		if t.logger != nil {
			logTrackerDisabled(t.logger, t.name, err)
		}
		return nil, err
	}
	t.tracker = tracker
	return tracker, nil
}

var _ ports.Tracker = (*lazyTracker)(nil)
var _ ports.GitHubDependencyTracker = (*lazyTracker)(nil)
var _ ports.GitHubDependencyGraphWriter = (*lazyTracker)(nil)

func logTrackerDisabled(logger *slog.Logger, provider string, err error) {
	if errors.Is(err, trackergithub.ErrNoToken) || errors.Is(err, trackergitlab.ErrNoToken) {
		logger.Warn("tracker disabled: no usable token", "provider", provider, "err", err)
	} else {
		logger.Warn("tracker disabled: setup failed", "provider", provider, "err", err)
	}
}
