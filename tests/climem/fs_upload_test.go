package climem

import (
	"bytes"
	"context"
	"encoding/json"
	"gitslice.io/gitslice/cli"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestFSUploadWriteAndMkdirAreIdempotent(t *testing.T) {
	ctx := context.Background()
	tokens := map[string]string{}
	serverAddr, mem := startAgentSignupServerWithStores(t, true, tokens)

	subjectID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "svc-upload-idem", "idem@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.SetVerifiedEmails(ctx, subjectID, storage.ProviderService, []string{"idem@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, subjectID, "alice"); err != nil {
		t.Fatal(err)
	}
	token := "tok_alice_upload_idem"
	tokens[token] = subjectID

	home := t.TempDir()
	runner := cli.Runner{Home: home, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if err := runner.WriteUserConfig(cli.UserConfig{
		ServerAddr: serverAddr,
		Token:      token,
		SubjectID:  subjectID,
	}); err != nil {
		t.Fatal(err)
	}

	runAndDecode := func(args ...string) cli.TestFileMutationOutput {
		t.Helper()
		var stdout, stderr bytes.Buffer
		r := cli.Runner{Home: home, Stdout: &stdout, Stderr: &stderr}
		if err := r.Run(ctx, append(args, "--json")); err != nil {
			t.Fatalf("gs %v failed: %v\nstderr:\n%s", args, err, stderr.String())
		}
		var out cli.TestFileMutationOutput
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal gs %v output %q: %v", args, stdout.String(), err)
		}
		return out
	}
	publish := func(csID string) {
		t.Helper()
		if _, err := mem.Changesets.Submit(ctx, csID, ""); err != nil {
			t.Fatalf("submit %s: %v", csID, err)
		}
		if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
			t.Fatalf("publish %s: %v", csID, err)
		}
	}
	changesetCount := func() int {
		t.Helper()
		list, _, err := mem.Changesets.List(ctx, storage.ChangesetListFilter{
			Slice: &corev1.SliceRef{Account: "alice", Slice: "home"},
			Limit: 100,
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}

	// Build a local directory with 2 files and 1 empty directory.
	srcDir := filepath.Join(t.TempDir(), "bundle")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "README.md"), []byte("# Bundle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "a.txt"), []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// First upload creates a changeset with all 3 paths (2 files + 1 empty dir).
	first := runAndDecode("fs", "upload", srcDir, "/alice/bundle", "--recursive", "--no-submit")
	if first.UpToDate || first.ChangesetID == "" || len(first.ChangedPaths) != 3 {
		t.Fatalf("first upload = %+v, want 3 changed paths and a changeset", first)
	}
	publish(first.ChangesetID)
	countAfterFirst := changesetCount()

	// Re-uploading the exact same directory reports up-to-date and creates no changeset.
	var textOut, textErr bytes.Buffer
	textRunner := cli.Runner{Home: home, Stdout: &textOut, Stderr: &textErr}
	if err := textRunner.Run(ctx, []string{"fs", "upload", srcDir, "/alice/bundle", "--recursive", "--no-submit"}); err != nil {
		t.Fatalf("second upload text failed: %v\n%s", err, textErr.String())
	}
	if !strings.Contains(textOut.String(), "already up to date in alice:home") {
		t.Fatalf("second upload text = %q, want already up to date", textOut.String())
	}
	secondJSON := runAndDecode("fs", "upload", srcDir, "/alice/bundle", "--recursive", "--no-submit")
	if !secondJSON.UpToDate || secondJSON.ChangesetID != "" || len(secondJSON.ChangedPaths) != 0 {
		t.Fatalf("second upload json = %+v, want up_to_date=true and no changeset", secondJSON)
	}
	if got := changesetCount(); got != countAfterFirst {
		t.Fatalf("changeset count after identical re-upload = %d, want %d", got, countAfterFirst)
	}

	// Modifying only 1 file uploads only that 1 path.
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "a.txt"), []byte("beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	partial := runAndDecode("fs", "upload", srcDir, "/alice/bundle", "--recursive", "--no-submit")
	if partial.UpToDate || len(partial.ChangedPaths) != 1 || partial.ChangedPaths[0] != "/alice/bundle/sub/a.txt" {
		t.Fatalf("partial upload = %+v, want only /alice/bundle/sub/a.txt", partial)
	}
	publish(partial.ChangesetID)

	// Re-uploading a single unchanged file is a no-op.
	countBeforeSingle := changesetCount()
	singleNoOp := runAndDecode("fs", "upload", filepath.Join(srcDir, "README.md"), "/alice/bundle/README.md", "--no-submit")
	if !singleNoOp.UpToDate || singleNoOp.ChangesetID != "" {
		t.Fatalf("single file re-upload = %+v, want up_to_date=true", singleNoOp)
	}

	// Writing identical text to an existing file is a no-op.
	writeNoOp := runAndDecode("fs", "write", "/alice/bundle/README.md", "--text", "# Bundle\n", "--no-submit")
	if !writeNoOp.UpToDate || writeNoOp.ChangesetID != "" {
		t.Fatalf("identical fs write = %+v, want up_to_date=true", writeNoOp)
	}

	// mkdir on an existing directory is a no-op.
	mkdirNoOp := runAndDecode("fs", "mkdir", "/alice/bundle/empty", "--no-submit")
	if !mkdirNoOp.UpToDate || mkdirNoOp.ChangesetID != "" {
		t.Fatalf("existing fs mkdir = %+v, want up_to_date=true", mkdirNoOp)
	}
	if got := changesetCount(); got != countBeforeSingle {
		t.Fatalf("changeset count after no-op single/write/mkdir = %d, want %d", got, countBeforeSingle)
	}
}
