package httpd

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/daemonmeta"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
)

const (
	maxBrokerRequestBytes   = 8 << 10
	maxBrokerPRRequestBytes = 128 << 10
	// A 64 KiB reply body can grow sixfold when JSON-escaped.
	maxBrokerReplyRequestBytes = 512 << 10
)

type githubBrokerRequest struct {
	SessionID  string `json:"session_id"`
	Host       string `json:"host,omitempty"`
	Repository string `json:"repository,omitempty"`
}

type githubBrokerPRCreateRequest struct {
	SessionID  string `json:"session_id"`
	Host       string `json:"host,omitempty"`
	Repository string `json:"repository,omitempty"`
	Head       string `json:"head,omitempty"`
	Base       string `json:"base,omitempty"`
	Title      string `json:"title"`
	Body       string `json:"body,omitempty"`
	Draft      bool   `json:"draft,omitempty"`
}

type githubBrokerReviewReplyRequest struct {
	SessionID   string `json:"session_id"`
	Host        string `json:"host,omitempty"`
	Repository  string `json:"repository,omitempty"`
	PullRequest int    `json:"pull_request"`
	CommentID   int64  `json:"comment_id"`
	Body        string `json:"body"`
}

func mountGitHubBroker(r chi.Router, broker *githubbroker.Broker) {
	r.Post("/internal/github/broker/token", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		if !localControlRequest(req) {
			envelope.WriteJSON(w, http.StatusForbidden, map[string]any{
				"status": "forbidden", "service": daemonmeta.ServiceName,
			})
			return
		}
		if broker == nil {
			envelope.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": "github worker credential broker is disabled",
			})
			return
		}
		issueReq, ok := decodeBrokerRequest(w, req)
		if !ok {
			return
		}
		resp, err := broker.IssueToken(req.Context(), issueReq)
		if err != nil {
			writeBrokerError(w, err)
			return
		}
		envelope.WriteJSON(w, http.StatusOK, resp)
	})

	r.Post("/internal/github/broker/invalidate", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		if !localControlRequest(req) {
			envelope.WriteJSON(w, http.StatusForbidden, map[string]any{
				"status": "forbidden", "service": daemonmeta.ServiceName,
			})
			return
		}
		if broker == nil {
			envelope.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": "github worker credential broker is disabled",
			})
			return
		}
		issueReq, ok := decodeBrokerRequest(w, req)
		if !ok {
			return
		}
		if err := broker.InvalidateToken(req.Context(), issueReq); err != nil {
			writeBrokerError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	r.Post("/internal/github/broker/pull-requests", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		if !localControlRequest(req) {
			envelope.WriteJSON(w, http.StatusForbidden, map[string]any{
				"status": "forbidden", "service": daemonmeta.ServiceName,
			})
			return
		}
		if broker == nil {
			envelope.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": "github worker PR creation is disabled",
			})
			return
		}
		token, ok := parseBrokerBearerToken(req.Header.Get("Authorization"))
		if !ok {
			envelope.WriteJSON(w, http.StatusUnauthorized, map[string]any{
				"error":  "missing or invalid bearer token",
				"code":   "GITHUB_BROKER_UNAUTHORIZED",
				"reason": githubbroker.AuthRejectReasonMissingCredentials,
			})
			return
		}
		var body githubBrokerPRCreateRequest
		dec := json.NewDecoder(io.LimitReader(req.Body, maxBrokerPRRequestBytes))
		if err := dec.Decode(&body); err != nil {
			envelope.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid PR create request body"})
			return
		}
		resp, err := broker.CreatePullRequest(req.Context(), githubbroker.PullRequestCreateRequest{
			SessionID:   domain.SessionID(strings.TrimSpace(body.SessionID)),
			BrokerToken: token,
			Host:        strings.TrimSpace(body.Host),
			Repository:  strings.TrimSpace(body.Repository),
			Head:        strings.TrimSpace(body.Head),
			Base:        strings.TrimSpace(body.Base),
			Title:       body.Title,
			Body:        body.Body,
			Draft:       body.Draft,
		})
		if err != nil {
			writeBrokerError(w, err)
			return
		}
		envelope.WriteJSON(w, http.StatusOK, resp)
	})

	r.Post("/internal/github/broker/review-replies", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		if !localControlRequest(req) {
			envelope.WriteJSON(w, http.StatusForbidden, map[string]any{
				"status": "forbidden", "service": daemonmeta.ServiceName,
			})
			return
		}
		if broker == nil {
			envelope.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": "github worker review replies are disabled",
			})
			return
		}
		token, ok := parseBrokerBearerToken(req.Header.Get("Authorization"))
		if !ok {
			envelope.WriteJSON(w, http.StatusUnauthorized, map[string]any{
				"error":  "missing or invalid bearer token",
				"code":   "GITHUB_BROKER_UNAUTHORIZED",
				"reason": githubbroker.AuthRejectReasonMissingCredentials,
			})
			return
		}
		var body githubBrokerReviewReplyRequest
		dec := json.NewDecoder(io.LimitReader(req.Body, maxBrokerReplyRequestBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			envelope.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid review reply request body"})
			return
		}
		resp, err := broker.ReplyToReviewComment(req.Context(), githubbroker.ReviewReplyRequest{
			SessionID:   domain.SessionID(strings.TrimSpace(body.SessionID)),
			BrokerToken: token,
			Host:        strings.TrimSpace(body.Host),
			Repository:  strings.TrimSpace(body.Repository),
			PullRequest: body.PullRequest,
			CommentID:   body.CommentID,
			Body:        body.Body,
		})
		if err != nil {
			writeBrokerError(w, err)
			return
		}
		envelope.WriteJSON(w, http.StatusOK, resp)
	})
}

func decodeBrokerRequest(w http.ResponseWriter, req *http.Request) (githubbroker.IssueRequest, bool) {
	token, ok := parseBrokerBearerToken(req.Header.Get("Authorization"))
	if !ok {
		envelope.WriteJSON(w, http.StatusUnauthorized, map[string]any{
			"error":  "missing or invalid bearer token",
			"code":   "GITHUB_BROKER_UNAUTHORIZED",
			"reason": githubbroker.AuthRejectReasonMissingCredentials,
		})
		return githubbroker.IssueRequest{}, false
	}

	var body githubBrokerRequest
	dec := json.NewDecoder(io.LimitReader(req.Body, maxBrokerRequestBytes))
	if err := dec.Decode(&body); err != nil {
		envelope.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"error": "invalid json request body",
		})
		return githubbroker.IssueRequest{}, false
	}

	return githubbroker.IssueRequest{
		SessionID:   domain.SessionID(strings.TrimSpace(body.SessionID)),
		BrokerToken: token,
		Host:        strings.TrimSpace(body.Host),
		Repository:  strings.TrimSpace(body.Repository),
	}, true
}

func parseBrokerBearerToken(header string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(header), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func writeBrokerError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, githubbroker.ErrUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, githubbroker.ErrForbiddenRepo):
		status = http.StatusForbidden
	case errors.Is(err, githubbroker.ErrPermissionGrantRequired):
		status = http.StatusForbidden
	case errors.Is(err, githubbroker.ErrInvalidRequest):
		status = http.StatusBadRequest
	case errors.Is(err, githubbroker.ErrDisabled):
		status = http.StatusServiceUnavailable
	case errors.Is(err, githubbroker.ErrForbiddenBranch), errors.Is(err, githubbroker.ErrForbiddenReviewTarget):
		status = http.StatusForbidden
	case errors.Is(err, githubbroker.ErrActorMismatch), errors.Is(err, githubbroker.ErrPullRequestMismatch), errors.Is(err, githubbroker.ErrPullRequestConflict):
		status = http.StatusConflict
	}
	code := brokerErrorCode(err)
	payload := map[string]any{
		"error": githubapp.Redact(err.Error()),
		"code":  code,
	}
	var authErr *githubbroker.AuthRejectionError
	if errors.As(err, &authErr) && authErr.Reason != "" {
		payload["reason"] = authErr.Reason
	}
	var prErr *githubbroker.PRCreateError
	if errors.As(err, &prErr) {
		if prErr.Code != "" {
			payload["code"] = prErr.Code
		}
		if prErr.Stage != "" {
			payload["stage"] = prErr.Stage
		}
		if prErr.AuthorizedHead != "" {
			payload["authorized_head"] = prErr.AuthorizedHead
		}
		if prErr.RequestedHead != "" {
			payload["requested_head"] = prErr.RequestedHead
		}
	}
	envelope.WriteJSON(w, status, payload)
}

func brokerErrorCode(err error) string {
	switch {
	case errors.Is(err, githubbroker.ErrUnauthorized):
		return "GITHUB_BROKER_UNAUTHORIZED"
	case errors.Is(err, githubbroker.ErrForbiddenRepo):
		return "GITHUB_BROKER_REPOSITORY_FORBIDDEN"
	case errors.Is(err, githubbroker.ErrPermissionGrantRequired):
		return "GITHUB_BROKER_PERMISSION_GRANT_REQUIRED"
	case errors.Is(err, githubbroker.ErrForbiddenBranch):
		return "GITHUB_BROKER_BRANCH_FORBIDDEN"
	case errors.Is(err, githubbroker.ErrForbiddenReviewTarget):
		return "GITHUB_BROKER_REVIEW_TARGET_FORBIDDEN"
	case errors.Is(err, githubbroker.ErrReplyOutcomeUnknown):
		return "GITHUB_BROKER_REPLY_OUTCOME_UNKNOWN"
	case errors.Is(err, githubbroker.ErrActorMismatch):
		return "GITHUB_BROKER_ACTOR_MISMATCH"
	case errors.Is(err, githubbroker.ErrPullRequestMismatch):
		return "GITHUB_BROKER_PULL_REQUEST_MISMATCH"
	case errors.Is(err, githubbroker.ErrPullRequestConflict):
		return "GITHUB_BROKER_PULL_REQUEST_CONFLICT"
	case errors.Is(err, githubbroker.ErrInvalidRequest):
		return "GITHUB_BROKER_INVALID_REQUEST"
	case errors.Is(err, githubbroker.ErrDisabled):
		return "GITHUB_BROKER_DISABLED"
	default:
		return "GITHUB_BROKER_FAILED"
	}
}
