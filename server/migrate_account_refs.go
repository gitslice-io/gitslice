package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/paths"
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
	Account             string
	All                 bool
	Exclude             []string
	Apply               bool
	Verify              bool
	VerifyRebuild       bool
	AllowSkippedSlices  bool
	ExpectedDatabase    string
	JSON                bool
	Rollback            bool
	FailStaleGitImports bool
	MinStaleImportAge   time.Duration
}

// AccountRefMigrationItem reports the outcome for a single account.
type AccountRefMigrationItem struct {
	Account               string                               `json:"account"`
	Tier                  string                               `json:"tier,omitempty"`
	Result                *storage.AccountRefMigrationResult   `json:"result,omitempty"`
	StaleGitImports       []storage.AccountGitImportDiagnostic `json:"stale_git_imports,omitempty"`
	IntegrityOK           *bool                                `json:"integrity_ok,omitempty"`
	RebuildVerified       bool                                 `json:"rebuild_verified,omitempty"`
	PreGitHeads           map[string]string                    `json:"pre_git_heads,omitempty"`
	PostGitHeads          map[string]string                    `json:"post_git_heads,omitempty"`
	TreeVerifiedSlices    []string                             `json:"tree_verified_slices,omitempty"`
	SkippedSlices         []string                             `json:"skipped_slices,omitempty"`
	ProjectorReconciled   bool                                 `json:"projector_reconciled,omitempty"`
	VerificationPersisted bool                                 `json:"verification_persisted,omitempty"`
	Error                 string                               `json:"error,omitempty"`
}

// AccountRefMigrationReport is the structured summary printed by
// MigrateAccountRefs and RollbackAccountRef.
type AccountRefMigrationReport struct {
	Mode                 string                            `json:"mode"`
	Apply                bool                              `json:"apply"`
	Verify               bool                              `json:"verify"`
	LegacyAccounts       []storage.LegacyAccountSummary    `json:"legacy_accounts,omitempty"`
	ProjectorCheckpoints *storage.ProjectorCheckpointAudit `json:"projector_checkpoints,omitempty"`
	Items                []AccountRefMigrationItem         `json:"items"`
}

// RunAccountRefMigrationCommand executes -migrate-account-refs or
// -rollback-account-ref using the server's standard production configuration
// (DatabaseURL + ObjectStore/R2 + packed store + treestore).
func RunAccountRefMigrationCommand(ctx context.Context, cfg Config, opts AccountRefMigrationCommandOptions, out io.Writer) (*AccountRefMigrationReport, error) {
	if out == nil {
		out = os.Stdout
	}
	if opts.FailStaleGitImports {
		return runFailStaleGitImportsCommand(ctx, cfg, opts, out)
	}
	if opts.Rollback {
		return runRollbackAccountRefCommand(ctx, cfg, opts, out)
	}
	return runMigrateAccountRefsCommand(ctx, cfg, opts, out)
}

func runMigrateAccountRefsCommand(ctx context.Context, cfg Config, opts AccountRefMigrationCommandOptions, out io.Writer) (report *AccountRefMigrationReport, err error) {
	// Always force primary database reads during migration, verification, and
	// rollback so read-replica lag can never skew Git projection or integrity checks.
	cfg.Storage.ReadDatabaseURL = ""
	if strings.TrimSpace(opts.ExpectedDatabase) != "" {
		cfg.Storage.ExpectedDatabase = strings.TrimSpace(opts.ExpectedDatabase)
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
		return nil, fmt.Errorf("account-ref migration requires SQL backend, got %T", inf.db)
	}
	if err := verifyExpectedDatabase(ctx, pgDB, opts.ExpectedDatabase); err != nil {
		return nil, err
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
		if !opts.Apply {
			cpAudit, cpErr := pgDB.AuditProjectorCheckpoints(ctx, []string{
				service.SliceManifestProjectorName,
				automations.TriggerProjectorName,
			})
			if cpErr != nil {
				return nil, fmt.Errorf("audit projector checkpoints: %w", cpErr)
			}
			report.ProjectorCheckpoints = cpAudit
		}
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
	for idx, slug := range targets {
		acctStarted := time.Now()
		item := AccountRefMigrationItem{
			Account: slug,
			Tier:    tierBySlug[slug],
		}
		if opts.Apply {
			slog.Info("account-ref migration starting", "index", idx+1, "total", len(targets), "account", slug, "tier", item.Tier)
		}

		// When -verify is enabled and we are applying, compute pre-migration
		// projected Git HEADs for all slices of the account using an isolated
		// temporary cache directory (skipMirror=true; never touches remotes).
		// Reusing the same isolated temp cache for post-migration lets
		// gitcompat verify C_fork incrementally against the exact pre-migration
		// slice tree without downloading all historical blobs from R2 twice.
		var (
			preHeads        map[string]string
			preTreeVerified []string
			preSkipped      []string
			verifyCache     string
			cleanupCache    func()
			alreadyMigrated bool
		)
		if opts.Apply && opts.Verify {
			if curRef, refErr := storage.ResolveAccountTargetRef(ctx, inf.db.Auth(), slug); refErr == nil && curRef == storage.AccountMainRef(slug) {
				alreadyMigrated = true
			}
		}
		if opts.Apply && opts.Verify && !alreadyMigrated {
			tmpCache, tmpErr := os.MkdirTemp("", "gitslice-migrate-git-verify-*")
			if tmpErr != nil {
				item.Error = fmt.Sprintf("create verify git cache: %v", tmpErr)
				report.Items = append(report.Items, item)
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %s", slug, item.Error)
				}
				continue
			}
			verifyCache = tmpCache
			cleanupCache = func() { _ = os.RemoveAll(tmpCache) }

			preStarted := time.Now()
			var projErr error
			preHeads, preTreeVerified, preSkipped, projErr = computeAccountSliceGitHeads(ctx, inf, slug, verifyCache, nil)
			if projErr != nil {
				cleanupCache()
				item.Error = fmt.Sprintf("pre-migration git projection failed: %v", projErr)
				report.Items = append(report.Items, item)
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %s", slug, item.Error)
				}
				continue
			}
			item.PreGitHeads = preHeads
			item.TreeVerifiedSlices = preTreeVerified
			item.SkippedSlices = preSkipped
			if !opts.AllowSkippedSlices && len(preSkipped) > 0 {
				cleanupCache()
				item.Error = fmt.Sprintf("pre-migration git verification skipped oversized unmirrored slice(s): %s (rerun with explicit -allow-skipped-slices only after independent verification)", strings.Join(preSkipped, ", "))
				report.Items = append(report.Items, item)
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %s", slug, item.Error)
				}
				continue
			}
			slog.Info("account-ref pre-git-heads complete", "account", slug, "slices", len(preHeads), "tree_verified", len(preTreeVerified), "skipped", len(preSkipped), "elapsed", time.Since(preStarted).Round(time.Millisecond).String())
		}

		migStarted := time.Now()
		res, migErr := pgDB.MigrateAccountRef(ctx, slug, storage.MigrateAccountRefOptions{
			DryRun:               !opts.Apply,
			PreMigrationGitHeads: preHeads,
		})
		item.Result = res
		if migErr != nil {
			if cleanupCache != nil {
				cleanupCache()
			}
			item.Error = migErr.Error()
			report.Items = append(report.Items, item)
			if firstErr == nil {
				firstErr = fmt.Errorf("migrate %s: %w", slug, migErr)
			}
			continue
		}
		if !opts.Apply && !opts.All && res != nil && len(res.PreflightBlockers) > 0 {
			if cleanupCache != nil {
				cleanupCache()
			}
			item.Error = fmt.Sprintf("preflight blocked: %s", strings.Join(res.PreflightBlockers, "; "))
			report.Items = append(report.Items, item)
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %s", slug, item.Error)
			}
			continue
		}
		if opts.Apply {
			slog.Info("account-ref cutover complete", "account", slug, "state", res.State, "elapsed", time.Since(migStarted).Round(time.Millisecond).String())
		}

		if opts.Apply && opts.Verify && res != nil && (res.State == "migrated" || res.State == "already_migrated") {
			recordFailure := func(msg string) {
				item.Error = msg
				if res.MigrationID != "" {
					if recErr := pgDB.RecordAccountRefMigrationVerification(ctx, res.MigrationID, false, msg); recErr != nil {
						slog.Warn("failed to persist migration verification error", "account", slug, "migration_id", res.MigrationID, "error", recErr)
					}
				}
				report.Items = append(report.Items, item)
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %s", slug, msg)
				}
			}

			// On retry/recovery of an already-migrated account, NEVER compare
			// against freshly computed local preHeads (which would compare the
			// new ref against itself). Always verify against the journaled
			// pre-migration Git heads and require complete journal evidence.
			expectedHeads := preHeads
			if res.State == "already_migrated" {
				if cleanupCache != nil {
					cleanupCache()
					cleanupCache = nil
					verifyCache = ""
				}
				if res.MigrationID == "" || res.ForkCommitID == "" || res.PreMigrationGitHeads == nil {
					recordFailure(fmt.Sprintf("cannot verify already-migrated account %s: incomplete migration journal evidence (migration_id=%q fork_commit_id=%q)", slug, res.MigrationID, res.ForkCommitID))
					continue
				}
				expectedHeads = res.PreMigrationGitHeads
				item.PreGitHeads = expectedHeads
			}

			// 1. Scoped integrity verification on the migrated account ref.
			verStarted := time.Now()
			intReport, intErr := pgDB.VerifyAccountRef(ctx, slug, nil)
			intOK := intErr == nil && intReport.OK()
			item.IntegrityOK = &intOK
			if intErr != nil || !intReport.OK() {
				if cleanupCache != nil {
					cleanupCache()
				}
				errDetail := fmt.Sprintf("%v", intErr)
				if intErr == nil {
					errDetail = storage.IntegrityError{Findings: intReport.Findings}.Error()
				}
				recordFailure(fmt.Sprintf("verify account ref failed: %s", errDetail))
				continue
			}
			slog.Info("account-ref integrity verified", "account", slug, "elapsed", time.Since(verStarted).Round(time.Millisecond).String())

			// 1b. Verify parent-linked commit ancestry continuity so tree-verified
			// oversized slices and Git projections share identical history.
			if err := verifyForkParentLink(ctx, inf, res); err != nil {
				if cleanupCache != nil {
					cleanupCache()
				}
				recordFailure(fmt.Sprintf("verify fork parent link failed: %v", err))
				continue
			}

			// 2. Post-migration projected Git HEAD / tree-digest equality check.
			postStarted := time.Now()
			forceTree := treeVerifiedSlicesFromHeads(expectedHeads)
			postHeads, postTreeVerified, postSkipped, projErr := computeAccountSliceGitHeads(ctx, inf, slug, verifyCache, forceTree)
			if cleanupCache != nil {
				cleanupCache()
			}
			if projErr != nil {
				recordFailure(fmt.Sprintf("post-migration git projection failed: %v", projErr))
				continue
			}
			item.PostGitHeads = postHeads
			if len(postTreeVerified) > 0 {
				item.TreeVerifiedSlices = postTreeVerified
			}
			if len(postSkipped) > 0 {
				item.SkippedSlices = postSkipped
			}
			if !opts.AllowSkippedSlices && len(postSkipped) > 0 {
				recordFailure(fmt.Sprintf("post-migration git verification skipped oversized unmirrored slice(s): %s", strings.Join(postSkipped, ", ")))
				continue
			}
			if err := compareProjectedGitHeads(expectedHeads, postHeads); err != nil {
				recordFailure(fmt.Sprintf("git projection SHA mismatch: %v", err))
				continue
			}
			slog.Info("account-ref post-git-heads matched", "account", slug, "slices", len(postHeads), "tree_verified", len(postTreeVerified), "skipped", len(postSkipped), "elapsed", time.Since(postStarted).Round(time.Millisecond).String())

			// 3. Optional strict derived-index rebuild verification (rehearsals).
			if opts.VerifyRebuild {
				rebStarted := time.Now()
				if rbErr := pgDB.RebuildAccountDerivedIndexes(ctx, res.TargetRef); rbErr != nil {
					recordFailure(fmt.Sprintf("rebuild derived indexes failed: %v", rbErr))
					continue
				}
				postRebuildReport, postRebuildErr := pgDB.VerifyAccountRef(ctx, slug, nil)
				if postRebuildErr != nil || !postRebuildReport.OK() {
					errDetail := fmt.Sprintf("%v", postRebuildErr)
					if postRebuildErr == nil {
						errDetail = storage.IntegrityError{Findings: postRebuildReport.Findings}.Error()
					}
					recordFailure(fmt.Sprintf("verify account ref after rebuild failed: %s", errDetail))
					continue
				}
				item.RebuildVerified = true
				slog.Info("account-ref rebuild verified", "account", slug, "elapsed", time.Since(rebStarted).Round(time.Millisecond).String())
			}

			// 4. Reconcile FileProjectors on the new per-account ref (no mirror pushes).
			if err := reconcileMigratedAccountRefProjectors(ctx, inf, res.TargetRef, slug); err != nil {
				recordFailure(fmt.Sprintf("post-migration projector reconciliation failed: %v", err))
				continue
			}
			item.ProjectorReconciled = true

			if res.MigrationID != "" {
				if err := pgDB.RecordAccountRefMigrationVerification(ctx, res.MigrationID, true, ""); err != nil {
					recordFailure(fmt.Sprintf("persist migration verification status failed: %v", err))
					continue
				}
				item.VerificationPersisted = true
				res.VerificationStatus = "verified"
				res.VerificationError = ""
			}
		} else if cleanupCache != nil {
			cleanupCache()
		}

		if opts.Apply {
			slog.Info("account-ref migration complete", "index", idx+1, "total", len(targets), "account", slug, "elapsed", time.Since(acctStarted).Round(time.Millisecond).String())
		}
		report.Items = append(report.Items, item)
	}

	if err := writeAccountRefMigrationReport(out, report, opts.JSON); err != nil {
		return report, err
	}
	return report, firstErr
}

func runFailStaleGitImportsCommand(ctx context.Context, cfg Config, opts AccountRefMigrationCommandOptions, out io.Writer) (report *AccountRefMigrationReport, err error) {
	cfg.Storage.ReadDatabaseURL = ""
	if strings.TrimSpace(opts.ExpectedDatabase) != "" {
		cfg.Storage.ExpectedDatabase = strings.TrimSpace(opts.ExpectedDatabase)
	}
	slug := strings.TrimSpace(opts.Account)
	if slug == "" {
		return nil, fmt.Errorf("-migrate-account <slug> is required for -fail-stale-git-imports")
	}
	minAge := opts.MinStaleImportAge
	if minAge <= 0 {
		minAge = 24 * time.Hour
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
		return nil, fmt.Errorf("stale git import remediation requires SQL backend, got %T", inf.db)
	}
	if err := verifyExpectedDatabase(ctx, pgDB, opts.ExpectedDatabase); err != nil {
		return nil, err
	}

	report = &AccountRefMigrationReport{
		Mode:   "fail_stale_git_imports",
		Apply:  opts.Apply,
		Verify: false,
	}
	item := AccountRefMigrationItem{Account: slug}
	rows, failErr := pgDB.FailStaleRunningGitImports(ctx, slug, minAge, !opts.Apply)
	item.StaleGitImports = rows
	if failErr != nil {
		item.Error = failErr.Error()
	}
	report.Items = append(report.Items, item)
	if err := writeAccountRefMigrationReport(out, report, opts.JSON); err != nil {
		return report, err
	}
	return report, failErr
}

func runRollbackAccountRefCommand(ctx context.Context, cfg Config, opts AccountRefMigrationCommandOptions, out io.Writer) (report *AccountRefMigrationReport, err error) {
	cfg.Storage.ReadDatabaseURL = ""
	if strings.TrimSpace(opts.ExpectedDatabase) != "" {
		cfg.Storage.ExpectedDatabase = strings.TrimSpace(opts.ExpectedDatabase)
	}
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
	if err := verifyExpectedDatabase(ctx, pgDB, opts.ExpectedDatabase); err != nil {
		return nil, err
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
	} else if !opts.Apply && res != nil && len(res.PreflightBlockers) > 0 {
		item.Error = fmt.Sprintf("rollback preflight blocked: %s", strings.Join(res.PreflightBlockers, "; "))
		rbErr = fmt.Errorf("%s: %s", slug, item.Error)
	} else if opts.Apply && res != nil && res.State == "rolled_back" {
		if err := reconcileMigratedAccountRefProjectors(ctx, inf, res.SourceRef, slug); err != nil {
			item.Error = fmt.Sprintf("post-rollback projector reconciliation failed: %v", err)
			rbErr = fmt.Errorf("%s: %s", slug, item.Error)
		} else {
			item.ProjectorReconciled = true
		}
	}
	report.Items = append(report.Items, item)
	if err := writeAccountRefMigrationReport(out, report, opts.JSON); err != nil {
		return report, err
	}
	return report, rbErr
}

func verifyExpectedDatabase(ctx context.Context, pgDB storage.AccountRefMigrator, expected string) error {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return nil
	}
	actual, err := pgDB.CurrentDatabaseName(ctx)
	if err != nil {
		return fmt.Errorf("verify connected database name: %w", err)
	}
	if actual != expected {
		return fmt.Errorf("database safety check failed: connected to %q, expected %q", actual, expected)
	}
	return nil
}

var maxUnmirroredSliceEntitiesForGitVerify = 10000

const sliceTreeDigestPrefix = "tree-sha256:"

func treeVerifiedSlicesFromHeads(heads map[string]string) map[string]bool {
	if len(heads) == 0 {
		return nil
	}
	var out map[string]bool
	for sliceSlug, val := range heads {
		if strings.HasPrefix(val, sliceTreeDigestPrefix) {
			if out == nil {
				out = map[string]bool{}
			}
			out[sliceSlug] = true
		}
	}
	return out
}

func computeSliceTreeDigest(ctx context.Context, inf *infra, sl *corev1.Slice) (string, error) {
	targetRef, err := storage.ResolveSliceDefaultTargetRef(ctx, inf.db.Auth(), sl)
	if err != nil {
		return "", fmt.Errorf("resolve target ref: %w", err)
	}
	ref, err := inf.db.Repository().GetRef(ctx, targetRef)
	if errors.Is(err, storage.ErrNotFound) || ref == nil || strings.TrimSpace(ref.GetCommitId()) == "" {
		return sliceTreeDigestPrefix + "empty", nil
	}
	if err != nil {
		return "", fmt.Errorf("get ref %s: %w", targetRef, err)
	}
	var prefixes []string
	seenPrefix := map[string]struct{}{}
	for _, raw := range sl.GetDefinition().GetIncludedPaths() {
		canonical, err := paths.CanonicalPrefix(raw)
		if err != nil {
			return "", fmt.Errorf("canonicalize included path %q: %w", raw, err)
		}
		if _, dup := seenPrefix[canonical]; !dup {
			seenPrefix[canonical] = struct{}{}
			prefixes = append(prefixes, canonical)
		}
	}
	sort.Strings(prefixes)

	byPath := map[string]storage.FileEntry{}
	for _, prefix := range prefixes {
		files, err := inf.db.Repository().ListFiles(ctx, ref.GetCommitId(), prefix)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("list files for %s at %s: %w", prefix, ref.GetCommitId(), err)
		}
		for _, f := range files {
			byPath[f.Path] = f
		}
	}
	sortedPaths := make([]string, 0, len(byPath))
	for p := range byPath {
		sortedPaths = append(sortedPaths, p)
	}
	sort.Strings(sortedPaths)

	h := sha256.New()
	_, _ = fmt.Fprintf(h, "gitslice.slice-tree-verify.v1\x00%s\x00%d\x00", sl.GetDefinitionHash(), len(sortedPaths))
	for _, p := range sortedPaths {
		f := byPath[p]
		_, _ = fmt.Fprintf(h, "%s\x00%o\x00%d\x00%s\x00%s\n", f.Path, f.Mode, f.Size, f.BlobID, f.ContentHash)
	}
	return sliceTreeDigestPrefix + hex.EncodeToString(h.Sum(nil)), nil
}

func verifyForkParentLink(ctx context.Context, inf *infra, res *storage.AccountRefMigrationResult) error {
	if res == nil || strings.TrimSpace(res.ForkCommitID) == "" {
		return fmt.Errorf("missing fork_commit_id in migration result")
	}
	forkCommit, err := inf.db.Repository().GetCommit(ctx, res.ForkCommitID)
	if err != nil {
		return fmt.Errorf("load fork commit %s: %w", res.ForkCommitID, err)
	}
	if strings.TrimSpace(res.SourceHeadCommitID) != "" {
		parents := forkCommit.GetParentIds()
		if len(parents) != 1 || parents[0] != res.SourceHeadCommitID {
			return fmt.Errorf("fork commit %s parents=%v, want [%s]", res.ForkCommitID, parents, res.SourceHeadCommitID)
		}
	}
	curRef, err := inf.db.Repository().GetRef(ctx, res.TargetRef)
	if err != nil {
		return fmt.Errorf("load target ref %s: %w", res.TargetRef, err)
	}
	if curRef.GetCommitId() != res.ForkCommitID {
		ancestry, err := inf.db.Repository().CommitAncestry(ctx, curRef.GetCommitId(), 0)
		if err != nil {
			return fmt.Errorf("load ancestry for %s: %w", curRef.GetCommitId(), err)
		}
		found := false
		for _, id := range ancestry {
			if id == res.ForkCommitID {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("target ref %s head %s does not descend from fork commit %s", res.TargetRef, curRef.GetCommitId(), res.ForkCommitID)
		}
	}
	return nil
}

func computeAccountSliceGitHeads(ctx context.Context, inf *infra, accountSlug, cacheRoot string, forceTreeSlices map[string]bool) (map[string]string, []string, []string, error) {
	var allSlices []*corev1.Slice
	cursor := ""
	for {
		page, nextCursor, err := inf.db.Slices().ListSorted(ctx, accountSlug, "all", "", cursor, 200, false, storage.SliceSortName)
		if err != nil {
			return nil, nil, nil, err
		}
		allSlices = append(allSlices, page...)
		if nextCursor == "" || len(page) == 0 {
			break
		}
		cursor = nextCursor
	}
	heads := make(map[string]string, len(allSlices))
	if len(allSlices) == 0 {
		return heads, nil, nil, nil
	}
	if cacheRoot == "" {
		tmpCache, err := os.MkdirTemp("", "gitslice-migrate-git-verify-*")
		if err != nil {
			return nil, nil, nil, err
		}
		defer os.RemoveAll(tmpCache)
		cacheRoot = tmpCache
	}

	proj, err := gitcompat.NewProjector(gitcompat.ProjectorStores{
		Auth:       inf.db.Auth(),
		Repository: inf.db.Repository(),
		Slices:     inf.db.Slices(),
		Blobs:      inf.db.Blobs(),
	}, inf.objectStore, cacheRoot)
	if err != nil {
		return nil, nil, nil, err
	}
	var treeVerified []string
	var skipped []string
	for _, sl := range allSlices {
		if sl == nil || sl.GetRef() == nil {
			continue
		}
		sliceSlug := sl.GetRef().GetSlice()
		hasPushMirror := false
		if inf.db.GitMirrors() != nil && sl.GetId() != "" {
			if m, err := inf.db.GitMirrors().GetGitMirror(ctx, sl.GetId()); err == nil && m != nil && !m.IsFollow() {
				hasPushMirror = true
			}
		}
		useTreeDigest := false
		if !hasPushMirror && len(sl.GetDefinition().GetIncludedPaths()) > 0 {
			if forceTreeSlices[sliceSlug] {
				useTreeDigest = true
			} else {
				targetRef, refErr := storage.ResolveSliceDefaultTargetRef(ctx, inf.db.Auth(), sl)
				if refErr == nil {
					entities, entErr := inf.db.Repository().CurrentPathEntitiesByPrefixesLimited(
						ctx,
						targetRef,
						sl.GetDefinition().GetIncludedPaths(),
						maxUnmirroredSliceEntitiesForGitVerify+1,
					)
					if entErr == nil && len(entities) > maxUnmirroredSliceEntitiesForGitVerify {
						useTreeDigest = true
					}
				}
			}
		}
		if useTreeDigest {
			digest, err := computeSliceTreeDigest(ctx, inf, sl)
			if err != nil {
				return nil, treeVerified, skipped, fmt.Errorf("slice %s/%s tree digest: %w", accountSlug, sliceSlug, err)
			}
			slog.Info("verified oversized non-push-mirrored slice via cryptographic tree digest",
				"account", accountSlug,
				"slice", sliceSlug,
				"digest", digest,
				"entity_limit", maxUnmirroredSliceEntitiesForGitVerify,
			)
			heads[sliceSlug] = digest
			treeVerified = append(treeVerified, sliceSlug)
			continue
		}
		head, err := proj.ProjectSliceHead(ctx, accountSlug, sliceSlug)
		if err != nil {
			return nil, treeVerified, skipped, fmt.Errorf("slice %s/%s: %w", accountSlug, sliceSlug, err)
		}
		heads[sliceSlug] = head
	}
	return heads, treeVerified, skipped, nil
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

func reconcileMigratedAccountRefProjectors(ctx context.Context, inf *infra, targetRef, accountSlug string) error {
	if inf.db.Projectors() == nil {
		return nil
	}
	runner := projector.NewRunner(projector.Config{
		Repo:        inf.db.Repository(),
		Checkpoints: inf.db.Projectors(),
		Coordinator: inf.db.Coordinator(),
		Owner:       fmt.Sprintf("account-ref-migration-%d", os.Getpid()),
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
		Slices:      inf.db.Slices(),
		Repository:  inf.db.Repository(),
	}, automations.Options{
		Tree: service.TreeFiles{Repository: inf.db.Repository(), Objects: inf.objectStore},
	})
	runner.Register(autoEngine.NewTriggerProjector())
	const maxLeaseAttempts = 10
	for attempt := 0; attempt < maxLeaseAttempts; attempt++ {
		stats, err := runner.ReconcileAccount(ctx, targetRef, accountSlug)
		if err != nil {
			return err
		}
		if stats.RefsScanned > 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("could not acquire projector lease for %s after %d attempts", targetRef, maxLeaseAttempts)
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
		if report.Mode == "fail_stale_git_imports" {
			if item.Error == "" {
				if report.Apply {
					state = "failed_stale"
				} else {
					state = "dry_run"
				}
			}
			extra = fmt.Sprintf(" stale_imports=%d", len(item.StaleGitImports))
		}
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
