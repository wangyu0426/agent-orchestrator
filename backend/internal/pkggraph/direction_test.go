package pkggraph

import (
	"slices"
	"strings"
	"testing"
)

var (
	coreAreas    = []string{"session_manager", "lifecycle", "observe"}
	featureAreas = append([]string{"service", "httpd", "cli", "daemon", "storage", "adapters"}, coreAreas...)
)

// directionRules says which areas must not import which.
var directionRules = []struct {
	from, to []string
}{
	{from: []string{"service"}, to: []string{"httpd"}},
	{from: coreAreas, to: []string{"service", "cli"}},
	{from: []string{"storage", "adapters"}, to: append([]string{"service", "httpd"}, coreAreas...)},
	{from: []string{"terminal"}, to: []string{"httpd"}},
	{from: []string{"domain", "ports"}, to: featureAreas},
}

// directionExceptions are the violations that existed when the rules were
// added, as "importer -> imported". The list only shrinks: fix the import
// rather than adding a line, and delete the line in the change that fixes one.
var directionExceptions = []string{
	"internal/adapters/scm/multi -> internal/observe/scm",
	"internal/lifecycle -> internal/service/githubreview",
	"internal/observe/usage -> internal/service/usage",
	"internal/service/agent -> internal/httpd/apierr",
	"internal/service/agentauth -> internal/httpd/apierr",
	"internal/service/automation -> internal/httpd/apierr",
	"internal/service/browser -> internal/httpd/apierr",
	"internal/service/computeruse -> internal/httpd/apierr",
	"internal/service/cue -> internal/httpd/apierr",
	"internal/service/dependencygraph -> internal/httpd/apierr",
	"internal/service/devimport -> internal/httpd/apierr",
	"internal/service/fsbrowser -> internal/httpd/apierr",
	"internal/service/githubpat -> internal/httpd/apierr",
	"internal/service/importer -> internal/httpd/apierr",
	"internal/service/linkpreview -> internal/httpd/apierr",
	"internal/service/notification -> internal/httpd/apierr",
	"internal/service/orderbook -> internal/httpd/apierr",
	"internal/service/project -> internal/httpd/apierr",
	"internal/service/report -> internal/httpd/apierr",
	"internal/service/roadmap -> internal/httpd/apierr",
	"internal/service/scheduledintake -> internal/httpd/apierr",
	"internal/service/session -> internal/httpd/apierr",
	"internal/service/sessionimport -> internal/httpd/apierr",
	"internal/service/sessionsearch -> internal/httpd/apierr",
	"internal/service/settings -> internal/httpd/apierr",
	"internal/service/shellterm -> internal/httpd/apierr",
	"internal/service/systemcheck -> internal/httpd/apierr",
	"internal/service/usage -> internal/httpd/apierr",
	"internal/session_manager -> internal/service/githubbroker",
	"internal/session_manager -> internal/service/sessionfork",
	"internal/session_manager -> internal/service/sessionimport",
	"internal/storage/sqlite/store -> internal/service/shellterm",
}

func TestDependencyDirection(t *testing.T) {
	found := directionViolations(mustLoad(t))
	for _, v := range found {
		if !slices.Contains(directionExceptions, v) {
			t.Errorf("forbidden import: %s\nMove the shared code to a package both may import (see docs/backend-code-structure.md).", v)
		}
	}
	for _, v := range directionExceptions {
		if !slices.Contains(found, v) {
			t.Errorf("%q is no longer a violation: delete it from directionExceptions", v)
		}
	}
}

// directionViolations lists the forbidden non-test imports on any platform.
// Lab code is not production code: it may import anything, but no production
// package may import it.
func directionViolations(g *graph) []string {
	var found []string
	for name, p := range g.pkgs {
		if strings.HasPrefix(name, "internal/lab/") {
			continue
		}
		for imp := range p.imports {
			if strings.HasPrefix(imp, "internal/lab/") {
				found = append(found, name+" -> "+imp)
				continue
			}
			for _, rule := range directionRules {
				if slices.Contains(rule.from, area(name)) && slices.Contains(rule.to, area(imp)) {
					found = append(found, name+" -> "+imp)
					break
				}
			}
		}
	}
	slices.Sort(found)
	return found
}

func TestDirectionRulesCatchReverseImports(t *testing.T) {
	g := &graph{pkgs: map[string]*pkg{}}
	add := func(from, to string) {
		g.pkgs[from] = &pkg{imports: map[string]bool{to: true}}
	}
	add("internal/service/a", "internal/httpd/controllers")
	add("internal/lifecycle", "internal/service/a")
	add("internal/storage/sqlite", "internal/session_manager")
	add("internal/adapters/x", "internal/service/a")
	add("internal/domain", "internal/adapters/x")
	add("internal/ports", "internal/observe/scm")
	add("internal/httpd", "internal/service/a")
	add("internal/lab/y", "internal/service/a")
	add("internal/lab/z", "internal/lab/y")
	add("internal/daemon", "internal/lab/y")
	add(".", "internal/lab/z")
	add("internal/terminal", "internal/httpd")
	add("internal/storage/other", "internal/httpd/apierr")
	add("internal/adapters/y", "internal/httpd/controllers")
	add("internal/observe/x", "internal/cli")

	want := []string{
		". -> internal/lab/z",
		"internal/adapters/x -> internal/service/a",
		"internal/adapters/y -> internal/httpd/controllers",
		"internal/daemon -> internal/lab/y",
		"internal/domain -> internal/adapters/x",
		"internal/lifecycle -> internal/service/a",
		"internal/observe/x -> internal/cli",
		"internal/ports -> internal/observe/scm",
		"internal/service/a -> internal/httpd/controllers",
		"internal/storage/other -> internal/httpd/apierr",
		"internal/storage/sqlite -> internal/session_manager",
		"internal/terminal -> internal/httpd",
	}
	if got := directionViolations(g); !slices.Equal(got, want) {
		t.Fatalf("violations = %q, want %q", got, want)
	}
}
