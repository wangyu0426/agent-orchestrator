package controllers

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/operatorintake"
)

const (
	maxOwnerScheduleBody = 4 << 10
	// Holds a maximum-length issue with every character escaped as a surrogate
	// pair (12 bytes each, about 800 KB). The gateway has the same cap.
	maxOwnerIssueBody = 1 << 20
)

// OperatorIntakeService holds the owner's two work-intake writes.
type OperatorIntakeService interface {
	Schedule(context.Context, operatorintake.ScheduleRequest) (domain.TrackerScheduledIntake, error)
	CreateIssue(context.Context, domain.ProjectID, operatorintake.CreateIssueRequest) (ports.CreatedTrackerIssue, error)
}

// OwnerIntakeController serves the owner's work-intake writes. The operator
// gateway is its only supported client.
type OwnerIntakeController struct {
	Svc   OperatorIntakeService
	Entry OwnerEntry
}

// Register mounts the owner work-intake routes on the supplied router.
func (c *OwnerIntakeController) Register(r chi.Router) {
	r.Method(http.MethodPost, OwnerRoutePrefix+"/scheduled-intakes", c.Entry.Route(c.schedule))
	r.Method(http.MethodPost, OwnerRoutePrefix+"/projects/{id}/issues", c.Entry.Route(c.createIssue))
}

func (c *OwnerIntakeController) schedule(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/owner/scheduled-intakes")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOwnerScheduleBody)
	var in operatorintake.ScheduleRequest
	if err := decodeSingleJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid, unknown-field, or oversized JSON body", nil)
		return
	}
	entry, err := c.Svc.Schedule(r.Context(), in)
	if err != nil {
		writeIntakeError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusCreated, entry)
}

func (c *OwnerIntakeController) createIssue(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/owner/projects/{id}/issues")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOwnerIssueBody)
	var in operatorintake.CreateIssueRequest
	if err := decodeSingleJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid, unknown-field, or oversized JSON body", nil)
		return
	}
	created, err := c.Svc.CreateIssue(r.Context(), projectID(r), in)
	if errors.Is(err, operatorintake.ErrIssueOutcomeUnknown) {
		envelope.WriteAPIError(w, r, http.StatusBadGateway, "bad_gateway", "ISSUE_CREATE_OUTCOME_UNKNOWN",
			"GitHub may have created the issue; check the repository before retrying", nil)
		return
	}
	if err != nil {
		writeIntakeError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusCreated, CreatedIssueResponse{Number: created.Number, URL: created.URL})
}

// writeIntakeError maps a service rejection to the API envelope. Other errors,
// including the scheduled intake service's own, pass through unchanged.
func writeIntakeError(w http.ResponseWriter, r *http.Request, err error) {
	var rejection *operatorintake.Rejection
	if errors.As(err, &rejection) {
		switch rejection.Kind {
		case operatorintake.RejectedNotFound:
			err = apierr.NotFound(rejection.Code, rejection.Message)
		case operatorintake.RejectedUnavailable:
			err = apierr.Unavailable(rejection.Code, rejection.Message)
		default:
			err = apierr.Invalid(rejection.Code, rejection.Message, nil)
		}
	}
	envelope.WriteError(w, r, err)
}
