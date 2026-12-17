package intent

import (
	"bytes"
	"context"
	"net"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

type fakeChangesetServer struct {
	corev1.UnimplementedChangesetServiceServer
	gotAuth    string
	gotReq     *corev1.ListChangesetsRequest
	changesets []*corev1.Changeset
}

func (f *fakeChangesetServer) ListChangesets(ctx context.Context, req *corev1.ListChangesetsRequest) (*corev1.ListChangesetsResponse, error) {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			f.gotAuth = vals[0]
		}
	}
	f.gotReq = req
	return &corev1.ListChangesetsResponse{Changesets: f.changesets}, nil
}

func startFakeChangesetConn(t *testing.T, srvImpl *fakeChangesetServer) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(srv, srvImpl)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestCollectPathOverlapWarningsQueriesOpenDraftsOnly(t *testing.T) {
	fake := &fakeChangesetServer{
		changesets: []*corev1.Changeset{
			{
				Id:            "cs_self_12345678",
				Title:         "My own stack changeset",
				Author:        "alice",
				AffectedPaths: []string{"/acme/app/main.go"},
			},
			{
				Id:            "cs_peer_abcdef12",
				Title:         "Refactor router",
				Author:        "bob",
				AffectedPaths: []string{"/acme/app/main.go", "/acme/app/other.go"},
			},
			{
				Id:            "cs_other_99999999",
				Title:         "Unrelated",
				Author:        "carol",
				AffectedPaths: []string{"/acme/app/readme.md"},
			},
		},
	}
	conn := startFakeChangesetConn(t, fake)

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	warnings := CollectPathOverlapWarnings(
		context.Background(),
		nil,
		conn,
		workspace.UserConfig{Token: "tok_test"},
		sliceRef,
		[]string{"/acme/app/main.go"},
		[]string{"cs_self_12345678"},
	)

	if fake.gotAuth != "Bearer tok_test" {
		t.Fatalf("auth header = %q, want Bearer tok_test", fake.gotAuth)
	}
	if fake.gotReq == nil || !fake.gotReq.GetSummary() || fake.gotReq.GetLimit() != 200 || !reflect.DeepEqual(fake.gotReq.GetStatuses(), []string{"draft"}) {
		t.Fatalf("unexpected ListChangesets request: %+v", fake.gotReq)
	}
	if len(warnings) != 1 {
		t.Fatalf("warnings = %+v, want 1", warnings)
	}
	w := warnings[0]
	if w.Kind != "changeset" || w.ID != "cs_peer_abcdef12" || w.Owner != "bob" || w.Message != "Refactor router" {
		t.Fatalf("unexpected warning: %+v", w)
	}
	if !reflect.DeepEqual(w.MatchedPaths, []string{"/acme/app/main.go"}) {
		t.Fatalf("matched_paths = %v", w.MatchedPaths)
	}
	if !strings.Contains(w.Summary, "bob") || !strings.Contains(w.Summary, "/acme/app/main.go") {
		t.Fatalf("unexpected summary: %q", w.Summary)
	}

	var buf bytes.Buffer
	PrintOverlapWarnings(&buf, warnings)
	if !strings.Contains(buf.String(), w.Summary) {
		t.Fatalf("PrintOverlapWarnings output = %q", buf.String())
	}
}

func TestExcludeChangesetIDsFromStack(t *testing.T) {
	ids := ExcludeChangesetIDsFromStack("cs_1", &corev1.ChangesetStack{
		Entries: []*corev1.ChangesetStackEntry{
			{ChangesetId: "cs_1"},
			{ChangesetId: "cs_2", Changeset: &corev1.Changeset{Id: "cs_3"}},
		},
	})
	want := []string{"cs_1", "cs_2", "cs_3"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("ExcludeChangesetIDsFromStack = %v, want %v", ids, want)
	}
}

func TestOverlapWarningsDeduplicateCompactAndVerbose(t *testing.T) {
	fake := &fakeChangesetServer{
		changesets: []*corev1.Changeset{
			{
				Id:            "cs_peer_11111111",
				Title:         "First peer",
				Author:        "bob",
				AffectedPaths: []string{"/acme/app/a.go"},
			},
			// Duplicate entry for the same changeset ID must be deduplicated.
			{
				Id:            "cs_peer_11111111",
				Title:         "First peer",
				Author:        "bob",
				AffectedPaths: []string{"/acme/app/b.go"},
			},
			{
				Id:            "cs_peer_22222222",
				Title:         "Second peer",
				Author:        "carol",
				AffectedPaths: []string{"/acme/app/a.go"},
			},
		},
	}
	conn := startFakeChangesetConn(t, fake)
	warnings := CollectPathOverlapWarnings(
		context.Background(),
		nil,
		conn,
		workspace.UserConfig{Token: "tok_test"},
		&corev1.SliceRef{Account: "acme", Slice: "app"},
		[]string{"/acme/app/a.go", "/acme/app/b.go"},
		nil,
	)
	if len(warnings) != 2 {
		t.Fatalf("len(warnings) = %d, want 2 deduplicated warnings: %+v", len(warnings), warnings)
	}

	var compact bytes.Buffer
	PrintOverlapWarnings(&compact, warnings)
	compactLines := strings.Split(strings.TrimSpace(compact.String()), "\n")
	if len(compactLines) != 1 || !strings.Contains(compactLines[0], "overlap 2 open changesets") || !strings.Contains(compactLines[0], "--verbose") {
		t.Fatalf("compact output = %q", compact.String())
	}

	var verbose bytes.Buffer
	PrintOverlapWarningsVerbose(&verbose, warnings, true)
	verboseLines := strings.Split(strings.TrimSpace(verbose.String()), "\n")
	if len(verboseLines) != 2 || !strings.Contains(verbose.String(), "First peer") || !strings.Contains(verbose.String(), "Second peer") {
		t.Fatalf("verbose output = %q", verbose.String())
	}
}
