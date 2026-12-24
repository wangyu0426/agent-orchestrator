package buildplan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// Tree is a read-only snapshot of the repository at one commit.
type Tree interface {
	// Files maps each path to an opaque content id. Equal ids mean equal content.
	Files() (map[string]string, error)
	Read(path string) ([]byte, error)
}

// Source yields the tree for a full commit SHA. It must not resolve refs.
type Source interface {
	Tree(sha string) (Tree, error)
}

// MapSource is an in-memory Source for tests and fixtures.
type MapSource map[string]map[string]string

// Tree implements Source.
func (m MapSource) Tree(sha string) (Tree, error) {
	files, ok := m[sha]
	if !ok {
		return nil, reject(CodeSource, "no tree for %s", sha)
	}
	return mapTree(files), nil
}

type mapTree map[string]string

func (t mapTree) Files() (map[string]string, error) {
	out := make(map[string]string, len(t))
	for p, c := range t {
		sum := sha256.Sum256([]byte(c))
		out[p] = hex.EncodeToString(sum[:])
	}
	return out, nil
}

func (t mapTree) Read(path string) ([]byte, error) {
	c, ok := t[path]
	if !ok {
		return nil, os.ErrNotExist
	}
	return []byte(c), nil
}

// GitSource reads trees from a repository with read-only Git plumbing.
type GitSource struct {
	Repo string
}

// Tree implements Source. The SHA must be a full commit id; a ref name is
// refused so the planner can never follow a moving head.
func (g GitSource) Tree(sha string) (Tree, error) {
	if !shaPattern.MatchString(sha) {
		return nil, reject(CodeBadTarget, "%q is not a full commit sha", sha)
	}
	out, err := g.git("cat-file", "-t", sha)
	if err != nil || strings.TrimSpace(string(out)) != "commit" {
		return nil, reject(CodeSource, "%s is not a commit in the repository", sha)
	}
	return gitTree{repo: g.Repo, sha: sha}, nil
}

func (g GitSource) git(args ...string) ([]byte, error) {
	return runGit(g.Repo, args...)
}

type gitTree struct{ repo, sha string }

func runGit(repo string, args ...string) ([]byte, error) {
	cmd := process.CommandContext(context.Background(), "git", append([]string{"-C", repo}, args...)...) //nolint:gosec // fixed read-only plumbing verbs
	cmd.Env = gitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (t gitTree) Files() (map[string]string, error) {
	out, err := runGit(t.repo, "ls-tree", "-r", "-z", t.sha)
	if err != nil {
		return nil, reject(CodeSource, "list %s: %v", t.sha, err)
	}
	files := map[string]string{}
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, path, ok := bytes.Cut(rec, []byte{'\t'})
		fields := strings.Fields(string(meta))
		if !ok || len(fields) != 3 {
			return nil, reject(CodeSource, "unparseable tree entry in %s", t.sha)
		}
		files[string(path)] = fields[0] + ":" + fields[2]
	}
	return files, nil
}

// ReadMany reads many blobs with one git process.
func (t gitTree) ReadMany(paths []string) (map[string][]byte, error) {
	var in bytes.Buffer
	for _, p := range paths {
		in.WriteString(t.sha + ":" + p + "\n")
	}
	cmd := process.CommandContext(context.Background(), "git", "-C", t.repo, "cat-file", "--batch") //nolint:gosec // fixed read-only verb
	cmd.Env = gitEnv()
	cmd.Stdin = &in
	out, err := cmd.Output()
	if err != nil {
		return nil, reject(CodeSource, "read %s: %v", t.sha, err)
	}
	res := make(map[string][]byte, len(paths))
	for _, p := range paths {
		nl := bytes.IndexByte(out, '\n')
		if nl < 0 {
			return nil, reject(CodeSource, "truncated batch output for %s", p)
		}
		var oid, typ string
		var size int
		if n, _ := fmt.Sscanf(string(out[:nl]), "%s %s %d", &oid, &typ, &size); n != 3 || typ != "blob" || size < 0 || nl+1+size >= len(out)+1 {
			return nil, reject(CodeSource, "cannot read %s at %s", p, t.sha)
		}
		res[p] = out[nl+1 : nl+1+size]
		out = out[nl+1+size+1:]
	}
	return res, nil
}

func (t gitTree) Read(path string) ([]byte, error) {
	return runGit(t.repo, "cat-file", "blob", t.sha+":"+path)
}

func gitEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"}
}
