package pkggraph

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite docs/package-inventory.md")

const inventoryHeader = `# Backend package inventory

Generated from the Go import graph for linux, darwin and windows. Do not edit:
run ` + "`npm run inventory`" + ` and commit the result.

Status:

- **live**: the daemon or the ` + "`ao`" + ` CLI depends on it on at least one platform.
- **dormant**: labelled ` + "`//ao:lifecycle dormant`" + `. It stays in place but nothing activates it.
- **lab**: under ` + "`internal/lab/`" + `. Frozen; production code must not depend on it.
- **unreached**: none of the above. Developer tools, test support and code that
  neither shipped binary depends on.

"Depends on" lists the areas a package's non-test code imports: the first path
element under ` + "`internal/`" + `, or ` + "`pkg`" + `.

| Package | Status | Depends on |
| --- | --- | --- |
`

func TestPackageInventoryIsCurrent(t *testing.T) {
	g := mustLoad(t)
	want, err := renderInventory(g)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("..", "..", "..", "docs", "package-inventory.md")
	if *update {
		if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Windows checkouts may convert line endings.
	if strings.ReplaceAll(string(got), "\r\n", "\n") != want {
		t.Fatal("docs/package-inventory.md is stale: run `npm run inventory` and commit the result")
	}
}

func renderInventory(g *graph) (string, error) {
	var out strings.Builder
	out.WriteString(inventoryHeader)
	names := make([]string, 0, len(g.pkgs))
	for name := range g.pkgs {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		status, err := status(g, name)
		if err != nil {
			return "", err
		}
		var areas []string
		for imp := range g.pkgs[name].imports {
			areas = append(areas, area(imp))
		}
		slices.Sort(areas)
		deps := strings.Join(slices.Compact(areas), ", ")
		if deps == "" {
			deps = "-"
		}
		out.WriteString("| `" + name + "` | " + status + " | " + deps + " |\n")
	}
	return out.String(), nil
}

func status(g *graph, name string) (string, error) {
	if strings.HasPrefix(name, "internal/lab/") {
		return "lab", nil
	}
	files, wholePackage, err := dormantFiles(g.pkgs[name])
	if err != nil {
		return "", err
	}
	if wholePackage {
		return "dormant", nil
	}
	status := "unreached"
	if g.shipped[name] {
		status = "live"
	}
	if len(files) > 0 {
		status += " (dormant files: " + strings.Join(files, ", ") + ")"
	}
	return status, nil
}

func area(name string) string {
	name = strings.TrimPrefix(name, "internal/")
	first, _, _ := strings.Cut(name, "/")
	return first
}
