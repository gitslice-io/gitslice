package cli_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// TestSliceGitMirrorReconcileOverwriteAndMarkerE2E verifies end-to-end Git mirror
// divergence recovery via SliceService.ReconcileSliceGitMirror in both:
// 1. overwrite mode (divergent remote file changes -> preview -> confirmed overwrite -> normal push resumes)
// 2. marker mode (remote commit with identical tree -> preview -> confirmed marker -> normal push resumes)
func TestSliceGitMirrorReconcileOverwriteAndMarkerE2E(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, ts, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")
	submitWorkspaceFile(t, home, ws, "one.go", "package payment\nconst One = 1\n", "payment one")

	remote := filepath.Join(t.TempDir(), "remote.git")
	runGit(t, "", "init", "-q", "--bare", "-b", "main", remote)

	runCLIStreamsWithInput(t, home, ws, "tok3n", "slice", "secret", "set", "acme/payment", "MIRROR_TOKEN")
	runCLI(t, home, ws, "slice", "mirror", "set", "acme/payment", "--url", remote, "--token-secret", "MIRROR_TOKEN")
	status := waitForMirror(t, home, ws, "acme/payment", func(s mirrorStatus) bool {
		return !s.Pending && (s.LastPushedCommit != "" || s.LastError != "")
	})
	if status.LastError != "" {
		t.Fatalf("initial mirror push failed: %s", status.LastError)
	}

	grpcCtx, cancel := context.WithTimeout(grpcAuthContext(readToken(t, home)), 90*time.Second)
	defer cancel()
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	sliceClient := corev1.NewSliceServiceClient(conn)
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}

	// --- Scenario A: Divergent remote with different tree -> reconcile mode="overwrite" ---
	clone := filepath.Join(t.TempDir(), "clone")
	runGit(t, "", "clone", "-q", remote, clone)
	if err := os.WriteFile(filepath.Join(clone, "rogue.txt"), []byte("rogue edit on remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, clone, "add", "-A")
	runGit(t, clone, "-c", "user.name=Rogue", "-c", "user.email=rogue@example.invalid", "commit", "-q", "-m", "rogue remote commit")
	runGit(t, clone, "push", "-q", "origin", "HEAD:main")

	submitWorkspaceFile(t, home, ws, "two.go", "package payment\nconst Two = 2\n", "payment two")
	status = waitForMirror(t, home, ws, "acme/payment", func(s mirrorStatus) bool {
		return s.LastError != ""
	})
	if !strings.Contains(status.LastError, "did not come from Gitslice") {
		t.Fatalf("expected divergence error, got %q", status.LastError)
	}

	// Read-only reconcile preview reports diverged + trees differ + OverwritePreviewId.
	preview, err := sliceClient.ReconcileSliceGitMirror(grpcCtx, &corev1.ReconcileSliceGitMirrorRequest{
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("ReconcileSliceGitMirror(preview overwrite): %v", err)
	}
	if preview.GetState() != "diverged" || preview.GetTreesMatch() || preview.GetOverwritePreviewId() == "" || preview.GetRemoteCommits() != 1 {
		t.Fatalf("unexpected overwrite preview: %+v", preview)
	}

	// Confirmed apply with mode="overwrite" appends a fast-forward sync commit matching Gitslice.
	applied, err := sliceClient.ReconcileSliceGitMirror(grpcCtx, &corev1.ReconcileSliceGitMirrorRequest{
		Slice:     sliceRef,
		Apply:     true,
		PreviewId: preview.GetOverwritePreviewId(),
		Mode:      "overwrite",
	})
	if err != nil {
		t.Fatalf("ReconcileSliceGitMirror(apply overwrite): %v", err)
	}
	if applied.GetMarkerCommit() == "" {
		t.Fatalf("expected MarkerCommit from overwrite reconcile, got %+v", applied)
	}

	// Mirror clears its error and settles on the reconciled commit.
	status = waitForMirror(t, home, ws, "acme/payment", func(s mirrorStatus) bool {
		return !s.Pending && s.LastError == "" && s.LastPushedCommit == applied.GetMarkerCommit()
	})
	if got := runGit(t, remote, "show", "main:two.go"); !strings.Contains(got, "const Two = 2") {
		t.Fatalf("reconciled remote missing two.go:\n%s", got)
	}
	if _, _, err := runGitResult(remote, "show", "main:rogue.txt"); err == nil {
		t.Fatal("reconciled remote still contains rogue.txt after overwrite")
	}

	// Subsequent landing mirrors cleanly via normal fast-forward.
	submitWorkspaceFile(t, home, ws, "three.go", "package payment\nconst Three = 3\n", "payment three")
	waitForMirror(t, home, ws, "acme/payment", func(s mirrorStatus) bool {
		if s.Pending || s.LastError != "" {
			return false
		}
		out, _, err := runGitResult(remote, "show", "main:three.go")
		return err == nil && strings.Contains(out, "const Three = 3")
	})

	// --- Scenario B: Divergent remote with identical tree (empty commit) -> reconcile mode="marker" ---
	clone2 := filepath.Join(t.TempDir(), "clone2")
	runGit(t, "", "clone", "-q", remote, clone2)
	runGit(t, clone2, "-c", "user.name=Maintainer", "-c", "user.email=m@example.invalid", "commit", "--allow-empty", "-q", "-m", "empty remote commit")
	runGit(t, clone2, "push", "-q", "origin", "HEAD:main")
	runCLI(t, home, ws, "slice", "mirror", "push", "acme/payment")

	status = waitForMirror(t, home, ws, "acme/payment", func(s mirrorStatus) bool {
		return s.LastError != ""
	})
	if !strings.Contains(status.LastError, "did not come from Gitslice") {
		t.Fatalf("expected divergence error on empty remote commit, got %q", status.LastError)
	}

	markerPreview, err := sliceClient.ReconcileSliceGitMirror(grpcCtx, &corev1.ReconcileSliceGitMirrorRequest{
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("ReconcileSliceGitMirror(preview marker): %v", err)
	}
	if markerPreview.GetState() != "diverged" || !markerPreview.GetTreesMatch() || markerPreview.GetPreviewId() == "" {
		t.Fatalf("unexpected marker preview: %+v", markerPreview)
	}

	markerApplied, err := sliceClient.ReconcileSliceGitMirror(grpcCtx, &corev1.ReconcileSliceGitMirrorRequest{
		Slice:     sliceRef,
		Apply:     true,
		PreviewId: markerPreview.GetPreviewId(),
		Mode:      "marker",
	})
	if err != nil {
		t.Fatalf("ReconcileSliceGitMirror(apply marker): %v", err)
	}
	if markerApplied.GetMarkerCommit() == "" {
		t.Fatalf("expected MarkerCommit from marker reconcile, got %+v", markerApplied)
	}
	waitForMirror(t, home, ws, "acme/payment", func(s mirrorStatus) bool {
		return !s.Pending && s.LastError == "" && s.LastPushedCommit == markerApplied.GetMarkerCommit()
	})
}

// TestSliceGitMirrorDraftChangesetBranchesAndTransientFailureRecoveryE2E verifies:
// 1. Draft changeset branch mirroring (`refs/heads/gitslice/cs-*`) on create, update, and cleanup on submit.
// 2. Retry and clean recovery after a transient bare-repo remote failure.
func TestSliceGitMirrorDraftChangesetBranchesAndTransientFailureRecoveryE2E(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, ts, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")
	submitWorkspaceFile(t, home, ws, "base.go", "package payment\nconst Base = 1\n", "base commit")

	remoteDir := t.TempDir()
	remote := filepath.Join(remoteDir, "remote.git")
	runGit(t, "", "init", "-q", "--bare", "-b", "main", remote)

	runCLIStreamsWithInput(t, home, ws, "tok3n", "slice", "secret", "set", "acme/payment", "MIRROR_TOKEN")
	runCLI(t, home, ws, "slice", "mirror", "set", "acme/payment", "--url", remote, "--token-secret", "MIRROR_TOKEN", "--mirror-changesets")
	status := waitForMirror(t, home, ws, "acme/payment", func(s mirrorStatus) bool {
		return !s.Pending && (s.LastPushedCommit != "" || s.LastError != "")
	})
	if status.LastError != "" {
		t.Fatalf("initial push failed: %s", status.LastError)
	}

	// 1. Create a draft changeset (unsubmitted) -> mirrored to refs/heads/gitslice/cs-<id>.
	writeWorkspaceFile(t, ws, "acme/payment/draft.go", "package payment\nconst Draft = 1\n")
	runCLI(t, home, ws, "create", "--all", "--message", "draft feature v1")
	state := workspaceState(t, ws)
	if state.CurrentChangesetID == "" {
		t.Fatal("expected active changeset ID")
	}
	draftRef := "refs/heads/gitslice/cs-" + model.ShortChangesetID(state.CurrentChangesetID)

	waitUntil(t, "draft changeset branch "+draftRef+" to be mirrored", 30*time.Second, func() bool {
		out, _, err := runGitResult(remote, "show", draftRef+":draft.go")
		return err == nil && strings.Contains(out, "const Draft = 1")
	})

	// 2. Update the draft changeset -> mirrored branch updates in place.
	writeWorkspaceFile(t, ws, "acme/payment/draft.go", "package payment\nconst Draft = 2\n")
	runCLI(t, home, ws, "modify", "--all", "--message", "draft feature v2")
	waitUntil(t, "draft changeset branch "+draftRef+" to reflect v2", 30*time.Second, func() bool {
		out, _, err := runGitResult(remote, "show", draftRef+":draft.go")
		return err == nil && strings.Contains(out, "const Draft = 2")
	})

	// 3. Submit the changeset -> main updates AND ephemeral gitslice/cs-* branch is removed.
	runCLI(t, home, ws, "submit")
	waitUntil(t, "submitted changeset to reach main and clean up "+draftRef, 30*time.Second, func() bool {
		mainOut, _, mainErr := runGitResult(remote, "show", "main:draft.go")
		if mainErr != nil || !strings.Contains(mainOut, "const Draft = 2") {
			return false
		}
		_, _, refErr := runGitResult(remote, "show-ref", "--verify", draftRef)
		return refErr != nil
	})

	// 4. Transient bare-repo remote failure -> mirror records error, then recovers cleanly after remote returns.
	runCLI(t, home, ws, "sync")
	offlinePath := filepath.Join(remoteDir, "remote.git.offline")
	if err := os.Rename(remote, offlinePath); err != nil {
		t.Fatal(err)
	}
	submitWorkspaceFile(t, home, ws, "recovered.go", "package payment\nconst Recovered = true\n", "commit during outage")
	status = waitForMirror(t, home, ws, "acme/payment", func(s mirrorStatus) bool {
		return s.LastError != ""
	})
	if status.LastError == "" {
		t.Fatalf("expected mirror error while remote was offline: %+v", status)
	}

	// Restore the bare remote and trigger a retry push.
	if err := os.Rename(offlinePath, remote); err != nil {
		t.Fatal(err)
	}
	runCLI(t, home, ws, "slice", "mirror", "push", "acme/payment")
	status = waitForMirror(t, home, ws, "acme/payment", func(s mirrorStatus) bool {
		if s.Pending || s.LastError != "" {
			return false
		}
		out, _, err := runGitResult(remote, "show", "main:recovered.go")
		return err == nil && strings.Contains(out, "const Recovered = true")
	})
	if status.LastError != "" {
		t.Fatalf("mirror did not clear error after recovery: %+v", status)
	}
}
