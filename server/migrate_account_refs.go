package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitcompat"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
)

// AccountRefMigrationCommandOptions configures the gitslice-server
// -migrate-account-refs and -rollback-account-ref subcommands.
type AccountRefMigrationCommandOptions struct {
	Account       string
	All           bool
	Exclude       []string
	Apply         bool
	Verify        bool
	VerifyRebuild bool
	JSON          bool
	Rollback      bool
}

// AccountRefMigrationItem reports the outcome for a single account.
type AccountRefMigrationItem struct {
	Account             string                             `json:"account"`
	Tier                string                             `json:"tier,omitempty"`
	Result              *storage.AccountRefMigrationResult `json:"result,omitempty"`
	IntegrityOK         *bool                              `json:"integrity_ok,omitempty"`
	RebuildVerified     bool                               `json:"rebuild_verified,omitempty"`
	PreGitHeads         map[string]string                  `json:"pre_git_heads,omitempty"`
	PostGitHeads        map[string]string                  `json:"post_git_heads,omitempty"`
	ProjectorReconciled bool                               `json:"projector_reconciled,omitempty"`
	Error               string                             `json:"error,omitempty"`
}

// AccountRefMigrationReport is the structured summary printed by
// MigrateAccountRefs and RollbackAccountRef.
type AccountRefMigrationReport struct {
	Mode           string                         `json:"mode"`
	Apply          bool                           `json:"apply"`
	Verify         bool                           `json:"verify"`
	LegacyAccounts []storage.LegacyAccountSummary `json:"legacy_accounts,omitempty"`
	Items          []AccountRefMigrationItem      `json:"items"`
}

// RunAccountRefMigrationCommand executes -migrate-account-refs or
// -rollback-account-ref using the server's standard production configuration
// (DatabaseURL + ObjectStore/R2 + packed store + treestore).
func RunAccountRefMigrationCommand(ctx context.Context, cfg Config, opts AccountRefMigrationCommandOptions, out io.Writer) (*AccountRefMigrationReport, error) {
	if out == nil {
		out = os.Stdout
	}
	if opts.Rollback {
		return runRollbackAccountRefCommand(ctx, cfg, opts, out)
	}
	return runMigrateAccountRefsCommand(ctx, cfg, opts, out)
}

func runMigrateAccountRefsCommand(ctx context.Context, cfg Config, opts AccountRefMigrationCommandOptions, out io.Writer) (report *AccountRefMigrationReport, err error) {
	inf, err := openInfra(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := inf.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	pgDB, ok := inf.db.(storage.AccountRefMigrator)
	if !ok {
		return nil, fmt.Errorf("account-ref migration requires SQL backend, got %T", inf.db)
	}

	excludeSet := map[string]bool{}
	for _, ex := range opts.Exclude {
		for _, part := range strings.Split(ex, ",") {
			if slug := strings.TrimSpace(part); slug != "" {
				excludeSet[slug] = true
			}
		}
	}

	var targets []string
	tierBySlug := map[string]string{}
	report = &AccountRefMigrationReport{
		Mode:   "migrate",
		Apply:  opts.Apply,
		Verify: opts.Verify,
	}

	if opts.All {
		legacy, err := pgDB.ListLegacyAccounts(ctx)
		if err != nil {
			return nil, fmt.Errorf("list legacy accounts: %w", err)
		}
		report.LegacyAccounts = legacy
		for _, acct := range legacy {
			if excludeSet[acct.Slug] {
				continue
			}
			targets = append(targets, acct.Slug)
			tierBySlug[acct.Slug] = acct.Tier
		}
	} else {
		slug := strings.TrimSpace(opts.Account)
		if slug == "" {
			return nil, fmt.Errorf("either -migrate-account <slug> or -migrate-all is required")
		}
		targets = []string{slug}
	}

	var firstErr error
	for _, slug := range targets {
		item := AccountRefMigrationItem{
			Account: slug,
			Tier:    tierBySlug[slug],
		}

		// When -verify is enabled and we are applying, compute pre-migration
		// projected Git HEADs for all slices of the account using an isolated
		// temporary cache directory (skipMirror=true; never touches remotes).
		var preHeads map[string]string
		if opts.Apply && opts.Verify {
			var projErr error
			preHeads, projErr = computeAccountSliceGitHeads(ctx, inf, slug)
			if projErr != nil {
				item.Error = fmt.Sprintf("pre-migration git projection failed: %v", projErr)
				report.Items = append(report.Items, item)
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %s", slug, item.Error)
				}
				continue
			}
			item.PreGitHeads = preHeads
		}

		res, migErr := pgDB.MigrateAccountRef(ctx, slug, storage.MigrateAccountRefOptions{
			DryRun:               !opts.Apply,
			PreMigrationGitHeads: preHeads,
		})
		item.Result = res
		if migErr != nil {
			item.Error = migErr.Error()
			report.Items = append(report.Items, item)
			if firstErr == nil {
				firstErr = fmt.Errorf("migrate %s: %w", slug, migErr)
			}
			continue
		}

		if opts.Apply && opts.Verify && res != nil && (res.State == "migrated" || res.State == "already_migrated") {
			// 1. Scoped integrity verification on the migrated account ref.
			intReport, intErr := pgDB.VerifyAccountRef(ctx, slug, nil)
			intOK := intErr == nil && intReport.OK()
			item.IntegrityOK = &intOK
			if intErr != nil {
				item.Error = fmt.Sprintf("verify account ref failed: %v", intErr)
				report.Items = append(report.Items, item)
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %s", slug, item.Error)
				}
				continue
			}

			// 2. Post-migration projected Git HEAD equality check.
			postHeads, projErr := computeAccountSliceGitHeads(ctx, inf, slug)
			if projErr != nil {
				item.Error = fmt.Sprintf("post-migration git projection failed: %v", projErr)
				report.Items = append(report.Items, item)
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %s", slug, item.Error)
				}
				continue
			}
			item.PostGitHeads = postHeads
			if err := compareProjectedGitHeads(preHeads, postHeads); err != nil {
				item.Error = fmt.Sprintf("git projection SHA mismatch: %v", err)
				report.Items = append(report.Items, item)
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %s", slug, item.Error)
				}
				continue
			}

			// 3. Optional strict derived-index rebuild verification (rehearsals).
			if opts.VerifyRebuild {
				if rbErr := pgDB.RebuildAccountDerivedIndexes(ctx, res.TargetRef); rbErr != nil {
					item.Error = fmt.Sprintf("rebuild derived indexes failed: %v", rbErr)
					report.Items = append(report.Items, item)
					if firstErr == nil {
						firstErr = fmt.Errorf("%s: %s", slug, item.Error)
					}
					continue
				}
				postRebuildReport, postRebuildErr := pgDB.VerifyAccountRef(ctx, slug, nil)
				if postRebuildErr != nil || !postRebuildReport.OK() {
					item.Error = fmt.Sprintf("verify account ref after rebuild failed: %v", postRebuildErr)
					report.Items = append(report.Items, item)
					if firstErr == nil {
						firstErr = fmt.Errorf("%s: %s", slug, item.Error)
					}
					continue
				}
				item.RebuildVerified = true
			}

			// 4. Reconcile FileProjectors on the new per-account ref (no mirror pushes).
			if err := reconcileMigratedAccountRefProjectors(ctx, inf, res.TargetRef); err != nil {
				slog.Warn("post-migration projector reconciliation warning", "account", slug, "ref", res.TargetRef, "error", err)
			} else {
				item.ProjectorReconciled = true
			}
		}

		report.Items = append(report.Items, item)
	}

	if err := writeAccountRefMigrationReport(out, report, opts.JSON); err != nil {
		return report, err
	}
	return report, firstErr
}

func runRollbackAccountRefCommand(ctx context.Context, cfg Config, opts AccountRefMigrationCommandOptions, out io.Writer) (report *AccountRefMigrationReport, err error) {
	slug := strings.TrimSpace(opts.Account)
	if slug == "" {
		return nil, fmt.Errorf("-migrate-account <slug> is required for -rollback-account-ref")
	}
	inf, err := openInfra(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := inf.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	pgDB, ok := inf.db.(storage.AccountRefMigrator)
	if !ok {
		return nil, fmt.Errorf("account-ref rollback requires SQL backend, got %T", inf.db)
	}

	report = &AccountRefMigrationReport{
		Mode:   "rollback",
		Apply:  opts.Apply,
		Verify: opts.Verify,
	}
	item := AccountRefMigrationItem{Account: slug}
	res, rbErr := pgDB.RollbackAccountRef(ctx, slug, !opts.Apply)
	item.Result = res
	if rbErr != nil {
		item.Error = rbErr.Error()
	}
	report.Items = append(report.Items, item)
	if err := writeAccountRefMigrationReport(out, report, opts.JSON); err != nil {
		return report, err
	}
	return report, rbErr
}

func computeAccountSliceGitHeads(ctx context.Context, inf *infra, accountSlug string) (map[string]string, error) {
	var allSlices []*corev1.Slice
	cursor := ""
	for {
		page, nextCursor, err := inf.db.Slices().ListSorted(ctx, accountSlug, "", "", cursor, 200, false, storage.SliceSortName)
		if err != nil {
			return nil, err
		}
		allSlices = append(allSlices, page...)
		if nextCursor == "" || len(page) == 0 {
			break
		}
		cursor = nextCursor
	}
	heads := make(map[string]string, len(allSlices))
	if len(allSlices) == 0 {
		return heads, nil
	}
	tmpCache, err := os.MkdirTemp("", "gitslice-migrate-git-verify-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpCache)

	proj, err := gitcompat.NewProjector(gitcompat.ProjectorStores{
		Auth:       inf.db.Auth(),
		Repository: inf.db.Repository(),
		Slices:     inf.db.Slices(),
		Blobs:      inf.db.Blobs(),
	}, inf.objectStore, tmpCache)
	if err != nil {
		return nil, err
	}
	for _, sl := range allSlices {
		if sl == nil || sl.GetRef() == nil {
			continue
		}
		sliceSlug := sl.GetRef().GetSlice()
		head, err := proj.ProjectSliceHead(ctx, accountSlug, sliceSlug)
		if err != nil {
			return nil, fmt.Errorf("slice %s/%s: %w", accountSlug, sliceSlug, err)
		}
		heads[sliceSlug] = head
	}
	return heads, nil
}

func compareProjectedGitHeads(pre, post map[string]string) error {
	for sliceSlug, preHead := range pre {
		postHead, ok := post[sliceSlug]
		if !ok {
			return fmt.Errorf("slice %s missing post-migration projection (pre=%s)", sliceSlug, preHead)
		}
		if preHead != postHead {
			return fmt.Errorf("slice %s Git HEAD changed: pre=%s post=%s", sliceSlug, preHead, postHead)
		}
	}
	for sliceSlug, postHead := range post {
		if _, ok := pre[sliceSlug]; !ok {
			return fmt.Errorf("unexpected extra slice %s post-migration (post=%s)", sliceSlug, postHead)
		}
	}
	return nil
}

func reconcileMigratedAccountRefProjectors(ctx context.Context, inf *infra, targetRef string) error {
	if inf.db.Projectors() == nil {
		return nil
	}
	runner := projector.NewRunner(projector.Config{
		Repo:        inf.db.Repository(),
		Checkpoints: inf.db.Projectors(),
	})
	runner.Register(&service.SliceManifestProjector{
		Auth:       inf.db.Auth(),
		Repository: inf.db.Repository(),
		Slices:     inf.db.Slices(),
		Objects:    inf.objectStore,
		Mirrors:    inf.db.GitMirrors(),
	})
	autoEngine := automations.NewEngine(automations.Stores{
		Auth:        inf.db.Auth(),
		Automations: inf.db.Automations(),
	}, automations.Options{
		Tree: service.TreeFiles{Repository: inf.db.Repository(), Objects: inf.objectStore},
	})
	runner.Register(autoEngine.NewTriggerProjector())
	_, err := runner.Reconcile(ctx, "", targetRef)
	return err
}

func writeAccountRefMigrationReport(out io.Writer, report *AccountRefMigrationReport, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	mode := report.Mode
	if !report.Apply {
		mode += " (dry-run)"
	}
	fmt.Fprintf(out, "Account ref %s: %d account(s)\n", mode, len(report.Items))
	for _, item := range report.Items {
		state := "error"
		extra := ""
		if item.Result != nil {
			state = item.Result.State
			if item.Result.ForkCommitID != "" {
				extra = fmt.Sprintf(" fork=%s drafts=%d stacks=%d imports=%d",
					item.Result.ForkCommitID,
					len(item.Result.RetargetedChangesetIDs),
					len(item.Result.RetargetedStackIDs),
					len(item.Result.RetargetedGitImportIDs),
				)
			}
			if len(item.Result.PreflightBlockers) > 0 {
				extra += fmt.Sprintf(" blockers=[%s]", strings.Join(item.Result.PreflightBlockers, "; "))
			}
		}
		if item.IntegrityOK != nil {
			extra += fmt.Sprintf(" verify=%v", *item.IntegrityOK)
		}
		if item.Error != "" {
			extra += " error=" + item.Error
		}
		fmt.Fprintf(out, "  %-24s state=%-16s%s\n", item.Account, state, extra)
	}
	return nil
}
