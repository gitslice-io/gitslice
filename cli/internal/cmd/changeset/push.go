package changeset

import (
	"context"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// PushOptions configures `gs push`.
type PushOptions struct {
	Message              string
	Description          string
	DescriptionSet       bool
	New                  bool
	Parent               string
	Root                 bool
	Sibling              bool
	All                  bool
	AllowSecrets         bool
	AllowConflictMarkers bool
	Sync                 bool
	NoRestack            bool
	NoVerify             bool
	Land                 bool
	Wait                 bool
	NoWatch              bool
	WatchTimeout         time.Duration
	AutoMerge            bool
	SemanticWarnings     bool
	Empty                EmptyChangesetOptions
	Review               ReviewOptions
}

// RunPush implements top-level `gs push`: creates a new changeset when none is
// active on the workspace (or when --new/--root/--sibling/--base is passed), or
// pushes a new revision onto the active open changeset otherwise. With --land
// (or --submit), also enqueues the changeset in the land queue.
func RunPush(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, pushOpts PushOptions) error {
	if err := pushOpts.Empty.Validate(); err != nil {
		return err
	}
	if pushOpts.AllowSecrets {
		deps.AllowSecrets = true
	}
	if pushOpts.AllowConflictMarkers {
		deps.AllowConflictMarkers = true
	}

	forceCreate := pushOpts.New || pushOpts.Root || pushOpts.Sibling || strings.TrimSpace(pushOpts.Parent) != ""
	shouldCreate := forceCreate

	cfg, _, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	prevChangesetID := state.CurrentChangesetID
	prevPatchsetID := state.CurrentPatchsetID

	if !shouldCreate {
		if strings.TrimSpace(state.CurrentChangesetID) == "" {
			shouldCreate = true
		} else {
			conn, err := app.DialServer(ctx, cfg.ServerAddr)
			if err != nil {
				return err
			}
			cs, getErr := corev1.NewChangesetServiceClient(conn).GetChangeset(
				deps.authContext(ctx, cfg),
				&corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID},
			)
			_ = conn.Close()
			switch {
			case getErr == nil && (cs.GetStatus() == "submitted" || cs.GetStatus() == "abandoned"):
				shouldCreate = true
			case grpcstatus.Code(getErr) == codes.NotFound:
				shouldCreate = true
			case getErr != nil:
				return getErr
			default:
				shouldCreate = false
			}
		}
	}

	// When --land and --json are both set, suppress intermediate JSON from the
	// push step so stdout receives a single valid JSON object from RunLand.
	pushRunOpts := opts
	if pushOpts.Land && opts.JSONOutput() {
		pushRunOpts.Format = "text"
		pushRunOpts.Quiet = true
	}

	if shouldCreate {
		if err := RunStackCreateWithVerify(
			app,
			deps,
			ctx,
			pushRunOpts,
			pushOpts.Message,
			pushOpts.Description,
			pushOpts.Parent,
			pushOpts.Root,
			pushOpts.Sibling,
			pushOpts.All,
			CreateSubmitOptions{},
			pushOpts.Empty,
			pushOpts.Review,
			pushOpts.NoVerify,
		); err != nil {
			return err
		}
		if !pushOpts.Land {
			if pushOpts.SemanticWarnings {
				if afterState, stateErr := deps.readWorkspaceState(app); stateErr == nil && strings.TrimSpace(afterState.CurrentChangesetID) != "" {
					PrintAdvisorySemanticConflicts(app, deps, ctx, opts, cfg, afterState.CurrentChangesetID)
				}
			}
			return nil
		}
		// If --if-changed produced a no-op without creating a changeset, do not land.
		afterState, stateErr := deps.readWorkspaceState(app)
		if stateErr != nil {
			return stateErr
		}
		if strings.TrimSpace(afterState.CurrentChangesetID) == "" ||
			(afterState.CurrentChangesetID == prevChangesetID && afterState.CurrentPatchsetID == prevPatchsetID) {
			return nil
		}
	} else {
		if pushOpts.Sync {
			if err := RunStackModifyWithSync(app, deps, ctx, pushRunOpts, pushOpts.Message, pushOpts.NoRestack, pushOpts.All); err != nil {
				return err
			}
		} else {
			if err := RunStackModifyWithVerify(app, deps, ctx, pushRunOpts, pushOpts.Message, pushOpts.NoRestack, pushOpts.All, pushOpts.NoVerify); err != nil {
				return err
			}
		}
		if pushOpts.DescriptionSet {
			if err := updateActiveChangesetDescription(app, deps, ctx, cfg, state.CurrentChangesetID, pushOpts.Description); err != nil {
				return err
			}
		}
		if !pushOpts.Land {
			if pushOpts.SemanticWarnings {
				PrintAdvisorySemanticConflicts(app, deps, ctx, opts, cfg, state.CurrentChangesetID)
			}
			return nil
		}
	}

	landDeps := deps
	landDeps.AllowSecrets = false
	return RunLand(app, landDeps, ctx, opts, "", LandOptions{
		NoPush:           true,
		Wait:             pushOpts.Wait,
		NoWatch:          pushOpts.NoWatch,
		WatchTimeout:     pushOpts.WatchTimeout,
		AutoMerge:        pushOpts.AutoMerge,
		WaitForChecks:    true,
		PushedBeforeLand: true,
	})
}

func updateActiveChangesetDescription(app clibase.App, deps Deps, ctx context.Context, cfg workspace.UserConfig, changesetID, description string) error {
	if strings.TrimSpace(changesetID) == "" {
		return nil
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = corev1.NewChangesetServiceClient(conn).UpdateChangesetInfo(
		deps.authContext(ctx, cfg),
		&corev1.UpdateChangesetInfoRequest{
			ChangesetId: changesetID,
			Description: &description,
		},
	)
	return err
}
