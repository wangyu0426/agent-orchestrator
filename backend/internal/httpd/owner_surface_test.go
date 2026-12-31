package httpd_test

import (
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
)

// Every non-GET dependency graph route and every route under /api/v1/owner
// declares its surface at registration. A new one fails here until it declares a
// surface and a reviewer adds it to the table below.
func TestDependencyGraphWriteRoutesDeclareTheirSurface(t *testing.T) {
	const (
		owner = "/api/v1" + controllers.OwnerRoutePrefix + "/"
		graph = "projects/{id}/dependency-graph"
	)
	want := map[string]controllers.RouteSurface{
		"POST " + owner + graph + "/roots/{root}/register":            controllers.RouteSurfaceOwner,
		"DELETE " + owner + graph + "/roots/{root}":                   controllers.RouteSurfaceOwner,
		"POST " + owner + graph + "/manifest-approval":                controllers.RouteSurfaceOwner,
		"POST " + owner + graph + "/apply":                            controllers.RouteSurfaceOwner,
		"POST " + owner + graph + "/operations/{operationID}/recover": controllers.RouteSurfaceOwner,
		"POST " + owner + "scheduled-intakes":                         controllers.RouteSurfaceOwner,
		"POST " + owner + "projects/{id}/issues":                      controllers.RouteSurfaceOwner,
		"POST " + owner + "projects/{id}/auto-merge":                  controllers.RouteSurfaceOwner,
		"POST " + owner + "projects/{id}/auto-merge/config":           controllers.RouteSurfaceOwner,
		"POST /api/v1/" + graph + "/preview":                          controllers.RouteSurfaceAgent,
		"POST /api/v1/" + graph + "/manifest-approval/preview":        controllers.RouteSurfaceAgent,
		"POST /api/v1/" + graph + "/roots/{root}/register":            controllers.RouteSurfaceRetired,
		"DELETE /api/v1/" + graph + "/roots/{root}":                   controllers.RouteSurfaceRetired,
		"POST /api/v1/" + graph + "/manifest-approval":                controllers.RouteSurfaceRetired,
		"POST /api/v1/" + graph + "/apply":                            controllers.RouteSurfaceRetired,
		"POST /api/v1/" + graph + "/operations/{operationID}/recover": controllers.RouteSurfaceRetired,
	}

	router := httpd.NewRouterWithControl(config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, httpd.APIDeps{}, httpd.ControlDeps{})
	got := map[string]controllers.RouteSurface{}
	err := chi.Walk(router, func(method, route string, handler http.Handler, _ ...func(http.Handler) http.Handler) error {
		underOwner := strings.HasPrefix(route, owner)
		if !underOwner && (method == http.MethodGet || !strings.Contains(route, "dependency-graph")) {
			return nil
		}
		declared, ok := handler.(interface {
			Surface() controllers.RouteSurface
		})
		if !ok {
			t.Errorf("%s %s declares no surface; register it with OwnerEntry.Route or agentRoute", method, route)
			return nil
		}
		if underOwner != (declared.Surface() == controllers.RouteSurfaceOwner) {
			t.Errorf("%s %s is declared %q; owner routes and only owner routes live under %s", method, route, declared.Surface(), owner)
		}
		got[method+" "+route] = declared.Surface()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("declared surfaces = %v\nwant %v", got, want)
	}
}
