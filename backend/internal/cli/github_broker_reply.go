package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
)

const maxGHReplyInputBytes = 64 << 10

type brokerReviewReplyRequestDTO struct {
	SessionID   string `json:"session_id"`
	Host        string `json:"host,omitempty"`
	Repository  string `json:"repository,omitempty"`
	PullRequest int    `json:"pull_request"`
	CommentID   int64  `json:"comment_id"`
	Body        string `json:"body"`
}

type brokerReviewReplyResponseDTO struct {
	ID          int64  `json:"id"`
	URL         string `json:"url"`
	InReplyToID int64  `json:"in_reply_to_id"`
	Repository  string `json:"repository"`
	PullRequest int    `json:"pull_request"`
	Author      string `json:"author"`
	Body        string `json:"body"`
	Existing    bool   `json:"existing,omitempty"`
}

type ghReviewReply struct {
	host        string
	repository  string
	pullRequest int
	commentID   int64
	body        string
	silent      bool
}

type ghAPIOption struct{ name, value string }

// ghAPIValueFlags maps the `gh api` flags that consume a value to their long
// names, so a flag value is never mistaken for the endpoint.
var ghAPIValueFlags = map[string]string{
	"-X": "--method", "--method": "--method",
	"-f": "--raw-field", "--raw-field": "--raw-field",
	"-F": "--field", "--field": "--field",
	"-H": "--header", "--header": "--header",
	"-q": "--jq", "--jq": "--jq",
	"-t": "--template", "--template": "--template",
	"-p": "--preview", "--preview": "--preview",
	"-R": "--repo", "--repo": "--repo",
	"--input": "--input", "--hostname": "--hostname", "--cache": "--cache",
}

func splitGHAPIArgs(args []string) (options []ghAPIOption, positionals []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}
		name, value, hasValue := arg, "", false
		if strings.HasPrefix(arg, "--") {
			name, value, hasValue = strings.Cut(arg, "=")
		} else if len(arg) > 2 && ghAPIValueFlags[arg[:2]] != "" {
			// Attached shorthand: -XPOST, -fbody=x, -f=body=x.
			name, value, hasValue = arg[:2], strings.TrimPrefix(arg[2:], "="), true
		}
		if long := ghAPIValueFlags[name]; long != "" {
			if !hasValue && i+1 < len(args) {
				i++
				value = args[i]
			}
			options = append(options, ghAPIOption{long, value})
			continue
		}
		options = append(options, ghAPIOption{name: arg})
	}
	return options, positionals
}

// matchGHReviewReplyPath matches repos/{owner}/{repo}/pulls/{number}/comments/{id}/replies,
// optionally behind the GHES api/v3 prefix.
func matchGHReviewReplyPath(path string) (owner, repo, number, comment string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(strings.Trim(path, "/"), "api/v3/"), "/")
	if len(parts) != 8 || parts[0] != "repos" || parts[3] != "pulls" || parts[5] != "comments" || parts[7] != "replies" {
		return "", "", "", "", false
	}
	return parts[1], parts[2], parts[4], parts[6], true
}

// parseGHReviewReplyArgs recognizes `gh api` POSTs to the inline review reply
// endpoint. ok means the broker owns the command: it is never forwarded to gh,
// even when err rejects it.
func parseGHReviewReplyArgs(args []string, stdin io.Reader) (reply ghReviewReply, ok bool, err error) {
	if len(args) < 2 || args[0] != "api" {
		return ghReviewReply{}, false, nil
	}
	options, positionals := splitGHAPIArgs(args[1:])
	var endpoint *url.URL
	var owner, repo, number, comment string
	for _, positional := range positionals {
		parsed, parseErr := url.Parse(positional)
		if parseErr != nil {
			continue
		}
		o, r, n, c, matched := matchGHReviewReplyPath(parsed.Path)
		if matched {
			endpoint, owner, repo, number, comment = parsed, o, r, n, c
			break
		}
	}
	if endpoint == nil {
		return ghReviewReply{}, false, nil
	}

	method, hasFields := "", false
	for _, option := range options {
		switch option.name {
		case "--method":
			method = strings.ToUpper(option.value)
		case "--field", "--raw-field", "--input":
			hasFields = true
		}
	}
	if (method == "" && !hasFields) || method == http.MethodGet {
		return ghReviewReply{}, false, nil
	}

	reject := func(format string, a ...any) (ghReviewReply, bool, error) {
		return ghReviewReply{}, true, fmt.Errorf("github-broker: review reply: "+format, a...)
	}
	if method != "" && method != http.MethodPost {
		return reject("only POST is supported, got %s", method)
	}
	if len(positionals) != 1 {
		return reject("expected exactly one endpoint argument")
	}
	if endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.User != nil {
		return reject("the endpoint must not contain a query, fragment or credentials")
	}

	bodies := 0
	for _, option := range options {
		switch option.name {
		case "--method":
		case "--silent":
			reply.silent = true
		case "--hostname":
			reply.host = strings.ToLower(strings.TrimSpace(option.value))
		case "--header":
			name, _, _ := strings.Cut(option.value, ":")
			if name = strings.ToLower(strings.TrimSpace(name)); name != "accept" && name != "x-github-api-version" {
				return reject("unsupported header %q", name)
			}
		case "--field", "--raw-field":
			key, value, found := strings.Cut(option.value, "=")
			if !found || key != "body" {
				return reject("the only supported field is body")
			}
			// Like gh, only -F/--field expands @file and @- values.
			if source, isFile := strings.CutPrefix(value, "@"); isFile && option.name == "--field" {
				data, readErr := readGHReplyInput(source, stdin)
				if readErr != nil {
					return reject("%w", readErr)
				}
				value = string(data)
			}
			reply.body = value
			bodies++
		case "--input":
			data, readErr := readGHReplyInput(option.value, stdin)
			if readErr != nil {
				return reject("%w", readErr)
			}
			var input struct {
				Body *string `json:"body"`
			}
			decoder := json.NewDecoder(strings.NewReader(string(data)))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&input) != nil || input.Body == nil || decoder.Decode(&struct{}{}) != io.EOF {
				return reject(`--input must be a single JSON object with only "body"`)
			}
			reply.body = *input.Body
			bodies++
		default:
			return reject("unsupported option %q; use -f body=..., -F body=@file, --input or --silent", option.name)
		}
	}
	if bodies != 1 || strings.TrimSpace(reply.body) == "" {
		return reject("exactly one non-empty body is required")
	}

	reply.pullRequest, err = strconv.Atoi(number)
	if err != nil || reply.pullRequest <= 0 {
		return reject("invalid pull request number %q", number)
	}
	reply.commentID, err = strconv.ParseInt(comment, 10, 64)
	if err != nil || reply.commentID <= 0 {
		return reject("invalid comment id %q", comment)
	}
	// The {owner}/{repo} placeholders leave repository empty; the caller then
	// resolves it from the git origin.
	if owner != "{owner}" || repo != "{repo}" {
		if owner == "" || repo == "" || strings.ContainsAny(owner+repo, "{}") {
			return reject("invalid repository in endpoint")
		}
		reply.repository = owner + "/" + repo
	}

	if endpoint.Scheme != "" || endpoint.Host != "" {
		brokerHost := strings.ToLower(strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerHost)))
		if brokerHost == "" {
			brokerHost = githubbroker.DefaultGitHubHost
		}
		apiHost := strings.ToLower(endpoint.Host)
		if endpoint.Scheme != "https" || (apiHost != brokerHost && apiHost != "api."+brokerHost) {
			return reject("endpoint host %q is not the brokered GitHub host", apiHost)
		}
	}
	return reply, true, nil
}

func readGHReplyInput(source string, stdin io.Reader) ([]byte, error) {
	reader := stdin
	if source != "-" {
		file, err := os.Open(source)
		if err != nil {
			return nil, fmt.Errorf("read input file: %w", err)
		}
		defer func() { _ = file.Close() }()
		reader = file
	}
	// JSON input may escape the body, so allow more than the body limit.
	data, err := io.ReadAll(io.LimitReader(reader, 6*maxGHReplyInputBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read input: %w", err)
	}
	if len(data) > 6*maxGHReplyInputBytes {
		return nil, errors.New("input is too large")
	}
	return data, nil
}

func (c *commandContext) runWorkerReviewReply(ctx context.Context, out io.Writer, reply ghReviewReply) error {
	sessionID := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
	brokerToken := strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerToken))
	if sessionID == "" || brokerToken == "" {
		return errors.New("github-broker: missing AO_SESSION_ID or AO_GITHUB_BROKER_TOKEN")
	}
	host := reply.host
	if host == "" {
		host = strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerHost))
	}
	repository := reply.repository
	if repository == "" {
		repository = detectGitOriginRepo(ctx, host)
	}
	var resp brokerReviewReplyResponseDTO
	err := c.doJSONPathWithHeaders(ctx, http.MethodPost, "/internal/github/broker/review-replies", brokerReviewReplyRequestDTO{
		SessionID:   sessionID,
		Host:        host,
		Repository:  repository,
		PullRequest: reply.pullRequest,
		CommentID:   reply.commentID,
		Body:        reply.body,
	}, &resp, map[string]string{"Authorization": "Bearer " + brokerToken})
	if err != nil {
		reason := err.Error()
		// Broker envelopes carry their reason in "error", not "message".
		var apiErr apiResponseError
		if errors.As(err, &apiErr) && apiErr.ErrorBody.Detail != "" {
			reason = fmt.Sprintf("HTTP %d: %s", apiErr.StatusCode, apiErr.ErrorBody.String())
		}
		return fmt.Errorf("github-broker: review reply: %s. Do not fall back to personal credentials", githubapp.Redact(reason))
	}
	if resp.ID <= 0 || strings.TrimSpace(resp.Author) == "" {
		return errors.New("github-broker: daemon returned an incomplete verified review reply")
	}
	if reply.silent {
		return nil
	}
	// Shaped like GitHub's review comment so `gh api` callers can read it.
	return json.NewEncoder(out).Encode(map[string]any{
		"id":             resp.ID,
		"html_url":       resp.URL,
		"in_reply_to_id": resp.InReplyToID,
		"body":           resp.Body,
		"user":           map[string]string{"login": resp.Author},
	})
}
