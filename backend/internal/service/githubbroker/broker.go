// Package githubbroker implements a repo-scoped GitHub App credential broker
// for AO worker sessions.
//
// Each worker session receives an unguessable per-session capability token
// bound to its session ID and registered repository identities. Workers call
// the broker on demand (via the Git credential helper and gh wrapper) to obtain
// short-lived, least-privilege, single-repository GitHub App installation
// tokens without ever seeing the App private key or broad daemon tokens.
package githubbroker

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
)

const (
	// DefaultGitHubHost is the default GitHub host served by the broker.
	DefaultGitHubHost = "github.com"
	// GitUsername is the HTTP Basic username required by GitHub for App installation tokens.
	GitUsername = "x-access-token"
)

var (
	// ErrDisabled indicates the worker credential broker is not enabled.
	ErrDisabled = errors.New("githubbroker: credential broker is disabled")
	// ErrUnauthorized indicates missing, invalid, or revoked session broker credentials.
	ErrUnauthorized = errors.New("githubbroker: unauthorized session credential")
	// ErrForbiddenRepo indicates the requested repository is not bound to the session or allowed by the App.
	ErrForbiddenRepo = errors.New("githubbroker: repository not authorized for session")
	// ErrPermissionGrantRequired indicates that the Worker App installation
	// rejected a requested scope that its operator must approve.
	ErrPermissionGrantRequired = errors.New("githubbroker: Worker App installation permission approval required")
	// ErrInvalidRequest indicates a malformed broker request.
	ErrInvalidRequest = errors.New("githubbroker: invalid request")
	// ErrUnsupportedIsolation indicates the host/sandbox configuration does not isolate the private key from workers.
	ErrUnsupportedIsolation = errors.New("githubbroker: unsupported worker isolation configuration")
	// ErrForbiddenBranch indicates a PR head does not match the branch bound to
	// the worker session and repository.
	ErrForbiddenBranch = errors.New("githubbroker: PR head branch is not authorized for session")
	// ErrActorMismatch indicates GitHub attributed an existing or newly created
	// PR to an actor other than the configured Worker App.
	ErrActorMismatch = errors.New("githubbroker: pull request author does not match Worker App")
	// ErrPullRequestMismatch indicates GitHub returned a PR for a different
	// repository, head, or base than the operation requested.
	ErrPullRequestMismatch = errors.New("githubbroker: pull request identity does not match request")
	// ErrPullRequestConflict indicates the matching branch already has a PR in a
	// state that cannot be treated as a successful create retry.
	ErrPullRequestConflict = errors.New("githubbroker: pull request already exists in a non-open state")
)

const (
	// AuthRejectReasonMissingCredentials indicates the request omitted a session
	// ID or broker bearer token.
	AuthRejectReasonMissingCredentials = "missing_credentials"
	// AuthRejectReasonMissingGrant indicates no active broker grant is registered
	// for the requested session ID.
	AuthRejectReasonMissingGrant = "missing_grant"
	// AuthRejectReasonRevokedGrant indicates the session's broker grant was revoked.
	AuthRejectReasonRevokedGrant = "revoked_grant"
	// AuthRejectReasonVerifierMismatch indicates the presented broker token does
	// not match the session's current persisted verifier (for example, a stale or
	// foreign-session credential).
	AuthRejectReasonVerifierMismatch = "verifier_mismatch"
	// AuthRejectReasonInactiveSession indicates the session is no longer active
	// in durable state and its grant was revoked.
	AuthRejectReasonInactiveSession = "inactive_session"
)

// AuthRejectionError wraps ErrUnauthorized with a sanitized diagnostic reason
// code suitable for structured logs and error responses. It never carries raw
// tokens, verifiers, or Authorization headers.
type AuthRejectionError struct {
	Reason string
}

func (e *AuthRejectionError) Error() string {
	if e == nil || e.Reason == "" {
		return ErrUnauthorized.Error()
	}
	return fmt.Sprintf("%s (%s)", ErrUnauthorized.Error(), e.Reason)
}

func (e *AuthRejectionError) Unwrap() error {
	return ErrUnauthorized
}

// DefaultWorkerPermissions defines the least-privilege GitHub App permissions
// minted for worker git push and generic gh/API operations. The durable session
// policy narrows Actions read to Worker sessions and may add workflows:write for
// allowlisted projects; PR creation and inline review replies use separate
// daemon-held tokens.
// Administrative, Actions write, and organization permissions are excluded.
var DefaultWorkerPermissions = map[string]string{
	"contents":      "write",
	"pull_requests": "read",
	"issues":        "write",
	"metadata":      "read",
	"checks":        "read",
	"statuses":      "read",
	"actions":       "read",
}

// WorkerPermissionScope contains the only optional permissions the durable
// session policy may add to or remove from the broker's configured scope.
type WorkerPermissionScope struct {
	ActionsRead    bool
	WorkflowsWrite bool
}

// PullRequestCreatePermissions are held by the daemon during PR creation and
// never returned to a worker process.
var PullRequestCreatePermissions = map[string]string{
	"contents":      "read",
	"pull_requests": "write",
	"metadata":      "read",
}

// TokenMinter is the subset of githubapp.Provider used by the broker.
type TokenMinter interface {
	MintScopedToken(ctx context.Context, req githubapp.ScopedTokenRequest) (githubapp.ScopedToken, error)
	InvalidateScopedToken(req githubapp.ScopedTokenRequest)
}

// Config configures a worker credential Broker.
type Config struct {
	Provider       TokenMinter
	AllowedRepos   []string
	GitHubHost     string
	Permissions    map[string]string
	PrivateKeyPath string
	IsolationMode  string
	// GrantsPath optionally persists session grant verifiers (never raw tokens)
	// so surviving live workers stay authorized across daemon restarts.
	GrantsPath string
	// APIBaseURL is the GitHub REST API base served by the Worker App.
	APIBaseURL string
	// HTTPClient is used for daemon-owned worker PR creation.
	HTTPClient *http.Client
	// PullRequestCreationEnabled is set only when the broker is backed by the
	// distinct Worker App. A shared legacy App must not create worker PRs or
	// reply to review comments.
	PullRequestCreationEnabled bool
	Logger                     *slog.Logger
}

// RepositoryBranch binds one session repository to its intended branch and
// default PR base. Base may be empty when the repository's provider default is
// not yet known; callers then must provide --base explicitly.
type RepositoryBranch struct {
	Head string `json:"head"`
	Base string `json:"base,omitempty"`
}

type sessionGrant struct {
	sessionID domain.SessionID
	projectID domain.ProjectID
	verifier  string
	// allowedRepos maps normalized lowercase "owner/repo" -> repo name (without owner).
	allowedRepos map[string]string
	// canonicalFull maps normalized lowercase "owner/repo" -> original "owner/repo".
	canonicalFull map[string]string
	branches      map[string]RepositoryBranch
	revoked       bool
	// held fails closed: adoption could not prove the grant, so it is refused
	// but not destroyed. Never persisted.
	held bool
}

// Broker authenticates worker sessions and mints least-privilege,
// single-repository GitHub App installation tokens on demand.
type Broker struct {
	provider TokenMinter
	// allowedRepos maps normalized lowercase "owner/repo" -> repo name (without owner).
	allowedRepos             map[string]string
	githubHost               string
	permissions              map[string]string
	grantsPath               string
	apiBaseURL               string
	httpClient               *http.Client
	createPR                 bool
	logger                   *slog.Logger
	sessionActive            func(ctx context.Context, id domain.SessionID) (bool, error)
	branchResolver           func(ctx context.Context, id domain.SessionID) (map[string]RepositoryBranch, error)
	permissionScopeResolver  func(ctx context.Context, sessionID domain.SessionID, projectID domain.ProjectID, repository string) (WorkerPermissionScope, error)
	publicationStateRecorder func(ctx context.Context, id domain.SessionID, state *domain.SessionPublicationBlocked) error
	publicationStateClearer  func(ctx context.Context, id domain.SessionID, repository, head, base, headSHA string) error
	localCommitResolver      func(ctx context.Context, id domain.SessionID, repository, branch string) (string, error)
	pullRequestChecker       SessionPullRequestChecker
	adoptionResolver         AdoptionResolver

	mu         sync.RWMutex
	createPRMu sync.Mutex
	replyMu    sync.Mutex
	grants     map[domain.SessionID]*sessionGrant
}

// IssueRequest is a broker token request from an authenticated worker session.
type IssueRequest struct {
	SessionID   domain.SessionID
	BrokerToken string
	Host        string
	// Repository is "owner/repo" (optional only when the session has exactly one registered repo).
	Repository string
}

// IssueResponse is a short-lived, repo-scoped GitHub App credential for a worker.
type IssueResponse struct {
	Token      string    `json:"token"`
	ExpiresAt  time.Time `json:"expires_at"`
	Username   string    `json:"username"`
	Host       string    `json:"host"`
	Repository string    `json:"repository"`
}

// PullRequestCreateRequest is a session-authenticated request to create a PR.
// Head may be omitted to select the branch bound to the session; if supplied it
// must match that branch exactly (or use the same repo owner's head selector).
type PullRequestCreateRequest struct {
	SessionID   domain.SessionID
	BrokerToken string
	Host        string
	Repository  string
	Head        string
	Base        string
	Title       string
	Body        string
	Draft       bool
}

// PullRequestCreateResponse is returned only after GitHub's response matches
// the requested repo/head/base and Worker App actor.
type PullRequestCreateResponse struct {
	URL        string `json:"url"`
	Number     int    `json:"number"`
	Repository string `json:"repository"`
	Head       string `json:"head"`
	Base       string `json:"base"`
	Author     string `json:"author"`
	State      string `json:"state"`
	Draft      bool   `json:"draft"`
	Existing   bool   `json:"existing,omitempty"`
}

// String implements fmt.Stringer without exposing the token value.
func (r IssueResponse) String() string {
	return fmt.Sprintf("githubbroker.IssueResponse(host=%q, repo=%q, expires_at=%s, token=[REDACTED])",
		r.Host, r.Repository, r.ExpiresAt.UTC().Format(time.RFC3339))
}

// GoString implements fmt.GoStringer without exposing the token value.
func (r IssueResponse) GoString() string {
	return r.String()
}

// New validates cfg, enforces the worker isolation check, and returns a Broker.
func New(cfg Config) (*Broker, error) {
	if cfg.Provider == nil {
		return nil, fmt.Errorf("%w: token provider is required", ErrInvalidRequest)
	}
	if len(cfg.AllowedRepos) == 0 {
		return nil, fmt.Errorf("%w: at least one owner/repo entry is required in AllowedRepos", ErrInvalidRequest)
	}
	allowed := make(map[string]string, len(cfg.AllowedRepos))
	for _, raw := range cfg.AllowedRepos {
		full, repoName, err := parseOwnerRepo(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
		allowed[strings.ToLower(full)] = repoName
	}
	if err := ValidateIsolation(cfg.IsolationMode, cfg.PrivateKeyPath); err != nil {
		return nil, err
	}

	host := strings.ToLower(strings.TrimSpace(cfg.GitHubHost))
	if host == "" {
		host = DefaultGitHubHost
	}
	apiBaseURL := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if apiBaseURL == "" {
		apiBaseURL = "https://api.github.com"
	}
	if err := validateAPIBaseURL(apiBaseURL); err != nil {
		return nil, fmt.Errorf("%w: invalid GitHub API base URL: %w", ErrInvalidRequest, err)
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	perms := cloneMap(cfg.Permissions)
	if len(perms) == 0 {
		perms = cloneMap(DefaultWorkerPermissions)
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if strings.EqualFold(strings.TrimSpace(cfg.IsolationMode), "unsafe-same-uid") {
		logger.Warn("github app worker broker running with unsafe-same-uid override; same-UID workers share filesystem access with daemon")
	}

	b := &Broker{
		provider:     cfg.Provider,
		allowedRepos: allowed,
		githubHost:   host,
		permissions:  perms,
		grantsPath:   strings.TrimSpace(cfg.GrantsPath),
		apiBaseURL:   apiBaseURL,
		httpClient:   httpClient,
		createPR:     cfg.PullRequestCreationEnabled,
		logger:       logger,
		grants:       make(map[domain.SessionID]*sessionGrant),
	}
	if err := b.loadGrants(); err != nil {
		return nil, fmt.Errorf("githubbroker: load persisted grants: %w", err)
	}
	return b, nil
}

// GitHubHost returns the GitHub host served by this broker.
func (b *Broker) GitHubHost() string {
	if b == nil {
		return DefaultGitHubHost
	}
	return b.githubHost
}

// AllowsRepository reports whether a host and owner/repo are in the broker's
// configured scope. It does not grant a session permission to publish.
func (b *Broker) AllowsRepository(host, repository string) bool {
	_, allowed := b.allowedRepos[strings.ToLower(repository)]
	return allowed && strings.EqualFold(host, b.githubHost)
}

// SetSessionActiveChecker installs a durable session-liveness check used both
// to reconcile persisted grants on startup and to fail closed on IssueToken
// when a session has been terminated out-of-band (for example by tracker facts).
func (b *Broker) SetSessionActiveChecker(fn func(ctx context.Context, id domain.SessionID) (bool, error)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.sessionActive = fn
	b.mu.Unlock()
}

// SetSessionBranchResolver installs the durable lookup used to restore tracked
// branch metadata for surviving workers after a daemon replacement. It updates
// only the grant's repository branch data and never rotates the worker capability.
func (b *Broker) SetSessionBranchResolver(fn func(ctx context.Context, id domain.SessionID) (map[string]RepositoryBranch, error)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.branchResolver = fn
	b.mu.Unlock()
}

// SetWorkerPermissionScopeResolver installs the durable session/project/repository
// lookup used to grant Actions read and the optional workflows:write permission.
// The resolver cannot supply arbitrary token permissions.
func (b *Broker) SetWorkerPermissionScopeResolver(fn func(ctx context.Context, sessionID domain.SessionID, projectID domain.ProjectID, repository string) (WorkerPermissionScope, error)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.permissionScopeResolver = fn
	b.mu.Unlock()
}

// SetPublicationStateRecorder installs the durable callback that persists
// redacted PR publication-blocked state on a session.
func (b *Broker) SetPublicationStateRecorder(fn func(ctx context.Context, id domain.SessionID, state *domain.SessionPublicationBlocked) error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.publicationStateRecorder = fn
	b.mu.Unlock()
}

// SetPublicationStateClearer installs the conditional callback that clears a
// persisted publication-blocked state only when the verified PR matches.
func (b *Broker) SetPublicationStateClearer(fn func(ctx context.Context, id domain.SessionID, repository, head, base, headSHA string) error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.publicationStateClearer = fn
	b.mu.Unlock()
}

// SetLocalCommitResolver installs the lookup that resolves the local 40-char
// commit SHA for refs/heads/<branch> in the session's registered worktree.
func (b *Broker) SetLocalCommitResolver(fn func(ctx context.Context, id domain.SessionID, repository, branch string) (string, error)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.localCommitResolver = fn
	b.mu.Unlock()
}

// ReconcileSessions prunes any persisted grants whose sessions are missing or
// terminated according to the configured session-active checker.
func (b *Broker) ReconcileSessions(ctx context.Context) {
	if b == nil {
		return
	}
	b.mu.RLock()
	checker := b.sessionActive
	branchResolver := b.branchResolver
	if checker == nil && branchResolver == nil {
		b.mu.RUnlock()
		return
	}
	ids := make([]domain.SessionID, 0, len(b.grants))
	for id := range b.grants {
		ids = append(ids, id)
	}
	b.mu.RUnlock()

	for _, id := range ids {
		if checker != nil {
			active, err := checker(ctx, id)
			if err != nil {
				b.logger.Warn("githubbroker: skipping reconcile for session due to lookup error", "session", id, "error", githubapp.Redact(err.Error()))
				continue
			}
			if !active {
				b.RevokeSession(id)
				continue
			}
		}
		if branchResolver != nil {
			branches, err := branchResolver(ctx, id)
			if err != nil {
				b.logger.Warn("githubbroker: skipping branch binding reconcile for session due to lookup error", "session", id, "error", githubapp.Redact(err.Error()))
				continue
			}
			if err := b.updateSessionBranches(id, branches); err != nil {
				b.logger.Warn("githubbroker: failed to persist reconciled branch bindings", "session", id, "error", githubapp.Redact(err.Error()))
			}
		}
	}
}

func (b *Broker) updateSessionBranches(sessionID domain.SessionID, branches map[string]RepositoryBranch) error {
	branchMap := make(map[string]RepositoryBranch, len(branches))
	for raw, binding := range branches {
		full, _, err := parseOwnerRepo(raw)
		if err != nil || !validBranchName(binding.Head) || (binding.Base != "" && !validBranchName(binding.Base)) {
			continue
		}
		branchMap[strings.ToLower(full)] = RepositoryBranch{Head: binding.Head, Base: binding.Base}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	grant := b.grants[sessionID]
	if grant == nil {
		return nil
	}
	for repo := range branchMap {
		if _, ok := grant.allowedRepos[repo]; !ok {
			delete(branchMap, repo)
		}
	}
	previous := grant.branches
	grant.branches = branchMap
	if err := b.persistGrantsLocked(); err != nil {
		grant.branches = previous
		return err
	}
	return nil
}

// RegisterSession binds a fresh unguessable broker capability token to
// sessionID and its registered repository identities ("owner/repo").
func (b *Broker) RegisterSession(sessionID domain.SessionID, projectID domain.ProjectID, registeredRepos []string) (string, error) {
	return b.RegisterSessionWithBranches(sessionID, projectID, registeredRepos, nil)
}

// RegisterSessionWithBranches binds a fresh broker capability to the session's
// registered repositories and their durable worktree branch/base facts.
func (b *Broker) RegisterSessionWithBranches(sessionID domain.SessionID, projectID domain.ProjectID, registeredRepos []string, branches map[string]RepositoryBranch) (string, error) {
	if b == nil {
		return "", ErrDisabled
	}
	if strings.TrimSpace(string(sessionID)) == "" {
		return "", fmt.Errorf("%w: session_id is required", ErrInvalidRequest)
	}
	if len(registeredRepos) == 0 {
		return "", fmt.Errorf("%w: at least one registered repository is required", ErrForbiddenRepo)
	}

	allowedMap := make(map[string]string, len(registeredRepos))
	canonicalMap := make(map[string]string, len(registeredRepos))
	branchMap := make(map[string]RepositoryBranch, len(branches))
	for _, raw := range registeredRepos {
		full, repoName, err := parseOwnerRepo(raw)
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrForbiddenRepo, err)
		}
		key := strings.ToLower(full)
		if _, ok := b.allowedRepos[key]; !ok {
			return "", fmt.Errorf("%w: repository %q is not in the GitHub App allowlist", ErrForbiddenRepo, full)
		}
		allowedMap[key] = repoName
		canonicalMap[key] = full
	}
	for raw, binding := range branches {
		full, _, err := parseOwnerRepo(raw)
		if err != nil {
			return "", fmt.Errorf("%w: invalid branch binding repository: %w", ErrForbiddenRepo, err)
		}
		key := strings.ToLower(full)
		if _, ok := allowedMap[key]; !ok {
			return "", fmt.Errorf("%w: branch binding repository %q is not registered", ErrForbiddenRepo, full)
		}
		binding.Head = strings.TrimSpace(binding.Head)
		binding.Base = strings.TrimSpace(binding.Base)
		if !validBranchName(binding.Head) || (binding.Base != "" && !validBranchName(binding.Base)) {
			return "", fmt.Errorf("%w: invalid branch binding for repository %q", ErrInvalidRequest, full)
		}
		branchMap[key] = binding
	}

	raw := make([]byte, sha256.Size)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("githubbroker: generate session token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)

	b.mu.Lock()
	prev, hadPrev := b.grants[sessionID]
	b.grants[sessionID] = &sessionGrant{
		sessionID:     sessionID,
		projectID:     projectID,
		verifier:      tokenVerifier(sessionID, token),
		allowedRepos:  allowedMap,
		canonicalFull: canonicalMap,
		branches:      branchMap,
	}
	if persistErr := b.persistGrantsLocked(); persistErr != nil {
		if hadPrev {
			b.grants[sessionID] = prev
		} else {
			delete(b.grants, sessionID)
		}
		b.mu.Unlock()
		return "", fmt.Errorf("githubbroker: persist session grant: %w", persistErr)
	}
	b.mu.Unlock()

	return token, nil
}

// RevokeSession immediately revokes the broker capability for sessionID.
func (b *Broker) RevokeSession(sessionID domain.SessionID) {
	if b == nil || sessionID == "" {
		return
	}
	b.mu.Lock()
	delete(b.grants, sessionID)
	persistErr := b.persistGrantsLocked()
	if persistErr != nil && b.grantsPath != "" {
		// Fail closed: remove the stale grants file so a daemon restart cannot
		// reload a revoked grant.
		_ = os.Remove(b.grantsPath)
	}
	b.mu.Unlock()
	if persistErr != nil {
		b.logger.Warn("githubbroker: failed to persist session revocation; removed grants file to fail closed", "session", sessionID, "error", persistErr)
	}
}

// IssueToken authenticates the session caller, validates the requested
// repository against the session's registered repositories and App allowlist,
// and mints a least-privilege single-repository installation token.
func (b *Broker) IssueToken(ctx context.Context, req IssueRequest) (IssueResponse, error) {
	if b == nil {
		return IssueResponse{}, ErrDisabled
	}
	b.retryHeld(ctx, req.SessionID)
	projectID, fullRepo, repoName, err := b.authorize("issue_token", req)
	if err != nil {
		return IssueResponse{}, err
	}
	b.mu.RLock()
	checker := b.sessionActive
	b.mu.RUnlock()
	if checker != nil {
		active, checkErr := checker(ctx, req.SessionID)
		if checkErr != nil {
			return IssueResponse{}, fmt.Errorf("githubbroker: verify session state: %w", checkErr)
		}
		if !active {
			b.logAuthRejected("issue_token", req.SessionID, projectID, AuthRejectReasonInactiveSession)
			b.RevokeSession(req.SessionID)
			return IssueResponse{}, &AuthRejectionError{Reason: AuthRejectReasonInactiveSession}
		}
	}
	permissions, err := b.workerPermissions(ctx, req.SessionID, projectID, fullRepo)
	if err != nil {
		return IssueResponse{}, err
	}

	mintReq := githubapp.ScopedTokenRequest{
		Repositories: []string{repoName},
		Permissions:  permissions,
	}
	scoped, err := b.provider.MintScopedToken(ctx, mintReq)
	if err != nil {
		if errors.Is(err, githubapp.ErrScopeDenied) {
			return IssueResponse{}, workerPermissionGrantError(permissions)
		}
		return IssueResponse{}, fmt.Errorf("githubbroker: mint token: %w", errors.New(githubapp.Redact(err.Error())))
	}
	// Verify that the GitHub installation actually minted a token bound to the
	// exact authorized owner/repo. This fails closed if AO_GITHUB_APP_INSTALLATION_OWNER
	// is misconfigured for the installation ID or if GitHub returns a different repo.
	if len(scoped.FullNames) != 1 || !strings.EqualFold(scoped.FullNames[0], fullRepo) {
		b.provider.InvalidateScopedToken(mintReq)
		return IssueResponse{}, fmt.Errorf("%w: minted token scope %v does not match authorized repository %q", ErrForbiddenRepo, scoped.FullNames, fullRepo)
	}

	return IssueResponse{
		Token:      scoped.Token,
		ExpiresAt:  scoped.ExpiresAt,
		Username:   GitUsername,
		Host:       b.githubHost,
		Repository: fullRepo,
	}, nil
}

// InvalidateToken authenticates the caller and evicts the cached token for the
// session's authorized repository scope so the next request mints a fresh one.
func (b *Broker) InvalidateToken(ctx context.Context, req IssueRequest) error {
	if b == nil {
		return ErrDisabled
	}
	projectID, fullRepo, repoName, err := b.authorize("invalidate_token", req)
	if err != nil {
		return err
	}
	permissions, err := b.workerPermissions(ctx, req.SessionID, projectID, fullRepo)
	if err != nil {
		return err
	}
	b.provider.InvalidateScopedToken(githubapp.ScopedTokenRequest{
		Repositories: []string{repoName},
		Permissions:  permissions,
	})
	return nil
}

func (b *Broker) workerPermissions(ctx context.Context, sessionID domain.SessionID, projectID domain.ProjectID, repository string) (map[string]string, error) {
	permissions := cloneMap(b.permissions)
	b.mu.RLock()
	resolver := b.permissionScopeResolver
	b.mu.RUnlock()
	if resolver == nil {
		return permissions, nil
	}
	scope, err := resolver(ctx, sessionID, projectID, repository)
	if err != nil {
		return nil, fmt.Errorf("githubbroker: resolve worker permission scope: %w", err)
	}
	delete(permissions, "actions")
	delete(permissions, "workflows")
	if scope.ActionsRead {
		permissions["actions"] = "read"
	}
	if scope.ActionsRead && scope.WorkflowsWrite {
		permissions["workflows"] = "write"
	}
	return permissions, nil
}

func workerPermissionGrantError(permissions map[string]string) error {
	requested := make([]string, 0, 2)
	if permissions["actions"] == "read" {
		requested = append(requested, "Actions: read")
	}
	if permissions["workflows"] == "write" {
		requested = append(requested, "Workflows: write")
	}
	if len(requested) == 0 {
		requested = append(requested, "the requested repository permissions")
	}
	return fmt.Errorf("%w: github rejected the requested Worker App token scope; confirm the installation has access to this repository and has approved %s, then retry", ErrPermissionGrantRequired, strings.Join(requested, " and "))
}

func (b *Broker) logAuthRejected(operation string, sessionID domain.SessionID, projectID domain.ProjectID, reason string) {
	if b == nil || b.logger == nil {
		return
	}
	b.logger.Warn("githubbroker: rejected session authorization",
		"operation", operation,
		"session", sessionID,
		"project", projectID,
		"reason", reason,
	)
}

func (b *Broker) authorize(operation string, req IssueRequest) (projectID domain.ProjectID, fullRepo, repoName string, err error) {
	if strings.TrimSpace(string(req.SessionID)) == "" || strings.TrimSpace(req.BrokerToken) == "" {
		b.logAuthRejected(operation, req.SessionID, "", AuthRejectReasonMissingCredentials)
		return "", "", "", &AuthRejectionError{Reason: AuthRejectReasonMissingCredentials}
	}

	host := strings.ToLower(strings.TrimSpace(req.Host))
	if host != "" && host != b.githubHost {
		return "", "", "", fmt.Errorf("%w: unsupported host %q", ErrInvalidRequest, host)
	}

	b.mu.RLock()
	grant, ok := b.grants[req.SessionID]
	if !ok {
		b.mu.RUnlock()
		b.logAuthRejected(operation, req.SessionID, "", AuthRejectReasonMissingGrant)
		return "", "", "", &AuthRejectionError{Reason: AuthRejectReasonMissingGrant}
	}
	if grant.revoked || grant.verifier == "" {
		projectID = grant.projectID
		b.mu.RUnlock()
		b.logAuthRejected(operation, req.SessionID, projectID, AuthRejectReasonRevokedGrant)
		return "", "", "", &AuthRejectionError{Reason: AuthRejectReasonRevokedGrant}
	}
	if grant.held {
		projectID = grant.projectID
		b.mu.RUnlock()
		b.logAuthRejected(operation, req.SessionID, projectID, AuthRejectReasonAdoptionHeld)
		return "", "", "", &AuthRejectionError{Reason: AuthRejectReasonAdoptionHeld}
	}
	expected := grant.verifier
	projectID = grant.projectID
	allowedRepos := grant.allowedRepos
	canonicalFull := grant.canonicalFull
	b.mu.RUnlock()

	presented := tokenVerifier(req.SessionID, req.BrokerToken)
	if !hmac.Equal([]byte(expected), []byte(presented)) {
		b.logAuthRejected(operation, req.SessionID, projectID, AuthRejectReasonVerifierMismatch)
		return "", "", "", &AuthRejectionError{Reason: AuthRejectReasonVerifierMismatch}
	}

	rawRepo := strings.TrimSpace(req.Repository)
	if rawRepo == "" {
		if len(allowedRepos) == 1 {
			for k, name := range allowedRepos {
				return projectID, canonicalFull[k], name, nil
			}
		}
		return "", "", "", fmt.Errorf("%w: repository is required for multi-repository session", ErrInvalidRequest)
	}

	parsedFull, _, err := parseOwnerRepo(rawRepo)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: %w", ErrForbiddenRepo, err)
	}
	key := strings.ToLower(parsedFull)
	boundName, ok := allowedRepos[key]
	if !ok {
		return "", "", "", fmt.Errorf("%w: repository %q is not bound to session %s", ErrForbiddenRepo, parsedFull, req.SessionID)
	}
	if _, ok := b.allowedRepos[key]; !ok {
		return "", "", "", fmt.Errorf("%w: repository %q is not in the GitHub App allowlist", ErrForbiddenRepo, parsedFull)
	}
	return projectID, canonicalFull[key], boundName, nil
}

func tokenVerifier(sessionID domain.SessionID, token string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("ao-github-broker-v1\x00"))
	_, _ = h.Write([]byte(sessionID))
	_, _ = h.Write([]byte{'\x00'})
	_, _ = h.Write([]byte(token))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// parseOwnerRepo normalizes "owner/repo", "/owner/repo.git", etc. into ("owner/repo", "repo").
func parseOwnerRepo(raw string) (string, string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "/")
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".git")
	parts := strings.Split(s, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("repository %q must be in owner/repo format", raw)
	}
	if parts[0] == "." || parts[0] == ".." || parts[1] == "." || parts[1] == ".." {
		return "", "", fmt.Errorf("repository %q contains invalid path segments", raw)
	}
	return parts[0] + "/" + parts[1], parts[1], nil
}

func cloneMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

type persistedGrant struct {
	SessionID domain.SessionID            `json:"session_id"`
	ProjectID domain.ProjectID            `json:"project_id"`
	Verifier  string                      `json:"verifier"`
	Repos     []string                    `json:"repos"`
	Branches  map[string]RepositoryBranch `json:"branches,omitempty"`
}

func (b *Broker) loadGrants() error {
	if b.grantsPath == "" {
		return nil
	}
	data, err := os.ReadFile(b.grantsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var records []persistedGrant
	if err := json.Unmarshal(data, &records); err != nil {
		return err
	}
	for _, rec := range records {
		if rec.SessionID == "" || rec.Verifier == "" || len(rec.Repos) == 0 {
			continue
		}
		allowedMap := make(map[string]string, len(rec.Repos))
		canonicalMap := make(map[string]string, len(rec.Repos))
		for _, raw := range rec.Repos {
			full, repoName, err := parseOwnerRepo(raw)
			if err != nil {
				continue
			}
			key := strings.ToLower(full)
			if _, ok := b.allowedRepos[key]; !ok {
				continue
			}
			allowedMap[key] = repoName
			canonicalMap[key] = full
		}
		if len(allowedMap) == 0 {
			continue
		}
		branchMap := make(map[string]RepositoryBranch, len(rec.Branches))
		for raw, binding := range rec.Branches {
			full, _, err := parseOwnerRepo(raw)
			if err != nil || !validBranchName(binding.Head) || (binding.Base != "" && !validBranchName(binding.Base)) {
				continue
			}
			key := strings.ToLower(full)
			if _, ok := allowedMap[key]; ok {
				branchMap[key] = binding
			}
		}
		b.grants[rec.SessionID] = &sessionGrant{
			sessionID:     rec.SessionID,
			projectID:     rec.ProjectID,
			verifier:      rec.Verifier,
			allowedRepos:  allowedMap,
			canonicalFull: canonicalMap,
			branches:      branchMap,
		}
	}
	return nil
}

func (b *Broker) persistGrantsLocked() error {
	if b.grantsPath == "" {
		return nil
	}
	records := make([]persistedGrant, 0, len(b.grants))
	for _, g := range b.grants {
		if g.revoked || g.verifier == "" {
			continue
		}
		repos := make([]string, 0, len(g.canonicalFull))
		for _, full := range g.canonicalFull {
			repos = append(repos, full)
		}
		branches := make(map[string]RepositoryBranch, len(g.branches))
		for key, binding := range g.branches {
			if full, ok := g.canonicalFull[key]; ok {
				branches[full] = binding
			}
		}
		records = append(records, persistedGrant{
			SessionID: g.sessionID,
			ProjectID: g.projectID,
			Verifier:  g.verifier,
			Repos:     repos,
			Branches:  branches,
		})
	}
	data, err := json.Marshal(records)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(b.grantsPath), 0o700); err != nil {
		return err
	}
	tmpPath := b.grantsPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, b.grantsPath)
}
