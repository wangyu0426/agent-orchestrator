package domain

// These are the resolver's observation limits. Keep consumers that project
// resolver work (such as dependency graph Preview) on the same policy.
const (
	// MaxTrackerDependencyRootBodyBytes is GitHub's issue body limit; a root body
	// carrying a manifest must stay within it.
	MaxTrackerDependencyRootBodyBytes = 65536

	// MaxTrackerDependencyIssuesPerRoot bounds a root's sub-issue tree and
	// blocker closure observations.
	MaxTrackerDependencyIssuesPerRoot = 500
	// MaxTrackerDependencyIssuesPerProject bounds observations across all roots.
	MaxTrackerDependencyIssuesPerProject = 1000
	// MaxTrackerDependencyEdgesPerRoot bounds blocker edges observed for one root.
	MaxTrackerDependencyEdgesPerRoot = 5000
	// MaxTrackerDependencyEdgesPerProject bounds all parent and blocker edges
	// observed for one project.
	MaxTrackerDependencyEdgesPerProject = 10000
	// MaxTrackerDependencyDepth bounds the number of parent edges below a root.
	MaxTrackerDependencyDepth = 8
)
