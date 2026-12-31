package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// autoMergeStatusDTO mirrors the daemon's auto-merge status body.
type autoMergeStatusDTO struct {
	ProjectID    string             `json:"projectId"`
	Policy       autoMergePolicyDTO `json:"policy"`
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

type autoMergePolicyUpdateDTO struct {
	Enabled        *bool    `json:"enabled,omitempty"`
	Paused         *bool    `json:"paused,omitempty"`
	RequiredChecks []string `json:"requiredChecks,omitempty"`
}

type autoMergeOptions struct {
	enable, disable, pause, resume, json bool
	requiredChecks                       []string
}

func newProjectAutoMergeCommand(ctx *commandContext) *cobra.Command {
	var opts autoMergeOptions
	cmd := &cobra.Command{
		Use:   "auto-merge <id>",
		Short: "Show or change a project's auto-merge policy (changes are owner-only)",
		Long: "Without flags, show the policy, why each open PR has not merged, and the audit records.\n" +
			"--enable, --disable, --pause (kill switch), --resume and --require-check change the policy. " +
			"They are owner-only: set AO_OPERATOR_TOKEN in a trusted shell; the write goes through the operator gateway.",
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
			id := url.PathEscape(strings.TrimSpace(args[0]))
			if opts.enable && opts.disable || opts.pause && opts.resume {
				return usageError{errors.New("choose one of --enable/--disable and one of --pause/--resume")}
			}
			update := autoMergePolicyUpdateDTO{RequiredChecks: opts.requiredChecks}
			yes, no := true, false
			switch {
			case opts.enable:
				update.Enabled = &yes
			case opts.disable:
				update.Enabled = &no
			}
			switch {
			case opts.pause:
				update.Paused = &yes
			case opts.resume:
				update.Paused = &no
			}
			if update.Enabled != nil || update.Paused != nil || len(update.RequiredChecks) > 0 {
				var policy autoMergePolicyDTO
				if err := ctx.ownerGatewayJSON(cmd.Context(), http.MethodPost, "projects/"+id+"/auto-merge", update, &policy); err != nil {
					return err
				}
				if opts.json {
					return writeJSON(cmd.OutOrStdout(), policy)
				}
				return writeAutoMergePolicy(cmd.OutOrStdout(), policy)
			}
			var status autoMergeStatusDTO
			if err := ctx.getJSON(cmd.Context(), "projects/"+id+"/auto-merge", &status); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), status)
			}
			return writeAutoMergeStatus(cmd.OutOrStdout(), status)
		},
	}
	f := cmd.Flags()
	f.BoolVar(&opts.enable, "enable", false, "Opt the project in (needs at least one required check)")
	f.BoolVar(&opts.disable, "disable", false, "Opt the project out")
	f.BoolVar(&opts.pause, "pause", false, "Kill switch: stop auto-merging without touching dispatch or review")
	f.BoolVar(&opts.resume, "resume", false, "Lift the kill switch")
	f.StringArrayVar(&opts.requiredChecks, "require-check", nil, "CI check that must run and pass (repeatable; replaces the list)")
	f.BoolVar(&opts.json, "json", false, "Output as JSON")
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
	if err := writeAutoMergePolicy(out, s.Policy); err != nil {
		return err
	}
	var b strings.Builder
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
