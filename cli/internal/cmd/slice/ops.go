package slice

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func runCreate(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, sliceRef string, includedPaths []string, mkdir bool, visibility string, requiredApprovals, requiredHumanApprovals int, approvers, description string) error {
	includedPaths, err := expandSliceIncludedPaths(includedPaths)
	if err != nil {
		return err
	}
	if requiredApprovals < 0 {
		return clibase.UserError("invalid_args", "required approvals must be zero or greater", "Pass --required-approvals 0 or higher.")
	}
	if requiredHumanApprovals < 0 {
		return clibase.UserError("invalid_args", "required human approvals must be zero or greater", "Pass --required-human-approvals 0 or higher.")
	}
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		if len(includedPaths) == 0 {
			includedPaths = defaultSliceIncludedPaths(ref)
		}
		createReq := &corev1.CreateSliceRequest{
			Ref:                    ref,
			IncludedPaths:          includedPaths,
			Visibility:             visibility,
			RequiredApprovals:      int32(requiredApprovals),
			RequiredHumanApprovals: int32(requiredHumanApprovals),
			Approvers:              strings.TrimSpace(approvers),
			Description:            description,
		}
		slice, err := s.Slice().CreateSlice(s.Ctx(), createReq)
		if err != nil {
			message := grpcstatus.Convert(err).Message()
			if grpcstatus.Code(err) == codes.FailedPrecondition && strings.Contains(message, "included path does not exist") {
				if !mkdir {
					return clibase.UserError("included_path_missing", message,
						"Pass --mkdir to create missing directories in "+ref.Account+"/home automatically, or add files there first (gs init "+ref.Account+"/home).")
				}
				if deps.MkdirMissingSlicePaths == nil {
					return clibase.UserError("internal_error", "mkdir support is not configured", "")
				}
				if mkErr := deps.MkdirMissingSlicePaths(ctx, s, ref.Account, includedPaths); mkErr != nil {
					return mkErr
				}
				slice, err = s.Slice().CreateSlice(s.Ctx(), createReq)
			}
			if err != nil {
				return err
			}
		}
		return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, ToOutput(slice), func() error {
			fmt.Fprintf(app.Stdout(), "created slice %s\n", clibase.SliceRefLabel(slice.Ref))
			if link := clibase.WebSliceResourceURL(slice.Ref); link != "" {
				fmt.Fprintf(app.Stdout(), "view: %s\n", link)
			}
			return WriteText(app.Stdout(), slice)
		})
	})
}

func runList(app clibase.App, ctx context.Context, opts clibase.Options, account string, sharedOnly, includeArchived bool) error {
	return app.WithSession(ctx, func(s clibase.Session) error {
		// Listing your own account also lists what others shared with you.
		defaultAccount := strings.TrimSpace(account) == ""
		var shared []SharedOutput
		var err error
		if sharedOnly || defaultAccount {
			if shared, err = ListShared(s.Ctx(), s.Slice()); err != nil {
				return err
			}
		}
		if sharedOnly {
			if opts.JSONOutput() {
				return app.WriteJSONOutput(opts, map[string]any{"shared": nonNilShared(shared)})
			}
			if opts.Quiet {
				return nil
			}
			if len(shared) == 0 {
				fmt.Fprintln(app.Stdout(), "no slices are shared with you")
				return nil
			}
			writeSharedSlicesText(app.Stdout(), shared)
			return nil
		}
		if strings.TrimSpace(account) == "" {
			account, err = s.DefaultAccount()
			if err != nil {
				return err
			}
		} else {
			account, err = clibase.NormalizeSlug(account, "account")
			if err != nil {
				return err
			}
		}
		slices, err := ListAllIncluding(s.Ctx(), s.Slice(), account, includeArchived)
		if err != nil {
			return err
		}
		out := make([]Output, 0, len(slices))
		for _, sl := range slices {
			out = append(out, ToOutput(sl))
		}
		if opts.JSONOutput() {
			payload := map[string]any{
				"account": account,
				"slices":  out,
			}
			if defaultAccount {
				payload["shared"] = nonNilShared(shared)
			}
			return app.WriteJSONOutput(opts, payload)
		}
		if opts.Quiet {
			return nil
		}
		if len(out) == 0 {
			fmt.Fprintf(app.Stdout(), "no slices found for account %s\n", account)
		} else {
			fmt.Fprintf(app.Stdout(), "slices for account %s:\n", account)
			for _, sl := range out {
				if sl.Archived {
					fmt.Fprintf(app.Stdout(), "  %s (archived)\n", sl.Ref)
				} else {
					fmt.Fprintf(app.Stdout(), "  %s\n", sl.Ref)
				}
				fmt.Fprintf(app.Stdout(), "    visibility: %s\n", sl.Visibility)
				fmt.Fprintf(app.Stdout(), "    included paths: %s\n", strings.Join(clibase.FormatDepotPaths(sl.IncludedPaths), ", "))
				fmt.Fprintf(app.Stdout(), "    required approvals: %d\n", sl.RequiredApprovals)
				if sl.RequiredHumanApprovals > 0 {
					fmt.Fprintf(app.Stdout(), "    required human approvals: %d\n", sl.RequiredHumanApprovals)
				}
				if sl.Approvers != "" {
					fmt.Fprintf(app.Stdout(), "    approvers: %s\n", sl.Approvers)
				}
			}
		}
		if len(shared) > 0 {
			writeSharedSlicesText(app.Stdout(), shared)
		}
		return nil
	})
}

func nonNilShared(shared []SharedOutput) []SharedOutput {
	if shared == nil {
		return []SharedOutput{}
	}
	return shared
}

func resolveSlice(app clibase.App, ctx context.Context, sliceRef string) (*corev1.Slice, error) {
	var resolved *corev1.Slice
	err := clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		sl, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{Ref: ref})
		resolved = sl
		return err
	})
	return resolved, err
}

func runInfo(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string) error {
	var out Output
	err := clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		sl, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{Ref: ref})
		if err != nil {
			return err
		}
		out = ToOutput(sl)
		if repoClient := s.Repository(); repoClient != nil {
			if status, statusErr := repoClient.GetGitImportStatus(s.Ctx(), &corev1.GetGitImportStatusRequest{
				Slice:     sl.GetRef(),
				TargetRef: model.DefaultTargetRef,
			}); statusErr == nil && status.GetFound() {
				out.GitImport = gitImportStatusToOutput(status)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, out, func() error {
		return WriteOutputText(app.Stdout(), out)
	})
}

func runPaths(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string) error {
	sl, err := resolveSlice(app, ctx, sliceRef)
	if err != nil {
		return err
	}
	out := ToOutput(sl)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{
			"ref":            out.Ref,
			"included_paths": out.IncludedPaths,
		})
	}
	if opts.Quiet {
		return nil
	}
	for _, p := range out.IncludedPaths {
		fmt.Fprintln(app.Stdout(), clibase.FormatDepotPath(p))
	}
	return nil
}

func runHistory(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string, pageSize int) error {
	if pageSize < 0 {
		return clibase.UserError("invalid_args", "page size must be zero or greater", "Pass --page-size 0 or higher.")
	}
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		sl, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{Ref: ref})
		if err != nil {
			return err
		}
		res, err := s.Slice().ListSliceDefinitionVersions(s.Ctx(), &corev1.ListSliceDefinitionVersionsRequest{
			SliceId:  sl.Id,
			PageSize: int32(pageSize),
		})
		if err != nil {
			return err
		}
		versions := make([]DefinitionVersionOutput, 0, len(res.Versions))
		for _, version := range res.Versions {
			versions = append(versions, DefinitionVersionToOutput(version))
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"ref":      clibase.SliceRefLabel(sl.Ref),
				"slice_id": sl.Id,
				"versions": versions,
			})
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "history for %s:\n", clibase.SliceRefLabel(sl.Ref))
		if len(versions) == 0 {
			fmt.Fprintln(app.Stdout(), "  no definition versions")
			return nil
		}
		for _, version := range versions {
			fmt.Fprintf(app.Stdout(), "  version: %d\n", version.Version)
			fmt.Fprintf(app.Stdout(), "    definition_hash: %s\n", version.DefinitionHash)
			fmt.Fprintf(app.Stdout(), "    visibility: %s\n", version.Visibility)
			fmt.Fprintf(app.Stdout(), "    included_paths: %s\n", strings.Join(clibase.FormatDepotPaths(version.IncludedPaths), ", "))
			fmt.Fprintf(app.Stdout(), "    required_approvals: %d\n", version.RequiredApprovals)
			fmt.Fprintf(app.Stdout(), "    required_human_approvals: %d\n", version.RequiredHumanApprovals)
			if version.Approvers != "" {
				fmt.Fprintf(app.Stdout(), "    approvers: %s\n", version.Approvers)
			}
			if version.CreatedBy != "" {
				fmt.Fprintf(app.Stdout(), "    created_by: %s\n", version.CreatedBy)
			} else {
				fmt.Fprintln(app.Stdout(), "    created_by: unknown")
			}
			fmt.Fprintf(app.Stdout(), "    created_at: %s\n", version.CreatedAt)
		}
		return nil
	})
}

func runUpdate(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string, includedPaths []string, includesChanged bool, visibility string, visibilityChanged bool, requiredApprovals int, requiredApprovalsChanged bool, requiredHumanApprovals int, requiredHumanApprovalsChanged bool, approvers string, approversChanged bool, description *string, mergeOnSubmit *bool, mergeQueueMode *string) error {
	definitionChanged := includesChanged || visibilityChanged || requiredApprovalsChanged || requiredHumanApprovalsChanged || approversChanged
	if !definitionChanged && description == nil && mergeOnSubmit == nil && mergeQueueMode == nil {
		return clibase.UserError("invalid_args", "no slice updates requested", "Pass --include, --visibility, --required-approvals, --required-human-approvals, --approvers, --description, --merge-on-submit, or --merge-queue-mode.")
	}
	if requiredApprovals < 0 {
		return clibase.UserError("invalid_args", "required approvals must be zero or greater", "Pass --required-approvals 0 or higher.")
	}
	if requiredHumanApprovals < 0 {
		return clibase.UserError("invalid_args", "required human approvals must be zero or greater", "Pass --required-human-approvals 0 or higher.")
	}
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		client := s.Slice()
		callCtx := s.Ctx()
		current, err := client.ResolveSlice(callCtx, &corev1.ResolveSliceRequest{Ref: ref})
		if err != nil {
			return err
		}
		nextIncluded := append([]string{}, current.Definition.IncludedPaths...)
		if includesChanged {
			includedPaths, err = expandSliceIncludedPaths(includedPaths)
			if err != nil {
				return err
			}
			nextIncluded = includedPaths
		}
		nextVisibility := current.Definition.Visibility
		if visibilityChanged {
			nextVisibility = visibility
		}
		nextRequiredApprovals := current.Definition.RequiredApprovals
		if requiredApprovalsChanged {
			nextRequiredApprovals = int32(requiredApprovals)
		}
		nextRequiredHumanApprovals := current.Definition.RequiredHumanApprovals
		if requiredHumanApprovalsChanged {
			nextRequiredHumanApprovals = int32(requiredHumanApprovals)
		}
		nextApprovers := current.Definition.Approvers
		if approversChanged {
			nextApprovers = strings.TrimSpace(approvers)
		}
		if definitionChanged {
			_, err = client.UpdateSliceDefinition(callCtx, &corev1.UpdateSliceDefinitionRequest{
				SliceId:                current.Id,
				ExpectedDefinitionHash: current.DefinitionHash,
				Definition: &corev1.SliceDefinition{
					IncludedPaths:          nextIncluded,
					Visibility:             nextVisibility,
					RequiredApprovals:      nextRequiredApprovals,
					RequiredHumanApprovals: nextRequiredHumanApprovals,
					Approvers:              nextApprovers,
				},
			})
			if err != nil {
				return err
			}
		}
		if description != nil {
			if _, err := client.SetSliceDescription(callCtx, &corev1.SetSliceDescriptionRequest{Slice: ref, Description: *description}); err != nil {
				return err
			}
		}
		if mergeOnSubmit != nil {
			if _, err := client.SetSliceMergeOnSubmit(callCtx, &corev1.SetSliceMergeOnSubmitRequest{Slice: ref, Enabled: *mergeOnSubmit}); err != nil {
				return err
			}
		}
		if mergeQueueMode != nil {
			if _, err := client.SetSliceMergeQueueMode(callCtx, &corev1.SetSliceMergeQueueModeRequest{Slice: ref, Mode: *mergeQueueMode}); err != nil {
				return err
			}
		}
		updated, err := client.ResolveSlice(callCtx, &corev1.ResolveSliceRequest{Ref: ref})
		if err != nil {
			return err
		}
		return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, ToOutput(updated), func() error {
			fmt.Fprintf(app.Stdout(), "updated slice %s\n", clibase.SliceRefLabel(updated.Ref))
			if link := clibase.WebSliceResourceURL(updated.Ref); link != "" {
				fmt.Fprintf(app.Stdout(), "view: %s\n", link)
			}
			return WriteText(app.Stdout(), updated)
		})
	})
}

func runDelete(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string, yes bool) error {
	if !yes {
		return clibase.UserError("confirmation_required", "slice deletion requires --yes", "Run gs slice delete "+sliceRef+" --yes to confirm.")
	}
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		sl, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{Ref: ref})
		if err != nil {
			return err
		}
		deleted, err := s.Slice().DeleteSlice(s.Ctx(), &corev1.DeleteSliceRequest{SliceId: sl.Id})
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"slice_id":     sl.Id,
				"ref":          clibase.SliceRefLabel(sl.Ref),
				"history_kept": deleted.GetHistoryKept(),
			})
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "deleted slice %s\n", clibase.SliceRefLabel(sl.Ref))
		if deleted.GetHistoryKept() {
			fmt.Fprintln(app.Stdout(), "its changesets remain, so its history stays readable on the paths it covered; the name stays reserved")
		}
		return nil
	})
}

func runSetCIDaemon(app clibase.App, ctx context.Context, opts clibase.Options, sliceRef string, daemonID string, add, remove bool) error {
	return clibase.WithSliceSession(app, ctx, sliceRef, false, func(s clibase.Session, ref *corev1.SliceRef) error {
		resolvedID := strings.TrimSpace(daemonID)
		if resolvedID != "" && s.Runner() != nil {
			if list, lerr := s.Runner().ListRunners(s.Ctx(), &corev1.ListRunnersRequest{ForSlice: ref}); lerr == nil && list != nil {
				id, rerr := clibase.ResolveRunnerSelector(list.GetRunners(), resolvedID, ref.GetAccount())
				if rerr != nil {
					return rerr
				}
				resolvedID = id
			}
		}
		_, err := s.Runner().SetSliceRunnerPool(s.Ctx(), &corev1.SetSliceRunnerPoolRequest{
			Slice:    ref,
			RunnerId: resolvedID,
			Add:      add,
			Remove:   remove,
		})
		if grpcstatus.Code(err) == codes.NotFound && (strings.Contains(err.Error(), "daemon not found") || strings.Contains(err.Error(), "runner not found")) {
			return clibase.UserError("daemon_not_found", "there is no runner "+daemonID+" that you can use", "A runner executes a slice's checks and holds its secrets, so you can name the runners you registered or that belong to an account you own or administer, and the runners their owners exposed to this slice. gs runner status --slice "+sliceRef+" lists them; the owner of any other runner can expose it with gs runner expose <runner> "+sliceRef+".")
		}
		if err != nil {
			return err
		}
		updated, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{Ref: ref})
		if err != nil {
			return err
		}
		return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, ToOutput(updated), func() error {
			fmt.Fprintf(app.Stdout(), "updated slice %s\n", clibase.SliceRefLabel(updated.Ref))
			return WriteText(app.Stdout(), updated)
		})
	})
}
