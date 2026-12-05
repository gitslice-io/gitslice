package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestMergeOnSubmitAutoMergesGoASTAndJSONYAML(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "smart-merge"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/app"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}

	baseGo := `package app

import "fmt"

func Base() string {
	return fmt.Sprint("base")
}
`
	baseJSON := `{
  "name": "app",
  "scripts": {
    "build": "vite build"
  }
}
`
	baseYAML := `version: 1
checks:
  unit:
    run: go test ./...
`

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/app/handler.go":   baseGo,
		"/acme/app/package.json": baseJSON,
		"/acme/app/config.yaml":  baseYAML,
	}, "seed smart merge files")

	// Author creates a draft based on baseCommit adding an import + EOF func,
	// a JSON key, and a YAML key.
	oursGo := `package app

import (
	"fmt"
	"strings"
)

func Base() string {
	return fmt.Sprint("base")
}

func OursFunc(s string) string {
	return strings.TrimSpace(s)
}
`
	oursJSON := `{
  "name": "app",
  "scripts": {
    "build": "vite build",
    "lint": "eslint ."
  }
}
`
	oursYAML := `version: 1
checks:
  unit:
    run: go test ./...
  lint:
    run: go vet ./...
`
	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/app/handler.go":   oursGo,
		"/acme/app/package.json": oursJSON,
		"/acme/app/config.yaml":  oursYAML,
	}, "ours additions")

	// Upstream lands concurrent EOF additions in all three files (each would
	// conflict under plain 3-way line merge!).
	theirsGo := `package app

import (
	"fmt"
	"strconv"
)

func Base() string {
	return fmt.Sprint("base")
}

func TheirsFunc(n int) string {
	return strconv.Itoa(n)
}
`
	theirsJSON := `{
  "name": "app",
  "scripts": {
    "build": "vite build",
    "test": "vitest run"
  }
}
`
	theirsYAML := `version: 1
checks:
  unit:
    run: go test ./...
  build:
    run: go build ./...
`
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/app/handler.go":   theirsGo,
		"/acme/app/package.json": theirsJSON,
		"/acme/app/config.yaml":  theirsYAML,
	}, "theirs additions")

	// Submit triggers merge_on_submit -> structured auto-merge resolves all 3 cleanly!
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps1.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset expected clean structured auto-merge, got err: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	head, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}

	gotGo, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/app/handler.go"})
	if err != nil {
		t.Fatalf("ReadFile handler.go: %v", err)
	}
	for _, want := range []string{`"fmt"`, `"strconv"`, `"strings"`, "func OursFunc(", "func TheirsFunc("} {
		if !strings.Contains(string(gotGo.Data), want) {
			t.Fatalf("merged handler.go missing %q:\n%s", want, string(gotGo.Data))
		}
	}

	gotJSON, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/app/package.json"})
	if err != nil {
		t.Fatalf("ReadFile package.json: %v", err)
	}
	var pkg map[string]any
	if err := json.Unmarshal(gotJSON.Data, &pkg); err != nil {
		t.Fatalf("merged package.json invalid: %v\n%s", err, string(gotJSON.Data))
	}
	scripts := pkg["scripts"].(map[string]any)
	if scripts["lint"] != "eslint ." || scripts["test"] != "vitest run" {
		t.Fatalf("merged package.json scripts = %+v", scripts)
	}

	gotYAML, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/app/config.yaml"})
	if err != nil {
		t.Fatalf("ReadFile config.yaml: %v", err)
	}
	if !strings.Contains(string(gotYAML.Data), "go vet ./...") || !strings.Contains(string(gotYAML.Data), "go build ./...") {
		t.Fatalf("merged config.yaml missing expected keys:\n%s", string(gotYAML.Data))
	}
}

func TestMergeOnSubmitAutoMergesTypeScriptAndPython(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "smart-merge-tspy"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/app"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}

	baseTS := `import { base } from './base';

export function greet(name: string): string {
  return base(name);
}
`
	basePy := `import os


def base_fn() -> str:
    return os.name
`

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/app/service.ts": baseTS,
		"/acme/app/worker.py":  basePy,
	}, "seed TS and Python files")

	oursTS := `import { base, format } from './base';

export function greet(name: string): string {
  return base(name);
}

export function oursTS(x: string): string {
  return format(x);
}
`
	oursPy := `from __future__ import annotations

import json
import os


def base_fn() -> str:
    return os.name


def ours_py(v: dict[str, str]) -> str:
    return json.dumps(v)
`
	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/app/service.ts": oursTS,
		"/acme/app/worker.py":  oursPy,
	}, "ours TS and Python additions")

	theirsTS := `import { base, validate } from './base';

export function greet(name: string): string {
  return base(name);
}

export function theirsTS(x: string): boolean {
  return validate(x);
}
`
	theirsPy := `import os
import re


def base_fn() -> str:
    return os.name


def theirs_py(text: str) -> list[str]:
    return re.findall(r"\w+", text)
`
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/app/service.ts": theirsTS,
		"/acme/app/worker.py":  theirsPy,
	}, "theirs TS and Python additions")

	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps1.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset expected clean TS/Python auto-merge, got err: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	head, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}

	gotTS, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/app/service.ts"})
	if err != nil {
		t.Fatalf("ReadFile service.ts: %v", err)
	}
	for _, want := range []string{"import { base, format, validate } from './base';", "export function oursTS(", "export function theirsTS("} {
		if !strings.Contains(string(gotTS.Data), want) {
			t.Fatalf("merged service.ts missing %q:\n%s", want, string(gotTS.Data))
		}
	}

	gotPy, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/app/worker.py"})
	if err != nil {
		t.Fatalf("ReadFile worker.py: %v", err)
	}
	pyOut := string(gotPy.Data)
	for _, want := range []string{"from __future__ import annotations", "import json", "import os", "import re", "def ours_py(", "def theirs_py("} {
		if !strings.Contains(pyOut, want) {
			t.Fatalf("merged worker.py missing %q:\n%s", want, pyOut)
		}
	}
	if strings.Index(pyOut, "from __future__ import annotations") > strings.Index(pyOut, "import os") {
		t.Fatalf("from __future__ must remain first in merged worker.py:\n%s", pyOut)
	}
}

func TestMergeOnSubmitRegenerateNeverTrustsStructuredAutoMerge(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "regen-json"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/regen"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/regen/.gitslice/merge.yaml": `version: 1
rules:
  - paths: ["package-lock.json"]
    merge: regenerate
    command: "npm install --package-lock-only"
`,
		"/acme/regen/package-lock.json": "{\n  \"name\": \"x\",\n  \"packages\": {\"a\": \"1.0\"}\n}\n",
	}, "seed regen json")

	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/regen/package-lock.json": "{\n  \"name\": \"x\",\n  \"packages\": {\"a\": \"1.0\", \"b\": \"1.0\"}\n}\n",
	}, "ours lockfile")

	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/regen/package-lock.json": "{\n  \"name\": \"x\",\n  \"packages\": {\"a\": \"1.0\", \"c\": \"1.0\"}\n}\n",
	}, "theirs lockfile")

	// Even though package-lock.json is valid JSON whose keys would merge cleanly
	// via JSON auto-merge, merge: regenerate MUST still refuse auto-merge!
	_, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps1.Id,
	})
	if err == nil || !strings.Contains(err.Error(), "requires regeneration via .gitslice/merge.yaml") {
		t.Fatalf("SubmitChangeset err = %v, want regenerate refusal", err)
	}
}

func TestRestackPopulatesStructuredConflictHunksWithSymbol(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "restack-hunks"}
	mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/svc"}, "private", 0)

	baseGo := `package svc

type Calc struct{}

func (c *Calc) Multiply(a, b int) int {
	return a * b
}
`
	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc/calc.go": baseGo,
	}, "seed calc.go")

	// Create a stack with a changeset that modifies Multiply.
	stack, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          "calc stack",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	cs, err := handlers.Stack.AddStackEntry(ctx, &corev1.AddStackEntryRequest{
		StackId: stack.Id,
		Title:   "ours multiply",
	})
	if err != nil {
		t.Fatalf("AddStackEntry: %v", err)
	}
	oursGo := `package svc

type Calc struct{}

func (c *Calc) Multiply(a, b int) int {
	return a * b * 2
}
`
	up, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte(oursGo), Slice: sliceRef})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	if _, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "update",
			Path:        "/acme/svc/calc.go",
			BlobId:      up.BlobId,
			ContentHash: up.ContentHash,
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}

	// Land a conflicting edit inside the same Multiply body upstream.
	theirsGo := `package svc

type Calc struct{}

func (c *Calc) Multiply(a, b int) int {
	return a * b * 3
}
`
	newHead := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc/calc.go": theirsGo,
	}, "theirs multiply")

	resp, err := handlers.Stack.Restack(ctx, &corev1.RestackRequest{
		StackId:            stack.Id,
		TargetBaseCommitId: newHead,
	})
	if err != nil {
		t.Fatalf("Restack: %v", err)
	}
	if len(resp.GetEntries()) != 1 {
		t.Fatalf("expected 1 restacked entry, got %d", len(resp.GetEntries()))
	}
	ps := currentPatchset(resp.GetEntries()[0])
	if ps == nil || len(ps.GetConflicts()) != 1 {
		t.Fatalf("expected 1 conflict on restacked patchset, got %+v", ps)
	}
	c := ps.GetConflicts()[0]
	if c.GetPath() != "/acme/svc/calc.go" || c.GetConflictClass() != "restack_content" {
		t.Fatalf("unexpected conflict metadata: %+v", c)
	}
	if len(c.GetHunks()) != 1 {
		t.Fatalf("expected 1 structured ConflictHunk, got %+v", c.GetHunks())
	}
	h := c.GetHunks()[0]
	if h.GetSymbol() != "(*Calc).Multiply" {
		t.Fatalf("hunk.Symbol = %q, want (*Calc).Multiply", h.GetSymbol())
	}
	if !strings.Contains(h.GetBase(), "return a * b") ||
		!strings.Contains(h.GetOurs(), "return a * b * 2") ||
		!strings.Contains(h.GetTheirs(), "return a * b * 3") {
		t.Fatalf("unexpected hunk sides: %+v", h)
	}
	if h.GetStartLine() <= 0 || h.GetEndLine() < h.GetStartLine() {
		t.Fatalf("invalid hunk line range: [%d, %d]", h.GetStartLine(), h.GetEndLine())
	}
}
