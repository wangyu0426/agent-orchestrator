package httpd

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/daemonmeta"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
)

func mountExternalReviews(r chi.Router, deps APIDeps) {
	svc, ok := reviewsvc.ExternalReviewsOf(deps.Reviews).(controllers.ExternalReviewsManager)
	if !ok {
		svc = nil
	}
	ctrl := &controllers.ExternalReviewsController{Svc: svc}
	r.Route("/internal", func(ir chi.Router) {
		ir.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !localControlRequest(req) {
					envelope.WriteJSON(w, http.StatusForbidden, map[string]any{
						"status":  "forbidden",
						"service": daemonmeta.ServiceName,
					})
					return
				}
				next.ServeHTTP(w, req)
			})
		})
		ctrl.Register(ir)
	})
}
