package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func cachedListingFiles(cacheDir string) []string {
	pb, _ := filepath.Glob(filepath.Join(cacheDir, "listings", "*", "*.pb"))
	legacy, _ := filepath.Glob(filepath.Join(cacheDir, "listings", "*", "*.json"))
	return append(pb, legacy...)
}

func stripCachedListingEntry(t *testing.T, listingPath, substr string) bool {
	t.Helper()
	data, err := os.ReadFile(listingPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc corev1.CheckoutEntries
	isJSON := len(bytes.TrimLeft(data, " \t\r\n")) > 0 && bytes.TrimLeft(data, " \t\r\n")[0] == '{'
	if isJSON {
		if err := protojson.Unmarshal(data, &doc); err != nil {
			t.Fatalf("unmarshal cached JSON listing %s: %v", listingPath, err)
		}
	} else {
		if err := proto.Unmarshal(data, &doc); err != nil {
			t.Fatalf("unmarshal cached protobuf listing %s: %v", listingPath, err)
		}
	}
	kept := make([]*corev1.TreeEntry, 0, len(doc.Entries))
	removed := false
	for _, entry := range doc.Entries {
		if strings.Contains(entry.GetPath(), substr) {
			removed = true
			continue
		}
		kept = append(kept, entry)
	}
	if !removed {
		return false
	}
	doc.Entries = kept
	var out []byte
	if isJSON {
		out, err = protojson.Marshal(&doc)
	} else {
		out, err = proto.Marshal(&doc)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(listingPath, out, 0o600); err != nil {
		t.Fatal(err)
	}
	return true
}

// TestCheckoutListingCache covers fb_3fc4 (5): a workspace made at a commit
// whose listing this machine already has takes the listing from the local
// cache (the server still answers the header, so access is checked), and
// GS_LISTING_CACHE=off goes to the server.
func TestCheckoutListingCache(t *testing.T) {
	isolateClientCache(t)
	ts := startTestServer(t)
	home := t.TempDir()
	cacheDir := filepath.Join(home, ".cache", "gitslice")
	first := t.TempDir()
	loginTestCLI(t, ts, home, first)
	runCLI(t, home, first, "workspace", "init", "acme/payment")
	writeWorkspaceFile(t, first, "acme/payment/keep.txt", "keep\n")
	writeWorkspaceFile(t, first, "acme/payment/drop.txt", "drop\n")
	runCLI(t, home, first, "create", "--all", "--message", "two files", "--submit")

	// With a warm object cache, a checkout asks for the listing only, and
	// keeps it.
	runCLI(t, home, t.TempDir(), "init", "acme/payment")
	listings := cachedListingFiles(cacheDir)
	if len(listings) == 0 {
		t.Fatalf("no listing cached under %s", cacheDir)
	}
	// Take drop.txt out of every cached listing: a checkout that uses the
	// cache does not have it.
	for _, path := range listings {
		stripCachedListingEntry(t, path, "drop.txt")
	}
	cached := t.TempDir()
	runCLI(t, home, cached, "init", "acme/payment")
	if _, err := os.Stat(workspaceDiskPath(cached, "acme/payment/drop.txt")); err == nil {
		t.Fatal("the checkout did not use the cached listing")
	}
	assertWorkspaceFile(t, cached, "acme/payment/keep.txt", "keep\n")

	t.Setenv("GS_LISTING_CACHE", "off")
	fresh := t.TempDir()
	runCLI(t, home, fresh, "init", "acme/payment")
	assertWorkspaceFile(t, fresh, "acme/payment/drop.txt", "drop\n")
}

// TestCheckoutListingDelta: once the slice has moved past the listing this
// machine has, a checkout asks for the changes since it (CheckoutHeader.delta)
// and applies them, so the new workspace has the new commit's files: added,
// changed and removed ones. The proof that the cached listing was the base: a
// file the test takes out of it, and which did not change since, is missing
// from the new workspace.
func TestCheckoutListingDelta(t *testing.T) {
	isolateClientCache(t)
	ts := startTestServer(t)
	home := t.TempDir()
	cacheDir := filepath.Join(home, ".cache", "gitslice")
	work := t.TempDir()
	loginTestCLI(t, ts, home, work)
	runCLI(t, home, work, "workspace", "init", "acme/payment")
	writeWorkspaceFile(t, work, "acme/payment/keep.txt", "keep\n")
	writeWorkspaceFile(t, work, "acme/payment/marker.txt", "marker\n")
	writeWorkspaceFile(t, work, "acme/payment/old/drop.txt", "drop\n")
	writeWorkspaceFile(t, work, "acme/payment/edit.txt", "before\n")
	runCLI(t, home, work, "create", "--all", "--message", "first", "--submit")

	runCLI(t, home, t.TempDir(), "init", "acme/payment") // caches the listing
	listings := cachedListingFiles(cacheDir)
	if len(listings) != 1 {
		t.Fatalf("cached listings = %v, want one", listings)
	}
	if !stripCachedListingEntry(t, listings[0], "marker.txt") {
		t.Fatalf("marker.txt is not in the cached listing %s", listings[0])
	}

	runCLI(t, home, work, "sync")
	writeWorkspaceFile(t, work, "acme/payment/edit.txt", "after\n")
	writeWorkspaceFile(t, work, "acme/payment/new/added.txt", "added\n")
	if err := os.RemoveAll(workspaceDiskPath(work, "acme/payment/old")); err != nil {
		t.Fatal(err)
	}
	runCLI(t, home, work, "create", "--all", "--message", "second", "--submit")

	next := t.TempDir()
	runCLI(t, home, next, "init", "acme/payment")
	assertWorkspaceFile(t, next, "acme/payment/keep.txt", "keep\n")
	assertWorkspaceFile(t, next, "acme/payment/edit.txt", "after\n")
	assertWorkspaceFile(t, next, "acme/payment/new/added.txt", "added\n")
	if _, err := os.Stat(workspaceDiskPath(next, "acme/payment/old")); err == nil {
		t.Fatal("old/ was removed upstream but is in the new workspace")
	}
	if _, err := os.Stat(workspaceDiskPath(next, "acme/payment/marker.txt")); err == nil {
		t.Fatal("marker.txt is in the new workspace: the checkout did not start from the cached listing")
	}
}
