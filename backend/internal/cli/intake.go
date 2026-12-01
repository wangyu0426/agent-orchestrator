package cli

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

type scheduledIntakeDTO struct {
	ID              string `json:"id"`
	ProjectID       string `json:"projectId"`
	IssueID         string `json:"issueId"`
	NotBefore       string `json:"notBefore"`
	Harness         string `json:"harness,omitempty"`
	Model           string `json:"model,omitempty"`
	Effort          string `json:"effort,omitempty"`
	AllowFallback   bool   `json:"allowFallback"`
	Status          string `json:"status"`
	StatusReason    string `json:"statusReason,omitempty"`
	SessionID       string `json:"sessionId,omitempty"`
	CreatedAt       string `json:"createdAt"`
	UpdatedAt       string `json:"updatedAt"`
	LastEvaluatedAt string `json:"lastEvaluatedAt,omitempty"`
	DispatchedAt    string `json:"dispatchedAt,omitempty"`
	CancelledAt     string `json:"cancelledAt,omitempty"`
}

type scheduledIntakeListDTO struct {
	Items []scheduledIntakeDTO `json:"items"`
}

type createScheduledIntakeDTO struct {
	Issue         string `json:"issue"`
	NotBefore     string `json:"notBefore"`
	Harness       string `json:"harness,omitempty"`
	Model         string `json:"model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	AllowFallback bool   `json:"allowFallback,omitempty"`
}

type cancelScheduledIntakeDTO struct {
	Reason             string `json:"reason,omitempty"`
	ReconcileSessionID string `json:"reconcileSessionId,omitempty"`
}

func newIntakeCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "intake",
		Short: "Manage one-shot scheduled tracker intakes",
		Long:  "Schedule, list, and cancel one-shot tracker intake entries with an explicit not-before admission instant.",
	}
	cmd.AddCommand(
		newIntakeScheduleCommand(ctx),
		newIntakeListCommand(ctx),
		newIntakeCancelCommand(ctx),
	)
	return cmd
}

func newIntakeScheduleCommand(ctx *commandContext) *cobra.Command {
	var project, issue, notBefore, harness, model, effort string
	var allowFallback, jsonOutput bool
	cmd := &cobra.Command{
		Use:   "schedule",
		Short: "Schedule a one-shot tracker intake with an explicit not-before time",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(issue) == "" {
				return usageError{errors.New("--issue is required")}
			}
			if strings.TrimSpace(notBefore) == "" {
				return usageError{errors.New("--not-before is required (RFC3339 with timezone offset, e.g. 2026-12-02T07:00:00+11:00)")}
			}
			if _, err := time.Parse(time.RFC3339, strings.TrimSpace(notBefore)); err != nil {
				return usageError{fmt.Errorf("invalid --not-before %q: must be RFC3339 with timezone offset (e.g. 2026-12-02T07:00:00+11:00)", notBefore)}
			}
			resolved, err := ctx.resolveSpawnProject(cmd.Context(), project)
			if err != nil {
				return err
			}
			body := createScheduledIntakeDTO{
				Issue:         strings.TrimSpace(issue),
				NotBefore:     strings.TrimSpace(notBefore),
				Harness:       strings.TrimSpace(harness),
				Model:         strings.TrimSpace(model),
				Effort:        strings.TrimSpace(effort),
				AllowFallback: allowFallback,
			}
			var response scheduledIntakeDTO
			if err := postScheduledIntake(ctx, cmd, "projects/"+url.PathEscape(resolved.ID)+"/scheduled-intakes", body, &response); err != nil {
				return err
			}
			if jsonOutput {
				return writeJSON(cmd.OutOrStdout(), response)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "scheduled %s for %s in project %s (not-before %s, status %s)\n",
				response.ID, response.IssueID, response.ProjectID, response.NotBefore, response.Status)
			return err
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Project id (default: AO_PROJECT_ID, current session, or current registered repo)")
	cmd.Flags().StringVar(&issue, "issue", "", "Issue reference (e.g. 115, owner/repo#115, or github:owner/repo#115)")
	cmd.Flags().StringVar(&notBefore, "not-before", "", "Earliest admission instant in RFC3339 with timezone offset (e.g. 2026-12-02T07:00:00+11:00)")
	cmd.Flags().StringVar(&harness, "harness", "", "Optional worker harness override (e.g. codex)")
	cmd.Flags().StringVar(&model, "model", "", "Optional worker model override")
	cmd.Flags().StringVar(&effort, "effort", "", "Optional worker effort override")
	cmd.Flags().BoolVar(&allowFallback, "allow-fallback", false, "Allow configured worker quota fallbacks when the primary route is unavailable")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print JSON")
	return cmd
}

func newIntakeListCommand(ctx *commandContext) *cobra.Command {
	var project string
	var all, jsonOutput bool
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List scheduled tracker intakes",
		Args:    usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := "scheduled-intakes"
			query := url.Values{}
			if strings.TrimSpace(project) != "" {
				path = "projects/" + url.PathEscape(strings.TrimSpace(project)) + "/scheduled-intakes"
			}
			if all {
				query.Set("all", "true")
			}
			if encoded := query.Encode(); encoded != "" {
				path += "?" + encoded
			}
			var response scheduledIntakeListDTO
			if err := ctx.getJSON(cmd.Context(), path, &response); err != nil {
				return err
			}
			if jsonOutput {
				return writeJSON(cmd.OutOrStdout(), response)
			}
			if len(response.Items) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "no scheduled intakes")
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			if _, err := fmt.Fprintln(tw, "ID\tPROJECT\tISSUE\tNOT_BEFORE\tROUTE\tSTATUS\tREASON"); err != nil {
				return err
			}
			for _, item := range response.Items {
				route := formatScheduledRoute(item)
				reason := item.StatusReason
				if item.SessionID != "" && reason == "" {
					reason = "session=" + item.SessionID
				}
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					item.ID, item.ProjectID, item.IssueID, item.NotBefore, route, item.Status, reason); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Filter by project id")
	cmd.Flags().BoolVar(&all, "all", false, "Include dispatched and cancelled entries")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print JSON")
	return cmd
}

func newIntakeCancelCommand(ctx *commandContext) *cobra.Command {
	var project, reason, reconcileSessionID string
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "cancel <schedule-id>",
		Short: "Cancel a scheduled tracker intake",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			scheduleID := strings.TrimSpace(args[0])
			if scheduleID == "" {
				return usageError{errors.New("schedule id is required")}
			}
			body := cancelScheduledIntakeDTO{Reason: strings.TrimSpace(reason), ReconcileSessionID: strings.TrimSpace(reconcileSessionID)}
			if cmd.Flags().Changed("reconcile-session") && body.ReconcileSessionID == "" {
				return usageError{errors.New("--reconcile-session requires a session id")}
			}
			resolved, err := ctx.resolveSpawnProject(cmd.Context(), project)
			if err != nil {
				return err
			}
			var response scheduledIntakeDTO
			path := "projects/" + url.PathEscape(resolved.ID) + "/scheduled-intakes/" + url.PathEscape(scheduleID) + "/cancel"
			if err := postScheduledIntake(ctx, cmd, path, body, &response); err != nil {
				return err
			}
			if jsonOutput {
				return writeJSON(cmd.OutOrStdout(), response)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "cancelled %s for %s (status %s)\n", response.ID, response.IssueID, response.Status)
			return err
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Project id (default: AO_PROJECT_ID, current session, or current registered repo)")
	cmd.Flags().StringVar(&reason, "reason", "", "Optional cancellation reason")
	cmd.Flags().StringVar(&reconcileSessionID, "reconcile-session", "", "Acknowledge the ambiguous session ID and close the schedule without retrying")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print JSON")
	return cmd
}

func formatScheduledRoute(item scheduledIntakeDTO) string {
	parts := make([]string, 0, 3)
	if item.Harness != "" {
		parts = append(parts, item.Harness)
	}
	if item.Model != "" {
		parts = append(parts, item.Model)
	}
	if item.Effort != "" {
		parts = append(parts, item.Effort)
	}
	route := "default"
	if len(parts) > 0 {
		route = strings.Join(parts, "/")
	}
	if !item.AllowFallback {
		route += " (no-fallback)"
	}
	return route
}

func postScheduledIntake(ctx *commandContext, cmd *cobra.Command, path string, body, out any) error {
	token := strings.TrimSpace(os.Getenv("AO_SCHEDULED_INTAKE_OWNER_TOKEN"))
	if token == "" {
		return usageError{errors.New("set AO_SCHEDULED_INTAKE_OWNER_TOKEN in the operator shell")}
	}
	return ctx.doJSONPathWithHeaders(cmd.Context(), http.MethodPost, "/api/v1/"+path, body, out,
		map[string]string{"Authorization": "Bearer " + token})
}
