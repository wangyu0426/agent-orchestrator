// Package museremote holds the experimental, default-off contract for a
// remote Muse worker: daemon-scope configuration, the task envelope sent
// over ACP, the submission outcome state machine, and the single-flight
// gate. It deliberately contains no dispatch wiring: nothing here is
// registered as a harness, chat driver, reviewer, or routing target, and
// enabling the configuration alone starts no work. Live dispatch requires
// the follow-up slices in docs/muse-remote-worker.md (durable submission
// ledger, execution-location session dimension, ACP transport seam, and
// SCM attribution for the worker identity), coordinated with the
// delegated-execution ownership in issue #151.
//
// The remote worker executes in its own filesystem under its own GitHub
// identity with its own native tools. ACP is communication only: AO sends
// repository identity, never local worktree paths, local MCP servers, or
// daemon credentials.
package museremote

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Environment variables for the experimental remote Muse worker gate.
// They are daemon-scope only, mirroring the GitHub App identity block:
// enablement must never come from mutable project configuration.
const (
	// EnabledEnv opts in to the experiment when set to "on". Defaults to off.
	EnabledEnv = "AO_MUSE_REMOTE_ENABLED"
	// AdapterCommandEnv is the absolute path of the local ACP adapter
	// executable (communication only). Required when enabled.
	AdapterCommandEnv = "AO_MUSE_REMOTE_ADAPTER_COMMAND"
	// WorkerLoginEnv is the expected GitHub login that authors remote
	// branches and pull requests. Required when enabled.
	WorkerLoginEnv = "AO_MUSE_REMOTE_WORKER_LOGIN"
	// RepositoriesEnv is a comma-separated allowlist of owner/repo slugs
	// the remote worker may be dispatched against. Required when enabled.
	RepositoriesEnv = "AO_MUSE_REMOTE_REPOSITORIES"
)

// Config is the validated daemon-scope gate for the experiment.
type Config struct {
	Enabled        bool
	AdapterCommand string
	WorkerLogin    string
	Repositories   []string
}

var (
	githubLoginPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)
	repositoryPattern  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// LoadConfig parses the gate from lookup (os.LookupEnv in production).
// The zero value is disabled. When enabled, every required setting must
// be present and well-formed; incomplete configuration is an error, never
// a silent enable or a silent disable.
func LoadConfig(lookup func(string) (string, bool)) (Config, error) {
	var cfg Config
	if raw, present := lookup(EnabledEnv); present && strings.TrimSpace(raw) != "" {
		enabled, err := parseToggle(EnabledEnv, raw)
		if err != nil {
			return Config{}, err
		}
		cfg.Enabled = enabled
	}
	if raw, present := lookup(AdapterCommandEnv); present {
		cfg.AdapterCommand = strings.TrimSpace(raw)
	}
	if raw, present := lookup(WorkerLoginEnv); present {
		cfg.WorkerLogin = strings.TrimSpace(raw)
	}
	if raw, present := lookup(RepositoriesEnv); present && strings.TrimSpace(raw) != "" {
		repos, err := parseRepositories(raw)
		if err != nil {
			return Config{}, err
		}
		cfg.Repositories = repos
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func parseToggle(name, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on", "true", "1", "yes":
		return true, nil
	case "off", "false", "0", "no":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be off|on", name)
	}
}

func parseRepositories(raw string) ([]string, error) {
	seen := make(map[string]struct{})
	var repos []string
	for _, entry := range strings.Split(raw, ",") {
		repo := strings.TrimSpace(entry)
		if repo == "" {
			continue
		}
		if !repositoryPattern.MatchString(repo) {
			return nil, fmt.Errorf("invalid %s entry %q: want owner/repo", RepositoriesEnv, repo)
		}
		key := strings.ToLower(repo)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		repos = append(repos, repo)
	}
	return repos, nil
}

// Validate enforces fail-closed configuration: a disabled gate imposes no
// requirements, an enabled gate requires all of them.
func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.AdapterCommand == "" {
		return fmt.Errorf("%s is required when %s is on", AdapterCommandEnv, EnabledEnv)
	}
	if !filepath.IsAbs(c.AdapterCommand) {
		return fmt.Errorf("%s must be an absolute path, got %q", AdapterCommandEnv, c.AdapterCommand)
	}
	if c.WorkerLogin == "" {
		return fmt.Errorf("%s is required when %s is on", WorkerLoginEnv, EnabledEnv)
	}
	if !githubLoginPattern.MatchString(c.WorkerLogin) {
		return fmt.Errorf("invalid %s %q: not a GitHub login", WorkerLoginEnv, c.WorkerLogin)
	}
	if len(c.Repositories) == 0 {
		return fmt.Errorf("%s must contain at least one owner/repo when %s is on", RepositoriesEnv, EnabledEnv)
	}
	for _, repo := range c.Repositories {
		if !repositoryPattern.MatchString(repo) {
			return fmt.Errorf("invalid repository %q: want owner/repo", repo)
		}
	}
	return nil
}

// AllowsRepository reports whether repo (owner/repo) is on the allowlist.
// GitHub slugs are case-insensitive.
func (c Config) AllowsRepository(repo string) bool {
	for _, allowed := range c.Repositories {
		if strings.EqualFold(allowed, strings.TrimSpace(repo)) {
			return true
		}
	}
	return false
}
