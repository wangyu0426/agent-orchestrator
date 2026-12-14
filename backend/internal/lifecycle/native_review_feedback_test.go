package lifecycle

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type nativeFeedbackStore struct {
	*fakeStore
	runs []domain.ReviewRun
}

func (s nativeFeedbackStore) ListNativeReviewRunsForPR(context.Context, string) ([]domain.ReviewRun, error) {
	return s.runs, nil
}

func TestNativeReviewFeedbackDoesNotTriggerAnSCMResume(t *testing.T) {
	const prURL = "https://github.com/acme/example/pull/277"
	const head = "325af8d585ae8c00a1eebc57905c15d845367c2f"
	const runID = "native-review-run"
	store := nativeFeedbackStore{fakeStore: newFakeStore(), runs: []domain.ReviewRun{{
		ID: runID, PRURL: prURL, TargetSHA: head, GithubReviewExpectedActor: "ao-reviewer[bot]",
	}}}
	manager := New(store, &fakeMessenger{})
	marker := fmt.Sprintf("<!-- ao-review-run:%x payload:fingerprint -->", sha256.Sum256([]byte(runID)))
	reviews := []domain.PullRequestReview{
		{ID: "PRR_native", URL: prURL + "#pullrequestreview-27701", Author: "ao-reviewer", IsBot: true, TargetSHA: head, Body: "Findings\n" + marker},
		{ID: "PRR_external", URL: prURL + "#pullrequestreview-27702", Author: "ao-reviewer", TargetSHA: head, Body: "Human feedback\n" + marker},
	}
	comments := []ports.PRCommentObservation{
		{ID: "inline-native", ReviewID: "27701"},
		{ID: "inline-external", ReviewID: "27702"},
	}
	gotReviews, gotComments, err := manager.withoutNativeReviewFeedback(context.Background(), prURL, reviews, comments)
	require.NoError(t, err)
	require.Equal(t, reviews[1:], gotReviews)
	require.Equal(t, comments[1:], gotComments)

	// Provider read-back persisted the numeric ID. The provider can later
	// return the same review with an edited body and no marker.
	store.runs[0].GithubReviewID = "27701"
	reviews[0].Body = "Edited summary"
	gotReviews, gotComments, err = manager.withoutNativeReviewFeedback(context.Background(), prURL, reviews, comments)
	require.NoError(t, err)
	require.Equal(t, reviews[1:], gotReviews)
	require.Equal(t, comments[1:], gotComments)
}

func TestPendingStrictReviewKeepsIndependentFeedbackFromSameBot(t *testing.T) {
	store := nativeFeedbackStore{fakeStore: newFakeStore(), runs: []domain.ReviewRun{
		{StrictPlanDigest: "full", GithubReviewExpectedActor: "reviewer[bot]", GithubReviewComments: "[]", GithubReviewState: domain.GithubReviewStatePending},
		{GithubReviewID: "44", GithubReviewExpectedActor: "reviewer[bot]"},
	}}
	comments := []ports.PRCommentObservation{
		{Author: "reviewer[bot]", ReviewID: "42", AutoInjectReview: true},
		{Author: "reviewer", ReviewID: "43", AutoInjectReview: true},
		{Author: "reviewer[bot]", ReviewID: "44", AutoInjectReview: true},
	}
	_, got, err := New(store, &fakeMessenger{}).withoutNativeReviewFeedback(context.Background(), "pr", nil, comments)
	require.NoError(t, err)
	require.Equal(t, comments[:2], got)
}
