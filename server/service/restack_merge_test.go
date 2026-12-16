package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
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
		"/acme/regen/.gitslice/config.yaml": `version: 1
merge:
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

func TestMergePolicyLineDisablesASTAndSubfolderOverridesBackToAST(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "policy-line-ast"}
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

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/app/.gitslice/config.yaml": `version: 1
merge:
  rules:
    - paths: ["**"]
      merge: line
`,
		"/acme/app/smart/.gitslice/config.yaml": `version: 1
merge:
  rules:
    - paths: ["**"]
      merge: ast
`,
		"/acme/app/handler.go":       baseGo,
		"/acme/app/smart/handler.go": baseGo,
	}, "seed line parent and ast subfolder")

	// 1. Draft touching parent folder (merge: line): concurrent imports + EOF funcs
	// would auto-merge via Go AST, but merge: line MUST disable AST merge and conflict.
	csLine, psLine := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/app/handler.go": oursGo,
	}, "ours parent line")

	// 2. Draft touching subfolder (merge: ast override): MUST cleanly AST-merge!
	csAST, psAST := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/app/smart/handler.go": oursGo,
	}, "ours subfolder ast")

	// Land upstream concurrent edits in both files.
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/app/handler.go":       theirsGo,
		"/acme/app/smart/handler.go": theirsGo,
	}, "theirs concurrent additions")

	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               csLine.Id,
		ExpectedCurrentPatchsetId: psLine.Id,
	}); err == nil || !strings.Contains(err.Error(), "/acme/app/handler.go") {
		t.Fatalf("SubmitChangeset under merge: line err = %v, want conflict on /acme/app/handler.go", err)
	}

	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               csAST.Id,
		ExpectedCurrentPatchsetId: psAST.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset under subfolder merge: ast override err = %v, want clean AST merge", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	head, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	gotAST, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/app/smart/handler.go"})
	if err != nil {
		t.Fatalf("ReadFile smart/handler.go: %v", err)
	}
	for _, want := range []string{`"fmt"`, `"strconv"`, `"strings"`, "func OursFunc(", "func TheirsFunc("} {
		if !strings.Contains(string(gotAST.Data), want) {
			t.Fatalf("AST-merged smart/handler.go missing %q:\n%s", want, string(gotAST.Data))
		}
	}
}

func TestMergePolicyFailConflictsOnDisjointEditsAndAllowsIdentical(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "policy-fail"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/ledger"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}

	baseText := "line1\nctx1\nctx2\nctx3\nctx4\nline6\n"
	oursDisjoint := "line1\nctx1\nctx2\nctx3\nctx4\nline6-ours\n"
	theirsDisjoint := "line1-theirs\nctx1\nctx2\nctx3\nctx4\nline6\n"

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/ledger/.gitslice/config.yaml": `version: 1
merge:
  rules:
    - paths: ["**"]
      merge: fail
`,
		"/acme/ledger/rules.txt": baseText,
		"/acme/ledger/same.txt":  "v1\n",
	}, "seed fail policy")

	// 1. Disjoint edits on merge_on_submit MUST fail with merge: fail refusal.
	csSubmit, psSubmit := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/ledger/rules.txt": oursDisjoint,
	}, "ours disjoint submit")

	// 2. Identical edit + another non-conflicting file MUST still succeed under merge: fail.
	csSame, psSame := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/ledger/same.txt": "v2\n",
		"/acme/ledger/note.txt": "added\n",
	}, "identical edit plus note")

	// 3. Disjoint edits on a stack Restack MUST emit restack_manual conflict without auto-merging.
	stack, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          "fail stack",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	csStack, err := handlers.Stack.AddStackEntry(ctx, &corev1.AddStackEntryRequest{
		StackId: stack.Id,
		Title:   "ours disjoint stack",
	})
	if err != nil {
		t.Fatalf("AddStackEntry: %v", err)
	}
	up, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte(oursDisjoint), Slice: sliceRef})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	if _, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  csStack.Id,
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "update",
			Path:        "/acme/ledger/rules.txt",
			BlobId:      up.BlobId,
			ContentHash: up.ContentHash,
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}

	// Land upstream disjoint edit to rules.txt and identical edit to same.txt.
	newHead := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/ledger/rules.txt": theirsDisjoint,
		"/acme/ledger/same.txt":  "v2\n",
	}, "theirs disjoint")

	// Verify merge_on_submit rejects disjoint edit with clear merge: fail message.
	_, err = handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               csSubmit.Id,
		ExpectedCurrentPatchsetId: psSubmit.Id,
	})
	if err == nil || !strings.Contains(err.Error(), "disallows auto-merge via .gitslice/merge.yaml (merge: fail)") {
		t.Fatalf("SubmitChangeset under merge: fail err = %v, want merge: fail refusal", err)
	}

	// Verify Restack emits restack_manual conflict and preserves ours (never auto-merged).
	resp, err := handlers.Stack.Restack(ctx, &corev1.RestackRequest{
		StackId:            stack.Id,
		TargetBaseCommitId: newHead,
	})
	if err != nil {
		t.Fatalf("Restack: %v", err)
	}
	ps := currentPatchset(resp.GetEntries()[0])
	if ps == nil || len(ps.GetConflicts()) != 1 {
		t.Fatalf("expected 1 conflict on restacked patchset, got %+v", ps)
	}
	c := ps.GetConflicts()[0]
	if c.GetPath() != "/acme/ledger/rules.txt" || c.GetConflictClass() != "restack_manual" {
		t.Fatalf("unexpected conflict metadata: %+v", c)
	}
	if len(ps.GetFileEdits()) != 1 || ps.GetFileEdits()[0].GetContentHash() != up.ContentHash {
		t.Fatalf("merge: fail restack should keep patchset copy unmodified, got edits=%+v", ps.GetFileEdits())
	}

	// Verify identical changes still merge cleanly even under merge: fail.
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               csSame.Id,
		ExpectedCurrentPatchsetId: psSame.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset with identical change under merge: fail err = %v", err)
	}
}

func TestRestackRejectsNonAdjacentSemanticHazardsAfterCleanLineMerge(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "semantic-hazards"}
	mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/svc"}, "private", 0)

	mergeYAML := `version: 1
merge:
  rules:
    - paths: ["lineonly/**"]
      merge: line
    - paths: ["**"]
      merge: ast
`
	baseProto := `syntax = "proto3";

package acme.v1;

message Profile {
  string id = 1;
  string email = 2;
  string name = 3;
  string org = 4;
  string role = 5;
  string timezone = 6;
  string locale = 7;
  string bio = 8;
}
`
	baseGo := `package util

func One() int {
	return 1
}

func Two() int {
	return 2
}

func Three() int {
	return 3
}

func Four() int {
	return 4
}
`
	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc/.gitslice/config.yaml":  mergeYAML,
		"/acme/svc/profile.proto":          baseProto,
		"/acme/svc/helpers.go":             baseGo,
		"/acme/svc/lineonly/profile.proto": baseProto,
	}, "seed proto, go, and config.yaml")

	stack, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          "semantic hazard stack",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	cs, err := handlers.Stack.AddStackEntry(ctx, &corev1.AddStackEntryRequest{
		StackId: stack.Id,
		Title:   "ours distant additions",
	})
	if err != nil {
		t.Fatalf("AddStackEntry: %v", err)
	}

	oursProto := strings.Replace(baseProto, "  string id = 1;", "  string id = 1;\n  string nickname = 15;", 1)
	oursGo := strings.Replace(baseGo, "func One() int {", "func Helper() int {\n\treturn 10\n}\n\nfunc One() int {", 1)
	upProto, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte(oursProto), Slice: sliceRef})
	if err != nil {
		t.Fatalf("UploadBlob proto: %v", err)
	}
	upGo, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte(oursGo), Slice: sliceRef})
	if err != nil {
		t.Fatalf("UploadBlob go: %v", err)
	}
	if _, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{
			{Op: "update", Path: "/acme/svc/profile.proto", BlobId: upProto.BlobId, ContentHash: upProto.ContentHash, Mode: 0o100644},
			{Op: "update", Path: "/acme/svc/helpers.go", BlobId: upGo.BlobId, ContentHash: upGo.ContentHash, Mode: 0o100644},
			{Op: "update", Path: "/acme/svc/lineonly/profile.proto", BlobId: upProto.BlobId, ContentHash: upProto.ContentHash, Mode: 0o100644},
		},
	}); err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}

	// Upstream adds colliding tag 15 and colliding func Helper() on distant lines (clean line merge!).
	theirsProto := strings.Replace(baseProto, "  string bio = 8;", "  string bio = 8;\n  string handle = 15;", 1)
	theirsGo := baseGo + "\nfunc Helper() int {\n\treturn 20\n}\n"
	newHead := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc/profile.proto":          theirsProto,
		"/acme/svc/helpers.go":             theirsGo,
		"/acme/svc/lineonly/profile.proto": theirsProto,
	}, "theirs distant colliding additions")

	resp, err := handlers.Stack.Restack(ctx, &corev1.RestackRequest{
		StackId:            stack.Id,
		TargetBaseCommitId: newHead,
	})
	if err != nil {
		t.Fatalf("Restack: %v", err)
	}
	ps := currentPatchset(resp.GetEntries()[0])
	// profile.proto and helpers.go (merge: ast) MUST conflict; lineonly/profile.proto (merge: line) bypasses ValidateMerged.
	if ps == nil || len(ps.GetConflicts()) != 2 {
		t.Fatalf("expected 2 semantic conflicts on restacked patchset (and lineonly clean), got %+v", ps.GetConflicts())
	}

	conflictsByPath := map[string]*corev1.PatchsetConflict{}
	for _, c := range ps.GetConflicts() {
		conflictsByPath[c.GetPath()] = c
	}

	pc := conflictsByPath["/acme/svc/profile.proto"]
	if pc == nil || pc.GetConflictClass() != "restack_content" || len(pc.GetHunks()) != 1 {
		t.Fatalf("expected structured semantic conflict for profile.proto, got %+v", pc)
	}
	if !strings.Contains(pc.GetHunks()[0].GetSymbol(), "semantic:") || !strings.Contains(pc.GetHunks()[0].GetSymbol(), "15") {
		t.Fatalf("profile.proto hunk symbol = %q, want semantic tag 15 reason", pc.GetHunks()[0].GetSymbol())
	}

	gc := conflictsByPath["/acme/svc/helpers.go"]
	if gc == nil || gc.GetConflictClass() != "restack_content" || len(gc.GetHunks()) != 1 {
		t.Fatalf("expected structured semantic conflict for helpers.go, got %+v", gc)
	}
	if !strings.Contains(gc.GetHunks()[0].GetSymbol(), "semantic:") || !strings.Contains(gc.GetHunks()[0].GetSymbol(), "Helper") {
		t.Fatalf("helpers.go hunk symbol = %q, want semantic Helper reason", gc.GetHunks()[0].GetSymbol())
	}
}
