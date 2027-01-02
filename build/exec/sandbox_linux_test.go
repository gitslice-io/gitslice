//go:build linux

package exec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSandboxExecutor_ReadOnlyWorkspaceAndHiddenHost(t *testing.T) {
	if err := ProbeSandbox(); err != nil {
		t.Skipf("Linux mount-namespace sandbox unavailable on this host: %v", err)
	}

	parent := t.TempDir()
	ws := filepath.Join(parent, "slice-ws")
	mat := filepath.Join(parent, "materialized")
	hostGoPath := filepath.Join(parent, "host-gopath")
	hostModCache := filepath.Join(parent, "host-modcache")
	for _, d := range []string{ws, mat, hostGoPath, filepath.Join(hostModCache, "example.com", "fixture@v1.0.0")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("live-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mat, "hello.txt"), []byte("immutable-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "host_secret.txt"), []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostGoPath, "config.txt"), []byte("mutable-gopath"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostModCache, "example.com", "fixture@v1.0.0", "data.txt"), []byte("mutable-modcache"), 0o644); err != nil {
		t.Fatal(err)
	}

	sb := NewSandboxExecutor()
	if !sb.FilesystemIsolated() || sb.IsolationPolicy() != IsolationPolicyLinuxSandboxV4 {
		t.Fatalf("expected SandboxExecutor strict isolation policy %q, got isolated=%v policy=%q",
			IsolationPolicyLinuxSandboxV4, sb.FilesystemIsolated(), sb.IsolationPolicy())
	}

	// 1. With MaterializedWorkspaceRoot: mounts immutable tree at canonical /workspace,
	//    blocks writes, hides host sibling files, host $GOPATH, and host $GOMODCACHE,
	//    enforces deterministic umask 0022, provides fresh ephemeral /tmp and $GOCACHE,
	//    and reports FilesystemIsolated=true + IsolationPolicyLinuxSandboxV4.
	res := sb.Run(context.Background(), CommandRequest{
		WorkDir:                   ws,
		WorkspaceRoot:             ws,
		MaterializedWorkspaceRoot: mat,
		TargetEnv:                 map[string]string{"GOPATH": hostGoPath, "GOMODCACHE": hostModCache},
		Argv: []string{
			"/bin/sh", "-c",
			`set -e
test "$(pwd)" = "/workspace"
test "$(umask)" = "0022"
val="$(cat hello.txt)"
test "$val" = "immutable-data"
if touch mutated.txt 2>/dev/null; then
  echo "ERROR_WS_WRITABLE"
  exit 10
fi
if cat ../host_secret.txt 2>/dev/null; then
  echo "ERROR_EXT_VISIBLE"
  exit 11
fi
test "$GOPATH" = "/tmp/gopath"
if cat "$GOPATH/config.txt" 2>/dev/null; then
  echo "ERROR_GOPATH_VISIBLE"
  exit 12
fi
test "$GOMODCACHE" = "/gomodcache"
if cat "$GOMODCACHE/example.com/fixture@v1.0.0/data.txt" 2>/dev/null; then
  echo "ERROR_HOST_MODCACHE_VISIBLE"
  exit 13
fi
test "$GOCACHE" = "/tmp/gocache"
printf 'ok' > "$TMPDIR/scratch.txt"
test "$(cat "$TMPDIR/scratch.txt")" = "ok"
echo "SANDBOX_VERIFIED"
`,
		},
	})
	if res.ExitCode != 0 || !res.FilesystemIsolated || res.IsolationPolicy != IsolationPolicyLinuxSandboxV4 || !strings.Contains(res.Output, "SANDBOX_VERIFIED") {
		t.Fatalf("unexpected materialized sandbox result: exit=%d isolated=%v policy=%q output=%q",
			res.ExitCode, res.FilesystemIsolated, res.IsolationPolicy, res.Output)
	}

	// 2. Without MaterializedWorkspaceRoot (live bind mount): still runs read-only safely,
	//    but MUST withhold strict isolation evidence (FilesystemIsolated=false, IsolationPolicy="").
	liveRes := sb.Run(context.Background(), CommandRequest{
		WorkDir:       ws,
		WorkspaceRoot: ws,
		Argv:          []string{"/bin/sh", "-c", `test "$(pwd)" = "/workspace" && test "$(cat hello.txt)" = "live-data"`},
	})
	if liveRes.ExitCode != 0 || liveRes.FilesystemIsolated || liveRes.IsolationPolicy != "" {
		t.Fatalf("live bind mount MUST withhold strict isolation, got exit=%d isolated=%v policy=%q out=%q",
			liveRes.ExitCode, liveRes.FilesystemIsolated, liveRes.IsolationPolicy, liveRes.Output)
	}

	// 3. Persistent GoCacheDir configured: MUST withhold strict isolation.
	sbWithCache := NewSandboxExecutor()
	sbWithCache.GoCacheDir = filepath.Join(parent, "persistent-gocache")
	if sbWithCache.FilesystemIsolated() || sbWithCache.IsolationPolicy() != "" {
		t.Fatalf("SandboxExecutor with persistent GoCacheDir MUST withhold strict isolation, got isolated=%v policy=%q",
			sbWithCache.FilesystemIsolated(), sbWithCache.IsolationPolicy())
	}

	// 4. Unkeyed ExtraReadOnlyPaths configured: MUST withhold strict isolation.
	sbWithExtra := NewSandboxExecutor()
	sbWithExtra.ExtraReadOnlyPaths = []string{hostModCache}
	if sbWithExtra.FilesystemIsolated() || sbWithExtra.IsolationPolicy() != "" {
		t.Fatalf("SandboxExecutor with ExtraReadOnlyPaths MUST withhold strict isolation, got isolated=%v policy=%q",
			sbWithExtra.FilesystemIsolated(), sbWithExtra.IsolationPolicy())
	}

	// 5. WorkDir escaping WorkspaceRoot must fail closed with FilesystemIsolated == false.
	esc := sb.Run(context.Background(), CommandRequest{
		WorkDir:       parent,
		WorkspaceRoot: ws,
		Argv:          []string{"/bin/sh", "-c", "echo escaped"},
	})
	if esc.ExitCode == 0 || esc.FilesystemIsolated || esc.IsolationPolicy != "" {
		t.Fatalf("expected escaping workdir to fail closed, got exit=%d isolated=%v policy=%q out=%q",
			esc.ExitCode, esc.FilesystemIsolated, esc.IsolationPolicy, esc.Output)
	}
}

func TestStdlibCacheOwnershipMismatchPreservesForeignMarkerAndContents(t *testing.T) {
	// Case 1: Pre-existing .gs-stdlib-cache-v1 with a foreign .gs-stdlib-cache-owner
	// body and unrelated data must NOT be overwritten, and seeds/staging must NOT be created.
	t.Run("foreign_owner_marker_preserved", func(t *testing.T) {
		cacheRoot := t.TempDir()
		ownedRoot := stdlibOwnedCacheRoot(cacheRoot)
		if err := os.MkdirAll(ownedRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		foreignMarkerBody := "foreign-tool-owner-v9\n"
		ownerMarker := filepath.Join(ownedRoot, stdlibCacheOwnerMarkerFile)
		if err := os.WriteFile(ownerMarker, []byte(foreignMarkerBody), 0o600); err != nil {
			t.Fatal(err)
		}
		foreignData := filepath.Join(ownedRoot, "keep.txt")
		if err := os.WriteFile(foreignData, []byte("precious-user-data\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Repro with nonexistent Go binary (and again with default Go binary).
		for _, goBin := range []string{"/nonexistent/go-bin", "go"} {
			seedDir, state, diagErr := ensureStdlibGoCacheSeed(cacheRoot, 2, goBin, "/nonexistent/goroot")
			if seedDir != "" || state != "skipped" || !strings.Contains(diagErr, "ownership mismatch") {
				t.Fatalf("goBin=%q: expected skipped ownership mismatch diagnostic, got dir=%q state=%q err=%q",
					goBin, seedDir, state, diagErr)
			}
		}

		// Foreign marker and user file MUST be completely unchanged; seeds/ and staging/ MUST NOT be created.
		gotMarker, err := os.ReadFile(ownerMarker)
		if err != nil || string(gotMarker) != foreignMarkerBody {
			t.Fatalf("foreign owner marker was overwritten or damaged: err=%v got=%q want=%q", err, string(gotMarker), foreignMarkerBody)
		}
		gotData, err := os.ReadFile(foreignData)
		if err != nil || string(gotData) != "precious-user-data\n" {
			t.Fatalf("foreign file was damaged: err=%v got=%q", err, string(gotData))
		}
		for _, sub := range []string{stdlibSeedsSubdir, stdlibStagingSubdir} {
			if _, err := os.Lstat(filepath.Join(ownedRoot, sub)); !os.IsNotExist(err) {
				t.Fatalf("expected %q NOT to be created under foreign ownedRoot, stat err=%v", sub, err)
			}
		}

		// CleanupStdlibCache must also leave foreign cache directory intact.
		sb := NewSandboxExecutor()
		sb.StdlibCacheRoot = cacheRoot
		if err := sb.CleanupStdlibCache(); err != nil {
			t.Fatalf("CleanupStdlibCache returned error on foreign dir: %v", err)
		}
		if got, err := os.ReadFile(ownerMarker); err != nil || string(got) != foreignMarkerBody {
			t.Fatalf("CleanupStdlibCache damaged foreign owner marker: err=%v got=%q", err, string(got))
		}
		if got, err := os.ReadFile(foreignData); err != nil || string(got) != "precious-user-data\n" {
			t.Fatalf("CleanupStdlibCache damaged foreign file: err=%v got=%q", err, string(got))
		}
	})

	// Case 2: Pre-existing .gs-stdlib-cache-v1 without ANY owner marker (non-empty or empty)
	// must NOT be claimed or populated with markers/subdirs.
	t.Run("existing_unmarked_dir_preserved", func(t *testing.T) {
		for _, withFile := range []bool{true, false} {
			cacheRoot := t.TempDir()
			ownedRoot := stdlibOwnedCacheRoot(cacheRoot)
			if err := os.MkdirAll(ownedRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			var userFile string
			if withFile {
				userFile = filepath.Join(ownedRoot, "note.txt")
				if err := os.WriteFile(userFile, []byte("unmarked-dir\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			seedDir, state, diagErr := ensureStdlibGoCacheSeed(cacheRoot, 2, "/nonexistent/go-bin", "")
			if seedDir != "" || state != "skipped" || !strings.Contains(diagErr, "ownership mismatch") {
				t.Fatalf("withFile=%v: expected skipped ownership mismatch, got dir=%q state=%q err=%q",
					withFile, seedDir, state, diagErr)
			}
			if _, err := os.Lstat(filepath.Join(ownedRoot, stdlibCacheOwnerMarkerFile)); !os.IsNotExist(err) {
				t.Fatalf("withFile=%v: owner marker MUST NOT be created in pre-existing unmarked dir", withFile)
			}
			for _, sub := range []string{stdlibSeedsSubdir, stdlibStagingSubdir} {
				if _, err := os.Lstat(filepath.Join(ownedRoot, sub)); !os.IsNotExist(err) {
					t.Fatalf("withFile=%v: %q MUST NOT be created in pre-existing unmarked dir", withFile, sub)
				}
			}
			if withFile {
				if got, err := os.ReadFile(userFile); err != nil || string(got) != "unmarked-dir\n" {
					t.Fatalf("unmarked dir user file damaged: err=%v got=%q", err, string(got))
				}
			}
		}
	})
}
