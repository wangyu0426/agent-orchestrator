package controllers

import (
	"context"
	"net/http"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
)

// OrderBookService is the read-only use case behind
// GET /projects/{id}/order-book.
type OrderBookService interface {
	Get(context.Context, domain.ProjectID) (domain.OrderBook, error)
}

func (c *ProjectsController) orderBook(w http.ResponseWriter, r *http.Request) {
	if c.OrderBook == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/projects/{id}/order-book")
		return
	}
	book, err := c.OrderBook.Get(r.Context(), projectID(r))
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, book)
}
