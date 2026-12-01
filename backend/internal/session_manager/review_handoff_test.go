package sessionmanager

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestReviewFeedbackUsesStableChatMessageIdentity(t *testing.T) {
	st := newFakeStore()
	st.sessions["worker"] = domain.SessionRecord{ID: "worker", Mode: domain.SessionModeChat,
		Activity: domain.Activity{State: domain.ActivityIdle}, AutoInjectReview: true}
	chat := &recordingLauncher{}
	m := New(Deps{Store: st, Chat: chat})
	ctx := context.Background()
	run := domain.ReviewRun{ID: "run", SessionID: "worker"}
	deny := errors.New("review target changed")

	state, err := m.DeliverReviewFeedback(ctx, run, "Fix the findings", func(context.Context, bool) error { return deny })
	require.ErrorIs(t, err, deny)
	require.Empty(t, state)
	require.Empty(t, chat.relayIDs)

	state, err = m.DeliverReviewFeedback(ctx, run, "Fix the findings", func(_ context.Context, terminal bool) error {
		require.False(t, terminal)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "delivered", state)
	require.Equal(t, []string{"native-review:run"}, chat.relayIDs)
	require.Equal(t, []string{"Fix the findings"}, chat.relayed)
}

func TestReviewFeedbackTerminalFencesOnlyAnAdmittedWrite(t *testing.T) {
	st := newFakeStore()
	rec := domain.SessionRecord{ID: "worker", Harness: "claude-code", Mode: domain.SessionModeTUI,
		Activity: domain.Activity{State: domain.ActivityBlocked}, AutoInjectReview: true,
		FirstSignalAt: time.Now(), Metadata: domain.SessionMetadata{RuntimeHandleID: "handle"}}
	st.sessions["worker"] = rec
	messenger := &fakeMessenger{}
	m := newSendTestManager(t, fakeAgent{}, messenger, st)
	ctx := context.Background()
	run := domain.ReviewRun{ID: "run", SessionID: "worker"}
	reservations := 0
	admit := func(_ context.Context, terminal bool) error {
		require.True(t, terminal)
		require.Empty(t, messenger.msgs)
		reservations++
		return nil
	}
	state, err := m.DeliverReviewFeedback(ctx, run, "Fix the findings", admit)
	require.NoError(t, err)
	require.Equal(t, "worker_paused", state)
	require.Zero(t, reservations)
	require.Empty(t, messenger.msgs)

	rec.Activity.State = domain.ActivityIdle
	st.sessions["worker"] = rec
	state, err = m.DeliverReviewFeedback(ctx, run, "Fix the findings", admit)
	require.NoError(t, err)
	require.Equal(t, "delivered", state)
	require.Equal(t, 1, reservations)
	require.Len(t, messenger.msgs, 1)
}
