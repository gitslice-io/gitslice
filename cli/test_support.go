package cli

import (
	"os"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/cmd/auth"
	"gitslice.io/gitslice/cli/internal/cmd/auto"
	"gitslice.io/gitslice/cli/internal/cmd/changeset"
	"gitslice.io/gitslice/cli/internal/cmd/claims"
	"gitslice.io/gitslice/cli/internal/cmd/contextcmd"
	fscmd "gitslice.io/gitslice/cli/internal/cmd/fs"
	"gitslice.io/gitslice/cli/internal/cmd/group"
	"gitslice.io/gitslice/cli/internal/cmd/intent"
	"gitslice.io/gitslice/cli/internal/cmd/slice"
	stackcmd "gitslice.io/gitslice/cli/internal/cmd/stack"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// Test-support exports used by cross-module integration tests in tests/climem
// without requiring cli to depend on server or storage packages.
type (
	TestAllowPatchsetSecretsOutput   = auto.AllowPatchsetSecretsOutput
	TestAPIKeyOutput                 = clibase.APIKeyOutput
	TestApprovePatchsetCIOutput      = auto.ApprovePatchsetCIOutput
	TestAuthStatusOutput             = auth.StatusOutput
	TestAuthWebLoginOutput           = auth.WebLoginOutput
	TestChangesetOutput              = changeset.ChangesetOutput
	TestContextOutput                = contextcmd.Output
	TestCreateAgentInviteOutput      = auth.CreateAgentInviteOutput
	TestFileMutationOutput           = fscmd.FileMutationOutput
	TestGroupOutput                  = group.Output
	TestOnboardOutput                = auth.OnboardOutput
	TestPathIntentOutput             = intent.PathIntentOutput
	TestPendingClaimOutput           = claims.PendingClaimOutput
	TestSliceDefinitionVersionOutput = slice.DefinitionVersionOutput
	TestSliceMembersOutput           = slice.MembersOutput
	TestSliceOutput                  = slice.Output
	TestStackOutput                  = stackcmd.StackOutput
	TestWatchChangesetSummary        = auto.WatchChangesetSummary
	TestWatchNotificationOutput      = auto.WatchNotificationOutput
)

const TestWebLoginKeyPurpose = auth.WebLoginKeyPurpose

func (r Runner) WriteUserConfig(cfg UserConfig) error           { return r.writeUserConfig(cfg) }
func (r Runner) ReadUserConfig() (UserConfig, error)            { return r.readUserConfig() }
func (r Runner) ReadPartialUserConfig() (UserConfig, error)     { return r.readPartialUserConfig() }
func (r Runner) WriteWorkspaceConfig(cfg WorkspaceConfig) error { return r.writeWorkspaceConfig(cfg) }
func (r Runner) ReadWorkspaceState() (WorkspaceState, error)    { return r.readWorkspaceState() }
func (r Runner) WriteWorkspaceState(st WorkspaceState) error    { return r.writeWorkspaceState(st) }
func (r Runner) PendingAgentRegistrationPath() string {
	return auth.PendingAgentRegistrationPath(r.homeDir())
}

func IsUserErrorCode(err error, code string) bool { return isUserErrorCode(err, code) }

func WriteJSONFile(path string, v any, mode os.FileMode) error { return writeJSONFile(path, v, mode) }
func CurrentPatchset(cs *corev1.Changeset) *corev1.Patchset    { return changeset.CurrentPatchset(cs) }
func ChangedPathsFromEdits(edits []*corev1.FileEdit) []string {
	return changeset.ChangedPathsFromEdits(edits)
}

func SetOpenWebLoginBrowserForTest(fn func(string) error) func() {
	return auth.SetOpenWebLoginBrowserForTest(fn)
}

func SetRegisterAgentRetryDelayForTest(d time.Duration) func() {
	return auth.SetRegisterAgentRetryDelayForTest(d)
}

func SetWatchAppearGraceForTest(d time.Duration) func() {
	return auto.SetWatchAppearGraceForTest(d)
}
