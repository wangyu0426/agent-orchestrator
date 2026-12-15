package review

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
)

const reviewEvidenceVersion = 1

var errReviewEvidenceObjectUnavailable = errors.New("review evidence: ancestry commit object unavailable")

// GitReviewEvidenceStore captures Git objects into AO-owned, content-addressed
// files and exposes a separate read-only directory to each reviewer. It never
// reads the checkout's worktree or index when producing review source. These
// pins prevent worker edits from changing the selected evidence. File modes
// and hashes detect retained snapshot changes, but they are not a process
// sandbox: whether a reviewer can read other host paths remains adapter- and
// prompt-dependent.
type GitReviewEvidenceStore struct{ root string }

// NewGitReviewEvidenceStore creates the evidence store below AO's data dir.
func NewGitReviewEvidenceStore(dataDir string) *GitReviewEvidenceStore {
	return &GitReviewEvidenceStore{root: filepath.Join(dataDir, "review-evidence", "sha256")}
}

// Capture pins the provider-observed PR identity and exact Git objects before
// reviewer launch. Source bytes are copied to AO-owned storage before the
// asynchronous reviewer can run.
func (s *GitReviewEvidenceStore) Capture(ctx context.Context, request EvidenceRequest) (domain.ReviewEvidencePlan, error) {
	if strings.TrimSpace(s.root) == "" || strings.TrimSpace(request.RunID) == "" || strings.TrimSpace(request.RunPRURL) == "" || strings.TrimSpace(request.WorkspaceRoot) == "" {
		return domain.ReviewEvidencePlan{}, errors.New("review evidence: store, run id, run PR URL and workspace root are required")
	}
	pr, err := reviewPRIdentity(request)
	if err != nil {
		return domain.ReviewEvidencePlan{}, err
	}
	if !validGitOID(request.BaseSHA) || !validGitOID(request.TargetSHA) {
		return domain.ReviewEvidencePlan{}, errors.New("review evidence: base and target must be full Git object ids")
	}
	repoRoot, workspaceRepositoryPath, err := resolveReviewRepository(ctx, request, pr)
	if err != nil {
		return domain.ReviewEvidencePlan{}, err
	}
	baseSHA, err := gitText(ctx, repoRoot, "rev-parse", "--verify", request.BaseSHA+"^{commit}")
	if err != nil || !strings.EqualFold(baseSHA, request.BaseSHA) {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("review evidence: pinned base object %q is unavailable in repository %s", request.BaseSHA, pr.Repository)
	}
	targetSHA, err := gitText(ctx, repoRoot, "rev-parse", "--verify", request.TargetSHA+"^{commit}")
	if err != nil || !strings.EqualFold(targetSHA, request.TargetSHA) {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("review evidence: pinned target object %q is unavailable in repository %s", request.TargetSHA, pr.Repository)
	}
	targetTreeSHA, err := gitText(ctx, repoRoot, "rev-parse", "--verify", targetSHA+"^{tree}")
	if err != nil || !validGitOID(targetTreeSHA) {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("review evidence: target tree for %q is unavailable", request.TargetSHA)
	}
	mergeBaseSHA, err := gitText(ctx, repoRoot, "merge-base", baseSHA, targetSHA)
	if err != nil || !validGitOID(mergeBaseSHA) {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("review evidence: no immutable merge base is available for base %s and target %s", request.BaseSHA, request.TargetSHA)
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("create review evidence root: %w", err)
	}
	stage, err := os.MkdirTemp(s.root, ".capture-")
	if err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("create review evidence staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stage) }()

	snapshotPath := filepath.Join(stage, "snapshot")
	if err := materializeGitTree(ctx, repoRoot, targetTreeSHA, snapshotPath); err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("materialize pinned review tree: %w", err)
	}

	patchCmd := aoprocess.CommandContext(ctx, "git", "-C", repoRoot, "diff", "--binary", "--text", "--no-ext-diff", "--no-textconv", "--no-color", "--find-renames", mergeBaseSHA, targetSHA)
	var patch bytes.Buffer
	var patchStderr bytes.Buffer
	patchCmd.Stdout = &patch
	patchCmd.Stderr = &patchStderr
	patchCmd.Env = reviewGitEnv()
	if err := patchCmd.Run(); err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("review evidence: create pinned diff: %w", errors.Join(err, gitStderr(patchStderr)))
	}
	patchPath := filepath.Join(stage, "patch.diff")
	patchBytes := patch.Bytes()
	if err := os.WriteFile(patchPath, patchBytes, 0o600); err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("write pinned review diff: %w", err)
	}

	snapshotSHA256, err := hashReviewTree(snapshotPath)
	if err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("hash pinned review tree: %w", err)
	}
	archivePath := filepath.Join(stage, "snapshot.tar")
	if err := writeReviewTreeArchive(snapshotPath, archivePath); err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("archive pinned review tree: %w", err)
	}
	archiveSHA256, err := hashFile(archivePath)
	if err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("hash target archive: %w", err)
	}
	plan := domain.ReviewEvidencePlan{
		Version:                 reviewEvidenceVersion,
		RunID:                   request.RunID,
		RunPRURL:                request.RunPRURL,
		PRURL:                   pr.URL,
		Provider:                pr.Provider,
		Host:                    pr.Host,
		Repository:              pr.Repository,
		HeadRepository:          request.HeadRepository,
		WorkspaceRepositoryPath: workspaceRepositoryPath,
		PRNumber:                pr.Number,
		BaseSHA:                 strings.ToLower(baseSHA),
		MergeBaseSHA:            strings.ToLower(mergeBaseSHA),
		TargetSHA:               strings.ToLower(targetSHA),
		TargetTreeSHA:           strings.ToLower(targetTreeSHA),
		ArchiveSHA256:           archiveSHA256,
		SnapshotSHA256:          snapshotSHA256,
		PatchSHA256:             digestHex(patchBytes),
	}
	plan.EvidenceID, err = reviewEvidenceID(plan)
	if err != nil {
		return domain.ReviewEvidencePlan{}, err
	}
	manifest, err := json.Marshal(plan)
	if err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("encode review evidence manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), manifest, 0o600); err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("write review evidence manifest: %w", err)
	}
	if err := makeReviewEvidenceReadOnly(stage); err != nil {
		return domain.ReviewEvidencePlan{}, fmt.Errorf("make review evidence read-only: %w", err)
	}
	destination := s.evidenceDir(plan.EvidenceID)
	if err := os.Rename(stage, destination); err != nil {
		if _, statErr := os.Stat(destination); statErr == nil {
			if _, verifyErr := s.Resolve(ctx, plan); verifyErr == nil {
				return plan, nil
			}
		}
		return domain.ReviewEvidencePlan{}, fmt.Errorf("publish review evidence %s: %w", plan.EvidenceID, err)
	}
	return plan, nil
}

// Resolve verifies all content-addressed files before a task is launched or a
// verdict is accepted.
func (s *GitReviewEvidenceStore) Resolve(ctx context.Context, plan domain.ReviewEvidencePlan) (EvidenceView, error) {
	if err := ctx.Err(); err != nil {
		return EvidenceView{}, err
	}
	if plan.Version != reviewEvidenceVersion || plan.EvidenceID == "" || plan.RunID == "" || plan.TargetSHA == "" || plan.TargetTreeSHA == "" {
		return EvidenceView{}, errors.New("review evidence: persisted evidence plan is incomplete or unsupported")
	}
	expectedID, err := reviewEvidenceID(plan)
	if err != nil || expectedID != plan.EvidenceID {
		return EvidenceView{}, errors.New("review evidence: persisted identity does not match its content address")
	}
	directory := s.evidenceDir(plan.EvidenceID)
	manifestBytes, err := os.ReadFile(filepath.Join(directory, "manifest.json"))
	if err != nil {
		return EvidenceView{}, fmt.Errorf("review evidence: read pinned manifest: %w", err)
	}
	var stored domain.ReviewEvidencePlan
	if err := json.Unmarshal(manifestBytes, &stored); err != nil || stored != plan {
		return EvidenceView{}, errors.New("review evidence: stored manifest does not match the persisted run plan")
	}
	archivePath := filepath.Join(directory, "snapshot.tar")
	archiveSHA256, err := hashFile(archivePath)
	if err != nil || archiveSHA256 != plan.ArchiveSHA256 {
		return EvidenceView{}, errors.New("review evidence: source archive is missing or has changed")
	}
	patchPath := filepath.Join(directory, "patch.diff")
	patchSHA256, err := hashFile(patchPath)
	if err != nil || patchSHA256 != plan.PatchSHA256 {
		return EvidenceView{}, errors.New("review evidence: pinned diff is missing or has changed")
	}
	snapshotPath := filepath.Join(directory, "snapshot")
	snapshotSHA256, err := hashReviewTree(snapshotPath)
	if err != nil || snapshotSHA256 != plan.SnapshotSHA256 {
		return EvidenceView{}, errors.New("review evidence: isolated source tree is missing or has changed")
	}
	if err := checkReviewEvidenceReadOnly(directory); err != nil {
		return EvidenceView{}, err
	}
	return EvidenceView{WorkspacePath: snapshotPath, PatchPath: patchPath}, nil
}

// IsAncestor checks commit reachability in the registered repository that
// produced the current evidence plan. Unknown paths or unavailable objects are
// errors so callers can choose a full review.
func (s *GitReviewEvidenceStore) IsAncestor(ctx context.Context, workspaceRoot string, plan domain.ReviewEvidencePlan, ancestorSHA string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if strings.TrimSpace(workspaceRoot) == "" || !validGitOID(ancestorSHA) || !validGitOID(plan.TargetSHA) {
		return false, errors.New("review evidence: ancestry check requires a workspace and full commit ids")
	}
	relative := filepath.Clean(filepath.FromSlash(plan.WorkspaceRepositoryPath))
	if relative != "." && (filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
		return false, errors.New("review evidence: ancestry repository path escapes the workspace")
	}
	workspace, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return false, fmt.Errorf("review evidence: resolve ancestry workspace: %w", err)
	}
	repository := workspace
	if relative != "." {
		repository = filepath.Join(workspace, relative)
	}
	actualRoot, err := gitText(ctx, repository, "rev-parse", "--show-toplevel")
	if err != nil {
		return false, fmt.Errorf("review evidence: resolve ancestry repository: %w", err)
	}
	actualRoot, err = filepath.Abs(actualRoot)
	if err != nil {
		return false, fmt.Errorf("review evidence: resolve ancestry repository path: %w", err)
	}
	expectedRoot, err := filepath.Abs(repository)
	if err != nil {
		return false, fmt.Errorf("review evidence: resolve expected ancestry repository path: %w", err)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(actualRoot); resolveErr == nil {
		actualRoot = resolved
	}
	if resolved, resolveErr := filepath.EvalSymlinks(expectedRoot); resolveErr == nil {
		expectedRoot = resolved
	}
	if !sameReviewPath(actualRoot, expectedRoot) {
		return false, errors.New("review evidence: ancestry repository does not match the pinned workspace path")
	}
	for _, oid := range []string{ancestorSHA, plan.TargetSHA} {
		if _, err := gitText(ctx, actualRoot, "cat-file", "-e", oid+"^{commit}"); err != nil {
			return false, fmt.Errorf("%w: %s: %w", errReviewEvidenceObjectUnavailable, oid, err)
		}
	}
	cmd := aoprocess.CommandContext(ctx, "git", "-C", actualRoot, "merge-base", "--is-ancestor", ancestorSHA, plan.TargetSHA)
	cmd.Env = reviewGitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("review evidence: verify baseline ancestry: %w", errors.Join(err, gitStderr(stderr)))
	}
	return true, nil
}

func (s *GitReviewEvidenceStore) evidenceDir(id string) string {
	return filepath.Join(s.root, id)
}

func reviewPRIdentity(request EvidenceRequest) (domain.ChangeRequestReference, error) {
	ref, err := domain.ParseChangeRequestURL(request.PRURL)
	if err != nil {
		return domain.ChangeRequestReference{}, fmt.Errorf("review evidence: invalid pull request identity: %w", err)
	}
	repository, err := domain.ParseRepositoryIdentity("https://" + request.Host + "/" + request.Repository)
	if err != nil || !strings.EqualFold(repository.Provider, request.Provider) || !strings.EqualFold(repository.Host, request.Host) ||
		!strings.EqualFold(repository.Namespace+"/"+repository.Name, ref.Repository) || request.PRNumber != ref.Number ||
		!strings.EqualFold(request.Provider, ref.Provider) || !strings.EqualFold(request.Host, ref.Host) {
		return domain.ChangeRequestReference{}, errors.New("review evidence: PR URL does not match the tracked provider, repository and number")
	}
	headRepository, err := domain.ParseRepositoryIdentity("https://" + request.Host + "/" + request.HeadRepository)
	if err != nil || !strings.EqualFold(headRepository.Provider, request.Provider) || !strings.EqualFold(headRepository.Host, request.Host) {
		return domain.ChangeRequestReference{}, errors.New("review evidence: provider-observed PR head repository is missing or does not match the tracked provider and host")
	}
	return ref, nil
}

func resolveReviewRepository(ctx context.Context, request EvidenceRequest, pr domain.ChangeRequestReference) (string, string, error) {
	if len(request.Repositories) == 0 {
		return "", "", errors.New("review evidence: no registered repository candidates are available")
	}
	root, err := filepath.Abs(request.WorkspaceRoot)
	if err != nil {
		return "", "", fmt.Errorf("review evidence: resolve workspace root: %w", err)
	}
	var matches []struct{ root, relativePath string }
	for _, candidate := range request.Repositories {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		relativePath := strings.ReplaceAll(filepath.Clean(filepath.FromSlash(candidate.RelativePath)), string(filepath.Separator), "/")
		if candidate.RelativePath == "" || relativePath == "." {
			relativePath = "."
		}
		candidatePath := root
		if relativePath != "." {
			rel := filepath.FromSlash(relativePath)
			if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			candidatePath = filepath.Join(root, rel)
		}
		actualRoot, rootErr := gitText(ctx, candidatePath, "rev-parse", "--show-toplevel")
		if rootErr != nil {
			continue // non-repository children and unavailable worktrees are not candidates
		}
		actualRoot, rootErr = filepath.Abs(actualRoot)
		if rootErr != nil {
			continue
		}
		if resolved, resolveErr := filepath.EvalSymlinks(actualRoot); resolveErr == nil {
			actualRoot = resolved
		}
		expectedRoot := candidatePath
		if resolved, resolveErr := filepath.EvalSymlinks(candidatePath); resolveErr == nil {
			expectedRoot = resolved
		}
		if !sameReviewPath(actualRoot, expectedRoot) {
			continue
		}
		remotes, remoteErr := gitRepositoryIdentities(ctx, actualRoot)
		if remoteErr != nil {
			continue
		}
		if candidate.OriginURL != "" {
			origin, parseErr := domain.ParseRepositoryIdentity(candidate.OriginURL)
			if parseErr != nil || !hasRepositoryIdentity(remotes, origin) {
				continue
			}
		}
		if !hasRepositoryIdentity(remotes, domain.RepositoryIdentity{Provider: pr.Provider, Host: pr.Host, Namespace: namespaceOf(pr.Repository), Name: nameOf(pr.Repository)}) {
			continue
		}
		matches = append(matches, struct{ root, relativePath string }{root: actualRoot, relativePath: relativePath})
	}
	switch len(matches) {
	case 0:
		return "", "", fmt.Errorf("review evidence: tracked repository %s is unavailable or does not match registered workspace remotes", pr.Repository)
	case 1:
		return matches[0].root, matches[0].relativePath, nil
	default:
		return "", "", fmt.Errorf("review evidence: repository %s matches multiple workspace repositories", pr.Repository)
	}
}

func gitRepositoryIdentities(ctx context.Context, repoRoot string) ([]domain.RepositoryIdentity, error) {
	remoteConfig, err := gitOutput(ctx, repoRoot, "config", "--local", "--no-includes", "--get-regexp", `^remote\..*\.url$`)
	if err != nil {
		return nil, err
	}
	var identities []domain.RepositoryIdentity
	for _, line := range strings.Split(strings.TrimSpace(string(remoteConfig)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		_, raw, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		identity, err := domain.ParseRepositoryIdentity(strings.TrimSpace(raw))
		if err == nil {
			identities = append(identities, identity)
		}
	}
	return identities, nil
}

func hasRepositoryIdentity(candidates []domain.RepositoryIdentity, expected domain.RepositoryIdentity) bool {
	for _, candidate := range candidates {
		if strings.EqualFold(candidate.Provider, expected.Provider) && strings.EqualFold(candidate.Host, expected.Host) &&
			strings.EqualFold(candidate.Namespace, expected.Namespace) && strings.EqualFold(candidate.Name, expected.Name) {
			return true
		}
	}
	return false
}

func namespaceOf(repository string) string {
	parts := strings.Split(repository, "/")
	if len(parts) < 2 {
		return ""
	}
	return strings.Join(parts[:len(parts)-1], "/")
}

func nameOf(repository string) string {
	parts := strings.Split(repository, "/")
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

func gitText(ctx context.Context, repoRoot string, args ...string) (string, error) {
	output, err := gitOutput(ctx, repoRoot, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func gitOutput(ctx context.Context, repoRoot string, args ...string) ([]byte, error) {
	cmd := aoprocess.CommandContext(ctx, "git", append([]string{"-C", repoRoot}, args...)...)
	cmd.Env = reviewGitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, errors.Join(err, gitStderr(stderr))
	}
	return output, nil
}

func reviewGitEnv() []string {
	env := make([]string, 0, len(os.Environ())+5)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "GIT_") {
			env = append(env, entry)
		}
	}
	return append(env, "GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_PAGER=cat")
}

func gitStderr(stderr bytes.Buffer) error {
	message := strings.TrimSpace(stderr.String())
	if message == "" {
		return nil
	}
	return errors.New(message)
}

func validGitOID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded)*2 == len(value)
}

func materializeGitTree(ctx context.Context, repoRoot, treeOID, destination string) error {
	if err := os.Mkdir(destination, 0o700); err != nil {
		return err
	}
	entries, err := gitOutput(ctx, repoRoot, "ls-tree", "-r", "-z", "--full-tree", treeOID)
	if err != nil {
		return err
	}
	for _, record := range bytes.Split(entries, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		separator := bytes.IndexByte(record, '\t')
		if separator < 0 {
			return errors.New("invalid git tree entry")
		}
		metadata := strings.Fields(string(record[:separator]))
		if len(metadata) != 3 {
			return errors.New("invalid git tree entry metadata")
		}
		mode, objectType, oid := metadata[0], metadata[1], metadata[2]
		name := string(record[separator+1:])
		if !safeReviewTreePath(name) {
			return fmt.Errorf("unsafe path in Git tree: %q", name)
		}
		if !validGitOID(oid) {
			return fmt.Errorf("invalid object id in Git tree entry %q", name)
		}
		if mode == "160000" || objectType == "commit" {
			return fmt.Errorf("git submodule %q cannot be materialized from this repository; review evidence is unavailable", name)
		}
		if objectType != "blob" || (mode != "100644" && mode != "100755" && mode != "120000") {
			return fmt.Errorf("unsupported Git tree entry mode %s type %s for %q", mode, objectType, name)
		}
		blob, err := gitOutput(ctx, repoRoot, "cat-file", "blob", oid)
		if err != nil {
			return fmt.Errorf("read pinned Git blob %s for %q: %w", oid, name, err)
		}
		full := filepath.Join(destination, filepath.FromSlash(name))
		if !pathWithin(destination, full) {
			return fmt.Errorf("unsafe path in Git tree: %q", name)
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return err
		}
		if mode == "120000" {
			linkTarget := string(blob)
			if !safeReviewSymlinkTarget(name, linkTarget) {
				return fmt.Errorf("unsafe symlink target in Git tree entry %q", name)
			}
			if err := os.Symlink(linkTarget, full); err != nil {
				return err
			}
			continue
		}
		fileMode := fs.FileMode(0o644)
		if mode == "100755" {
			fileMode = 0o755
		}
		file, err := os.OpenFile(full, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fileMode)
		if err != nil {
			return err
		}
		_, writeErr := file.Write(blob)
		closeErr := file.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return err
		}
	}
	return makeReviewEvidenceReadOnly(destination)
}

func safeReviewTreePath(name string) bool {
	if name == "" || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") {
		return false
	}
	for _, component := range strings.Split(name, "/") {
		if component == "" || component == "." || component == ".." {
			return false
		}
	}
	return true
}

func safeReviewSymlinkTarget(name, target string) bool {
	if target == "" || strings.ContainsRune(target, '\x00') || strings.Contains(target, "\\") || path.IsAbs(target) {
		return false
	}
	resolved := path.Clean(path.Join(path.Dir(name), target))
	return resolved != ".." && !strings.HasPrefix(resolved, "../") && !strings.HasPrefix(resolved, "/")
}

func writeReviewTreeArchive(root, archivePath string) error {
	var entries []string
	if err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name != root && !entry.IsDir() {
			entries = append(entries, name)
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool {
		left, _ := filepath.Rel(root, entries[i])
		right, _ := filepath.Rel(root, entries[j])
		return filepath.ToSlash(left) < filepath.ToSlash(right)
	})
	file, err := os.OpenFile(archivePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	writer := tar.NewWriter(file)
	for _, name := range entries {
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return errors.Join(err, writer.Close(), file.Close())
		}
		info, err := os.Lstat(name)
		if err != nil {
			return errors.Join(err, writer.Close(), file.Close())
		}
		header := &tar.Header{Name: filepath.ToSlash(rel), Mode: int64(info.Mode().Perm()), ModTime: time.Time{}, Format: tar.FormatPAX}
		if info.Mode()&os.ModeSymlink != 0 {
			header.Typeflag = tar.TypeSymlink
			header.Linkname, err = os.Readlink(name)
		} else if info.Mode().IsRegular() {
			header.Typeflag = tar.TypeReg
			header.Size = info.Size()
		} else {
			err = fmt.Errorf("invalid file in isolated review evidence: %s", name)
		}
		if err != nil {
			return errors.Join(err, writer.Close(), file.Close())
		}
		if err := writer.WriteHeader(header); err != nil {
			return errors.Join(err, writer.Close(), file.Close())
		}
		if header.Typeflag == tar.TypeReg {
			content, err := os.Open(name)
			if err != nil {
				return errors.Join(err, writer.Close(), file.Close())
			}
			_, copyErr := io.Copy(writer, content)
			closeErr := content.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				return errors.Join(err, writer.Close(), file.Close())
			}
		}
	}
	return errors.Join(writer.Close(), file.Close())
}

func pathWithin(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func hashReviewTree(root string) (string, error) {
	var files []string
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == root {
			return nil
		}
		if !entry.IsDir() {
			files = append(files, name)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	hash := sha256.New()
	for _, name := range files {
		info, err := os.Lstat(name)
		if err != nil {
			return "", fmt.Errorf("invalid file in isolated review evidence: %s", name)
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return "", err
		}
		gitMode := "100644"
		if info.Mode()&os.ModeSymlink != 0 {
			gitMode = "120000"
		} else if info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			gitMode = "100755"
		} else if !info.Mode().IsRegular() {
			return "", fmt.Errorf("unsupported file type in isolated review evidence: %s", name)
		}
		if _, err := io.WriteString(hash, filepath.ToSlash(rel)+"\x00"+gitMode+"\x00"); err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(name)
			if err != nil {
				return "", err
			}
			if _, err := io.WriteString(hash, target); err != nil {
				return "", err
			}
			_, _ = hash.Write([]byte{0})
			continue
		}
		file, err := os.Open(name)
		if err != nil {
			return "", err
		}
		_, copyErr := io.Copy(hash, file)
		closeErr := file.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return "", err
		}
		_, _ = hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func makeReviewEvidenceReadOnly(rootPath string) (retErr error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	var directories []string
	err = filepath.WalkDir(rootPath, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			directories = append(directories, name)
			return nil
		}
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		mode := fs.FileMode(0o444)
		if info.Mode().Perm()&0o111 != 0 {
			mode = 0o555
		}
		rel, err := filepath.Rel(rootPath, name)
		if err != nil {
			return err
		}
		return root.Chmod(rel, mode)
	})
	if err != nil {
		return err
	}
	for i := len(directories) - 1; i >= 0; i-- {
		rel, err := filepath.Rel(rootPath, directories[i])
		if err != nil {
			return err
		}
		if err := root.Chmod(rel, 0o555); err != nil { //nolint:gosec // Evidence directories must be read-only to reviewers.
			return err
		}
	}
	return nil
}

func checkReviewEvidenceReadOnly(root string) error {
	return filepath.WalkDir(root, func(name string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.Mode().Perm()&0o222 != 0 {
			return fmt.Errorf("review evidence: writable path detected: %s", name)
		}
		return nil
	})
}

func hashFile(filename string) (string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, file)
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func digestHex(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func reviewEvidenceID(plan domain.ReviewEvidencePlan) (string, error) {
	plan.EvidenceID = ""
	encoded, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	return digestHex(encoded), nil
}

func sameReviewPath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}
