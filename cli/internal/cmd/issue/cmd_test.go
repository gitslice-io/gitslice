package issue

import (
	"context"
	"errors"
	"io"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"google.golang.org/grpc"
)

type stubApp struct {
	wsCfg    workspace.Config
	wsCfgErr error
}

func (a *stubApp) Stdin() io.Reader                              { return nil }
func (a *stubApp) Stdout() io.Writer                             { return io.Discard }
func (a *stubApp) Stderr() io.Writer                             { return io.Discard }
func (a *stubApp) Cwd() string                                   { return "" }
func (a *stubApp) HomeDir() string                               { return "" }
func (a *stubApp) UserConfigPath() string                        { return "" }
func (a *stubApp) Version() string                               { return "test" }
func (a *stubApp) Getenv(string) string                          { return "" }
func (a *stubApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) { return workspace.UserConfig{}, nil }
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error                     { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error)                 { return a.wsCfg, a.wsCfgErr }
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error)                { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error { return nil }
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) {
	return nil, errors.New("unused")
}
func (a *stubApp) WriteJSONOutput(clibase.Options, any) error { return nil }

func TestResolveIssueSliceRef(t *testing.T) {
	wsApp := &stubApp{
		wsCfg: workspace.Config{Account: "acme", Slice: "payment"},
	}
	ref, err := resolveIssueSliceRef(wsApp, "")
	if err != nil {
		t.Fatalf("resolveIssueSliceRef inside workspace failed: %v", err)
	}
	if ref.GetAccount() != "acme" || ref.GetSlice() != "payment" {
		t.Fatalf("got %+v, want acme/payment", ref)
	}

	// Explicit canonical account/slice and legacy account:slice both work.
	for _, raw := range []string{"acme/billing", "acme:billing"} {
		ref, err := resolveIssueSliceRef(wsApp, raw)
		if err != nil {
			t.Fatalf("resolveIssueSliceRef(%q) failed: %v", raw, err)
		}
		if ref.GetAccount() != "acme" || ref.GetSlice() != "billing" {
			t.Fatalf("resolveIssueSliceRef(%q) = %+v, want acme/billing", raw, ref)
		}
	}

	outsideApp := &stubApp{wsCfgErr: clibase.UserError("not_in_workspace", "not in workspace", "")}
	if _, err := resolveIssueSliceRef(outsideApp, ""); !clibase.IsUserErrorCode(err, "missing_slice") {
		t.Fatalf("resolveIssueSliceRef outside workspace err = %v, want missing_slice", err)
	}
}
