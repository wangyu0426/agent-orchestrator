package cli

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// autoMergeStatusDTO mirrors the daemon's auto-merge status body.
type autoMergeStatusDTO struct {
	ProjectID string `json:"projectId"`
	Policy    struct {
		autoMergePolicyDTO
		EnabledSource string `json:"enabledSource"`
		PausedSource  string `json:"pausedSource"`
	} `json:"policy"`
	PolicyWritesEnabled bool `json:"policyWritesEnabled"`
	PolicyChanges       []struct {
		Actor     string             `json:"actor"`
		Target    string             `json:"target"`
		Before    autoMergePolicyDTO `json:"before"`
		After     autoMergePolicyDTO `json:"after"`
		ChangedAt time.Time          `json:"changedAt"`
	} `json:"policyChanges"`
	PullRequests []struct {
		PRURL       string `json:"prUrl"`
		HeadSHA     string `json:"headSha"`
		FailingGate string `json:"failingGate,omitempty"`
		Detail      string `json:"detail,omitempty"`
	} `json:"pullRequests"`
	Records []struct {
		PRURL          string `json:"prUrl"`
		HeadSHA        string `json:"headSha"`
		Outcome        string `json:"outcome"`
		MergeCommitSHA string `json:"mergeCommitSha,omitempty"`
		Error          string `json:"error,omitempty"`
		Gates          []struct {
			Gate   string `json:"gate"`
			Passed bool   `json:"passed"`
			Detail string `json:"detail,omitempty"`
		} `json:"gates"`
		CreatedAt time.Time `json:"createdAt"`
	} `json:"records"`
}

type autoMergePolicyDTO struct {
	Enabled        bool     `json:"enabled"`
	Paused         bool     `json:"paused,omitempty"`
	RequiredChecks []string `json:"requiredChecks,omitempty"`
}

func newProjectAutoMergeCommand(ctx *commandContext) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "auto-merge <id>",
		Short: "Show a project's auto-merge policy, blocked PRs and audit records",
		Long: "Show the auto-merge policy in force, why each open PR has not merged, and the audit records. " +
			"Read-only: the owner changes the policy through the daemon's owner routes (docs/auto-merge.md).",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" {
				return usageError{errors.New("project id is required")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var status autoMergeStatusDTO
			if err := ctx.getJSON(cmd.Context(), "projects/"+url.PathEscape(strings.TrimSpace(args[0]))+"/auto-merge", &status); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), status)
			}
			return writeAutoMergeStatus(cmd.OutOrStdout(), status)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	return cmd
}

func writeAutoMergePolicy(out io.Writer, p autoMergePolicyDTO) error {
	state := "off"
	switch {
	case p.Enabled && p.Paused:
		state = "paused (kill switch)"
	case p.Enabled:
		state = "on"
	}
	_, err := fmt.Fprintf(out, "Auto-merge: %s\nRequired checks: %s\n", state, strings.Join(p.RequiredChecks, ", "))
	return err
}

func writeAutoMergeStatus(out io.Writer, s autoMergeStatusDTO) error {
	if err := writeAutoMergePolicy(out, s.Policy.autoMergePolicyDTO); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Source: enabled from %s, kill switch from %s\n", s.Policy.EnabledSource, s.Policy.PausedSource)
	for _, pr := range s.PullRequests {
		reason := "all gates passed"
		if pr.FailingGate != "" {
			reason = pr.FailingGate + ": " + pr.Detail
		}
		fmt.Fprintf(&b, "%s  %s\n", pr.PRURL, reason)
	}
	if len(s.Records) > 0 {
		b.WriteString("Audit records (newest first):\n")
	}
	for _, r := range s.Records {
		fmt.Fprintf(&b, "%s  %s  %s  head %s", r.CreatedAt.Format(time.RFC3339), r.Outcome, r.PRURL, r.HeadSHA)
		if r.Error != "" {
			fmt.Fprintf(&b, "  %s", r.Error)
		}
		b.WriteString("\n")
	}
	_, err := io.WriteString(out, b.String())
	return err
}
