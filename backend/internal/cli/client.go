package cli

import (
	"bufio"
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
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/daemonmeta"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
)

// commandTimeout bounds a mutating daemon call. Calls do real work (tmux
// launch, hook install), so it is generous compared to the status probe
// timeout. A spawn or a restore runs the project's Setup and has no client
// timeout (postSetupJSON).
const commandTimeout = 2 * time.Minute

// maxDrainedBodyBytes bounds how much of an unused response body the CLI
// discards for keep-alive reuse without an unbounded read.
const maxDrainedBodyBytes = 4 << 10

// apiError is the subset of the daemon's JSON error envelope the CLI surfaces.
// RequestID is surfaced so a failed command can be correlated with daemon logs.
type apiError struct {
	Message   string `json:"message"`
	Detail    string `json:"error,omitempty"`
	Code      string `json:"code"`
	RequestID string `json:"requestId"`
}

type apiResponseError struct {
	StatusCode int
	ErrorBody  apiError
}

var errDaemonUnavailable = errors.New("the Orchestrator daemon is unavailable")

// errDaemonNotRunning distinguishes a missing/stale run file from transport
// failures so hooks can keep expected restart noise out of the agent's stderr.
var errDaemonNotRunning = errors.New("the Orchestrator daemon is not running")

// daemonUnavailableError keeps the established user-facing diagnostics while
// giving the few idempotent CLI operations that can safely retry a typed signal.
// Most commands continue returning this error immediately through doJSON.
type daemonUnavailableError struct {
	message string
	cause   error
}

func (e daemonUnavailableError) Error() string { return e.message }

func (e daemonUnavailableError) Unwrap() error { return e.cause }

func (e daemonUnavailableError) Is(target error) bool {
	return target == errDaemonUnavailable || errors.Is(e.cause, target)
}

// daemonResponseBody marks read failures for retry by idempotent calls. Keeping
// the marker at the reader boundary leaves JSON syntax and value errors intact.
type daemonResponseBody struct{ io.ReadCloser }

func (b daemonResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, daemonUnavailableError{message: err.Error(), cause: err}
	}
	return n, err
}

func (e apiResponseError) Error() string {
	if e.ErrorBody.Message == "" {
		return fmt.Sprintf("daemon returned HTTP %d", e.StatusCode)
	}
	return e.ErrorBody.String()
}

// String renders the envelope for the user: "<message> (<code>) [request <id>]",
// omitting whichever parts the daemon left empty.
func (e apiError) String() string {
	msg := e.Message
	if msg == "" {
		msg = e.Detail
	}
	if e.Code != "" {
		msg = fmt.Sprintf("%s (%s)", msg, e.Code)
	}
	if e.RequestID != "" {
		msg = fmt.Sprintf("%s [request %s]", msg, e.RequestID)
	}
	return msg
}

// daemonHTTPClient deliberately routes AO's fixed loopback address through
// the Codex-managed HTTP proxy only when the reviewer explicitly opts in.
// Go's ProxyFromEnvironment always bypasses loopback, so the normal shell
// proxy variables do not help sandboxed AO CLI calls. Refuse any proxy not
// itself bound to a loopback address: AO's unauthenticated local control API
// must not be forwarded to an arbitrary remote HTTP proxy.
func (c *commandContext) daemonHTTPClient() (http.Client, error) {
	client := *c.deps.HTTPClient
	if os.Getenv("AO_CLI_PROXY_LOOPBACK") != "1" {
		return client, nil
	}
	raw := strings.TrimSpace(os.Getenv("http_proxy"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("HTTP_PROXY"))
	}
	if raw == "" {
		return client, errors.New("AO_CLI_PROXY_LOOPBACK needs the sandbox's http_proxy or HTTP_PROXY")
	}
	proxyURL, err := url.Parse(raw)
	if err != nil || proxyURL.Scheme != "http" || proxyURL.User != nil || proxyURL.Hostname() == "" || proxyURL.Port() == "" {
		return client, errors.New("AO_CLI_PROXY_LOOPBACK requires an unauthenticated HTTP proxy URL bound to loopback")
	}
	host := proxyURL.Hostname()
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return client, errors.New("AO_CLI_PROXY_LOOPBACK refuses a non-loopback HTTP proxy")
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	transport, ok := base.(*http.Transport)
	if !ok {
		return client, errors.New("AO_CLI_PROXY_LOOPBACK cannot override a custom HTTP transport")
	}
	copied := transport.Clone()
	copied.Proxy = http.ProxyURL(proxyURL)
	client.Transport = copied
	return client, nil
}

// daemonMatchesRunFile confirms daemon ownership over loopback HTTP when the
// local process table cannot see the recorded host PID (e.g. a Codex Linux
// sandbox with a separate PID namespace). A successful TCP connection alone
// is insufficient: the health response must identify AO and the exact PID
// from the run-file. An unavailable/mismatched endpoint remains stale.
func (c *commandContext) daemonMatchesRunFile(ctx context.Context, info *runfile.Info, client *http.Client) bool {
	if info == nil || info.PID <= 0 || info.Port <= 0 || info.Port > 65535 {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet,
		fmt.Sprintf("http://%s:%d/healthz", config.LoopbackHost, info.Port), http.NoBody)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var body struct {
		Service string `json:"service"`
		PID     int    `json:"pid"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body); err != nil {
		return false
	}
	return body.Service == daemonmeta.ServiceName && body.PID == info.PID
}

// sameRunFileTarget reports whether two run-file reads still describe the
// same daemon instance. StartedAt distinguishes a restarted daemon even when
// the OS reuses its PID and the listener reuses its port.
func sameRunFileTarget(a, b *runfile.Info) bool {
	return a != nil && b != nil && a.PID == b.PID && a.Port == b.Port && a.StartedAt.Equal(b.StartedAt)
}

// getJSON sends GET /api/v1/<path> to the running daemon and decodes a 2xx
// response into out. A missing daemon or non-2xx API envelope is rendered the
// same way as mutating calls.
func (c *commandContext) getJSON(ctx context.Context, path string, out any) error {
	return c.doJSON(ctx, http.MethodGet, path, nil, out)
}

// postJSON sends body as JSON to POST /api/v1/<path> on the running daemon and
// decodes a 2xx response into out (out may be nil). A non-2xx response becomes
// an error built from the API error envelope. A missing run-file or a stale one
// (dead PID) yields a clear "not running" message rather than a
// connection-refused dump.
func (c *commandContext) postJSON(ctx context.Context, path string, body, out any) error {
	return c.doJSON(ctx, http.MethodPost, path, body, out)
}

// postSetupJSON is postJSON for a call that runs the project's Setup (a spawn,
// a restore) with no client timeout. The daemon bounds the call by the Setup
// steps' own time limits, and any client limit would be a ceiling under them:
// hanging up cancels the call and its Setup. Interrupting the command closes
// the connection, which cancels it on the daemon.
func (c *commandContext) postSetupJSON(ctx context.Context, path string, body, out any) error {
	return c.doJSONPathWithHeadersAndTimeout(ctx, http.MethodPost, "/api/v1/"+path, body, out, nil, 0, false)
}

// patchJSON sends body as JSON to PATCH /api/v1/<path> on the running daemon
// and decodes a 2xx response into out.
func (c *commandContext) patchJSON(ctx context.Context, path string, body, out any) error {
	return c.doJSON(ctx, http.MethodPatch, path, body, out)
}

// putJSON sends body as JSON to PUT /api/v1/<path> on the running daemon and
// decodes a 2xx response into out.
func (c *commandContext) putJSON(ctx context.Context, path string, body, out any) error {
	return c.doJSON(ctx, http.MethodPut, path, body, out)
}

// deleteJSON sends DELETE /api/v1/<path> to the running daemon and decodes a
// 2xx response into out.
func (c *commandContext) deleteJSON(ctx context.Context, path string, out any) error {
	return c.doJSON(ctx, http.MethodDelete, path, nil, out)
}

func (c *commandContext) doJSON(ctx context.Context, method, path string, body, out any) error {
	return c.doJSONPath(ctx, method, "/api/v1/"+path, body, out)
}

func (c *commandContext) postLoopbackJSON(ctx context.Context, path string, body any) error {
	return c.doJSONPath(ctx, http.MethodPost, path, body, nil)
}

func (c *commandContext) doJSONPath(ctx context.Context, method, path string, body, out any) error {
	return c.doJSONPathWithHeaders(ctx, method, path, body, out, nil)
}

func (c *commandContext) doJSONPathWithHeaders(
	ctx context.Context,
	method, path string,
	body, out any,
	headers map[string]string,
) error {
	return c.doJSONPathWithHeadersAndTimeout(ctx, method, path, body, out, headers, commandTimeout, false)
}

func (c *commandContext) doJSONPathWithHeadersAndTimeout(
	ctx context.Context,
	method, path string,
	body, out any,
	headers map[string]string,
	timeout time.Duration,
	directLoopback bool,
) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	info, err := runfile.Read(cfg.RunFilePath)
	if err != nil {
		return err
	}
	if info == nil {
		return daemonUnavailableError{message: "Orchestrator daemon is not running — start it with `ao start`", cause: errDaemonNotRunning}
	}
	client := *c.deps.HTTPClient
	if directLoopback {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		if client.Transport == nil {
			client.Transport = http.DefaultTransport
		}
		if transport, ok := client.Transport.(*http.Transport); ok {
			directTransport := transport.Clone()
			directTransport.Proxy = nil
			client.Transport = directTransport
			defer directTransport.CloseIdleConnections()
		}
	} else {
		client, err = c.daemonHTTPClient()
		if err != nil {
			return err
		}
	}
	// Verify the endpoint before sending an owner capability even if the PID
	// is alive, since a stale run-file may point to a reused PID and port.
	if (directLoopback || !c.deps.ProcessAlive(info.PID)) && !c.daemonMatchesRunFile(ctx, info, &client) {
		// A daemon may have atomically replaced running.json after this request
		// read the stale entry. Re-read once and accept a new target only when
		// its loopback health response identifies the AO service and exact PID.
		// Always probe the refreshed target: a live PID alone may have been
		// reused by an unrelated process.
		refreshed, readErr := runfile.Read(cfg.RunFilePath)
		if readErr != nil {
			return readErr
		}
		if !sameRunFileTarget(info, refreshed) && c.daemonMatchesRunFile(ctx, refreshed, &client) {
			info = refreshed
		} else {
			return daemonUnavailableError{message: fmt.Sprintf("Orchestrator daemon is not running (stale run-file at %s) — start it with `ao start`", cfg.RunFilePath), cause: errDaemonNotRunning}
		}
	}

	var reader io.Reader = http.NoBody
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(payload)
	}
	daemonURL := fmt.Sprintf("http://%s:%d%s", config.LoopbackHost, info.Port, path)
	req, err := http.NewRequestWithContext(ctx, method, daemonURL, reader) // #nosec G704 -- daemon host is fixed loopback; path is an internal API route.
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	if callerID := callerSession(); callerID != "" {
		req.Header.Set(caller.Header, callerID)
	}
	if sideID := os.Getenv("AO_SIDE_CONVERSATION_ID"); sideID != "" {
		req.Header.Set("X-AO-Side-Conversation", sideID)
	}

	// Use the same transport for the ownership probe and the daemon request.
	// The CLI's normal request timeout is longer than the health probe.
	client.Timeout = timeout
	resp, err := client.Do(req) // #nosec G704 -- request target is the fixed loopback daemon URL above.
	if err != nil {
		return daemonUnavailableError{message: fmt.Sprintf("call daemon: %v", err), cause: err}
	}
	resp.Body = daemonResponseBody{ReadCloser: resp.Body}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e apiError
		_ = json.NewDecoder(resp.Body).Decode(&e)
		return apiResponseError{StatusCode: resp.StatusCode, ErrorBody: e}
	}
	if out == nil {
		// Explicitly bodyless call (telemetry/activity hooks, fire-and-forget
		// posts). Drain only a bounded remainder so the connection can be
		// reused without an unbounded read.
		_, _ = io.CopyN(io.Discard, resp.Body, maxDrainedBodyBytes)
		return nil
	}
	// A 204 carries no body by contract; a zero-value out is the legitimate
	// result. Any other 2xx with a required decoded result must carry a
	// JSON document — an empty body is a broken contract, not success.
	if resp.StatusCode == http.StatusNoContent {
		_, _ = io.CopyN(io.Discard, resp.Body, maxDrainedBodyBytes)
		return nil
	}
	// Peek at the first non-whitespace byte before decoding: an empty body
	// surfaces as io.EOF, but a literal JSON null decodes successfully into
	// a zero value. Both are a broken contract for a required result, so
	// both are rejected here rather than silently succeeding.
	br := bufio.NewReader(resp.Body)
	for {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("decode response: missing required response body (HTTP %d %s %s): %w", resp.StatusCode, method, path, err)
			}
			return fmt.Errorf("decode response: %w", err)
		}
		if b == ' ' || b == '\t' || b == '\n' || b == '\r' {
			continue
		}
		if b == 'n' {
			if rest, err := br.Peek(3); err == nil && string(rest) == "ull" {
				return fmt.Errorf("decode response: missing required response body (HTTP %d %s %s): null response body", resp.StatusCode, method, path)
			}
		}
		if err := br.UnreadByte(); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		break
	}
	if err := json.NewDecoder(br).Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("decode response: missing required response body (HTTP %d %s %s): %w", resp.StatusCode, method, path, err)
		}
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// callerSession is the agent session running this command, so the daemon can
// file the action it takes under that agent's running turn. A shell the user
// opened in the session's terminal tab has none.
func callerSession() string {
	if os.Getenv(caller.ShellTerminalEnv) != "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
}
