package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
)

// operatorGatewayURLEnv points owner commands at another operator gateway.
const operatorGatewayURLEnv = "AO_OPERATOR_GATEWAY_URL"

const defaultOperatorGatewayURL = "http://127.0.0.1:3311"

// maxOwnerGatewayResponseBytes matches the gateway's own response cap.
const maxOwnerGatewayResponseBytes = 8 << 20

// ownerOutcomeUnknown tells the owner to look before repeating a write whose
// result was lost.
const ownerOutcomeUnknown = "the outcome is unknown, so read back `ao project dependency-graph <id>` (or `operation <id>`) before retrying"

// ownerGatewayJSON sends one owner write through the operator gateway's narrow
// route at /api/v1/<path>. The daemon's shared routes refuse these writes.
// The token comes only from the environment, never from a flag, and is never
// part of an error.
func (c *commandContext) ownerGatewayJSON(ctx context.Context, method, path string, body, out any) error {
	if callerSession() != "" {
		return usageError{errors.New("this command is owner-only; run it from a trusted local operator shell, not an agent session")}
	}
	token := strings.TrimSpace(os.Getenv(config.OperatorTokenEnv))
	if token == "" {
		return usageError{fmt.Errorf("set %s to the operator gateway token to run this owner command", config.OperatorTokenEnv)}
	}
	if len(token) > 4096 || strings.ContainsFunc(token, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return usageError{fmt.Errorf("%s must be printable ASCII without whitespace", config.OperatorTokenEnv)}
	}
	base, err := operatorGatewayBase()
	if err != nil {
		return usageError{err}
	}

	var reader io.Reader = http.NoBody
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+"/api/v1/"+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)

	client := *c.deps.HTTPClient
	client.Timeout = commandTimeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req) // #nosec G704 -- the target is loopback or an operator-configured HTTPS gateway.
	if err != nil {
		var dial *net.OpError
		if errors.As(err, &dial) && dial.Op == "dial" {
			return fmt.Errorf("cannot reach the operator gateway at %s; nothing was sent: %w", base, err)
		}
		return fmt.Errorf("call operator gateway: %w; %s", err, ownerOutcomeUnknown)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxOwnerGatewayResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read operator gateway response: %w; %s", err, ownerOutcomeUnknown)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ownerGatewayError(resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode operator gateway response: %w; %s", err, ownerOutcomeUnknown)
	}
	return nil
}

// ownerGatewayError passes a daemon error envelope through and explains the
// gateway's own short refusals.
func ownerGatewayError(status int, data []byte) error {
	var e apiError
	_ = json.Unmarshal(data, &e)
	if e.Code != "" {
		return apiResponseError{StatusCode: status, ErrorBody: e}
	}
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("the operator gateway refused the token in %s (HTTP 401)", config.OperatorTokenEnv)
	case http.StatusForbidden:
		return errors.New("the operator gateway has this owner route disabled or has no token configured (HTTP 403); see operator-gateway/README.md")
	case http.StatusNotImplemented:
		return errors.New("the operator gateway does not serve this owner route (HTTP 501); upgrade it to 1.5.0 or later")
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		return fmt.Errorf("the operator gateway got no complete answer from the daemon (HTTP %d); %s", status, ownerOutcomeUnknown)
	default:
		return fmt.Errorf("the operator gateway refused the request (HTTP %d)", status)
	}
}

// operatorGatewayBase allows plain HTTP only to loopback, so the token never
// crosses a network unencrypted.
func operatorGatewayBase() (string, error) {
	raw := strings.TrimSpace(os.Getenv(operatorGatewayURLEnv))
	if raw == "" {
		return defaultOperatorGatewayURL, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", fmt.Errorf("%s must be an origin such as https://host:8443", operatorGatewayURLEnv)
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
		return "", fmt.Errorf("%s must use https unless it is a loopback address", operatorGatewayURLEnv)
	}
	return u.Scheme + "://" + u.Host, nil
}
