package dependencyresolver

import "testing"

// TestRequestCostAtLargerSyntheticScale prints cold and steady cycle cost for
// growing completed history (before/after numbers in the PR) and asserts the
// steady cost (root retirement off, so history is fully observed) is
// independent of history and makes no native topology request.
func TestRequestCostAtLargerSyntheticScale(t *testing.T) {
	steadyRequests := 0
	for _, done := range []int{45, 400, 1600} {
		h := newSimHarness(t, done, Config{RootRetireAfter: -1})
		cycles := h.runCycles(t, 14)
		steady := cycles[len(cycles)-1]
		t.Logf("scale done=%d cold=%d/%s steady=%d/%s byKind=%v", done, cycles[0].requests, cycles[0].duration, steady.requests, steady.duration, h.tracker.byKind)
		for _, kind := range []string{"sub_issues", "parent", "blocked_by"} {
			if n := h.tracker.byKind[kind]; n != 0 {
				t.Fatalf("done=%d: %d native %q requests", done, n, kind)
			}
		}
		if steadyRequests == 0 {
			steadyRequests = steady.requests
		} else if steady.requests != steadyRequests {
			t.Fatalf("done=%d steady requests = %d, want history-independent %d", done, steady.requests, steadyRequests)
		}
	}
}
