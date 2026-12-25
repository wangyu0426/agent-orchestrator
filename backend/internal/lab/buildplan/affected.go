package buildplan

import (
	"bufio"
	"bytes"
	"go/parser"
	"go/token"
	"path"
	"sort"
	"strconv"
	"strings"
)

const (
	moduleDir  = "backend"
	modulePath = "github.com/aoagents/agent-orchestrator/backend"
)

// UnitDef declares a unit's build inputs.
type UnitDef struct {
	Unit Unit
	// GoRoots are package directories whose transitive in-module imports
	// (and embedded files) are inputs.
	GoRoots []string
	// Paths are non-Go input prefixes (a trailing slash means a directory).
	Paths []string
	// DependsOn lists units bundled into this one.
	DependsOn []Unit
}

// DefaultGlobalInputs affect every unit: toolchain, workspace and the build
// workflow itself.
func DefaultGlobalInputs() []string {
	return []string{
		"go.work", "go.work.sum", "backend/go.mod", "backend/go.sum",
		".github/workflows/build-artifacts.yml",
	}
}

// DefaultUnitDefs returns the repository's unit definitions.
func DefaultUnitDefs() []UnitDef {
	return []UnitDef{
		{Unit: UnitDaemon, GoRoots: []string{"backend", "backend/cmd/ao"}, Paths: []string{"backend/internal/httpd/apispec/openapi.yaml"}},
		{Unit: UnitCLI, GoRoots: []string{"backend/cmd/ao"}, Paths: []string{"backend/internal/httpd/apispec/openapi.yaml"}},
		{Unit: UnitHost, GoRoots: []string{"backend/internal/adapters/chatdriver/persistenthost", "backend/internal/adapters/runtime/ptyexec"}},
		{Unit: UnitPoller, GoRoots: []string{"backend/internal/lab/observe/scmjobs"}},
		{Unit: UnitGateway, Paths: []string{"operator-gateway/"}},
		{Unit: UnitDesktop, Paths: []string{"frontend/", "desktop-version-floor.json", "backend/internal/httpd/apispec/openapi.yaml"}, DependsOn: []Unit{UnitDaemon}},
	}
}

type pkg struct {
	imports []string
	embeds  bool
}

type graph map[string]*pkg

// loadGraph parses every non-test Go file under the module, ignoring build
// tags so the result is a superset of any single build.
func loadGraph(t Tree, files map[string]string) (graph, error) {
	g := graph{}
	fset := token.NewFileSet()
	var goFiles []string
	for p := range files {
		if strings.HasPrefix(p, moduleDir+"/") && strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") && !hasSegment(p, "testdata") {
			goFiles = append(goFiles, p)
		}
	}
	sort.Strings(goFiles)
	var bulk map[string][]byte
	if br, ok := t.(interface {
		ReadMany([]string) (map[string][]byte, error)
	}); ok {
		var err error
		if bulk, err = br.ReadMany(goFiles); err != nil {
			return nil, err
		}
	}
	for _, p := range goFiles {
		src, ok := bulk[p]
		if !ok {
			var err error
			if src, err = t.Read(p); err != nil {
				return nil, reject(CodeSource, "read %s: %v", p, err)
			}
		}
		f, err := parser.ParseFile(fset, p, src, parser.ImportsOnly)
		if err != nil {
			return nil, reject(CodeSource, "parse %s: %v", p, err)
		}
		dir := path.Dir(p)
		info := g[dir]
		if info == nil {
			info = &pkg{}
			g[dir] = info
		}
		for _, imp := range f.Imports {
			ip, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return nil, reject(CodeSource, "import in %s: %v", p, err)
			}
			switch {
			case ip == modulePath:
				info.imports = append(info.imports, moduleDir)
			case strings.HasPrefix(ip, modulePath+"/"):
				info.imports = append(info.imports, moduleDir+"/"+strings.TrimPrefix(ip, modulePath+"/"))
			}
		}
		sc := bufio.NewScanner(bytes.NewReader(src))
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "//go:embed ") {
				info.embeds = true
			}
		}
		if err := sc.Err(); err != nil {
			return nil, reject(CodeSource, "scan %s: %v", p, err)
		}
	}
	return g, nil
}

func (g graph) closure(roots []string) (map[string]bool, []string) {
	seen := map[string]bool{}
	var missing []string
	stack := append([]string(nil), roots...)
	for len(stack) > 0 {
		d := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[d] {
			continue
		}
		p, ok := g[d]
		if !ok {
			if contains(roots, d) {
				missing = append(missing, d)
			}
			continue
		}
		seen[d] = true
		stack = append(stack, p.imports...)
	}
	return seen, missing
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func hasSegment(p, seg string) bool {
	for _, s := range strings.Split(p, "/") {
		if s == seg {
			return true
		}
	}
	return false
}

func ignorable(p string) bool {
	switch {
	case strings.HasSuffix(p, "_test.go"), strings.HasSuffix(p, ".md"):
		return true
	case strings.HasPrefix(p, "docs/"), strings.HasPrefix(p, ".github/"):
		return true
	}
	return false
}

// classifier maps a changed path to the units it is a build input of.
type classifier struct {
	defs    []UnitDef
	global  []string
	graphs  []graph
	closure []map[Unit]map[string]bool // per graph
}

// newClassifier builds closures for the base graph (index 0) and the target
// graph (index 1). A root missing from the base means the unit did not exist
// there and is returned for the caller to rebuild; a root missing from the
// target is an error.
func newClassifier(defs []UnitDef, global []string, graphs []graph) (*classifier, []Unit, error) {
	c := &classifier{defs: defs, global: global, graphs: graphs}
	var absentInBase []Unit
	for gi, g := range graphs {
		m := map[Unit]map[string]bool{}
		for _, d := range defs {
			if len(d.GoRoots) == 0 {
				continue
			}
			cl, missing := g.closure(d.GoRoots)
			if len(missing) > 0 && gi == 0 {
				absentInBase = append(absentInBase, d.Unit)
				continue
			}
			if len(missing) > 0 {
				return nil, nil, reject(CodeSource, "unit %s root package missing: %s", d.Unit, strings.Join(missing, ", "))
			}
			m[d.Unit] = cl
		}
		c.closure = append(c.closure, m)
	}
	return c, absentInBase, nil
}

func pathMatches(p, prefix string) bool {
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(p, prefix)
	}
	return p == prefix
}

// classify returns the affected units, or known=false when the path is an
// input nobody has classified.
func (c *classifier) classify(p string) (units map[Unit]bool, known bool) {
	units = map[Unit]bool{}
	for _, gp := range c.global {
		if p == gp {
			for _, d := range c.defs {
				units[d.Unit] = true
			}
			return units, true
		}
	}
	matched := false
	for _, d := range c.defs {
		for _, pre := range d.Paths {
			if pathMatches(p, pre) {
				units[d.Unit], matched = true, true
			}
		}
	}
	// Markdown under the module may be embedded by a package, so it is only
	// ignorable when no enclosing package embeds files.
	if ignorable(p) && (!strings.HasPrefix(p, moduleDir+"/") || !strings.HasSuffix(p, ".md")) {
		return units, true
	}
	if strings.HasPrefix(p, moduleDir+"/") {
		dir := path.Dir(p)
		isGo := strings.HasSuffix(p, ".go")
		for dir != moduleDir && dir != "." {
			if c.isPackage(dir) {
				break
			}
			dir = path.Dir(dir)
		}
		if dir == moduleDir && !c.isPackage(dir) {
			return units, matched
		}
		switch {
		case isGo && path.Dir(p) == dir:
		case c.embeds(dir):
		case hasSegment(p, "testdata"), strings.HasSuffix(p, ".md"):
			return units, true
		default:
			return units, matched
		}
		for i := range c.graphs {
			for u, cl := range c.closure[i] {
				if cl[dir] {
					units[u] = true
				}
			}
		}
		return units, true
	}
	return units, matched
}

func (c *classifier) isPackage(dir string) bool {
	for _, g := range c.graphs {
		if _, ok := g[dir]; ok {
			return true
		}
	}
	return false
}

func (c *classifier) embeds(dir string) bool {
	for _, g := range c.graphs {
		if p, ok := g[dir]; ok && p.embeds {
			return true
		}
	}
	return false
}

func sortedUnits(m map[Unit]bool) []Unit {
	out := make([]Unit, 0, len(m))
	for u := range m {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
