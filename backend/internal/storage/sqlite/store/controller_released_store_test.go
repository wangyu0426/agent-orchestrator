package store_test

import (
	"context"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestSessionControllerReleaseNamesCurrentChatGeneration(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "released-chat")
	rec := sampleRecord("released-chat")
	rec.Mode = domain.SessionModeChat
	rec.Metadata.ControllerGeneration = "chat-generation-1"
	session, err := s.CreateSession(ctx, rec)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	if ok, err := s.SetSessionControllerReleased(ctx, session.ID, "chat-generation-old"); err != nil || ok {
		t.Fatalf("release of a noncurrent generation: ok=%v err=%v", ok, err)
	}
	if ok, err := s.SetSessionControllerReleased(ctx, session.ID, "chat-generation-1"); err != nil || !ok {
		t.Fatalf("release current chat generation: ok=%v err=%v", ok, err)
	}
	got, _, err := s.GetSession(ctx, session.ID)
	if err != nil || got.Metadata.ControllerReleasedGeneration != "chat-generation-1" {
		t.Fatalf("released generation = %q err=%v", got.Metadata.ControllerReleasedGeneration, err)
	}

	got.Metadata.ControllerReleasedGeneration = ""
	got.DisplayName = "preserve conversation"
	if err := s.UpdateSession(ctx, got); err != nil {
		t.Fatalf("update session: %v", err)
	}
	after, _, err := s.GetSession(ctx, session.ID)
	if err != nil || after.Metadata.ControllerReleasedGeneration != "chat-generation-1" {
		t.Fatalf("full-row update changed released generation to %q: %v", after.Metadata.ControllerReleasedGeneration, err)
	}

	after.Metadata.ControllerGeneration = "chat-generation-2"
	if err := s.UpdateSession(ctx, after); err != nil {
		t.Fatalf("replace current generation: %v", err)
	}
	if ok, err := s.SetSessionControllerReleased(ctx, session.ID, "chat-generation-1"); err != nil || ok {
		t.Fatalf("release of superseded generation: ok=%v err=%v", ok, err)
	}
}

func TestSessionRuntimeTreeReleaseNamesCurrentLaunch(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedProject(t, s, "released-runtime")
	rec := sampleRecord("released-runtime")
	rec.Metadata.RuntimeLaunchID = "launch-1"
	session, err := s.CreateSession(ctx, rec)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if ok, err := s.SetSessionRuntimeTreeReleased(ctx, session.ID, "launch-old"); err != nil || ok {
		t.Fatalf("release of noncurrent launch: ok=%v err=%v", ok, err)
	}
	if ok, err := s.SetSessionRuntimeTreeReleased(ctx, session.ID, "launch-1"); err != nil || !ok {
		t.Fatalf("release current launch: ok=%v err=%v", ok, err)
	}
	got, _, err := s.GetSession(ctx, session.ID)
	if err != nil || got.Metadata.RuntimeTreeReleasedLaunchID != "launch-1" {
		t.Fatalf("released launch = %q err=%v", got.Metadata.RuntimeTreeReleasedLaunchID, err)
	}
	got.Metadata.RuntimeTreeReleasedLaunchID = ""
	if err := s.UpdateSession(ctx, got); err != nil {
		t.Fatalf("update session: %v", err)
	}
	after, _, err := s.GetSession(ctx, session.ID)
	if err != nil || after.Metadata.RuntimeTreeReleasedLaunchID != "launch-1" {
		t.Fatalf("full-row update changed released launch to %q: %v", after.Metadata.RuntimeTreeReleasedLaunchID, err)
	}
	after.Metadata.RuntimeLaunchID = "launch-2"
	if err := s.UpdateSession(ctx, after); err != nil {
		t.Fatalf("replace current launch: %v", err)
	}
	if ok, err := s.SetSessionRuntimeTreeReleased(ctx, session.ID, "launch-1"); err != nil || ok {
		t.Fatalf("release of superseded launch: ok=%v err=%v", ok, err)
	}
}
