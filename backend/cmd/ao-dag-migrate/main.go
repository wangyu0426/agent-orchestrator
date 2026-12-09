// Command ao-dag-migrate is the read-only, one-time migration audit from
// GitHub's native sub-issue/blocked-by graph to the ao-dag root manifest.
//
// It exports the native membership and edges of each root, derives the
// manifest that reproduces them, diffs it against the manifest already in the
// root body, and previews the new root body. It performs GET requests only:
// it never edits a root, never writes a native relationship and never deletes
// one. It exits non-zero when the audit is incomplete, finds an unsupported
// shape or conflict, or any proposed manifest is invalid.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/tracker/github"
	"github.com/aoagents/agent-orchestrator/backend/internal/dagmigrate"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type intList []int

func (l *intList) String() string { return fmt.Sprint(*l) }
func (l *intList) Set(value string) error {
	for _, part := range strings.Split(value, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n <= 0 {
			return fmt.Errorf("invalid issue number %q", part)
		}
		*l = append(*l, n)
	}
	return nil
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("ao-dag-migrate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var roots intList
	repo := flags.String("repo", "", "owner/name of the repository (required)")
	flags.Var(&roots, "root", "root issue number; repeatable or comma separated (required)")
	baseURL := flags.String("base-url", "", "GitHub API base URL (default api.github.com)")
	sessionsPath := flags.String("sessions", "", "optional JSON file mapping issue number to AO session ids, for the ownership check")
	timeout := flags.Duration("timeout", 5*time.Minute, "overall timeout")
	format := flags.String("format", "json", "output format: json or text")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *repo == "" || len(roots) == 0 {
		say(stderr, "ao-dag-migrate: --repo and at least one --root are required\n")
		return 2
	}
	tracker, err := github.New(github.Options{
		Token:   github.EnvTokenSource{EnvVars: []string{"AO_GITHUB_TOKEN"}},
		BaseURL: *baseURL, UserAgent: "ao-dag-migrate",
	})
	if err != nil {
		say(stderr, "ao-dag-migrate: %v (set AO_GITHUB_TOKEN or GITHUB_TOKEN)\n", err)
		return 2
	}
	input := dagmigrate.Input{Repo: domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: *repo}, Roots: roots}
	if *sessionsPath != "" {
		sessions, err := readSessions(*sessionsPath)
		if err != nil {
			say(stderr, "ao-dag-migrate: %v\n", err)
			return 2
		}
		input.Sessions = sessions
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	report := dagmigrate.Run(ctx, tracker, input)
	if *format == "text" {
		writeText(stdout, report)
	} else {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			say(stderr, "ao-dag-migrate: %v\n", err)
			return 2
		}
	}
	if !report.Ready {
		return 1
	}
	return 0
}

func readSessions(path string) (map[int][]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read sessions file: %w", err)
	}
	raw := map[string][]string{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse sessions file: %w", err)
	}
	out := make(map[int][]string, len(raw))
	for key, ids := range raw {
		n, err := strconv.Atoi(key)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("sessions file key %q is not an issue number", key)
		}
		out[n] = ids
	}
	return out, nil
}

func writeText(out io.Writer, report dagmigrate.Report) {
	say(out, "repository %s: complete=%t ready=%t\n", report.Repository, report.Complete, report.Ready)
	for _, rr := range report.Roots {
		say(out, "root #%d: native %d members, %d externals; current manifest %s; matches=%t\n",
			rr.Native.Root, len(rr.Native.Members), len(rr.Native.Externals), rr.CurrentState, rr.Matches)
		say(out, "  +%d nodes -%d nodes, +%d edges -%d edges, +%d externals -%d externals\n",
			len(rr.Diff.AddedNodes), len(rr.Diff.RemovedNodes), len(rr.Diff.AddedEdges), len(rr.Diff.RemovedEdges),
			len(rr.Diff.AddedExternal), len(rr.Diff.RemovedExternal))
		say(out, "  structurally releasable (not runtime eligibility) native=%v manifest=%v\n", rr.NativeStructurallyReleasable, rr.ManifestStructurallyReleasable)
		for _, problem := range rr.Native.Unsupported {
			say(out, "  UNSUPPORTED: %s\n", problem)
		}
		if rr.CurrentError != "" {
			say(out, "  CURRENT MANIFEST INVALID: %s\n", rr.CurrentError)
		}
	}
	for _, conflict := range report.Conflicts {
		say(out, "CONFLICT: %s\n", conflict)
	}
	for _, problem := range report.Errors {
		say(out, "ERROR: %s\n", problem)
	}
}

// say writes best-effort operator output; a broken pipe is not actionable.
func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
