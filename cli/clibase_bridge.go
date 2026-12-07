package cli

import (
	"context"
	"io"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/cmd/checkpoint"
	"gitslice.io/gitslice/cli/internal/cmd/history"
	hookscmd "gitslice.io/gitslice/cli/internal/cmd/hooks"
	"gitslice.io/gitslice/cli/internal/cmd/intent"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	hookcontract "gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/core/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// High-frequency type aliases, constants, and Runner adapters bridging
// internal/cli onto internal/cli/clibase. Low-fanout helpers are called
// directly on internal/cli/clibase.
type (
	commandOptions    = clibase.Options
	diffContextOption = clibase.DiffContext
	commandError      = clibase.Error
	errorResponse     = clibase.ErrorResponse
	errorBody         = clibase.ErrorBody
)

const (
	ansiDim    = clibase.AnsiDim
	ansiBlue   = clibase.AnsiBlue
	ansiGreen  = clibase.AnsiGreen
	ansiRed    = clibase.AnsiRed
	ansiYellow = clibase.AnsiYellow

	schemaUseAnnotation        = clibase.SchemaUseAnnotation
	schemaSummaryAnnotation    = clibase.SchemaSummaryAnnotation
	schemaOutputAnnotation     = clibase.SchemaOutputAnnotation
	schemaOutputSetAnnotation  = clibase.SchemaOutputSetAnnotation
	schemaOutputTypeAnnotation = clibase.SchemaOutputTypeAnnotation
)

func requireSubcommand(name string) func(*cobra.Command, []string) error {
	return clibase.RequireSubcommand(name)
}
func noArgs(usage string) cobra.PositionalArgs              { return clibase.NoArgs(usage) }
func exactArgs(want int, usage string) cobra.PositionalArgs { return clibase.ExactArgs(want, usage) }
func maxArgs(max int, usage string) cobra.PositionalArgs    { return clibase.MaxArgs(max, usage) }
func rangeArgs(min, max int, usage string) cobra.PositionalArgs {
	return clibase.RangeArgs(min, max, usage)
}
func parsePositiveDurationFlag(name, value string) (time.Duration, error) {
	return clibase.ParsePositiveDurationFlag(name, value)
}

func isTerminal(w any) bool                            { return clibase.IsTerminal(w) }
func colorize(enabled bool, code, value string) string { return clibase.Colorize(enabled, code, value) }

func (r Runner) writeJSONOutput(opts commandOptions, v any) error {
	return clibase.WriteJSONOutput(r.Stdout, opts, v)
}
func writeSchemaOutput[T any](r Runner, opts commandOptions, val T, textFn func() error) error {
	return clibase.WriteSchemaOutput(r.Stdout, opts, val, textFn)
}

func startProgress(ctx context.Context, verb, unit string, total int) *clibase.ProgressReporter {
	return clibase.StartProgress(ctx, verb, unit, total)
}

func userError(code, message, hint string) error { return clibase.UserError(code, message, hint) }
func isUserErrorCode(err error, code string) bool {
	return clibase.IsUserErrorCode(err, code)
}
func exitCodeForError(err error) int { return clibase.ExitCodeForError(err) }

func markSchemaGroup(cmds ...*cobra.Command)    { clibase.MarkSchemaGroup(cmds...) }
func markSchemaExcluded(cmds ...*cobra.Command) { clibase.MarkSchemaExcluded(cmds...) }
func withSchemaOutput[T any](cmds ...*cobra.Command) {
	clibase.WithSchemaOutput[T](cmds...)
}
func withSchemaOutputFields(cmd *cobra.Command, fields ...string) {
	clibase.WithSchemaOutputFields(cmd, fields...)
}

// runnerApp adapts Runner to clibase.App for extracted internal/cli/cmd/* subpackages.
type runnerApp struct {
	r Runner
}

func (r Runner) asApp() clibase.App { return runnerApp{r: r} }

func (a runnerApp) Stdin() io.Reader                       { return a.r.stdin() }
func (a runnerApp) Stdout() io.Writer                      { return a.r.stdout() }
func (a runnerApp) Stderr() io.Writer                      { return a.r.stderr() }
func (a runnerApp) Cwd() string                            { return a.r.cwd() }
func (a runnerApp) HomeDir() string                        { return a.r.homeDir() }
func (a runnerApp) UserConfigPath() string                 { return a.r.userConfigPath() }
func (a runnerApp) Version() string                        { return cliVersionInfo().Version }
func (a runnerApp) Getenv(key string) string               { return a.r.Getenv(key) }
func (a runnerApp) ColorEnabled(opts clibase.Options) bool { return a.r.colorEnabled(opts) }
func (a runnerApp) ReadUserConfig() (workspace.UserConfig, error) {
	return a.r.readUserConfig()
}
func (a runnerApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.r.readPartialUserConfig()
}
func (a runnerApp) WriteUserConfig(cfg workspace.UserConfig) error {
	return a.r.writeUserConfig(cfg)
}
func (a runnerApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return a.r.readWorkspaceConfig()
}
func (a runnerApp) ResolveCommitLogPath(raw string) (string, error) {
	return history.ResolveCommitLogPath(a, a.r.historyDeps(), raw)
}
func (a runnerApp) WithSession(ctx context.Context, fn func(s clibase.Session) error) error {
	return a.r.withSession(ctx, func(s *Session) error {
		return fn(s)
	})
}
func (a runnerApp) DialServer(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	return a.r.dialServer(ctx, addr)
}
func (a runnerApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return a.r.writeJSONOutput(opts, v)
}

func webResourceURL(route string) string                { return clibase.WebResourceURL(route) }
func webRouteURL(baseURL, route string) (string, error) { return clibase.WebRouteURL(baseURL, route) }

type overlapWarningOutput = intent.OverlapWarningOutput

func excludeChangesetIDsFromStack(currentChangesetID string, stack *corev1.ChangesetStack) []string {
	return intent.ExcludeChangesetIDsFromStack(currentChangesetID, stack)
}
func printOverlapWarnings(w io.Writer, warnings []overlapWarningOutput) {
	intent.PrintOverlapWarnings(w, warnings)
}
func (r Runner) collectPathOverlapWarnings(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, sliceRef *corev1.SliceRef, targetPaths, excludeChangesetIDs []string) []overlapWarningOutput {
	return intent.CollectPathOverlapWarnings(ctx, authContext, conn, cfg, sliceRef, targetPaths, excludeChangesetIDs)
}

type (
	commitShowOptions = history.CommitShowOptions
	pathChange        = history.PathChange
)

func summarizeChanges(edits []*corev1.FileEdit, base BaseSnapshot, current map[string]workingFile, cache *clientcache.ObjectCache) []pathChange {
	return history.SummarizeChanges(edits, base, current, cache, readWorkingFile)
}
func changeTotals(changes []pathChange) (int, int, int) { return history.ChangeTotals(changes) }
func printChangeSummary(w io.Writer, changes []pathChange, indent string, color bool) {
	history.PrintChangeSummary(w, changes, indent, color)
}
func printIndentedPaths(w io.Writer, paths []string, indent string) {
	history.PrintIndentedPaths(w, paths, indent)
}
func printIndentedPathsColor(w io.Writer, paths []string, indent string, color bool) {
	history.PrintIndentedPathsColor(w, paths, indent, color)
}
func printPathListColor(w io.Writer, paths []string, color bool) {
	history.PrintPathListColor(w, paths, color)
}
func printUnifiedDiffStatColor(w io.Writer, paths []string, diffText string, color bool) {
	history.PrintUnifiedDiffStatColor(w, paths, diffText, color)
}
func filterDiffPaths(ws WorkspaceConfig, hasWS bool, allPaths []string, pathArgs []string) []string {
	return history.FilterDiffPaths(ws, hasWS, allPaths, pathArgs)
}
func filterUnifiedDiffByPaths(diffText string, keep map[string]bool) string {
	return history.FilterUnifiedDiffByPaths(diffText, keep)
}
func compactUnifiedDiff(diff string, contextLines int) string {
	return history.CompactUnifiedDiff(diff, contextLines)
}
func parseHunkHeader(line string) (int, int, int, int, bool) {
	return history.ParseHunkHeader(line)
}
func splitDiffArgs(args []string, dash int) ([]string, []string, error) {
	return history.SplitDiffArgs(args, dash)
}
func parentCommitForDiff(ctx context.Context, repo corev1.RepositoryServiceClient, parentID string) (*corev1.Commit, error) {
	return history.ParentCommitForDiff(ctx, repo, parentID)
}
func (r Runner) workspaceBaseDiffFile(ctx context.Context, repo corev1.RepositoryServiceClient, blob corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, base BaseSnapshot, baseCommitID, p string) (diffutil.File, error) {
	return history.WorkspaceBaseDiffFile(ctx, repo, blob, sliceRef, cache, base, baseCommitID, p)
}
func (r Runner) runWorkspaceDiff(ctx context.Context, opts commandOptions, pathArgs []string, nameOnly, stat bool, diffCtx clibase.DiffContext) error {
	return history.RunWorkspaceDiff(r.asApp(), r.historyDeps(), ctx, opts, pathArgs, nameOnly, stat, diffCtx)
}
func writeDiffOutput(w io.Writer, diffText string, diffCtx clibase.DiffContext, color bool) error {
	return history.WriteDiffOutput(w, diffText, diffCtx, color)
}

func editSlicePaths(edits []*corev1.FileEdit) []string {
	return hookscmd.EditSlicePaths(edits)
}
func (r Runner) runWorkspaceHooks(ctx context.Context, opts commandOptions, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, root string, base BaseSnapshot, events []hookcontract.Event, changedPaths []string, message string, noVerify bool) (int, bool, error) {
	return hookscmd.RunLocalHooks(r.asApp(), r.hooksDeps(), ctx, opts, conn, cfg, ws, root, base, events, changedPaths, message, noVerify)
}
func (r Runner) runHooksTrust(ctx context.Context, opts commandOptions) error {
	return hookscmd.RunTrust(r.asApp(), r.hooksDeps(), ctx, opts)
}
func (r Runner) runHooksUntrust(opts commandOptions) error {
	return hookscmd.RunUntrust(r.asApp(), opts)
}
func (r Runner) loadWorkspaceBaseSnapshotForHooks(ws WorkspaceConfig) (BaseSnapshot, error) {
	return r.hooksDeps().LoadBaseSnapshot(ws)
}

type (
	checkpointRecord = checkpoint.Record
	checkpointEdit   = checkpoint.Edit
)

func shortCommitLabel(commit string) string {
	return checkpoint.ShortCommitLabel(commit)
}
func checkpointSnapshot(base *lazyfs.Manifest, cp checkpointRecord) (BaseSnapshot, error) {
	return checkpoint.CheckpointSnapshot(base, cp)
}
func writeExclusiveCheckpointFile(dir string, startNumber int, cp *checkpointRecord) error {
	return checkpoint.WriteExclusiveCheckpointFile(dir, startNumber, cp)
}

var _ clibase.Session = (*Session)(nil)
var _ clibase.App = runnerApp{}
