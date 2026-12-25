// Package pkggraph checks the backend's import graph. It holds only tests, so
// nothing can depend on it.
package pkggraph

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const (
	module        = "github.com/aoagents/agent-orchestrator/backend"
	dormantMarker = "//ao:lifecycle dormant"
)

var platforms = []string{"linux", "darwin", "windows"}

// pkg is one backend package, merged across platforms. Paths are relative to
// the module; "." is the daemon's root package.
type pkg struct {
	imports map[string]bool // non-test imports of other backend packages
	files   map[string]string
}

type graph struct {
	pkgs map[string]*pkg
	// shipped holds what the daemon or the ao CLI depend on, on any platform.
	shipped map[string]bool
}

var load = sync.OnceValues(func() (*graph, error) {
	g := &graph{pkgs: map[string]*pkg{}, shipped: map[string]bool{}}
	for _, goos := range platforms {
		all, err := goList(goos, "./...")
		if err != nil {
			return nil, err
		}
		for _, p := range all {
			merged := g.pkgs[rel(p.ImportPath)]
			if merged == nil {
				merged = &pkg{imports: map[string]bool{}, files: map[string]string{}}
				g.pkgs[rel(p.ImportPath)] = merged
			}
			for _, imp := range p.Imports {
				if imp == module || strings.HasPrefix(imp, module+"/") {
					merged.imports[rel(imp)] = true
				}
			}
			for _, name := range slices.Concat(p.GoFiles, p.CgoFiles) {
				merged.files[name] = filepath.Join(p.Dir, name)
			}
		}
		deps, err := goList(goos, "-deps", ".", "./cmd/ao")
		if err != nil {
			return nil, err
		}
		for _, p := range deps {
			if p.ImportPath == module || strings.HasPrefix(p.ImportPath, module+"/") {
				g.shipped[rel(p.ImportPath)] = true
			}
		}
	}
	return g, nil
})

type listed struct {
	ImportPath, Dir            string
	GoFiles, CgoFiles, Imports []string
}

func goList(goos string, args ...string) ([]listed, error) {
	cmd := exec.Command("go", append([]string{"list", "-json=ImportPath,Dir,GoFiles,CgoFiles,Imports"}, args...)...)
	cmd.Dir = filepath.Join("..", "..")
	// Pin what would otherwise follow the host, so every machine gets the
	// same graph.
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH=amd64", "CGO_ENABLED=0", "GOFLAGS=")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, &listError{goos: goos, err: err, stderr: stderr.String()}
	}
	var pkgs []listed
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var p listed
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

type listError struct {
	goos, stderr string
	err          error
}

func (e *listError) Error() string {
	return "go list (" + e.goos + "): " + e.err.Error() + "\n" + e.stderr
}

func rel(importPath string) string {
	if importPath == module {
		return "."
	}
	return strings.TrimPrefix(importPath, module+"/")
}

func mustLoad(t *testing.T) *graph {
	t.Helper()
	g, err := load()
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// dormantFiles reports the package's files carrying the dormant marker, and
// whether that makes the whole package dormant: the marker is in its package
// documentation, or every file has it.
func dormantFiles(p *pkg) (files []string, wholePackage bool, err error) {
	for name, path := range p.files {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments)
		if err != nil {
			return nil, false, err
		}
		for _, group := range f.Comments {
			if !slices.ContainsFunc(group.List, func(c *ast.Comment) bool { return c.Text == dormantMarker }) {
				continue
			}
			files = append(files, name)
			if group == f.Doc {
				wholePackage = true
			}
			break
		}
	}
	slices.Sort(files)
	return files, wholePackage || (len(files) > 0 && len(files) == len(p.files)), nil
}
