package secret

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// NewSliceCommand builds `gs slice secret` (attached under `gs slice` via Deps).
func NewSliceCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	sliceSecretCmd := &cobra.Command{
		Use:   "secret",
		Short: "Manage the CI secrets of one slice",
		Long: "These commands manage the secrets that reach one slice. A secret shared with other slices,\n" +
			"or with every slice of the account, is managed with gs secret.",
		RunE: clibase.RequireSubcommand("slice secret"),
	}
	clibase.MarkSchemaGroup(sliceSecretCmd)

	sliceSecretSetCmd := &cobra.Command{
		Use:   "set <slice|account:slice> <NAME> [value]",
		Short: "Set a CI secret of this slice only, reading the value from stdin",
		Args:  clibase.RangeArgs(2, 3, "gs slice secret set <slice|account:slice> <NAME> < value"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 3 {
				fmt.Fprintln(cmd.ErrOrStderr(), "note: a value on the command line is kept in shell history; pipe it in instead: printf %s \"$VALUE\" | gs slice secret set "+args[0]+" "+args[1])
				return runSliceSecretSet(app, cmd.Context(), *opts, args[0], args[1], &args[2])
			}
			return runSliceSecretSet(app, cmd.Context(), *opts, args[0], args[1], nil)
		},
	}

	sliceSecretRemoveCmd := &cobra.Command{
		Use:     "rm <slice|account:slice> <NAME>",
		Aliases: []string{"delete", "remove"},
		Short:   "Remove a CI secret from this slice",
		Args:    clibase.ExactArgs(2, "gs slice secret rm <slice|account:slice> <NAME>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSliceSecretRemove(app, cmd.Context(), *opts, args[0], args[1])
		},
	}

	sliceSecretListCmd := &cobra.Command{
		Use:   "ls <slice|account:slice>",
		Short: "List the names of the CI secrets that reach this slice",
		Args:  clibase.ExactArgs(1, "gs slice secret ls <slice|account:slice>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSliceSecretList(app, cmd.Context(), *opts, args[0])
		},
	}

	sliceSecretCmd.AddCommand(sliceSecretSetCmd, sliceSecretRemoveCmd, sliceSecretListCmd)
	return sliceSecretCmd
}

func runSliceSecretSet(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef, name string, valueArg *string) error {
	if !model.ValidSliceSecretName(name) {
		return clibase.UserError("invalid_secret_name", "secret name must match ^[A-Z_][A-Z0-9_]*$", "Use an environment-variable style name such as CI_TOKEN.")
	}
	var value string
	if valueArg != nil {
		value = *valueArg
	} else {
		var err error
		if value, err = ReadValue(app, name); err != nil {
			return err
		}
	}
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		_, err := s.Slice().SetSliceSecret(s.Ctx(), &corev1.SetSliceSecretRequest{
			Slice: ref,
			Name:  name,
			Value: value,
		})
		if err != nil {
			return WrapError(err)
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"slice": clibase.SliceRefLabel(ref),
				"name":  name,
				"set":   true,
			})
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "set secret %s for slice %s\n", name, clibase.SliceRefLabel(ref))
		return nil
	})
}

func runSliceSecretRemove(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef, name string) error {
	if !model.ValidSliceSecretName(name) {
		return clibase.UserError("invalid_secret_name", "secret name must match ^[A-Z_][A-Z0-9_]*$", "Use an environment-variable style name such as CI_TOKEN.")
	}
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		_, err := s.Slice().DeleteSliceSecret(s.Ctx(), &corev1.DeleteSliceSecretRequest{
			Slice: ref,
			Name:  name,
		})
		if err != nil {
			return WrapError(err)
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"slice":   clibase.SliceRefLabel(ref),
				"name":    name,
				"deleted": true,
			})
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "removed secret %s from slice %s\n", name, clibase.SliceRefLabel(ref))
		return nil
	})
}

func runSliceSecretList(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string) error {
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		res, err := s.Slice().ListSliceSecrets(s.Ctx(), &corev1.ListSliceSecretsRequest{
			Slice: ref,
		})
		if err != nil {
			return err
		}
		// With --json, account admins also learn the folders each one comes from.
		type sliceSecretOutput struct {
			Name     string   `json:"name"`
			SecretID string   `json:"secret_id"`
			Paths    []string `json:"paths"`
		}
		sources := make([]sliceSecretOutput, 0, len(res.Secrets))
		for _, secret := range res.Secrets {
			sources = append(sources, sliceSecretOutput{Name: secret.Name, SecretID: secret.SecretId, Paths: append([]string{}, secret.Paths...)})
		}
		if opts.JSONOutput() {
			out := map[string]any{"names": res.Names}
			if len(sources) > 0 {
				out["secrets"] = sources
			}
			return app.WriteJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		for _, name := range res.Names {
			fmt.Fprintln(app.Stdout(), name)
		}
		return nil
	})
}
