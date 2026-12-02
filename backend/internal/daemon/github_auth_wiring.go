package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
)

// githubAuthWiring carries the daemon's resolved GitHub authentication mode.
// When appEnabled is true, all daemon GitHub SCM, Tracker, and resolver paths
// use appTokens exclusively and fail closed (never falling back to PAT/env/gh).
type githubAuthWiring struct {
	appEnabled        bool
	appProvider       *githubapp.Provider
	appTokens         *githubapp.ScopedTokenSource
	workerAppProvider *githubapp.Provider
	workerBroker      *githubbroker.Broker
	nativeReviewer    *githubreview.Submitter
	apiBaseURL        string
	graphqlURL        string
	operatorLogin     string
}

func newGitHubAuthWiring(cfg config.GitHubAppConfig, logger *slog.Logger) (githubAuthWiring, error) {
	if !cfg.Enabled {
		return githubAuthWiring{}, nil
	}
	if cfg.WorkerBrokerEnabled && !cfg.WorkerAppEnabled {
		return githubAuthWiring{appEnabled: true}, fmt.Errorf("github worker broker requires a distinct Worker App to keep worker and reviewer identities separate")
	}
	repos, err := githubapp.ValidateRepositories(cfg.Repositories)
	if err != nil {
		return githubAuthWiring{appEnabled: true}, fmt.Errorf("github app auth: %w", err)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	provider, err := githubapp.NewProvider(githubapp.Config{
		AppID:          cfg.AppID,
		InstallationID: cfg.InstallationID,
		PrivateKeyPath: cfg.PrivateKeyPath,
		BaseURL:        baseURL,
		Logger:         logger,
	})
	if err != nil {
		return githubAuthWiring{appEnabled: true}, fmt.Errorf("github app auth: %w", err)
	}
	workerProvider := provider
	var distinctWorkerProvider *githubapp.Provider
	if cfg.WorkerAppEnabled {
		workerBaseURL := strings.TrimRight(strings.TrimSpace(cfg.WorkerAPIBaseURL), "/")
		if workerBaseURL == "" {
			workerBaseURL = baseURL
		}
		distinctWorkerProvider, err = githubapp.NewProvider(githubapp.Config{
			AppID:          cfg.WorkerAppID,
			InstallationID: cfg.WorkerInstallationID,
			PrivateKeyPath: cfg.WorkerPrivateKeyPath,
			BaseURL:        workerBaseURL,
			Logger:         logger,
		})
		if err != nil {
			return githubAuthWiring{appEnabled: true}, fmt.Errorf("github worker app auth: %w", err)
		}
		workerProvider = distinctWorkerProvider
	}
	var broker *githubbroker.Broker
	if cfg.WorkerBrokerEnabled {
		brokerHost, hostErr := resolveBrokerGitHubHost(baseURL, cfg.GitHubHost)
		if hostErr != nil {
			return githubAuthWiring{appEnabled: true}, fmt.Errorf("github app worker broker: %w", hostErr)
		}
		owner := strings.TrimSpace(cfg.InstallationOwner)
		ownerQualifiedRepos := make([]string, 0, len(repos))
		for _, r := range repos {
			ownerQualifiedRepos = append(ownerQualifiedRepos, owner+"/"+r)
		}
		workerKeyPath := cfg.PrivateKeyPath
		if cfg.WorkerAppEnabled {
			workerKeyPath = cfg.WorkerPrivateKeyPath
		}
		broker, err = githubbroker.New(githubbroker.Config{
			Provider:                   workerProvider,
			AllowedRepos:               ownerQualifiedRepos,
			GitHubHost:                 brokerHost,
			APIBaseURL:                 firstConfiguredURL(cfg.WorkerAPIBaseURL, baseURL),
			PrivateKeyPath:             workerKeyPath,
			IsolationMode:              cfg.WorkerIsolationMode,
			GrantsPath:                 cfg.GrantsPath,
			PullRequestCreationEnabled: true,
			Logger:                     logger,
		})
		if err != nil {
			return githubAuthWiring{appEnabled: true}, fmt.Errorf("github app worker broker: %w", err)
		}
	}
	var nativeReviewer *githubreview.Submitter
	if broker != nil && cfg.WorkerAppEnabled {
		host, hostErr := resolveBrokerGitHubHost(baseURL, cfg.GitHubHost)
		if hostErr != nil {
			return githubAuthWiring{appEnabled: true}, fmt.Errorf("github native reviewer: %w", hostErr)
		}
		if _, err := resolveBrokerGitHubHost(firstConfiguredURL(cfg.WorkerAPIBaseURL, baseURL), host); err != nil {
			return githubAuthWiring{appEnabled: true}, fmt.Errorf("github native reviewer: worker App host: %w", err)
		}
		allowedRepositories := make([]string, 0, len(repos))
		owner := strings.TrimSpace(cfg.InstallationOwner)
		for _, repository := range repos {
			allowedRepositories = append(allowedRepositories, owner+"/"+repository)
		}
		nativeReviewer, err = githubreview.New(githubreview.Config{
			ReviewerApp:  provider,
			WorkerApp:    distinctWorkerProvider,
			APIBaseURL:   baseURL,
			GitHubHost:   host,
			Repositories: allowedRepositories,
		})
		if err != nil {
			return githubAuthWiring{appEnabled: true}, fmt.Errorf("github native reviewer: %w", err)
		}
	}
	return githubAuthWiring{
		appEnabled:        true,
		appProvider:       provider,
		appTokens:         provider.TokenSource(repos...),
		workerAppProvider: distinctWorkerProvider,
		workerBroker:      broker,
		nativeReviewer:    nativeReviewer,
		apiBaseURL:        baseURL,
		graphqlURL:        deriveGitHubGraphQLURL(baseURL),
		operatorLogin:     strings.TrimSpace(strings.TrimPrefix(cfg.OperatorLogin, "@")),
	}, nil
}

func firstConfiguredURL(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

// attributionResolver returns a ScopedIdentityResolver for PR attribution
// consumers (automatic PR discovery and branch PR claiming). When App mode has
// an explicit OperatorLogin configured, it supplies that operator identity for
// GitHub attribution checks without ever misrepresenting the App installation
// token itself as a human authenticated principal.
func (w githubAuthWiring) attributionResolver(base ports.ScopedIdentityResolver) ports.ScopedIdentityResolver {
	if !w.appEnabled || w.operatorLogin == "" {
		return base
	}
	return operatorAttributionResolver{
		operatorLogin: w.operatorLogin,
		fallback:      base,
	}
}

// workerAppActor is only used for automatic discovery. Explicit claims keep
// using the existing attribution and ownership rules.
func (w githubAuthWiring) workerAppActor(ctx context.Context, repo ports.SCMRepo) (string, error) {
	if w.workerAppProvider == nil || w.workerBroker == nil || repo.Provider != "github" ||
		!w.workerBroker.AllowsRepository(repo.Host, repo.Owner+"/"+repo.Name) {
		return "", nil
	}
	return w.workerAppProvider.AppActorLogin(ctx)
}

type operatorAttributionResolver struct {
	operatorLogin string
	fallback      ports.ScopedIdentityResolver
}

func (r operatorAttributionResolver) AuthenticatedIdentityForProvider(ctx context.Context, provider, host string) (ports.SCMIdentity, error) {
	if strings.EqualFold(strings.TrimSpace(provider), "github") {
		return ports.SCMIdentity{Login: r.operatorLogin, Human: true}, nil
	}
	if r.fallback == nil {
		return ports.SCMIdentity{}, nil
	}
	return r.fallback.AuthenticatedIdentityForProvider(ctx, provider, host)
}

func deriveGitHubGraphQLURL(restBase string) string {
	restBase = strings.TrimRight(strings.TrimSpace(restBase), "/")
	if restBase == "" {
		return ""
	}
	if prefix, ok := strings.CutSuffix(restBase, "/api/v3"); ok {
		return prefix + "/api/graphql"
	}
	return restBase + "/graphql"
}

func resolveBrokerGitHubHost(apiBaseURL, explicitHost string) (string, error) {
	explicit := strings.ToLower(strings.TrimSpace(explicitHost))
	if apiBaseURL == "" {
		if explicit != "" && explicit != githubbroker.DefaultGitHubHost {
			return "", fmt.Errorf("AO_GITHUB_APP_HOST %q does not match default API host %q", explicit, githubbroker.DefaultGitHubHost)
		}
		return githubbroker.DefaultGitHubHost, nil
	}
	u, err := url.Parse(apiBaseURL)
	if err != nil || strings.TrimSpace(u.Hostname()) == "" {
		return "", fmt.Errorf("invalid AO_GITHUB_APP_API_BASE_URL")
	}
	apiHost := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if apiHost == "localhost" {
		if explicit != "" {
			return explicit, nil
		}
		return githubbroker.DefaultGitHubHost, nil
	}
	if ip := net.ParseIP(apiHost); ip != nil && ip.IsLoopback() {
		if explicit != "" {
			return explicit, nil
		}
		return githubbroker.DefaultGitHubHost, nil
	}
	expected := strings.TrimPrefix(apiHost, "api.")
	if expected == "" {
		expected = apiHost
	}
	if explicit != "" && explicit != expected {
		return "", fmt.Errorf("AO_GITHUB_APP_HOST %q does not match AO_GITHUB_APP_API_BASE_URL host %q", explicit, expected)
	}
	return expected, nil
}
