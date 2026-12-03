package vfs_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/vfs"
	"gitslice.io/gitslice/vfs/blame"
	"gitslice.io/gitslice/vfs/memory"
)

func TestVFSReadWriteDiffAndUnifiedDiff(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}

	c1, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "alice",
		Message: "initial commit",
		Edits: []vfs.Edit{
			{Path: "/svc/api/main.go", Content: []byte("package main\n\nfunc main() {}\n")},
			{Path: "/svc/web/index.html", Content: []byte("<h1>hello</h1>\n")},
		},
	})
	if err != nil {
		t.Fatalf("commit 1: %v", err)
	}

	data, entry, err := fs.ReadFile(ctx, vfs.DefaultRef, "/svc/api/main.go")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "package main\n\nfunc main() {}\n" || entry.Mode != vfs.DefaultFileMode {
		t.Fatalf("unexpected file: %q mode=%o", data, entry.Mode)
	}

	entries, err := fs.ListDir(ctx, vfs.DefaultRef, "/svc")
	if err != nil || len(entries) != 2 {
		t.Fatalf("ListDir(/svc) = %v, %v", entries, err)
	}

	c2, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c1.Commit.ID,
		Author:       "bob",
		Message:      "update main and delete index",
		Edits: []vfs.Edit{
			{Path: "/svc/api/main.go", Content: []byte("package main\n\nfunc main() { println(\"ok\") }\n")},
			{Path: "/svc/web/index.html", Delete: true},
		},
	})
	if err != nil {
		t.Fatalf("commit 2: %v", err)
	}

	diff, err := fs.Diff(ctx, c1.Commit.ID, c2.Commit.ID, "/")
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if len(diff.Changes) != 2 {
		t.Fatalf("expected 2 changes, got %+v", diff.Changes)
	}

	udiff, err := fs.UnifiedDiff(ctx, c1.Commit.ID, c2.Commit.ID, "/svc/api")
	if err != nil {
		t.Fatalf("UnifiedDiff: %v", err)
	}
	if !strings.Contains(udiff, `println("ok")`) {
		t.Fatalf("expected updated line in unified diff:\n%s", udiff)
	}
}

func TestVFSParallelLandingDisjointPaths(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open(vfs.WithMaxLandingRetries(64))
	if err != nil {
		t.Fatal(err)
	}

	seed, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "seed",
		Message: "seed repo",
		Edits:   []vfs.Edit{{Path: "/README.md", Content: []byte("# Monorepo\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}

	const agents = 16
	var wg sync.WaitGroup
	errs := make([]error, agents)
	for i := 0; i < agents; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, err := fs.Commit(ctx, vfs.CommitRequest{
				BaseCommitID: seed.Commit.ID,
				Author:       fmt.Sprintf("agent-%02d", id),
				Message:      fmt.Sprintf("add module %02d", id),
				Edits: []vfs.Edit{{
					Path:    fmt.Sprintf("/services/agent-%02d/handler.go", id),
					Content: []byte(fmt.Sprintf("package agent%02d\n", id)),
				}},
			})
			errs[id] = err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("agent %d failed to land: %v", i, err)
		}
	}

	files, err := fs.ListFiles(ctx, vfs.DefaultRef, "/services")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != agents {
		t.Fatalf("expected %d landed files, got %d", agents, len(files))
	}
}

func TestVFSAutoMergeAndConflictDetection(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}

	baseText := strings.Join([]string{
		"line 1",
		"line 2",
		"line 3",
		"line 4",
		"line 5",
		"line 6",
		"line 7",
		"line 8",
	}, "\n") + "\n"

	seed, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "seed",
		Message: "base file",
		Edits:   []vfs.Edit{{Path: "/shared/config.txt", Content: []byte(baseText)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Agent A edits line 1.
	oursText := strings.Replace(baseText, "line 1", "line 1 (agent-a)", 1)
	if _, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: seed.Commit.ID,
		Author:       "agent-a",
		Message:      "update top",
		Edits:        []vfs.Edit{{Path: "/shared/config.txt", Content: []byte(oursText)}},
	}); err != nil {
		t.Fatal(err)
	}

	// Agent B edits line 8 against the stale seed base with AutoMerge enabled.
	theirsText := strings.Replace(baseText, "line 8", "line 8 (agent-b)", 1)
	res, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: seed.Commit.ID,
		Author:       "agent-b",
		Message:      "update bottom",
		AutoMerge:    true,
		Edits:        []vfs.Edit{{Path: "/shared/config.txt", Content: []byte(theirsText)}},
	})
	if err != nil {
		t.Fatalf("expected clean auto-merge, got: %v", err)
	}
	if !res.AutoMerged || len(res.MergedPaths) != 1 || res.MergedPaths[0] != "/shared/config.txt" {
		t.Fatalf("expected AutoMerged on /shared/config.txt, got %+v", res)
	}
	merged, _, err := fs.ReadFile(ctx, vfs.DefaultRef, "/shared/config.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(merged), "line 1 (agent-a)") || !strings.Contains(string(merged), "line 8 (agent-b)") {
		t.Fatalf("merged content missing one side:\n%s", merged)
	}

	// Agent C edits line 1 against the same stale seed -> genuine conflict.
	conflictText := strings.Replace(baseText, "line 1", "line 1 (agent-c)", 1)
	_, err = fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: seed.Commit.ID,
		Author:       "agent-c",
		Message:      "conflicting top edit",
		AutoMerge:    true,
		Edits:        []vfs.Edit{{Path: "/shared/config.txt", Content: []byte(conflictText)}},
	})
	if !errors.Is(err, vfs.ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}
	var ce *vfs.ConflictError
	if !errors.As(err, &ce) || len(ce.Conflicts) != 1 || ce.Conflicts[0].Path != "/shared/config.txt" {
		t.Fatalf("expected ConflictError for /shared/config.txt, got %#v", err)
	}
}

func TestVFSViewIsolationAndMoveAwareHistoryAndBlame(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}

	c1, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "alice",
		Message: "create billing and auth",
		Edits: []vfs.Edit{
			{Path: "/apps/billing/calc.go", Content: []byte("package billing\n\nfunc Total() int {\n\treturn 10\n}\n")},
			{Path: "/apps/auth/login.go", Content: []byte("package auth\n")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Move /apps/billing/calc.go -> /apps/billing/invoice.go and edit line 4.
	c2, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c1.Commit.ID,
		Author:       "bob",
		Message:      "rename calc.go to invoice.go and update return value",
		Edits: []vfs.Edit{
			{
				Path:     "/apps/billing/invoice.go",
				MoveFrom: "/apps/billing/calc.go",
				Content:  []byte("package billing\n\nfunc Total() int {\n\treturn 42\n}\n"),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Scope a View to /apps/billing.
	billing, err := fs.View("/apps/billing")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := billing.ReadFile(ctx, vfs.DefaultRef, "/apps/auth/login.go"); !errors.Is(err, vfs.ErrScopeViolation) {
		t.Fatalf("expected ErrScopeViolation reading outside view, got %v", err)
	}
	if _, err := billing.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c2.Commit.ID,
		Author:       "eve",
		Message:      "escape attempt",
		Edits:        []vfs.Edit{{Path: "/apps/auth/pwn.go", Content: []byte("nope")}},
	}); !errors.Is(err, vfs.ErrScopeViolation) {
		t.Fatalf("expected ErrScopeViolation writing outside view, got %v", err)
	}

	// FollowMoves Log should return BOTH c2 (invoice.go) and c1 (calc.go).
	page, err := billing.Log(ctx, vfs.LogQuery{Path: "/apps/billing/invoice.go", FollowMoves: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Commits) != 2 || page.Commits[0].ID != c2.Commit.ID || page.Commits[1].ID != c1.Commit.ID {
		t.Fatalf("expected [c2, c1] with FollowMoves, got %+v", page.Commits)
	}

	// Blame should credit lines 1..3 and 5 to alice (c1) and line 4 to bob (c2), even across the rename!
	res, err := billing.Blame(ctx, vfs.DefaultRef, "/apps/billing/invoice.go")
	if err != nil {
		t.Fatalf("Blame: %v", err)
	}
	if res.LineCount != 5 {
		t.Fatalf("LineCount = %d, want 5", res.LineCount)
	}
	lineOwner := func(line int) string {
		for _, rg := range res.Ranges {
			if line >= rg.StartLine && line < rg.StartLine+rg.LineCount {
				return res.Commits[rg.CommitID].Author
			}
		}
		return ""
	}
	if got := lineOwner(1); got != "alice" {
		t.Fatalf("line 1 author = %q, want alice", got)
	}
	if got := lineOwner(4); got != "bob" {
		t.Fatalf("line 4 author = %q, want bob", got)
	}
	if got := lineOwner(5); got != "alice" {
		t.Fatalf("line 5 author = %q, want alice", got)
	}

	// Second Blame call hits the cached snapshot cleanly.
	res2, err := billing.Blame(ctx, vfs.DefaultRef, "/apps/billing/invoice.go")
	if err != nil || len(res2.Ranges) != len(res.Ranges) {
		t.Fatalf("cached Blame mismatch: %+v, err=%v", res2, err)
	}

	// Binary files return blame.ErrBinary.
	if _, err := billing.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c2.Commit.ID,
		Author:       "alice",
		Message:      "add binary",
		Edits:        []vfs.Edit{{Path: "/apps/billing/logo.bin", Content: []byte{0x00, 0x01, 0x02}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := billing.Blame(ctx, vfs.DefaultRef, "/apps/billing/logo.bin"); !errors.Is(err, blame.ErrBinary) {
		t.Fatalf("expected blame.ErrBinary, got %v", err)
	}
}
