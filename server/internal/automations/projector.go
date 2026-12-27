package automations

import (
	"context"
	"errors"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
)

const (
	// TriggerProjectorName identifies the automation catalog, schedules &
	// inbound_webhooks projector in projector_checkpoints.
	TriggerProjectorName = "automation_triggers"
	// TriggerProjectorVersion bumps whenever projection logic changes to force
	// an automatic full reconciliation across all refs.
	TriggerProjectorVersion = 5
)

// TriggerProjector implements projector.FileProjector for */.gitslice/config.yaml,
// */.gitslice/automations/*.yaml, and */.gitslice/workflows/*.yaml files,
// keeping the workflow catalog, automation_schedules, and inbound_webhooks
// atomically in sync with each ref's landed head commit.
type TriggerProjector struct {
	engine *Engine
}

// NewTriggerProjector returns a FileProjector backed by e.
func (e *Engine) NewTriggerProjector() *TriggerProjector {
	return &TriggerProjector{engine: e}
}

func (p *TriggerProjector) Name() string { return TriggerProjectorName }
func (p *TriggerProjector) Version() int { return TriggerProjectorVersion }

func (p *TriggerProjector) MatchPath(filePath string) bool {
	return IsConfigPath(filePath)
}

func (p *TriggerProjector) Project(ctx context.Context, req projector.ProjectRequest) error {
	if p == nil || p.engine == nil {
		return nil
	}
	if len(req.ChangedPaths) > 0 || len(req.RemovedPaths) > 0 || req.Full {
		p.engine.mu.Lock()
		p.engine.filesCached = time.Time{}
		p.engine.mu.Unlock()
	}

	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		ref = storage.DefaultTargetRef
	}
	ownerRefCache := map[string]string{}
	isAuthoritative := func(account string) (bool, error) {
		if p.engine.stores.Auth == nil {
			return true, nil
		}
		ownerRef, cached := ownerRefCache[account]
		if !cached {
			var err error
			ownerRef, err = storage.ResolveAccountTargetRef(ctx, p.engine.stores.Auth, account)
			if err != nil {
				return false, err
			}
			ownerRefCache[account] = ownerRef
		}
		return ownerRef == ref, nil
	}

	seen := map[string]struct{}{}
	allPaths := make([]string, 0, len(req.ChangedPaths)+len(req.RemovedPaths))
	allPaths = append(allPaths, req.ChangedPaths...)
	allPaths = append(allPaths, req.RemovedPaths...)

	for _, filePath := range allPaths {
		folder := gitslicecfg.ConfigDir(strings.TrimSpace(filePath), gitslicecfg.UnifiedConfigName)
		if folder == "" {
			continue
		}
		account := req.Account
		if account == "" {
			account = projector.AccountFromPath(folder)
		}
		if account == "" {
			continue
		}
		okRef, err := isAuthoritative(account)
		if err != nil {
			return err
		}
		if !okRef {
			continue
		}
		key := account + "\x00" + folder
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		guardedCtx := storage.WithExpectedAccountRef(ctx, account, ref)
		if err := p.engine.SyncFolderTriggersAtTreeRef(guardedCtx, account, folder, req.RootTreeID, req.CommitID, ref); errors.Is(err, storage.ErrAccountRefChanged) {
			continue
		} else if err != nil {
			return err
		}
	}

	if req.Full && p.engine.stores.Automations != nil {
		existing, err := p.engine.stores.Automations.ListTriggerFolders(ctx, req.Account)
		if err != nil {
			return err
		}
		for _, tf := range existing {
			key := tf.Account + "\x00" + tf.Folder
			if _, ok := seen[key]; ok {
				continue
			}
			okRef, err := isAuthoritative(tf.Account)
			if err != nil {
				return err
			}
			if !okRef {
				continue
			}
			guardedCtx := storage.WithExpectedAccountRef(ctx, tf.Account, ref)
			if err := p.engine.SyncFolderTriggersAtTreeRef(guardedCtx, tf.Account, tf.Folder, req.RootTreeID, req.CommitID, ref); errors.Is(err, storage.ErrAccountRefChanged) {
				continue
			} else if err != nil {
				return err
			}
		}
	}
	return nil
}
