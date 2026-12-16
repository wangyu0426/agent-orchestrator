package domain

import "testing"

// Review and CI are independent signals: an approved review never makes a PR
// merge-ready without exact-head passing CI, and passing CI never overrides a
// blocking review.
func TestMergeReadinessKeepsReviewAndCIIndependent(t *testing.T) {
	base := MergeReadiness{CI: CIPassing, Review: ReviewApproved, Mergeability: MergeMergeable}
	cases := []struct {
		name   string
		mutate func(*MergeReadiness)
		want   bool
	}{
		{"approved review and passing CI", func(*MergeReadiness) {}, true},
		{"approved review with pending CI", func(r *MergeReadiness) { r.CI = CIPending }, false},
		{"approved review with failing CI", func(r *MergeReadiness) { r.CI = CIFailing }, false},
		{"approved review with missing CI", func(r *MergeReadiness) { r.CI = "" }, false},
		{"approved review with unknown CI", func(r *MergeReadiness) { r.CI = CIUnknown }, false},
		{"passing CI with blocking review", func(r *MergeReadiness) { r.Review = ReviewChangesRequest }, false},
		{"passing CI with unmergeable provider state", func(r *MergeReadiness) { r.Mergeability = "" }, false},
	}
	for _, tc := range cases {
		r := base
		tc.mutate(&r)
		if got := r.ReadyToMerge(); got != tc.want {
			t.Errorf("%s: ReadyToMerge() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
