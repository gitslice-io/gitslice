package automations

import (
	"context"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
)

const (
	// TriggerProjectorName identifies the automation_schedules & inbound_webhooks
	// projector in projector_checkpoints.
	TriggerProjectorName = "automation_triggers"
	// TriggerProjectorVersion bumps whenever projection logic changes to force
	// an automatic full reconciliation across all refs.
	TriggerProjectorVersion = 3
)

// TriggerProjector implements projector.FileProjector for */.gitslice/config.yaml,
// */.gitslice/automations/*.yaml, and legacy */.gitslice/automations.yaml files,
// keeping automation_schedules and inbound_webhooks durably in sync with each
// ref's landed head commit.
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

	seen := map[string]struct{}{}
	allPaths := make([]string, 0, len(req.ChangedPaths)+len(req.RemovedPaths))
	allPaths = append(allPaths, req.ChangedPaths...)
	allPaths = append(allPaths, req.RemovedPaths...)

	for _, filePath := range allPaths {
		folder := gitslicecfg.ConfigDir(strings.TrimSpace(filePath), FileName)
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
		key := account + "\x00" + folder
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if err := p.engine.SyncFolderTriggersAtTree(ctx, account, folder, req.RootTreeID, req.CommitID); err != nil {
			return err
		}
	}

	if req.Full && p.engine.stores.Automations != nil {
		existing, err := p.engine.stores.Automations.ListTriggerFolders(ctx, req.Account)
		if err != nil {
			return err
		}
		ref := strings.TrimSpace(req.Ref)
		if ref == "" {
			ref = storage.DefaultTargetRef
		}
		ownerRefCache := map[string]string{}
		for _, tf := range existing {
			key := tf.Account + "\x00" + tf.Folder
			if _, ok := seen[key]; ok {
				continue
			}
			ownerRef, cached := ownerRefCache[tf.Account]
			if !cached {
				var err error
				ownerRef, err = storage.ResolveAccountTargetRef(ctx, p.engine.stores.Auth, tf.Account)
				if err != nil {
					return err
				}
				ownerRefCache[tf.Account] = ownerRef
			}
			if ownerRef != ref {
				continue
			}
			if err := p.engine.SyncFolderTriggersAtTree(ctx, tf.Account, tf.Folder, req.RootTreeID, req.CommitID); err != nil {
				return err
			}
		}
	}
	return nil
}
