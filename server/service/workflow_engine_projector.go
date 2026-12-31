package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
)

// NewWorkflowProjector returns a commit-watermark FileProjector that compiles
// .gitslice/config.yaml and .gitslice/workflows/*.yaml into the SQL workflow catalog.
func (e *WorkflowEngine) NewWorkflowProjector() projector.FileProjector {
	return &workflowCatalogProjector{engine: e}
}

type workflowCatalogProjector struct {
	engine *WorkflowEngine
}

func (p *workflowCatalogProjector) Name() string { return WorkflowProjectorName }
func (p *workflowCatalogProjector) Version() int { return workflowProjectorVersion }

func (p *workflowCatalogProjector) MatchPath(filePath string) bool {
	clean := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(filePath), "/"))
	if strings.HasSuffix(clean, "/.gitslice/config.yaml") {
		return true
	}
	if strings.Contains(clean, "/.gitslice/workflows/") && (strings.HasSuffix(clean, ".yaml") || strings.HasSuffix(clean, ".yml")) {
		return true
	}
	if strings.Contains(clean, "/.gitslice/automations/") {
		return true
	}
	return false
}

func workflowProblemKey(folder, file, name string, idx int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d", folder, file, name, idx)))
	return "prob_" + hex.EncodeToString(sum[:20])
}

func clampVARCHAR(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

// ScanTree implements projector.FullScanProjector so full reconciliations skip
// accounts owned by per-account refs when scanning refs/global/main and avoid
// scanning the repository tree twice.
func (p *workflowCatalogProjector) ScanTree(ctx context.Context, repo storage.RepositoryStore, rootTreeID, account string) ([]string, error) {
	if repo == nil || strings.TrimSpace(rootTreeID) == "" {
		return nil, nil
	}
	var acctPrefixes []string
	if acct := strings.Trim(strings.TrimSpace(account), "/"); acct != "" {
		acctPrefixes = []string{"/" + acct}
	} else {
		roots, err := repo.ListDirectoryAtTree(ctx, rootTreeID, "/")
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range roots {
			if entry.Kind != "directory" || entry.Path == "" {
				continue
			}
			acct := projector.AccountFromPath(entry.Path)
			if acct == "" {
				continue
			}
			// On refs/global/main, skip accounts whose authoritative ref has
			// migrated to refs/accounts/<acct>/main so we neither waste I/O
			// walking frozen trees nor clobber their per-account catalog.
			if p.engine != nil && p.engine.stores.Auth != nil {
				ownerRef, rerr := storage.ResolveAccountTargetRef(ctx, p.engine.stores.Auth, acct)
				if rerr != nil && !errors.Is(rerr, storage.ErrNotFound) {
					return nil, rerr
				}
				if ownerRef != "" && ownerRef != storage.DefaultTargetRef {
					continue
				}
			}
			acctPrefixes = append(acctPrefixes, entry.Path)
		}
	}
	matched := map[string]struct{}{}
	var matchedMu sync.Mutex
	var walkTargets []string
	for _, prefix := range acctPrefixes {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		children, lerr := repo.ListDirectoryAtTree(ctx, rootTreeID, prefix)
		if errors.Is(lerr, storage.ErrNotFound) {
			continue
		}
		if lerr != nil {
			walkTargets = append(walkTargets, prefix)
			continue
		}
		for _, child := range children {
			if child.Kind == "directory" {
				walkTargets = append(walkTargets, child.Path)
			} else if p.MatchPath(child.Path) {
				matched[child.Path] = struct{}{}
			}
		}
	}
	if len(walkTargets) > 0 {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(16)
		for _, target := range walkTargets {
			target := target
			g.Go(func() error {
				var local []string
				err := repo.WalkTreeAtTree(gctx, rootTreeID, target, "", func(ent storage.TreeEntry) (bool, error) {
					if ent.Kind != "directory" && p.MatchPath(ent.Path) {
						local = append(local, ent.Path)
					}
					return true, nil
				})
				if errors.Is(err, storage.ErrNotFound) {
					return nil
				}
				if err != nil {
					return err
				}
				if len(local) > 0 {
					matchedMu.Lock()
					for _, fp := range local {
						matched[fp] = struct{}{}
					}
					matchedMu.Unlock()
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(matched))
	for fp := range matched {
		out = append(out, fp)
	}
	sort.Strings(out)
	return out, nil
}

func (p *workflowCatalogProjector) Project(ctx context.Context, req projector.ProjectRequest) error {
	if p.engine == nil || p.engine.stores.Workflows == nil || p.engine.stores.Repository == nil {
		return nil
	}
	targetRef := strings.TrimSpace(req.Ref)
	if targetRef == "" {
		targetRef = storage.DefaultTargetRef
	}
	accountsSet := map[string]struct{}{}
	matchedByAcct := map[string][]string{}
	if acct := strings.TrimSpace(req.Account); acct != "" {
		accountsSet[acct] = struct{}{}
	}
	for _, fp := range req.ChangedPaths {
		if acct := projector.AccountFromPath(fp); acct != "" {
			if req.Account == "" || req.Account == acct {
				accountsSet[acct] = struct{}{}
				matchedByAcct[acct] = append(matchedByAcct[acct], fp)
			}
		}
	}
	for _, fp := range req.RemovedPaths {
		if acct := projector.AccountFromPath(fp); acct != "" {
			if req.Account == "" || req.Account == acct {
				accountsSet[acct] = struct{}{}
			}
		}
	}
	accounts := make([]string, 0, len(accountsSet))
	for acct := range accountsSet {
		accounts = append(accounts, acct)
	}
	sort.Strings(accounts)

	for _, acct := range accounts {
		if p.engine.stores.Auth != nil {
			ownerRef, err := storage.ResolveAccountTargetRef(ctx, p.engine.stores.Auth, acct)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			if ownerRef != "" && ownerRef != targetRef {
				continue
			}
		}
		acctCtx := storage.WithExpectedAccountRef(ctx, acct, targetRef)
		prefetched := matchedByAcct[acct]
		usePrefetched := req.Full && req.ChangedPaths != nil
		if err := p.projectAccount(acctCtx, acct, targetRef, req.CommitID, req.RootTreeID, usePrefetched, prefetched); err != nil {
			return err
		}
	}
	return nil
}

func (p *workflowCatalogProjector) projectAccount(ctx context.Context, account, ref, commitID, rootTreeID string, usePrefetched bool, prefetchedPaths []string) error {
	folderSet := map[string]struct{}{}
	if usePrefetched {
		for _, fp := range prefetchedPaths {
			if !p.MatchPath(fp) {
				continue
			}
			if idx := strings.Index(fp, "/.gitslice/"); idx > 0 {
				folderSet[fp[:idx]] = struct{}{}
			}
		}
	} else {
		err := p.engine.stores.Repository.WalkTreeAtTree(ctx, rootTreeID, "/"+account, "", func(ent storage.TreeEntry) (bool, error) {
			if ent.Kind == "directory" || !p.MatchPath(ent.Path) {
				return true, nil
			}
			if idx := strings.Index(ent.Path, "/.gitslice/"); idx > 0 {
				folderSet[ent.Path[:idx]] = struct{}{}
			}
			return true, nil
		})
		if errors.Is(err, storage.ErrNotFound) {
			return p.engine.stores.Workflows.ReplaceAccountCatalog(ctx, account, storage.WorkflowCatalogSnapshot{
				SourceRef:        ref,
				DefinitionCommit: commitID,
			})
		}
		if err != nil {
			return err
		}
	}
	folders := make([]string, 0, len(folderSet))
	for f := range folderSet {
		folders = append(folders, f)
	}
	sort.Strings(folders)

	now := time.Now().UTC()
	snap := storage.WorkflowCatalogSnapshot{
		SourceRef:        ref,
		DefinitionCommit: commitID,
	}
	for _, folder := range folders {
		cf, loadErr := workflowspec.LoadFolder(ctx, p.engine.tree, rootTreeID, account, folder, workflowspec.ErrNotFound)
		if loadErr != nil {
			cfgFile := folder + "/.gitslice/config.yaml"
			snap.Problems = append(snap.Problems, storage.WorkflowDefinitionProblemRecord{
				AccountID:        account,
				ProblemKey:       workflowProblemKey(folder, cfgFile, "load", 0),
				Folder:           clampVARCHAR(folder, 255),
				ConfigFile:       clampVARCHAR(cfgFile, 512),
				Message:          loadErr.Error(),
				DefinitionCommit: commitID,
				UpdatedAt:        now,
			})
			continue
		}
		if cf == nil {
			continue
		}
		for i, prob := range cf.Problems {
			snap.Problems = append(snap.Problems, storage.WorkflowDefinitionProblemRecord{
				AccountID:        account,
				ProblemKey:       workflowProblemKey(prob.Folder, prob.File, prob.Name, i),
				Folder:           clampVARCHAR(prob.Folder, 255),
				ConfigFile:       clampVARCHAR(prob.File, 512),
				Name:             clampVARCHAR(prob.Name, 128),
				Message:          prob.Message,
				DefinitionCommit: commitID,
				UpdatedAt:        now,
			})
		}
		names := make([]string, 0, len(cf.Workflows))
		for k := range cf.Workflows {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			wf := cf.Workflows[k]
			revDigest := workflowspec.ComputeRevisionDigest(&wf)
			wf.RevisionDigest = revDigest
			specBytes, _ := json.Marshal(wf)

			var targetSliceID, targetSliceHandle, bindingStatus string
			var sliceVersion int64
			var scopeHash string
			if strings.TrimSpace(wf.Slice) != "" && p.engine.stores.Slices != nil {
				acct, slug, ok := strings.Cut(strings.TrimSpace(wf.Slice), "/")
				if ok && strings.EqualFold(acct, account) {
					if sl, serr := p.engine.stores.Slices.Resolve(ctx, &corev1.SliceRef{Account: acct, Slice: slug}); serr == nil && sl != nil {
						targetSliceID = sl.GetId()
						targetSliceHandle = acct + "/" + slug
						sliceVersion = sl.GetDefinition().GetVersion()
						if prefs, perr := normalizeSliceCheckoutPrefixes(account, sl.GetDefinition().GetIncludedPaths()); perr == nil {
							scopeHash = computeCheckoutScopeHash(prefs)
						}
						bindingStatus = "bound"
					} else {
						bindingStatus = "unresolved"
					}
				}
			}
			authDigest := computeWorkflowAuthorityDigest(&wf, targetSliceID, sliceVersion, scopeHash)

			wfID := clampVARCHAR(wf.ID, 191)
			snap.Revisions = append(snap.Revisions, storage.WorkflowRevisionRecord{
				RevisionDigest:   revDigest,
				AccountID:        account,
				WorkflowID:       wfID,
				CompiledSpecJSON: string(specBytes),
				AuthorityDigest:  authDigest,
				CreatedAt:        now,
			})

			hasManual, hasSched, hasWebhook := false, false, false
			seenTriggerKinds := map[string]struct{}{}
			for _, tr := range wf.Triggers {
				if _, dup := seenTriggerKinds[tr.Event]; !dup {
					seenTriggerKinds[tr.Event] = struct{}{}
					snap.Triggers = append(snap.Triggers, storage.WorkflowDefinitionTriggerRecord{
						AccountID:  account,
						WorkflowID: wfID,
						EventKind:  clampVARCHAR(tr.Event, 64),
						Folder:     clampVARCHAR(wf.Folder, 255),
					})
				}
				if tr.Event == "manual" {
					hasManual = true
				}
				if tr.Event == "schedule" && !hasSched {
					hasSched = true
					snap.Schedules = append(snap.Schedules, storage.WorkflowScheduleRecord{
						AccountID:    account,
						WorkflowID:   wfID,
						Folder:       clampVARCHAR(wf.Folder, 255),
						CronExpr:     clampVARCHAR(tr.Cron, 128),
						Timezone:     clampVARCHAR(firstNonEmptyString(tr.Timezone, "UTC"), 64),
						MissedPolicy: clampVARCHAR(firstNonEmptyString(tr.MissedPolicy, "skip"), 16),
						NextFireAt:   nextCronFire(tr.Cron, tr.Timezone, now),
						ScheduleGen:  1,
						UpdatedAt:    now,
					})
				}
				if tr.Event == "webhook" && !hasWebhook {
					hasWebhook = true
					snap.InboundWebhooks = append(snap.InboundWebhooks, storage.WorkflowInboundWebhookRecord{
						AccountID:         account,
						WorkflowID:        wfID,
						Folder:            clampVARCHAR(wf.Folder, 255),
						SecretName:        clampVARCHAR(tr.WebhookSecret, 128),
						SignatureHeader:   clampVARCHAR(tr.SignatureHeader, 128),
						SignatureScheme:   clampVARCHAR(tr.SignatureScheme, 32),
						DeliveryIDHeader:  clampVARCHAR(tr.DeliveryIDHeader, 128),
						RequireDeliveryID: tr.RequireDeliveryID,
						DedupeTTLSec:      tr.DedupeTTLSec,
						UpdatedAt:         now,
					})
				}
			}

			for _, chk := range wf.Checks {
				snap.Checks = append(snap.Checks, storage.WorkflowDefinitionCheckRecord{
					AccountID:    account,
					WorkflowID:   wfID,
					CheckKey:     clampVARCHAR(chk.Key, 191),
					Folder:       clampVARCHAR(wf.Folder, 255),
					ProducerMode: string(chk.ProducerMode),
					Required:     chk.Required,
					LocalCI:      string(chk.LocalCI),
				})
			}

			origin := "workflow_file"
			if wf.SourceOrigin == "checks_sugar" {
				origin = "config_checks"
			}
			snap.Definitions = append(snap.Definitions, storage.WorkflowDefinitionRecord{
				AccountID:             account,
				WorkflowID:            wfID,
				Name:                  clampVARCHAR(wf.LocalName, 128),
				Folder:                clampVARCHAR(wf.Folder, 255),
				ConfigFile:            clampVARCHAR(wf.ConfigFile, 512),
				SourceOrigin:          origin,
				DisplayName:           clampVARCHAR(wf.Name, 255),
				Description:           wf.Description,
				CurrentRevisionDigest: revDigest,
				TargetSliceID:         targetSliceID,
				TargetSliceHandle:     clampVARCHAR(targetSliceHandle, 191),
				BindingStatus:         bindingStatus,
				Enabled:               wf.Enabled,
				HasManual:             hasManual,
				HasSchedule:           hasSched,
				IsCheckProducer:       len(wf.Checks) > 0,
				SourceRef:             clampVARCHAR(ref, 128),
				DefinitionCommit:      clampVARCHAR(commitID, 128),
				UpdatedAt:             now,
			})
		}
	}

	if err := p.engine.stores.Workflows.ReplaceAccountCatalog(ctx, account, snap); err != nil {
		return err
	}
	if len(snap.Schedules) > 0 {
		earliest := snap.Schedules[0].NextFireAt
		for _, sc := range snap.Schedules[1:] {
			if sc.NextFireAt.Before(earliest) {
				earliest = sc.NextFireAt
			}
		}
		if seq, err := p.engine.preArmAlarm(ctx, earliest); err == nil && seq > 0 {
			p.engine.resolveAlarm(ctx, seq, true, earliest)
		}
	}
	return nil
}
