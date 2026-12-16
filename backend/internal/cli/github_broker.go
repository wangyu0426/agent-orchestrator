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
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/process"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
)

type brokerTokenRequestDTO struct {
	SessionID  string `json:"session_id"`
	Host       string `json:"host,omitempty"`
	Repository string `json:"repository,omitempty"`
}

type brokerTokenResponseDTO struct {
	Token      string    `json:"token"`
	ExpiresAt  time.Time `json:"expires_at"`
	Username   string    `json:"username"`
	Host       string    `json:"host"`
	Repository string    `json:"repository"`
}

type brokerPRCreateRequestDTO struct {
	SessionID  string `json:"session_id"`
	Host       string `json:"host,omitempty"`
	Repository string `json:"repository,omitempty"`
	Head       string `json:"head,omitempty"`
	Base       string `json:"base,omitempty"`
	Title      string `json:"title"`
	Body       string `json:"body,omitempty"`
	Draft      bool   `json:"draft,omitempty"`
}

type brokerPRCreateResponseDTO struct {
	URL        string `json:"url"`
	Number     int    `json:"number"`
	Repository string `json:"repository"`
	Head       string `json:"head"`
	Base       string `json:"base"`
	Author     string `json:"author"`
	Existing   bool   `json:"existing,omitempty"`
}

type ghPRCreateFlags struct {
	repository string
	head       string
	base       string
	title      string
	body       string
	draft      bool
}

func newGitHubBrokerCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "github-broker",
		Short:  "Internal GitHub App credential broker helpers for workers",
		Hidden: true,
	}
	cmd.AddCommand(newGitHubBrokerGitCredentialCommand(ctx))
	cmd.AddCommand(newGitHubBrokerGHCommand(ctx))
	cmd.AddCommand(newGitHubBrokerSSHGuardCommand())
	return cmd
}

func newGitHubBrokerSSHGuardCommand() *cobra.Command {
	return &cobra.Command{
		Use:                "ssh-guard [args...]",
		Short:              "Block Git SSH transport to the brokered GitHub host while allowing other hosts",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && args[0] == "--" {
				args = args[1:]
			}
			host := strings.ToLower(strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerHost)))
			if host == "" {
				host = githubbroker.DefaultGitHubHost
			}
			if sshArgsTargetHost(args, host) || sshResolvedHostnameTargetsHost(cmd.Context(), args, host) {
				return fmt.Errorf("github-broker: SSH transport to %s is disabled in broker mode; use HTTPS", host)
			}
			child := process.CommandContext(cmd.Context(), "ssh", args...)
			child.Stdin = cmd.InOrStdin()
			child.Stdout = cmd.OutOrStdout()
			child.Stderr = cmd.ErrOrStderr()
			if err := child.Run(); err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					return fmt.Errorf("github-broker: ssh exited with status %d", exitErr.ExitCode())
				}
				return err
			}
			return nil
		},
	}
}

func sshArgsTargetHost(args []string, host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	for _, a := range args {
		if strings.Contains(strings.ToLower(a), h) {
			return true
		}
	}
	return false
}

// sshResolvedHostnameTargetsHost runs `ssh -G` (config-only, no network) to
// resolve SSH Host aliases (e.g. `Host gh` -> `HostName github.com`) and fails
// closed if the resolved hostname matches the brokered GitHub host.
func sshResolvedHostnameTargetsHost(ctx context.Context, args []string, host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	gArgs := append([]string{"-G"}, args...)
	out, err := process.CommandContext(ctx, "ssh", gArgs...).Output()
	if err != nil {
		// Fail closed if ssh -G cannot resolve the target.
		return true
	}
	resolved := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(parseSSHConfigHostname(string(out))), "."))
	hClean := strings.TrimSuffix(h, ".")
	if resolved == "" || resolved == hClean || strings.HasSuffix(resolved, "."+hClean) {
		return true
	}
	// Fail closed on direct-IP SSH destinations (including aliases resolving to
	// an IP such as GitHub's 140.82.112.3) so workers cannot bypass the broker
	// by connecting to the GitHub host by IP.
	if net.ParseIP(strings.Trim(resolved, "[]")) != nil {
		return true
	}
	return false
}

func parseSSHConfigHostname(output string) string {
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && strings.EqualFold(fields[0], "hostname") {
			return strings.TrimSpace(fields[1])
		}
	}
	return ""
}

func newGitHubBrokerGitCredentialCommand(ctx *commandContext) *cobra.Command {
	return &cobra.Command{
		Use:   "git-credential <get|store|erase>",
		Short: "Git credential helper backed by the AO GitHub App broker",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			op := strings.ToLower(strings.TrimSpace(args[0]))
			switch op {
			case "store":
				// Never persist installation tokens to disk, keychain, or git config.
				return nil
			case "get", "erase":
				attrs := parseGitCredentialInput(cmd.InOrStdin())
				if proto := strings.ToLower(attrs["protocol"]); proto != "" && proto != "https" {
					return fmt.Errorf("github-broker: unsupported git credential protocol %q", proto)
				}
				if op == "erase" {
					return ctx.invalidateGitHubBrokerToken(cmd.Context(), attrs["host"], attrs["path"])
				}
				resp, err := ctx.fetchGitHubBrokerToken(cmd.Context(), attrs["host"], attrs["path"])
				if err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				_, _ = fmt.Fprintf(out, "protocol=https\nhost=%s\nusername=%s\npassword=%s\n\n", resp.Host, resp.Username, resp.Token)
				return nil
			default:
				return usageError{err: fmt.Errorf("unknown git-credential operation %q (expected get, store, or erase)", op)}
			}
		},
	}
}

func newGitHubBrokerGHCommand(ctx *commandContext) *cobra.Command {
	return &cobra.Command{
		Use:                "gh [args...]",
		Short:              "Invoke gh with an on-demand repo-scoped GitHub App token",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && args[0] == "--" {
				args = args[1:]
			}
			if flags, ok, err := parseGHPRCreateArgs(args, cmd.InOrStdin()); ok {
				if err != nil {
					return err
				}
				host := strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerHost))
				repo := flags.repository
				if repo == "" {
					repo = detectGitOriginRepo(cmd.Context(), host)
				} else {
					host, repo = splitGHRepoSelector(repo, host)
				}
				resp, err := ctx.createWorkerPullRequest(cmd.Context(), host, repo, flags)
				if err != nil {
					return err
				}
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), resp.URL)
				return nil
			}
			if reply, ok, err := parseGHReviewReplyArgs(args, cmd.InOrStdin()); ok {
				if err != nil {
					return err
				}
				return ctx.runWorkerReviewReply(cmd.Context(), cmd.OutOrStdout(), reply)
			}
			if isGHAPIPullRequestCreate(args) {
				return errors.New("github-broker: direct gh api pull request creation is disabled; use `gh pr create --title ... --body ...` so AO can verify session and Worker App identity")
			}
			repo := extractGHRepoFlag(args)
			host := strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerHost))
			if repo == "" {
				repo = detectGitOriginRepo(cmd.Context(), host)
			} else {
				host, repo = splitGHRepoSelector(repo, host)
			}
			resp, err := ctx.fetchGitHubBrokerToken(cmd.Context(), host, repo)
			if err != nil {
				return err
			}

			realGH, err := resolveRealGHBinary()
			if err != nil {
				return fmt.Errorf("github-broker: %w", err)
			}

			ghConfigParent, err := resolveBrokerGHConfigParent()
			if err != nil {
				return fmt.Errorf("github-broker: resolve gh config dir: %w", err)
			}
			isolatedConfigDir, err := os.MkdirTemp(ghConfigParent, "gh-*")
			if err != nil {
				return fmt.Errorf("github-broker: create isolated gh config dir: %w", err)
			}
			defer func() { _ = os.RemoveAll(isolatedConfigDir) }()

			child := process.CommandContext(cmd.Context(), realGH, args...)
			child.Stdin = cmd.InOrStdin()
			child.Stdout = cmd.OutOrStdout()
			child.Stderr = cmd.ErrOrStderr()
			child.Env = buildBrokerGHEnv(os.Environ(), resp.Token, resp.Host, isolatedConfigDir)

			if err := child.Run(); err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					return fmt.Errorf("github-broker: gh exited with status %d", exitErr.ExitCode())
				}
				return fmt.Errorf("github-broker: run gh: %v", githubapp.Redact(err.Error()))
			}
			return nil
		},
	}
}

func parseGHPRCreateArgs(args []string, stdin io.Reader) (ghPRCreateFlags, bool, error) {
	if len(args) < 2 || args[0] != "pr" || args[1] != "create" {
		return ghPRCreateFlags{}, false, nil
	}
	flags := ghPRCreateFlags{}
	set := func(name, value string) error {
		if value == "" {
			return fmt.Errorf("github-broker: `gh pr create` requires a value for %s", name)
		}
		switch name {
		case "--repo":
			flags.repository = value
		case "--head":
			flags.head = value
		case "--base":
			flags.base = value
		case "--title":
			flags.title = value
		case "--body":
			flags.body = value
		}
		return nil
	}
	for i := 2; i < len(args); i++ {
		arg := args[i]
		if arg == "--help" || arg == "-h" {
			return ghPRCreateFlags{}, false, nil
		}
		if arg == "--draft" {
			flags.draft = true
			continue
		}
		if arg == "--draft=false" {
			flags.draft = false
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		switch name {
		case "--repo", "-R", "--head", "-H", "--base", "-B", "--title", "-t", "--body", "-b":
			canonical := map[string]string{"-R": "--repo", "-H": "--head", "-B": "--base", "-t": "--title", "-b": "--body"}[name]
			if canonical == "" {
				canonical = name
			}
			if !hasValue {
				i++
				if i >= len(args) {
					return flags, true, fmt.Errorf("github-broker: `gh pr create` requires a value for %s", name)
				}
				value = args[i]
			}
			if err := set(canonical, value); err != nil {
				return flags, true, err
			}
		case "--body-file":
			if !hasValue {
				i++
				if i >= len(args) {
					return flags, true, errors.New("github-broker: `gh pr create` requires a value for --body-file")
				}
				value = args[i]
			}
			var data []byte
			var err error
			if value == "-" {
				data, err = io.ReadAll(io.LimitReader(stdin, (64<<10)+1))
			} else {
				var file *os.File
				file, err = os.Open(value)
				if err == nil {
					data, err = io.ReadAll(io.LimitReader(file, (64<<10)+1))
					if closeErr := file.Close(); err == nil {
						err = closeErr
					}
				}
			}
			if err != nil {
				return flags, true, fmt.Errorf("github-broker: read PR body file: %w", err)
			}
			if len(data) > 64<<10 {
				return flags, true, errors.New("github-broker: PR body file exceeds 64 KiB")
			}
			flags.body = string(data)
		default:
			if strings.HasPrefix(arg, "-") {
				return flags, true, fmt.Errorf("github-broker: unsupported `gh pr create` option %q in broker mode; use --title, --body, --base, --head, --repo, or --draft", arg)
			}
			return flags, true, fmt.Errorf("github-broker: positional arguments are unsupported for `gh pr create` in broker mode: %q", arg)
		}
	}
	if strings.TrimSpace(flags.title) == "" {
		return flags, true, errors.New("github-broker: `gh pr create` requires --title in broker mode")
	}
	return flags, true, nil
}

func isGHAPIPullRequestCreate(args []string) bool {
	if len(args) < 2 || args[0] != "api" {
		return false
	}
	method, endpoint := "GET", ""
	hasFields := false
	for i := 1; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-X" || arg == "--method" || arg == "-R" || arg == "--repo" || arg == "-H" || arg == "--hostname":
			if i+1 < len(args) {
				option := arg
				i++
				if option == "-X" || option == "--method" {
					method = strings.ToUpper(args[i])
				}
			}
		case strings.HasPrefix(arg, "--method="):
			method = strings.ToUpper(strings.TrimPrefix(arg, "--method="))
		case strings.HasPrefix(arg, "-X="):
			method = strings.ToUpper(strings.TrimPrefix(arg, "-X="))
		case strings.HasPrefix(arg, "-X") && len(arg) > 2:
			method = strings.ToUpper(strings.TrimPrefix(arg, "-X"))
		case strings.HasPrefix(arg, "--repo=") || strings.HasPrefix(arg, "--hostname="):
			// These options consume their value in the same argument.
		case arg == "-f" || arg == "--field" || arg == "-F" || arg == "--raw-field":
			hasFields = true
			i++
		case strings.HasPrefix(arg, "--field=") || strings.HasPrefix(arg, "--raw-field="):
			hasFields = true
		case arg == "--input":
			hasFields = true
			i++
		case strings.HasPrefix(arg, "--input="):
			hasFields = true
		case strings.HasPrefix(arg, "-"):
			continue
		case endpoint == "":
			endpoint = strings.Trim(strings.TrimSpace(arg), "/")
		}
	}
	if hasFields && method == "GET" {
		method = "POST"
	}
	if !strings.EqualFold(method, http.MethodPost) {
		return false
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	path := strings.Trim(parsed.Path, "/")
	parts := strings.Split(path, "/")
	return len(parts) >= 4 && strings.EqualFold(parts[len(parts)-4], "repos") &&
		parts[len(parts)-3] != "" && parts[len(parts)-2] != "" && strings.EqualFold(parts[len(parts)-1], "pulls")
}

func (c *commandContext) createWorkerPullRequest(ctx context.Context, host, repo string, flags ghPRCreateFlags) (brokerPRCreateResponseDTO, error) {
	sessionID := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
	brokerToken := strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerToken))
	if sessionID == "" || brokerToken == "" {
		return brokerPRCreateResponseDTO{}, errors.New("github-broker: missing AO_SESSION_ID or AO_GITHUB_BROKER_TOKEN")
	}
	head := strings.TrimSpace(flags.head)
	if head == "" {
		head = detectGitCurrentBranch(ctx)
	}
	var resp brokerPRCreateResponseDTO
	err := c.doJSONPathWithHeaders(ctx, http.MethodPost, "/internal/github/broker/pull-requests", brokerPRCreateRequestDTO{
		SessionID:  sessionID,
		Host:       host,
		Repository: repo,
		Head:       head,
		Base:       flags.base,
		Title:      flags.title,
		Body:       flags.body,
		Draft:      flags.draft,
	}, &resp, map[string]string{"Authorization": "Bearer " + brokerToken})
	if err != nil {
		return brokerPRCreateResponseDTO{}, formatPublicationBlockedError(ctx, sessionID, repo, head, flags.base, err)
	}
	if strings.TrimSpace(resp.URL) == "" || resp.Number <= 0 || strings.TrimSpace(resp.Author) == "" {
		return brokerPRCreateResponseDTO{}, errors.New("github-broker: daemon returned an incomplete verified pull request")
	}
	return resp, nil
}

func formatPublicationBlockedError(ctx context.Context, sessionID, repo, head, base string, err error) error {
	branch := normalizeSameRepoHeadForHandoff(head, repo)
	if branch == "" {
		branch = detectGitCurrentBranch(ctx)
	}
	commit := detectGitCommitSHA(ctx, branch)
	if repo == "" {
		repo = "unresolved"
	}
	if branch == "" {
		branch = "unresolved"
	}
	if base == "" {
		base = "unresolved"
	}
	if commit == "" {
		commit = "unresolved"
	}
	reason := githubapp.Redact(err.Error())
	return fmt.Errorf(
		"github-broker: create pull request: publication-blocked (session=%s repo=%s branch=%s base=%s commit=%s): %s. "+
			"Pushed branch/commit is retained; do not fall back to personal credentials or rerun implementation. "+
			"Hand off this branch and commit to an operator to open the PR manually (preserving independent review and human merge)",
		sessionID, repo, branch, base, commit, reason,
	)
}

func normalizeSameRepoHeadForHandoff(rawHead, fullRepo string) string {
	trimmed := strings.TrimSpace(rawHead)
	if trimmed == "" {
		return ""
	}
	owner, _, hasRepoOwner := strings.Cut(strings.TrimSpace(fullRepo), "/")
	if hasRepoOwner && owner != "" {
		if prefix, rest, ok := strings.Cut(trimmed, ":"); ok && strings.EqualFold(prefix, owner) {
			return rest
		}
	}
	return trimmed
}

func detectGitCurrentBranch(ctx context.Context) string {
	out, err := process.CommandContext(ctx, "git", "symbolic-ref", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func detectGitCommitSHA(ctx context.Context, ref string) string {
	target := strings.TrimSpace(ref)
	if target == "" {
		return ""
	}
	out, err := process.CommandContext(ctx, "git", "rev-parse", "--verify", target).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func parseGitCredentialInput(r io.Reader) map[string]string {
	attrs := make(map[string]string)
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		attrs[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return attrs
}

func (c *commandContext) fetchGitHubBrokerToken(ctx context.Context, host, repo string) (brokerTokenResponseDTO, error) {
	sessionID := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
	brokerToken := strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerToken))
	if sessionID == "" || brokerToken == "" {
		return brokerTokenResponseDTO{}, errors.New("github-broker: missing AO_SESSION_ID or AO_GITHUB_BROKER_TOKEN")
	}
	var resp brokerTokenResponseDTO
	err := c.doJSONPathWithHeaders(ctx, http.MethodPost, "/internal/github/broker/token", brokerTokenRequestDTO{
		SessionID:  sessionID,
		Host:       host,
		Repository: repo,
	}, &resp, map[string]string{
		"Authorization": "Bearer " + brokerToken,
	})
	if err != nil {
		return brokerTokenResponseDTO{}, fmt.Errorf("github-broker: %v", githubapp.Redact(err.Error()))
	}
	if resp.Token == "" {
		return brokerTokenResponseDTO{}, errors.New("github-broker: empty token returned by daemon")
	}
	return resp, nil
}

func (c *commandContext) invalidateGitHubBrokerToken(ctx context.Context, host, repo string) error {
	sessionID := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
	brokerToken := strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerToken))
	if sessionID == "" || brokerToken == "" {
		return errors.New("github-broker: missing AO_SESSION_ID or AO_GITHUB_BROKER_TOKEN")
	}
	if err := c.doJSONPathWithHeaders(ctx, http.MethodPost, "/internal/github/broker/invalidate", brokerTokenRequestDTO{
		SessionID:  sessionID,
		Host:       host,
		Repository: repo,
	}, nil, map[string]string{
		"Authorization": "Bearer " + brokerToken,
	}); err != nil {
		return fmt.Errorf("github-broker: invalidate token: %v", githubapp.Redact(err.Error()))
	}
	return nil
}

func callGitHubBrokerToken(ctx context.Context, baseURL string, httpClient *http.Client, host, repo string) (brokerTokenResponseDTO, error) {
	sessionID := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
	brokerToken := strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerToken))
	if sessionID == "" || brokerToken == "" {
		return brokerTokenResponseDTO{}, errors.New("github-broker: missing AO_SESSION_ID or AO_GITHUB_BROKER_TOKEN")
	}
	payload, err := json.Marshal(brokerTokenRequestDTO{
		SessionID:  sessionID,
		Host:       host,
		Repository: repo,
	})
	if err != nil {
		return brokerTokenResponseDTO{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/internal/github/broker/token", bytes.NewReader(payload))
	if err != nil {
		return brokerTokenResponseDTO{}, err
	}
	req.Header.Set("Authorization", "Bearer "+brokerToken)
	req.Header.Set("Content-Type", "application/json")

	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return brokerTokenResponseDTO{}, fmt.Errorf("github-broker: daemon request failed: %v", githubapp.Redact(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return brokerTokenResponseDTO{}, fmt.Errorf("github-broker: read response: %v", githubapp.Redact(err.Error()))
	}
	if resp.StatusCode != http.StatusOK {
		return brokerTokenResponseDTO{}, fmt.Errorf("github-broker: broker returned %d: %s", resp.StatusCode, githubapp.Redact(strings.TrimSpace(string(body))))
	}
	var parsed brokerTokenResponseDTO
	if err := json.Unmarshal(body, &parsed); err != nil {
		return brokerTokenResponseDTO{}, fmt.Errorf("github-broker: decode response: %v", githubapp.Redact(err.Error()))
	}
	if parsed.Token == "" {
		return brokerTokenResponseDTO{}, errors.New("github-broker: empty token returned by daemon")
	}
	return parsed, nil
}

func callGitHubBrokerInvalidate(ctx context.Context, baseURL string, httpClient *http.Client, host, repo string) error {
	sessionID := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
	brokerToken := strings.TrimSpace(os.Getenv(githubbroker.EnvBrokerToken))
	if sessionID == "" || brokerToken == "" {
		return nil
	}
	payload, err := json.Marshal(brokerTokenRequestDTO{
		SessionID:  sessionID,
		Host:       host,
		Repository: repo,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/internal/github/broker/invalidate", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+brokerToken)
	req.Header.Set("Content-Type", "application/json")
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github-broker: invalidate request failed: %v", githubapp.Redact(err.Error()))
	}
	_ = resp.Body.Close()
	return nil
}

func extractGHRepoFlag(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-R" || arg == "--repo" {
			if i+1 < len(args) {
				return strings.TrimSpace(args[i+1])
			}
		}
		if v, ok := strings.CutPrefix(arg, "--repo="); ok {
			return strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(arg, "-R="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func splitGHRepoSelector(raw, defaultHost string) (host, repo string) {
	s := strings.Trim(strings.TrimSpace(raw), "/")
	parts := strings.Split(s, "/")
	if len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != "" {
		return parts[0], parts[1] + "/" + parts[2]
	}
	return defaultHost, s
}

func detectGitOriginRepo(ctx context.Context, host string) string {
	out, err := process.CommandContext(ctx, "git", "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return parseOwnerRepoFromRemoteURL(strings.TrimSpace(string(out)), host)
}

func parseOwnerRepoFromRemoteURL(raw, host string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		h = githubbroker.DefaultGitHubHost
	}
	lower := strings.ToLower(raw)
	for _, prefix := range []string{
		"https://" + h + "/",
		"http://" + h + "/",
		"git@" + h + ":",
		"ssh://git@" + h + "/",
		"ssh://git@" + h + ":22/",
	} {
		if strings.HasPrefix(lower, prefix) {
			rest := strings.TrimSuffix(strings.Trim(raw[len(prefix):], "/"), ".git")
			if strings.Count(rest, "/") == 1 {
				return rest
			}
		}
	}
	return ""
}

func resolveRealGHBinary() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv(githubbroker.EnvRealGH)); explicit != "" {
		return explicit, nil
	}
	return resolveRealGHFromPath(os.Getenv("PATH"), runtime.GOOS, os.Getenv("PATHEXT"))
}

func resolveRealGHFromPath(pathEnv, goos, pathExt string) (string, error) {
	candidates := []string{"gh"}
	if goos == "windows" {
		exts := []string{".exe", ".cmd", ".bat", ".com"}
		if strings.TrimSpace(pathExt) != "" {
			var parsed []string
			for _, ext := range strings.Split(pathExt, ";") {
				ext = strings.ToLower(strings.TrimSpace(ext))
				if ext != "" && strings.HasPrefix(ext, ".") {
					parsed = append(parsed, ext)
				}
			}
			if len(parsed) > 0 {
				exts = parsed
			}
		}
		candidates = make([]string, 0, len(exts))
		for _, ext := range exts {
			candidates = append(candidates, "gh"+ext)
		}
	}

	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		clean := filepath.Clean(dir)
		if strings.Contains(clean, "github-broker-bin") {
			continue
		}
		for _, name := range candidates {
			candidate := filepath.Join(dir, name)
			info, err := os.Stat(candidate)
			if err == nil && !info.IsDir() {
				return candidate, nil
			}
		}
	}
	return "", fmt.Errorf("gh executable not found in PATH outside broker shim: %w", exec.ErrNotFound)
}

func buildBrokerGHEnv(baseEnv []string, token, host, configDir string) []string {
	scrub := map[string]struct{}{
		"GH_TOKEN":                {},
		"GITHUB_TOKEN":            {},
		"AO_GITHUB_TOKEN":         {},
		"GH_ENTERPRISE_TOKEN":     {},
		"GITHUB_ENTERPRISE_TOKEN": {},
		"GH_CONFIG_DIR":           {},
		"GH_HOST":                 {},
	}
	out := make([]string, 0, len(baseEnv)+3)
	for _, kv := range baseEnv {
		k, _, _ := strings.Cut(kv, "=")
		if _, skip := scrub[k]; skip {
			continue
		}
		out = append(out, kv)
	}
	h := strings.ToLower(strings.TrimSpace(host))
	tokenVar := "GH_TOKEN"
	if isEnterpriseGHESHost(h) {
		tokenVar = "GH_ENTERPRISE_TOKEN"
	}
	out = append(out, tokenVar+"="+token, "GH_CONFIG_DIR="+configDir)
	if h != "" {
		out = append(out, "GH_HOST="+h)
	}
	return out
}

func isEnterpriseGHESHost(host string) bool {
	if host == "" || host == "github.com" || host == "ghe.com" || strings.HasSuffix(host, ".ghe.com") || host == "github.localhost" {
		return false
	}
	return true
}

func resolveBrokerGHConfigParent() (string, error) {
	dataDir := strings.TrimSpace(os.Getenv("AO_DATA_DIR"))
	if dataDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dataDir = filepath.Join(home, ".ao")
	}
	parent := filepath.Join(dataDir, "runtime", "github-broker-gh-tmp")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	return parent, nil
}
