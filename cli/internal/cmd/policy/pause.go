package policy

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func resolvePauseScope(app clibase.App, accountFlag, sliceFlag string) (string, *corev1.SliceRef, error) {
	if s := strings.TrimSpace(sliceFlag); s != "" {
		ref, err := clibase.ParseSliceRef(s)
		if err != nil {
			return "", nil, err
		}
		return "", ref, nil
	}
	if a := strings.TrimSpace(accountFlag); a != "" {
		return a, nil, nil
	}
	if cfg, err := app.ReadWorkspaceConfig(); err == nil && strings.TrimSpace(cfg.Slice) != "" {
		ref, perr := clibase.ParseSliceRef(cfg.Slice)
		if perr == nil {
			return "", ref, nil
		}
	}
	return "", nil, clibase.UserError(
		"missing_scope",
		"specify --account <account> or --slice <account>/<slice> (or run inside a workspace)",
		"Pass --account <account> to control the whole account, or --slice <account>/<slice> for one slice.",
	)
}

func printAgentPauseState(app clibase.App, opts clibase.Options, st *corev1.AgentPauseState) error {
	if opts.Format == "json" {
		return app.WriteJSONOutput(opts, st)
	}
	stateStr := "active (autonomous agents allowed)"
	if st.GetAutomationsPaused() || st.GetAgentSubmitsPaused() {
		var parts []string
		if st.GetAutomationsPaused() {
			parts = append(parts, "automations_paused")
		}
		if st.GetAgentSubmitsPaused() {
			parts = append(parts, "agent_submits_paused")
		}
		stateStr = "PAUSED (" + strings.Join(parts, ", ") + ")"
	}
	fmt.Fprintf(app.Stdout(), "scope:  %s %s\nstatus: %s\n", st.GetScopeKind(), st.GetScopeId(), stateStr)
	if st.GetReason() != "" {
		fmt.Fprintf(app.Stdout(), "reason: %s\n", st.GetReason())
	}
	if st.GetPausedByUsername() != "" || st.GetPausedBySubjectId() != "" {
		who := st.GetPausedByUsername()
		if who == "" {
			who = st.GetPausedBySubjectId()
		}
		fmt.Fprintf(app.Stdout(), "by:     %s at %s\n", who, st.GetPausedAt())
	}
	return nil
}

func newPauseAgentsCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var accountFlag, sliceFlag, reason string
	var submitsOnly, automationsOnly bool
	cmd := &cobra.Command{
		Use:   "pause-agents",
		Short: "Emergency kill-switch: pause autonomous agent runs and agent submits (humans stay unblocked)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			account, sliceRef, err := resolvePauseScope(app, accountFlag, sliceFlag)
			if err != nil {
				return err
			}
			pauseAutomations := !submitsOnly
			pauseSubmits := !automationsOnly
			var st *corev1.AgentPauseState
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				st, err = s.Slice().SetAgentPauseState(s.Ctx(), &corev1.SetAgentPauseStateRequest{
					Account:            account,
					Slice:              sliceRef,
					AutomationsPaused:  pauseAutomations,
					AgentSubmitsPaused: pauseSubmits,
					Reason:             strings.TrimSpace(reason),
				})
				return err
			}); err != nil {
				return err
			}
			return printAgentPauseState(app, *opts, st)
		},
	}
	cmd.Flags().StringVar(&accountFlag, "account", "", "account slug to pause across all slices")
	cmd.Flags().StringVar(&sliceFlag, "slice", "", "slice ref (account/slice) to pause (defaults to current workspace)")
	cmd.Flags().StringVar(&reason, "reason", "", "operator reason displayed when agents are blocked")
	cmd.Flags().BoolVar(&submitsOnly, "submits-only", false, "pause agent-authored submits only (keep agent automations running)")
	cmd.Flags().BoolVar(&automationsOnly, "automations-only", false, "pause agent automation dispatch only (keep agent submits allowed)")
	return cmd
}

func newResumeAgentsCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var accountFlag, sliceFlag string
	cmd := &cobra.Command{
		Use:   "resume-agents",
		Short: "Clear the autonomous agent kill-switch for an account or slice",
		RunE: func(cmd *cobra.Command, _ []string) error {
			account, sliceRef, err := resolvePauseScope(app, accountFlag, sliceFlag)
			if err != nil {
				return err
			}
			var st *corev1.AgentPauseState
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				st, err = s.Slice().SetAgentPauseState(s.Ctx(), &corev1.SetAgentPauseStateRequest{
					Account:            account,
					Slice:              sliceRef,
					AutomationsPaused:  false,
					AgentSubmitsPaused: false,
				})
				return err
			}); err != nil {
				return err
			}
			return printAgentPauseState(app, *opts, st)
		},
	}
	cmd.Flags().StringVar(&accountFlag, "account", "", "account slug to resume")
	cmd.Flags().StringVar(&sliceFlag, "slice", "", "slice ref (account/slice) to resume (defaults to current workspace)")
	return cmd
}

func newAgentStatusCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var accountFlag, sliceFlag string
	cmd := &cobra.Command{
		Use:   "agent-status",
		Short: "Show autonomous agent kill-switch status for an account or slice",
		RunE: func(cmd *cobra.Command, _ []string) error {
			account, sliceRef, err := resolvePauseScope(app, accountFlag, sliceFlag)
			if err != nil {
				return err
			}
			var st *corev1.AgentPauseState
			if err := app.WithSession(cmd.Context(), func(s clibase.Session) error {
				var err error
				st, err = s.Slice().GetAgentPauseState(s.Ctx(), &corev1.GetAgentPauseStateRequest{
					Account: account,
					Slice:   sliceRef,
				})
				return err
			}); err != nil {
				return err
			}
			return printAgentPauseState(app, *opts, st)
		},
	}
	cmd.Flags().StringVar(&accountFlag, "account", "", "account slug to inspect")
	cmd.Flags().StringVar(&sliceFlag, "slice", "", "slice ref (account/slice) to inspect (defaults to current workspace)")
	return cmd
}
