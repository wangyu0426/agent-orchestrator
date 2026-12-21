package dependencygraph

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

// manifestApprovalClaim binds a signed approval to one exact transition
// (root, previous approved revision, new revision). The prefix cannot collide
// with a plan hash, so a plan approval token never authorizes a manifest.
func manifestApprovalClaim(root int, previous, hash string) string {
	return "manifest:" + strconv.Itoa(root) + ":" + previous + ":" + hash
}

const manifestApprovalKey = "manifest-approval"

// readRootManifest freshly reads one configured root and parses its manifest.
func (p *Planner) readRootManifest(ctx context.Context, projectID domain.ProjectID, rootNumber int) (domain.TrackerRepo, domain.TrackerDependencyRoot, dagmanifest.Manifest, error) {
	project, found, err := p.store.GetProject(ctx, string(projectID))
	if err != nil {
		return domain.TrackerRepo{}, domain.TrackerDependencyRoot{}, dagmanifest.Manifest{}, apierr.InternalCause("DEPENDENCY_GRAPH_PROJECT_READ", "Could not read project configuration", err)
	}
	if !found {
		return domain.TrackerRepo{}, domain.TrackerDependencyRoot{}, dagmanifest.Manifest{}, apierr.NotFound("PROJECT_NOT_FOUND", "Unknown project")
	}
	if !project.ArchivedAt.IsZero() {
		return domain.TrackerRepo{}, domain.TrackerDependencyRoot{}, dagmanifest.Manifest{}, apierr.Conflict("PROJECT_ARCHIVED", "Archived projects cannot approve manifests", nil)
	}
	intake, _ := project.Config.EffectiveTrackerIntake(p.defaults)
	intake = intake.WithDefaults()
	var configured *domain.TrackerDependencyRoot
	for i := range intake.DependencyRoots {
		if intake.DependencyRoots[i].Issue == rootNumber {
			configured = &intake.DependencyRoots[i]
		}
	}
	if configured == nil {
		return domain.TrackerRepo{}, domain.TrackerDependencyRoot{}, dagmanifest.Manifest{}, apierr.Invalid("DEPENDENCY_MANIFEST_ROOT", "Issue is not a configured dependency root of this project", nil)
	}
	repository, err := domain.ResolveGitHubDependencyRepository(project.RepoOriginURL, intake)
	if err != nil {
		return domain.TrackerRepo{}, domain.TrackerDependencyRoot{}, dagmanifest.Manifest{}, apierr.Invalid("DEPENDENCY_GRAPH_INVALID", "project has no valid GitHub repository scope", nil)
	}
	repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: repository}
	manifest, err := p.fetchAndParseRootManifest(ctx, repo, rootNumber)
	if err != nil {
		return domain.TrackerRepo{}, domain.TrackerDependencyRoot{}, dagmanifest.Manifest{}, err
	}
	return repo, *configured, manifest, nil
}

func (p *Planner) fetchAndParseRootManifest(ctx context.Context, repo domain.TrackerRepo, rootNumber int) (dagmanifest.Manifest, error) {
	issue, err := p.tracker.GetDependencyIssue(ctx, repo, rootNumber)
	if err != nil {
		return dagmanifest.Manifest{}, apierr.Unavailable("DEPENDENCY_MANIFEST_READ", "Could not read the root issue")
	}
	if issue.IsPullRequest {
		return dagmanifest.Manifest{}, apierr.Invalid("DEPENDENCY_MANIFEST_INVALID", "The configured root is a pull request", nil)
	}
	manifest, err := dagmanifest.Extract(issue.Body, rootNumber)
	if err != nil {
		return dagmanifest.Manifest{}, apierr.Invalid("DEPENDENCY_MANIFEST_INVALID", "The root issue has no valid ao-dag manifest: "+err.Error(), nil)
	}
	return manifest, nil
}

// PreviewManifestApproval is read-only. It reads the root's current manifest
// and returns it, with its hash and the currently approved hash, under a
// short-lived signed token bound to exactly that transition.
func (p *Planner) PreviewManifestApproval(ctx context.Context, projectID domain.ProjectID, request domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error) {
	identity, err := p.currentIdentity(ctx)
	if err != nil {
		return domain.TrackerDependencyManifestApproval{}, err
	}
	repo, root, manifest, err := p.readRootManifest(ctx, projectID, request.Root)
	if err != nil {
		return domain.TrackerDependencyManifestApproval{}, err
	}
	if err := p.authorizeWrite(ctx, repo.Native, identity); err != nil {
		return domain.TrackerDependencyManifestApproval{}, err
	}
	hash := manifest.Hash()
	expires := p.clock().UTC().Add(previewApprovalLifetime)
	token, err := p.signClaims(approvalClaims{ProjectID: string(projectID), Identity: identity, PlanHash: manifestApprovalClaim(request.Root, root.ApprovedManifestHash, hash), IdempotencyKey: manifestApprovalKey, ExpiresAt: expires.Unix()})
	if err != nil {
		return domain.TrackerDependencyManifestApproval{}, apierr.InternalCause("DEPENDENCY_GRAPH_APPROVAL", "Could not create manifest approval", err)
	}
	return domain.TrackerDependencyManifestApproval{
		ProjectID: projectID, Repository: repo.Native, Root: request.Root, Identity: identity,
		ManifestHash: hash, PreviousHash: root.ApprovedManifestHash, Nodes: len(manifest.Nodes), Edges: manifest.EdgeCount(),
		ManifestBlock: manifest.Block(), Approved: root.ApprovedManifestHash == hash, ApprovalToken: token, ExpiresAt: &expires,
	}, nil
}

// ApproveManifest records the owner's approval of one exact revision. It fails
// closed unless the signed token is bound to this project, identity, root,
// previous revision and new revision; the root body still carries exactly that
// revision; and the stored approved revision is still PreviousHash. It writes
// AO configuration only; GitHub is never written.
func (p *Planner) ApproveManifest(ctx context.Context, projectID domain.ProjectID, request domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error) {
	if !domain.ValidManifestHash(request.ManifestHash) || (request.PreviousHash != "" && !domain.ValidManifestHash(request.PreviousHash)) {
		return domain.TrackerDependencyManifestApproval{}, apierr.Invalid("DEPENDENCY_MANIFEST_HASH", "manifestHash and previousHash must be 64 lowercase hex characters", nil)
	}
	lock := p.projectLock(projectID)
	lock.Lock()
	defer lock.Unlock()
	identity, err := p.currentIdentity(ctx)
	if err != nil {
		return domain.TrackerDependencyManifestApproval{}, err
	}
	if !strings.EqualFold(identity, request.ApprovedIdentity) {
		return domain.TrackerDependencyManifestApproval{}, apierr.Forbidden("DEPENDENCY_GRAPH_APPROVAL_IDENTITY", "Approval identity does not match the authenticated planner")
	}
	if !p.verifyToken(request.ApprovalToken, projectID, identity, manifestApprovalClaim(request.Root, request.PreviousHash, request.ManifestHash), manifestApprovalKey) {
		return domain.TrackerDependencyManifestApproval{}, apierr.Forbidden("DEPENDENCY_GRAPH_APPROVAL_TOKEN", "Approval token is missing, expired, or bound to a different manifest transition")
	}
	repo, root, manifest, err := p.readRootManifest(ctx, projectID, request.Root)
	if err != nil {
		return domain.TrackerDependencyManifestApproval{}, err
	}
	if err := p.authorizeWrite(ctx, repo.Native, identity); err != nil {
		return domain.TrackerDependencyManifestApproval{}, err
	}
	if manifest.Hash() != request.ManifestHash {
		return domain.TrackerDependencyManifestApproval{}, apierr.Conflict("DEPENDENCY_MANIFEST_STALE", "The root issue manifest changed after it was previewed; preview and review the current revision", nil)
	}
	if root.ApprovedManifestHash != request.PreviousHash {
		return domain.TrackerDependencyManifestApproval{}, apierr.Conflict("DEPENDENCY_MANIFEST_STALE", "The approved revision changed after this approval was previewed", nil)
	}
	if err := p.store.ApproveTrackerDependencyRootManifest(ctx, projectID, request.Root, request.PreviousHash, request.ManifestHash); err != nil {
		if errors.Is(err, domain.ErrManifestApprovalStale) {
			return domain.TrackerDependencyManifestApproval{}, apierr.Conflict("DEPENDENCY_MANIFEST_STALE", err.Error(), nil)
		}
		return domain.TrackerDependencyManifestApproval{}, apierr.InternalCause("DEPENDENCY_MANIFEST_APPROVAL_WRITE", "Could not record the manifest approval", err)
	}
	return domain.TrackerDependencyManifestApproval{
		ProjectID: projectID, Repository: repo.Native, Root: request.Root, Identity: identity,
		ManifestHash: request.ManifestHash, PreviousHash: request.PreviousHash, Nodes: len(manifest.Nodes), Edges: manifest.EdgeCount(),
		ManifestBlock: manifest.Block(), Approved: true,
	}, nil
}

// RegisterRootManifest validates the ao-dag manifest freshly fetched from the
// root issue body and atomically registers a new root or updates an existing
// root's approved manifest hash using compare-and-swap on the previous hash.
// It writes AO configuration only; GitHub is never written.
func (p *Planner) RegisterRootManifest(
	ctx context.Context,
	projectID domain.ProjectID,
	rootNumber int,
	request domain.TrackerDependencyRootRegisterRequest,
) (domain.TrackerDependencyRootRegisterResult, error) {
	if rootNumber <= 0 || rootNumber >= dagmanifest.MaxIssueNumber {
		return domain.TrackerDependencyRootRegisterResult{}, apierr.Invalid("INVALID_ROOT_ISSUE", "Root issue number must be a positive integer", nil)
	}
	if !domain.ValidManifestHash(request.ExpectedManifestHash) {
		return domain.TrackerDependencyRootRegisterResult{}, apierr.Invalid("DEPENDENCY_MANIFEST_HASH", "expectedManifestHash must be 64 lowercase hex characters", nil)
	}
	if request.ExpectedPreviousApprovedManifestHash != nil && !domain.ValidManifestHash(*request.ExpectedPreviousApprovedManifestHash) {
		return domain.TrackerDependencyRootRegisterResult{}, apierr.Invalid("DEPENDENCY_MANIFEST_HASH", "expectedPreviousApprovedManifestHash must be null or 64 lowercase hex characters", nil)
	}

	lock := p.projectLock(projectID)
	lock.Lock()
	defer lock.Unlock()

	project, found, err := p.store.GetProject(ctx, string(projectID))
	if err != nil {
		return domain.TrackerDependencyRootRegisterResult{}, apierr.InternalCause("DEPENDENCY_GRAPH_PROJECT_READ", "Could not read project configuration", err)
	}
	if !found {
		return domain.TrackerDependencyRootRegisterResult{}, apierr.NotFound("PROJECT_NOT_FOUND", "Unknown project")
	}
	if !project.ArchivedAt.IsZero() {
		return domain.TrackerDependencyRootRegisterResult{}, apierr.Conflict("PROJECT_ARCHIVED", "Archived projects cannot register dependency roots", nil)
	}
	configured := project.Config.TrackerIntake
	if !configured.Enabled || configured.Disabled {
		return domain.TrackerDependencyRootRegisterResult{}, apierr.Invalid("DEPENDENCY_ROOT_INTAKE_DISABLED", domain.ErrDependencyRootIntakeDisabled.Error(), nil)
	}
	intake, _ := project.Config.EffectiveTrackerIntake(p.defaults)
	intake = intake.WithDefaults()
	if intake.Provider != "" && intake.Provider != domain.TrackerProviderGitHub {
		return domain.TrackerDependencyRootRegisterResult{}, apierr.Invalid("DEPENDENCY_ROOT_PROVIDER_UNSUPPORTED", domain.ErrDependencyRootProviderUnsupported.Error(), nil)
	}
	repository, err := domain.ResolveGitHubDependencyRepository(project.RepoOriginURL, intake)
	if err != nil {
		return domain.TrackerDependencyRootRegisterResult{}, apierr.Invalid("DEPENDENCY_GRAPH_INVALID", "project has no valid GitHub repository scope", nil)
	}

	var match *domain.TrackerDependencyRoot
	for i := range configured.DependencyRoots {
		if configured.DependencyRoots[i].Issue == rootNumber {
			if match != nil {
				return domain.TrackerDependencyRootRegisterResult{}, apierr.Conflict("DEPENDENCY_ROOT_DUPLICATE", domain.ErrDependencyRootDuplicate.Error(), nil)
			}
			match = &configured.DependencyRoots[i]
		}
	}

	var previousApproved *string
	if match != nil {
		if match.ApprovedManifestHash != "" {
			prev := match.ApprovedManifestHash
			previousApproved = &prev
		}
		if previousApproved == nil && request.ExpectedPreviousApprovedManifestHash != nil {
			return domain.TrackerDependencyRootRegisterResult{}, apierr.Conflict("DEPENDENCY_MANIFEST_STALE", "expectedPreviousApprovedManifestHash must be null or omitted for an unapproved root", nil)
		}
		if previousApproved != nil && (request.ExpectedPreviousApprovedManifestHash == nil || *request.ExpectedPreviousApprovedManifestHash != *previousApproved) {
			return domain.TrackerDependencyRootRegisterResult{}, apierr.Conflict("DEPENDENCY_MANIFEST_STALE", "expectedPreviousApprovedManifestHash does not match the currently approved manifest hash", nil)
		}
	} else {
		if request.ExpectedPreviousApprovedManifestHash != nil {
			return domain.TrackerDependencyRootRegisterResult{}, apierr.Conflict("DEPENDENCY_MANIFEST_STALE", "expectedPreviousApprovedManifestHash must be null or omitted for a first registration", nil)
		}
		if len(configured.DependencyRoots) >= domain.MaxTrackerDependencyRoots {
			return domain.TrackerDependencyRootRegisterResult{}, apierr.Conflict("DEPENDENCY_ROOT_LIMIT_REACHED", domain.ErrDependencyRootLimitReached.Error(), nil)
		}
		if _, err := domain.ResolveDependencyRootReleaseAssignee(intake); err != nil {
			return domain.TrackerDependencyRootRegisterResult{}, mapRootRegistrationError(err)
		}
	}

	repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: repository}
	manifest, err := p.fetchAndParseRootManifest(ctx, repo, rootNumber)
	if err != nil {
		return domain.TrackerDependencyRootRegisterResult{}, err
	}
	hash := manifest.Hash()
	if hash != request.ExpectedManifestHash {
		return domain.TrackerDependencyRootRegisterResult{}, apierr.Conflict("DEPENDENCY_MANIFEST_STALE", "The root issue manifest hash does not match expectedManifestHash", nil)
	}

	wouldChange := previousApproved == nil || *previousApproved != hash
	result := domain.TrackerDependencyRootRegisterResult{
		ProjectID:                    projectID,
		Repository:                   repository,
		Root:                         rootNumber,
		PreviousApprovedManifestHash: previousApproved,
		ApprovedManifestHash:         hash,
		Changed:                      wouldChange,
		DryRun:                       request.DryRun,
		Nodes:                        len(manifest.Nodes),
		Edges:                        manifest.EdgeCount(),
		RescanTriggered:              false,
	}
	if request.DryRun || !wouldChange {
		return result, nil
	}

	changed, _, err := p.store.RegisterTrackerDependencyRootManifest(ctx, projectID, rootNumber, request.ExpectedPreviousApprovedManifestHash, hash, p.defaults)
	if err != nil {
		return domain.TrackerDependencyRootRegisterResult{}, mapRootRegistrationError(err)
	}
	result.Changed = changed
	if changed {
		p.lockMu.Lock()
		trigger := p.rescanTrigger
		p.lockMu.Unlock()
		if trigger != nil {
			result.RescanTriggered = trigger()
		}
	}
	return result, nil
}

// RemoveRoot atomically removes a configured dependency root and clears its
// approved manifest hash from AO project configuration. It never writes to
// GitHub, never dispatches or releases issues, and leaves any in-flight member
// sessions running untouched.
func (p *Planner) RemoveRoot(
	ctx context.Context,
	projectID domain.ProjectID,
	rootNumber int,
) (domain.TrackerDependencyRootRemoveResult, error) {
	if rootNumber <= 0 || rootNumber >= dagmanifest.MaxIssueNumber {
		return domain.TrackerDependencyRootRemoveResult{}, apierr.Invalid("INVALID_ROOT_ISSUE", "Root issue number must be a positive integer", nil)
	}
	lock := p.projectLock(projectID)
	lock.Lock()
	defer lock.Unlock()

	project, found, err := p.store.GetProject(ctx, string(projectID))
	if err != nil {
		return domain.TrackerDependencyRootRemoveResult{}, apierr.InternalCause("DEPENDENCY_GRAPH_PROJECT_READ", "Could not read project configuration", err)
	}
	if !found {
		return domain.TrackerDependencyRootRemoveResult{}, apierr.NotFound("PROJECT_NOT_FOUND", "Unknown project")
	}
	if !project.ArchivedAt.IsZero() {
		return domain.TrackerDependencyRootRemoveResult{}, apierr.Conflict("PROJECT_ARCHIVED", "Archived projects cannot remove dependency roots", nil)
	}

	removed, prevHash, remaining, err := p.store.RemoveTrackerDependencyRoot(ctx, projectID, rootNumber)
	if err != nil {
		return domain.TrackerDependencyRootRemoveResult{}, apierr.InternalCause("DEPENDENCY_ROOT_REMOVE_WRITE", "Could not remove the dependency root", err)
	}
	if !removed {
		return domain.TrackerDependencyRootRemoveResult{}, apierr.NotFound("DEPENDENCY_ROOT_NOT_FOUND", fmt.Sprintf("Issue #%d is not a configured dependency root of this project", rootNumber))
	}
	result := domain.TrackerDependencyRootRemoveResult{
		ProjectID:      projectID,
		Root:           rootNumber,
		Removed:        true,
		RemainingRoots: remaining,
	}
	if prevHash != "" {
		prev := prevHash
		result.PreviousApprovedManifestHash = &prev
	}
	p.lockMu.Lock()
	trigger := p.rescanTrigger
	p.lockMu.Unlock()
	if trigger != nil {
		result.RescanTriggered = trigger()
	}
	return result, nil
}

func mapRootRegistrationError(err error) error {
	switch {
	case errors.Is(err, domain.ErrManifestApprovalStale):
		return apierr.Conflict("DEPENDENCY_MANIFEST_STALE", err.Error(), nil)
	case errors.Is(err, domain.ErrDependencyRootAssigneeAmbiguous):
		return apierr.Conflict("DEPENDENCY_ROOT_ASSIGNEE_AMBIGUOUS", err.Error(), nil)
	case errors.Is(err, domain.ErrDependencyRootAssigneeMissing):
		return apierr.Invalid("DEPENDENCY_ROOT_ASSIGNEE_MISSING", err.Error(), nil)
	case errors.Is(err, domain.ErrDependencyRootLimitReached):
		return apierr.Conflict("DEPENDENCY_ROOT_LIMIT_REACHED", err.Error(), nil)
	case errors.Is(err, domain.ErrDependencyRootDuplicate):
		return apierr.Conflict("DEPENDENCY_ROOT_DUPLICATE", err.Error(), nil)
	case errors.Is(err, domain.ErrDependencyRootIntakeDisabled):
		return apierr.Invalid("DEPENDENCY_ROOT_INTAKE_DISABLED", err.Error(), nil)
	case errors.Is(err, domain.ErrDependencyRootProviderUnsupported):
		return apierr.Invalid("DEPENDENCY_ROOT_PROVIDER_UNSUPPORTED", err.Error(), nil)
	default:
		return apierr.InternalCause("DEPENDENCY_ROOT_REGISTER_WRITE", "Could not register the dependency root manifest", err)
	}
}
