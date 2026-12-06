package gitmirror

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/server/internal/outbound"
)

func TestParseGitlinksGitmodulesAndResolveSubmoduleURL(t *testing.T) {
	rawTree := []byte(
		"100644 blob aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\tREADME.md\x00" +
			"160000 commit 1111111111111111111111111111111111111111\tvendor/lib\x00" +
			"160000 commit 2222222222222222222222222222222222222222\tlibs/core\x00",
	)
	links := ParseGitlinks(rawTree)
	if len(links) != 2 || links[0].Path != "libs/core" || links[0].CommitSHA != "2222222222222222222222222222222222222222" ||
		links[1].Path != "vendor/lib" || links[1].CommitSHA != "1111111111111111111111111111111111111111" {
		t.Fatalf("ParseGitlinks = %+v", links)
	}

	gitmodules := []byte(`
[submodule "vendor/lib"]
	path = vendor/lib
	url = ../shared-lib.git
[submodule "core"]
	path = libs/core
	url = git@github.com:acme/core.git
`)
	mods := ParseGitmodules(gitmodules)
	if mods["vendor/lib"] != "../shared-lib.git" || mods["libs/core"] != "git@github.com:acme/core.git" {
		t.Fatalf("ParseGitmodules = %+v", mods)
	}

	pubPolicy := outbound.Policy{}
	// Relative HTTPS URL resolved against parent.
	if got, err := ResolveSubmoduleURL("https://github.com/acme/app.git", "../shared-lib.git", pubPolicy); err != nil || got != "https://github.com/acme/shared-lib.git" {
		t.Fatalf("relative HTTPS resolve = (%q, %v)", got, err)
	}
	// SCP-style SSH URL converted to HTTPS.
	if got, err := ResolveSubmoduleURL("https://github.com/acme/app.git", "git@github.com:acme/core.git", pubPolicy); err != nil || got != "https://github.com/acme/core.git" {
		t.Fatalf("SCP SSH resolve = (%q, %v)", got, err)
	}
	// Private localhost URL blocked under public policy.
	if _, err := ResolveSubmoduleURL("https://github.com/acme/app.git", "https://127.0.0.1/secret.git", pubPolicy); err == nil {
		t.Fatal("expected private submodule URL to be blocked")
	}

	// Same-host credential forwarding only (never leak token to a different host).
	privPolicy := outbound.Policy{AllowPrivate: true}
	parent := Target{URL: "https://github.com/acme/app.git", Username: "x-access-token", Token: "ghp_tok", AllowLocal: true}
	if !sameCredentialOrigin(parent.URL, "https://github.com/acme/lib.git", false) {
		t.Fatal("same host should forward credentials")
	}
	if sameCredentialOrigin(parent.URL, "https://gitlab.com/other/lib.git", false) {
		t.Fatal("different host must NOT forward credentials")
	}
	localSub, err := ResolveSubmoduleURL("/tmp/org/app.git", "../lib.git", privPolicy)
	if err != nil || localSub != "/tmp/org/lib.git" {
		t.Fatalf("local relative resolve = (%q, %v)", localSub, err)
	}
}

func TestFetchSubmoduleCommit(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "sub.git")
	work := filepath.Join(tmp, "work")
	cacheDir := filepath.Join(tmp, "cache.git")

	runGitCmd(t, tmp, "init", "--bare", "-b", "main", remote)
	runGitCmd(t, tmp, "clone", remote, work)
	runGitCmd(t, work, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(work, "lib.go"), []byte("package lib\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, work, "add", ".")
	runGitCmd(t, work, "commit", "-m", "lib v1")
	c1 := runGitCmd(t, work, "rev-parse", "HEAD")
	runGitCmd(t, work, "push", "-u", "origin", "main")

	target := Target{URL: remote, AllowLocal: true}
	if err := FetchSubmoduleCommit(ctx, cacheDir, target, c1); err != nil {
		t.Fatalf("FetchSubmoduleCommit: %v", err)
	}
	// Second call is an immediate cache hit.
	if err := FetchSubmoduleCommit(ctx, cacheDir, target, c1); err != nil {
		t.Fatalf("cached FetchSubmoduleCommit: %v", err)
	}
	g := runner{dir: cacheDir}
	if !g.commitExists(ctx, c1) {
		t.Fatalf("expected commit %s in submodule cache", c1)
	}
}
