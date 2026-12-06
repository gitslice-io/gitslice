package cli

import (
	"os"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// Test-support exports used by cross-module integration tests in tests/climem
// without requiring cli to depend on server or storage packages.
type (
	TestAllowPatchsetSecretsOutput   = allowPatchsetSecretsOutput
	TestAPIKeyOutput                 = apiKeyOutput
	TestApprovePatchsetCIOutput      = approvePatchsetCIOutput
	TestAuthStatusOutput             = authStatusOutput
	TestAuthWebLoginOutput           = authWebLoginOutput
	TestChangesetOutput              = changesetOutput
	TestContextOutput                = contextOutput
	TestCreateAgentInviteOutput      = createAgentInviteOutput
	TestFileMutationOutput           = fileMutationOutput
	TestGroupOutput                  = groupOutput
	TestOnboardOutput                = onboardOutput
	TestPathIntentOutput             = pathIntentOutput
	TestPendingClaimOutput           = pendingClaimOutput
	TestSliceDefinitionVersionOutput = sliceDefinitionVersionOutput
	TestSliceMembersOutput           = sliceMembersOutput
	TestSliceOutput                  = sliceOutput
	TestStackOutput                  = stackOutput
	TestWatchChangesetSummary        = watchChangesetSummary
	TestWatchNotificationOutput      = watchNotificationOutput
)

const TestWebLoginKeyPurpose = webLoginKeyPurpose

func (r Runner) WriteUserConfig(cfg UserConfig) error           { return r.writeUserConfig(cfg) }
func (r Runner) ReadUserConfig() (UserConfig, error)            { return r.readUserConfig() }
func (r Runner) ReadPartialUserConfig() (UserConfig, error)     { return r.readPartialUserConfig() }
func (r Runner) WriteWorkspaceConfig(cfg WorkspaceConfig) error { return r.writeWorkspaceConfig(cfg) }
func (r Runner) ReadWorkspaceState() (WorkspaceState, error)    { return r.readWorkspaceState() }
func (r Runner) WriteWorkspaceState(st WorkspaceState) error    { return r.writeWorkspaceState(st) }
func (r Runner) PendingAgentRegistrationPath() string           { return r.pendingAgentRegistrationPath() }

func IsUserErrorCode(err error, code string) bool { return isUserErrorCode(err, code) }

func WriteJSONFile(path string, v any, mode os.FileMode) error { return writeJSONFile(path, v, mode) }
func CurrentPatchset(cs *corev1.Changeset) *corev1.Patchset    { return currentPatchset(cs) }
func ChangedPathsFromEdits(edits []*corev1.FileEdit) []string  { return changedPathsFromEdits(edits) }

func SetOpenWebLoginBrowserForTest(fn func(string) error) func() {
	prev := openWebLoginBrowser
	openWebLoginBrowser = fn
	return func() { openWebLoginBrowser = prev }
}

func SetRegisterAgentRetryDelayForTest(d time.Duration) func() {
	prev := registerAgentRetryDelay
	registerAgentRetryDelay = d
	return func() { registerAgentRetryDelay = prev }
}

func SetWatchAppearGraceForTest(d time.Duration) func() {
	prev := watchAppearGrace
	watchAppearGrace = d
	return func() { watchAppearGrace = prev }
}
