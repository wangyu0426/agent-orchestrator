package review

import (
	"context"
	"sync"
)

type externalPublicationReconciler interface {
	ReconcilePublications(ctx context.Context) error
}

type externalRunningRunReconciler interface {
	ReconcileRunningRuns(ctx context.Context) error
}

var externalReviewsRegistry sync.Map

// AttachExternalReviews binds an external PR review service instance to a
// review Service so the loopback HTTP router and background recovery sweeps
// can reuse the same daemon lifecycle wiring.
func AttachExternalReviews(s *Service, ext any) {
	if s == nil || ext == nil {
		return
	}
	externalReviewsRegistry.Store(s, ext)
}

// ExternalReviewsOf returns the external PR review service bound to m, if any.
func ExternalReviewsOf(m Manager) any {
	s, ok := m.(*Service)
	if !ok || s == nil {
		return nil
	}
	v, _ := externalReviewsRegistry.Load(s)
	return v
}

// ReconcileExternalPublications replays pending/degraded external PR review
// publications bound to s without rerunning any reviewer LLM.
func ReconcileExternalPublications(ctx context.Context, s *Service) error {
	if s == nil {
		return nil
	}
	v, ok := externalReviewsRegistry.Load(s)
	if !ok {
		return nil
	}
	rec, ok := v.(externalPublicationReconciler)
	if !ok {
		return nil
	}
	return rec.ReconcilePublications(ctx)
}

// ReconcileExternalRunningRuns marks orphaned external PR review runs
// (interrupted launches or dead reviewer handles) as failed without spawning a
// native Worker session or silently launching a replacement reviewer.
func ReconcileExternalRunningRuns(ctx context.Context, s *Service) error {
	if s == nil {
		return nil
	}
	v, ok := externalReviewsRegistry.Load(s)
	if !ok {
		return nil
	}
	rec, ok := v.(externalRunningRunReconciler)
	if !ok {
		return nil
	}
	return rec.ReconcileRunningRuns(ctx)
}
