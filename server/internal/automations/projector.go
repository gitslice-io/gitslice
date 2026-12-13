package automations

import (
	"context"
	"strings"

	"gitslice.io/gitslice/server/internal/projector"
)

const (
	// TriggerProjectorName identifies the automation_schedules & inbound_webhooks
	// projector in projector_checkpoints.
	TriggerProjectorName = "automation_triggers"
	// TriggerProjectorVersion bumps whenever projection logic changes to force
	// an automatic full reconciliation across all refs.
	TriggerProjectorVersion = 1
)

// TriggerProjector implements projector.FileProjector for */.gitslice/automations.yaml
// files, keeping automation_schedules and inbound_webhooks durably in sync with
// each ref's landed head commit.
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
	return strings.HasSuffix(strings.TrimSpace(filePath), "/"+FileName)
}

func (p *TriggerProjector) Project(ctx context.Context, req projector.ProjectRequest) error {
	if p == nil || p.engine == nil {
		return nil
	}
	seen := map[string]struct{}{}
	allPaths := make([]string, 0, len(req.ChangedPaths)+len(req.RemovedPaths))
	allPaths = append(allPaths, req.ChangedPaths...)
	allPaths = append(allPaths, req.RemovedPaths...)

	for _, filePath := range allPaths {
		folder := strings.TrimSuffix(strings.TrimSpace(filePath), "/"+FileName)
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
	return nil
}
