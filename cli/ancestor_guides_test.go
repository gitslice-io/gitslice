package cli

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

func TestAncestorGuideDirs(t *testing.T) {
	tests := []struct {
		name     string
		included []string
		want     []string
	}{
		{
			name:     "empty included paths",
			included: nil,
			want:     nil,
		},
		{
			name:     "global root slice has zero ancestors",
			included: []string{"/"},
			want:     nil,
		},
		{
			name:     "single-segment root-level slice has zero ancestors",
			included: []string{"/gitslice"},
			want:     nil,
		},
		{
			name:     "nested slice walks all parent dirs top-down",
			included: []string{"/acme/payments/checkout"},
			want:     []string{"/", "/acme", "/acme/payments"},
		},
		{
			name:     "two-level nested slice walks root and account",
			included: []string{"/acme/payments"},
			want:     []string{"/", "/acme"},
		},
		{
			name:     "sibling included paths deduplicate shared ancestors",
			included: []string{"/acme/payments/checkout", "/acme/payments/billing", "/acme/shared/lib"},
			want:     []string{"/", "/acme", "/acme/payments", "/acme/shared"},
		},
		{
			name:     "ancestor already covered by another included path is excluded",
			included: []string{"/acme", "/acme/payments/checkout"},
			want:     []string{"/"},
		},
		{
			name:     "global root among multiple paths disables ancestor lookup",
			included: []string{"/acme/payments/checkout", "/"},
			want:     nil,
		},
		{
			name:     "normalizes slashes and trailing slash",
			included: []string{`acme\payments\checkout/`},
			want:     []string{"/", "/acme", "/acme/payments"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ancestorGuideDirs(tc.included)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ancestorGuideDirs(%v) = %v, want %v", tc.included, got, tc.want)
			}
		})
	}
}

type fakeAncestorRepoServer struct {
	corev1.UnimplementedRepositoryServiceServer
	mu    sync.Mutex
	files map[string][]byte
	errs  map[string]error
	calls []string
}

func (f *fakeAncestorRepoServer) ReadFile(_ context.Context, req *corev1.ReadFileRequest) (*corev1.ReadFileResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req.GetPath())
	if err, ok := f.errs[req.GetPath()]; ok {
		return nil, err
	}
	if data, ok := f.files[req.GetPath()]; ok {
		return &corev1.ReadFileResponse{Data: data}, nil
	}
	return nil, grpcstatus.Error(codes.NotFound, "not found")
}

func startFakeAncestorRepoClient(t *testing.T, srvImpl *fakeAncestorRepoServer) corev1.RepositoryServiceClient {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(srv, srvImpl)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return corev1.NewRepositoryServiceClient(conn)
}

func TestHydrateAncestorAgentGuidesZeroOverheadForRootSlices(t *testing.T) {
	stub := &fakeAncestorRepoServer{
		files: map[string][]byte{
			"/AGENTS.md": []byte("root guide"),
		},
	}
	client := startFakeAncestorRepoClient(t, stub)
	wsDir := t.TempDir()

	for _, included := range [][]string{{"/"}, {"/gitslice"}} {
		got := (Runner{}).hydrateAncestorAgentGuides(context.Background(), client, wsDir, "sha256:head1", included)
		if len(got) != 0 {
			t.Fatalf("included=%v: expected no ancestor guides, got %+v", included, got)
		}
	}
	if len(stub.calls) != 0 {
		t.Fatalf("expected 0 ReadFile RPCs for root-level slices, got %v", stub.calls)
	}
}

func TestHydrateAncestorAgentGuidesMaterializesReadOnlyAndHandlesErrors(t *testing.T) {
	stub := &fakeAncestorRepoServer{
		files: map[string][]byte{
			"/acme/AGENTS.md":          []byte("# Acme Root Guide\n"),
			"/acme/payments/CLAUDE.md": []byte("# Payments Claude Guide\n"),
		},
		errs: map[string]error{
			"/AGENTS.md":               grpcstatus.Error(codes.PermissionDenied, "denied"),
			"/CLAUDE.md":               grpcstatus.Error(codes.PermissionDenied, "denied"),
			"/acme/CLAUDE.md":          grpcstatus.Error(codes.NotFound, "missing"),
			"/acme/payments/AGENTS.md": grpcstatus.Error(codes.NotFound, "missing"),
		},
	}
	client := startFakeAncestorRepoClient(t, stub)
	wsDir := t.TempDir()

	got := (Runner{}).hydrateAncestorAgentGuides(
		context.Background(),
		client,
		wsDir,
		"sha256:c1",
		[]string{"/acme/payments/checkout", "/acme/payments/billing"},
	)

	want := []AncestorAgentGuide{
		{LocalPath: ".gs/ancestor-guides/acme/AGENTS.md", SourcePath: "/acme/AGENTS.md"},
		{LocalPath: ".gs/ancestor-guides/acme/payments/CLAUDE.md", SourcePath: "/acme/payments/CLAUDE.md"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hydrateAncestorAgentGuides = %+v, want %+v", got, want)
	}

	// Verify deduplication: 3 unique ancestor dirs * 2 guide names = 6 calls.
	if len(stub.calls) != 6 {
		t.Fatalf("expected 6 deduplicated ReadFile calls, got %d (%v)", len(stub.calls), stub.calls)
	}

	// Verify file contents and read-only mode (0444).
	for _, item := range want {
		full := filepath.Join(wsDir, filepath.FromSlash(item.LocalPath))
		info, err := os.Stat(full)
		if err != nil {
			t.Fatalf("stat %s: %v", full, err)
		}
		if info.Mode().Perm() != 0o444 {
			t.Fatalf("%s mode = %o, want 0444", item.LocalPath, info.Mode().Perm())
		}
		data, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("read %s: %v", full, err)
		}
		if string(data) != string(stub.files[item.SourcePath]) {
			t.Fatalf("%s content = %q, want %q", item.LocalPath, string(data), string(stub.files[item.SourcePath]))
		}
	}

	// Simulate gs sync refresh: update one guide and remove the other.
	stub.mu.Lock()
	stub.files["/acme/AGENTS.md"] = []byte("# Acme Root Guide v2\n")
	delete(stub.files, "/acme/payments/CLAUDE.md")
	stub.mu.Unlock()

	refreshed := (Runner{}).hydrateAncestorAgentGuides(
		context.Background(),
		client,
		wsDir,
		"sha256:c2",
		[]string{"/acme/payments/checkout"},
	)
	wantRefreshed := []AncestorAgentGuide{
		{LocalPath: ".gs/ancestor-guides/acme/AGENTS.md", SourcePath: "/acme/AGENTS.md"},
	}
	if !reflect.DeepEqual(refreshed, wantRefreshed) {
		t.Fatalf("refreshed = %+v, want %+v", refreshed, wantRefreshed)
	}

	updatedPath := filepath.Join(wsDir, ".gs", "ancestor-guides", "acme", "AGENTS.md")
	data, err := os.ReadFile(updatedPath)
	if err != nil {
		t.Fatalf("read refreshed guide: %v", err)
	}
	if !strings.Contains(string(data), "v2") {
		t.Fatalf("expected refreshed v2 content, got %q", string(data))
	}
	info, err := os.Stat(updatedPath)
	if err != nil {
		t.Fatalf("stat refreshed guide: %v", err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("refreshed guide mode = %o, want 0444", info.Mode().Perm())
	}

	removedPath := filepath.Join(wsDir, ".gs", "ancestor-guides", "acme", "payments", "CLAUDE.md")
	if _, err := os.Stat(removedPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale ancestor guide %s to be pruned, got err=%v", removedPath, err)
	}
}
