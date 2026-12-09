package dependencyresolver

import (
	"sort"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
)

// buildTestManifestBody renders a root issue body (with surrounding prose) whose
// ao-dag manifest lists every transitive child of root and each member's
// prerequisites. Prerequisites that are not members become declared externals.
// Tests model topology in plain maps; the fakes publish it only through this
// body, exactly as GitHub would serve it.
func buildTestManifestBody(root int, children map[int][]int, blockers func(int) []int) string {
	members := map[int]bool{}
	queue := append([]int(nil), children[root]...)
	for len(queue) > 0 {
		issue := queue[0]
		queue = queue[1:]
		if members[issue] {
			continue
		}
		members[issue] = true
		queue = append(queue, children[issue]...)
	}
	manifest := dagmanifest.Manifest{Nodes: map[int][]int{}}
	externals := map[int]bool{}
	for issue := range members {
		deps := append([]int(nil), blockers(issue)...)
		sort.Ints(deps)
		manifest.Nodes[issue] = deps
		for _, dep := range deps {
			if !members[dep] && dep != root {
				externals[dep] = true
			}
		}
	}
	for issue := range externals {
		manifest.External = append(manifest.External, issue)
	}
	sort.Ints(manifest.External)
	body, err := dagmanifest.Embed("# Pipeline root\n\nHuman prose that is never scheduling metadata.\n\nDepends on #999\n", manifest)
	if err != nil {
		panic(err)
	}
	return body
}
