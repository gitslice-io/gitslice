package feedback

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/friction"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type fakeIssueServer struct {
	corev1.UnimplementedIssueServiceServer
	mu       sync.Mutex
	issues   []*corev1.Issue
	comments []*corev1.CreateIssueCommentRequest
}

func (s *fakeIssueServer) ListIssues(_ context.Context, _ *corev1.ListIssuesRequest) (*corev1.ListIssuesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &corev1.ListIssuesResponse{Issues: append([]*corev1.Issue(nil), s.issues...)}, nil
}

func (s *fakeIssueServer) CreateIssue(_ context.Context, req *corev1.CreateIssueRequest) (*corev1.Issue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	num := int64(len(s.issues) + 1)
	iss := &corev1.Issue{
		Id:     "iss_" + string(rune('0'+num)),
		Number: num,
		Slice:  req.GetSlice(),
		Title:  req.GetTitle(),
		Body:   req.GetBody(),
		Labels: req.GetLabels(),
		Status: "open",
	}
	s.issues = append(s.issues, iss)
	return iss, nil
}

func (s *fakeIssueServer) CreateIssueComment(_ context.Context, req *corev1.CreateIssueCommentRequest) (*corev1.IssueComment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.comments = append(s.comments, req)
	return &corev1.IssueComment{Id: "cmt_1", Body: req.GetBody()}, nil
}

type fakeFeedbackApp struct {
	home   string
	cwd    string
	cfg    workspace.UserConfig
	ws     workspace.Config
	env    map[string]string
	addr   string
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func (a *fakeFeedbackApp) Stdin() io.Reader  { return strings.NewReader("") }
func (a *fakeFeedbackApp) Stdout() io.Writer { return &a.stdout }
func (a *fakeFeedbackApp) Stderr() io.Writer { return &a.stderr }
func (a *fakeFeedbackApp) Cwd() string       { return a.cwd }
func (a *fakeFeedbackApp) HomeDir() string   { return a.home }
func (a *fakeFeedbackApp) UserConfigPath() string {
	return filepath.Join(a.home, ".gitslice", "config.json")
}
func (a *fakeFeedbackApp) Version() string { return "v0.9.0-test" }
func (a *fakeFeedbackApp) Getenv(k string) string {
	return a.env[k]
}
func (a *fakeFeedbackApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *fakeFeedbackApp) ReadUserConfig() (workspace.UserConfig, error) { return a.cfg, nil }
func (a *fakeFeedbackApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.cfg, nil
}
func (a *fakeFeedbackApp) WriteUserConfig(cfg workspace.UserConfig) error { a.cfg = cfg; return nil }
func (a *fakeFeedbackApp) ReadWorkspaceConfig() (workspace.Config, error) { return a.ws, nil }
func (a *fakeFeedbackApp) ResolveCommitLogPath(raw string) (string, error) {
	return raw, nil
}
func (a *fakeFeedbackApp) DialServer(_ context.Context, addr string) (*grpc.ClientConn, error) {
	return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
}
func (a *fakeFeedbackApp) WithSession(ctx context.Context, fn func(clibase.Session) error) error {
	conn, err := a.DialServer(ctx, a.addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(&fakeFeedbackSession{ctx: ctx, conn: conn})
}
func (a *fakeFeedbackApp) WriteJSONOutput(_ clibase.Options, v any) error {
	return json.NewEncoder(&a.stdout).Encode(v)
}

type fakeFeedbackSession struct {
	clibase.Session
	ctx  context.Context
	conn *grpc.ClientConn
}

func (s *fakeFeedbackSession) Ctx() context.Context { return s.ctx }
func (s *fakeFeedbackSession) Issue() corev1.IssueServiceClient {
	return corev1.NewIssueServiceClient(s.conn)
}
func (s *fakeFeedbackSession) ResolveSliceRef(raw string, _ bool) (*corev1.SliceRef, error) {
	acc, sl, _ := strings.Cut(raw, "/")
	return &corev1.SliceRef{Account: acc, Slice: sl}, nil
}

func TestFeedbackAttachFrictionDedupeAndCheckSession(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &fakeIssueServer{}
	gs := grpc.NewServer()
	corev1.RegisterIssueServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	defer func() {
		gs.Stop()
		_ = lis.Close()
	}()

	home := t.TempDir()
	app := &fakeFeedbackApp{
		home: home,
		cwd:  home,
		ws:   workspace.Config{Account: "gitslice", Slice: "home"},
		env:  map[string]string{"GITSLICE_HARNESS": "agy"},
		addr: lis.Addr().String(),
	}
	cfgDir := filepath.Dir(app.UserConfigPath())
	wsKey := friction.WorkspaceKey("gitslice/home", home)

	// Record a CLI error and verify check-session emits a prompt once.
	if err := friction.RecordError(cfgDir, wsKey, []string{"runner", "list"}, "missing_subcommand", "missing runner subcommand", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := runCheckSession(app, clibase.Options{Format: "text"}, "30m", "15m", false); err != nil {
		t.Fatalf("runCheckSession #1: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "[gs feedback]") || !strings.Contains(app.stdout.String(), "`gs runner list`") {
		t.Fatalf("expected friction prompt from check-session, got %q", app.stdout.String())
	}
	// Second check-session within cooldown is silent.
	app.stdout.Reset()
	if err := runCheckSession(app, clibase.Options{Format: "text"}, "30m", "15m", false); err != nil {
		t.Fatalf("runCheckSession #2: %v", err)
	}
	if app.stdout.String() != "" {
		t.Fatalf("expected silent check-session during cooldown, got %q", app.stdout.String())
	}

	// Sending feedback with --attach-friction attaches recent_friction & harness and clears workspace friction.
	app.stdout.Reset()
	if err := runSend(app, context.Background(), clibase.Options{Format: "text"}, []string{"gs runner list should alias status"}, sendOptions{
		category:       "bug",
		attachFriction: true,
	}); err != nil {
		t.Fatalf("runSend #1: %v", err)
	}
	if len(srv.issues) != 1 {
		t.Fatalf("created issues = %d, want 1", len(srv.issues))
	}
	_, ctxMap := splitIssueBody(srv.issues[0].GetBody())
	if ctxMap["harness"] != "agy" || !strings.Contains(ctxMap["recent_friction"], "gs runner list [missing_subcommand]") || ctxMap["feedback_key"] == "" {
		t.Fatalf("unexpected context map: %+v", ctxMap)
	}
	if remaining := friction.RecentEntries(cfgDir, wsKey, friction.DefaultWindow, time.Now()); len(remaining) != 0 {
		t.Fatalf("expected friction cleared after send, got %+v", remaining)
	}

	// Sending the same feedback again deduplicates by adding an occurrence comment instead of a second issue.
	app.stdout.Reset()
	if err := runSend(app, context.Background(), clibase.Options{Format: "text"}, []string{"gs runner list should alias status"}, sendOptions{
		category: "bug",
	}); err != nil {
		t.Fatalf("runSend #2 (dedupe): %v", err)
	}
	if len(srv.issues) != 1 || len(srv.comments) != 1 {
		t.Fatalf("after dedupe: issues=%d comments=%d, want 1, 1", len(srv.issues), len(srv.comments))
	}
	if !strings.Contains(app.stdout.String(), "added occurrence comment to existing feedback #1") {
		t.Fatalf("unexpected dedupe output: %q", app.stdout.String())
	}

	// Explicit --no-dedupe files a fresh issue.
	app.stdout.Reset()
	if err := runSend(app, context.Background(), clibase.Options{Format: "text"}, []string{"gs runner list should alias status"}, sendOptions{
		category: "bug",
		noDedupe: true,
	}); err != nil {
		t.Fatalf("runSend #3 (no-dedupe): %v", err)
	}
	if len(srv.issues) != 2 {
		t.Fatalf("after --no-dedupe: issues=%d, want 2", len(srv.issues))
	}
}
