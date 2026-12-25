package controllers

import (
	"net/http"

	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
)

// OwnerRoutePrefix is where owner routes live under /api/v1. The LAN listener
// does not serve it.
const OwnerRoutePrefix = "/owner"

// RouteSurface names who a route is for.
type RouteSurface string

const (
	// RouteSurfaceOwner routes require the operator token on every request.
	RouteSurfaceOwner RouteSurface = "owner"
	// RouteSurfaceAgent routes belong to the agent work surface and change neither
	// AO configuration nor GitHub.
	RouteSurfaceAgent RouteSurface = "agent"
	// RouteSurfaceRetired routes refuse every request and name their owner route.
	RouteSurfaceRetired RouteSurface = "retired"
)

// SurfaceRoute is a handler that carries its declared surface, so a walk of the
// router can read it. Declare owner routes with OwnerEntry.Route, which also
// enforces the operator token.
type SurfaceRoute struct {
	surface RouteSurface
	next    http.HandlerFunc
}

// Surface returns the declared surface.
func (s SurfaceRoute) Surface() RouteSurface { return s.surface }

// ServeHTTP implements http.Handler.
func (s SurfaceRoute) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.next(w, r) }

// agentRoute declares a route that agents may call.
func agentRoute(next http.HandlerFunc) SurfaceRoute {
	return SurfaceRoute{surface: RouteSurfaceAgent, next: next}
}

// retiredRoute declares a shared route whose write moved to the owner surface.
// It reads nothing from the request and refuses every caller.
func retiredRoute(ownerRoute string) SurfaceRoute {
	return SurfaceRoute{surface: RouteSurfaceRetired, next: func(w http.ResponseWriter, r *http.Request) {
		envelope.WriteError(w, r, apierr.Forbidden("OWNER_ROUTE_REQUIRED",
			"this write is owner-only; the owner runs it through the operator gateway, which calls "+ownerRoute))
	}}
}

// OwnerEntry admits owner requests. The operator token is the only thing that
// authorizes: X-AO-Caller-Session is self-declared, so sending, omitting or
// forging it changes nothing here.
type OwnerEntry struct {
	// Credential returns the SHA-256 of the operator token. It is called per
	// request, so rotation and revocation apply at once. Nil, an error or a zero
	// digest means unconfigured, which refuses every request.
	Credential func() ([32]byte, error)
}

// Route declares an owner route and enforces the operator token on it.
func (e OwnerEntry) Route(next http.HandlerFunc) SurfaceRoute {
	return SurfaceRoute{surface: RouteSurfaceOwner, next: func(w http.ResponseWriter, r *http.Request) {
		if e.authorize(w, r) {
			next(w, r)
		}
	}}
}

func (e OwnerEntry) authorize(w http.ResponseWriter, r *http.Request) bool {
	if requestscope.IsLAN(r.Context()) {
		envelope.WriteError(w, r, apierr.Forbidden("LOOPBACK_ONLY", "owner routes are loopback-only"))
		return false
	}
	var digest [32]byte
	var err error
	if e.Credential != nil {
		digest, err = e.Credential()
	}
	if err != nil || digest == ([32]byte{}) {
		envelope.WriteError(w, r, apierr.Forbidden("OWNER_CREDENTIAL_UNCONFIGURED",
			"owner routes are refused until the operator gateway token is configured for the daemon"))
		return false
	}
	if !bearerMatchesDigest(r, digest) {
		envelope.WriteError(w, r, apierr.Forbidden("OWNER_CREDENTIAL_REQUIRED", "owner routes require the operator gateway token"))
		return false
	}
	return true
}
