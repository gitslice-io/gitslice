package gitcompat

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
)

func TestReconcilePushMirror(t *testing.T) {
	f := newLazyFixture(t)
	ctx := context.Background()
	remote := filepath.Join(t.TempDir(), "remote.git")
	work := filepath.Join(t.TempDir(), "work.git")
	gitIn(t, "", nil, "init", "-q", "--bare", "-b", "main", remote)
	target := MirrorTarget{URL: remote, Branch: "main", AllowLocal: true}
	push := func() *MirrorResult {
		res, _, err := f.p.pushMirrorRepo(ctx, f.repo, work, "acme/p", target)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// Seed the remote objects, then branch independently from the first export.
	head := push().Head
	rev := func(spec string) string { return gitIn(t, remote, nil, "rev-parse", spec) }
	last := rev(head + "~2")
	tree := rev(head + "^{tree}")
	move := func(parent, tree string) string {
		args := []string{"-c", "user.name=outside", "-c", "user.email=outside@example.org", "commit-tree", tree, "-m", "direct commit"}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		next := gitIn(t, remote, nil, args...)
		gitIn(t, remote, nil, "update-ref", "refs/heads/main", next)
		return next
	}
	proj := &Projection{GitCommitID: f.head, history: map[string]string{f.head: "sha256:n3"}}
	req := gitmirror.Reconciliation{Target: gitmirror.Target{URL: remote, Branch: "main", AllowLocal: true}, LastPush: last}
	check := func() error { return nil }
	hydrate := func(ctx context.Context, ids []string) error {
		return f.p.hydrate(ctx, f.repo, ids)
	}
	run := func() (*corev1.ReconcileSliceGitMirrorResponse, error) {
		return reconcileRepo(ctx, f.repo, work, "acme/p", proj, req, check, hydrate)
	}

	// Already in sync returns already_syncable instead of an unsafe error.
	ready, err := run()
	if err != nil || ready.State != gitmirror.ReconcileStateAlreadySyncable || !ready.TreesMatch || ready.PreviewId != "" {
		t.Fatalf("already syncable: %+v %v", ready, err)
	}

	// Rewritten / unrelated branch history still compares trees and allows marker reconciliation when trees match.
	rewrittenMatch := move("", tree)
	rewrittenPreview, err := run()
	if err != nil || rewrittenPreview.State != gitmirror.ReconcileStateHistoryRewritten || !rewrittenPreview.TreesMatch || rewrittenPreview.PreviewId == "" || rewrittenPreview.OverwritePreviewId != "" || rewrittenPreview.RemoteHead != rewrittenMatch {
		t.Fatalf("rewritten matching branch: %+v %v", rewrittenPreview, err)
	}
	// Marker preview cannot be applied in overwrite mode.
	req.Mode = gitmirror.ReconcileModeOverwrite
	req.PreviewID = rewrittenPreview.PreviewId
	if _, err := run(); !errors.Is(err, gitmirror.ErrReconcileStale) || rev("main") != rewrittenMatch {
		t.Fatalf("cross-mode apply should fail: %v", err)
	}
	req.Mode = ""
	req.PreviewID = ""

	// Rewritten branch with differing files returns overwrite_preview_id and allows lease-guarded overwrite sync.
	rewrittenDiff := move("", rev(head+"~1^{tree}"))
	rewrittenDiffResp, err := run()
	if err != nil || rewrittenDiffResp.State != gitmirror.ReconcileStateHistoryRewritten || rewrittenDiffResp.TreesMatch || rewrittenDiffResp.PreviewId != "" || rewrittenDiffResp.OverwritePreviewId == "" {
		t.Fatalf("rewritten differing branch: %+v %v", rewrittenDiffResp, err)
	}
	// Overwrite mode respects the remote tip lease (concurrent change fails).
	req.Mode = gitmirror.ReconcileModeOverwrite
	req.PreviewID = rewrittenDiffResp.OverwritePreviewId
	check = func() error { gitIn(t, remote, nil, "update-ref", "refs/heads/main", last); return nil }
	if _, err := run(); !errors.Is(err, gitmirror.ErrReconcilePush) || rev("main") != last {
		t.Fatalf("overwrite lease race: %v", err)
	}
	// Restore rewrittenDiff and apply overwrite cleanly.
	gitIn(t, remote, nil, "update-ref", "refs/heads/main", rewrittenDiff)
	check = func() error { return nil }
	overwritten, err := run()
	if err != nil || overwritten.MarkerCommit == "" {
		t.Fatalf("overwrite apply: %+v %v", overwritten, err)
	}
	if rev("main") != overwritten.MarkerCommit || rev("main^") != rewrittenDiff || rev("main^{tree}") != tree {
		t.Fatalf("overwrite commit did not preserve parent and sync tree: head=%s parent=%s tree=%s", rev("main"), rev("main^"), rev("main^{tree}"))
	}
	if next := push(); next.Exported != 0 || next.Head != overwritten.MarkerCommit {
		t.Fatalf("normal exporter failed to resume after overwrite: %+v", next)
	}
	req.Mode = ""
	req.PreviewID = ""

	// No prior push still compares trees cleanly.
	req.LastPush = ""
	noPriorHead := move("", rev(head+"~1^{tree}"))
	noPriorResp, err := run()
	if err != nil || noPriorResp.State != gitmirror.ReconcileStateNoPriorPush || noPriorResp.TreesMatch || noPriorResp.OverwritePreviewId == "" || noPriorResp.RemoteHead != noPriorHead {
		t.Fatalf("no prior push: %+v %v", noPriorResp, err)
	}
	req.LastPush = last

	// Standard diverged branch containing last push.
	different := move(last, rev(head+"~1^{tree}"))
	diff, err := run()
	if err != nil || diff.State != gitmirror.ReconcileStateDiverged || diff.TreesMatch || diff.PreviewId != "" || diff.OverwritePreviewId == "" {
		t.Fatalf("different: %v %v", diff, err)
	}
	req.PreviewID = "bypass"
	if _, err := run(); !errors.Is(err, gitmirror.ErrReconcileMismatch) || rev("main") != different {
		t.Fatalf("mismatch apply: %v", err)
	}
	req.PreviewID = ""
	tip := move(different, tree)
	preview, err := run()
	if err != nil || preview.State != gitmirror.ReconcileStateDiverged || !preview.TreesMatch || preview.PreviewId == "" || preview.RemoteCommits != 2 || preview.RemoteHead != tip || rev("main") != tip {
		t.Fatalf("preview: %v %v", preview, err)
	}
	req.PreviewID = preview.PreviewId
	check = func() error { return gitmirror.ErrReconcileStale }
	if _, err := run(); !errors.Is(err, gitmirror.ErrReconcileStale) || rev("main") != tip {
		t.Fatalf("config changed: %v", err)
	}
	// Race a rewind after the final check. Even a fast-forward would lose
	// the branch owner's decision, so the push must require the reviewed tip.
	check = func() error { gitIn(t, remote, nil, "update-ref", "refs/heads/main", last); return nil }
	if _, err := run(); !errors.Is(err, gitmirror.ErrReconcilePush) || rev("main") != last {
		t.Fatalf("rewind: %v", err)
	}
	check = func() error { return nil }
	tip = move(tip, tree)
	if _, err := run(); !errors.Is(err, gitmirror.ErrReconcileStale) || rev("main") != tip {
		t.Fatalf("stale preview: %v", err)
	}
	req.PreviewID = ""
	preview, err = run()
	if err != nil {
		t.Fatal(err)
	}
	req.PreviewID = preview.PreviewId
	result, err := run()
	if err != nil {
		t.Fatal(err)
	}
	marker := result.MarkerCommit
	if rev("main") != marker || rev("main^") != tip || rev("main^{tree}") != tree || gitIn(t, remote, nil, "show", "-s", "--format=%P", "main") != tip {
		t.Fatalf("marker %s changed history or files", marker)
	}
	if _, err := run(); err == nil || rev("main") != marker {
		t.Fatal("replayed a reconciliation")
	}
	if next := push(); next.Exported != 0 || next.Head != marker {
		t.Fatalf("normal exporter failed to resume: %+v", next)
	}

	// The next landing must append directly to the marker without replaying
	// either of the two Gitslice commits already present in the snapshot.
	nextTree := gitIn(t, f.repo, nil, "rev-parse", f.head+"~1^{tree}")
	nextHead := gitIn(t, f.repo, nil, "-c", "user.name=author", "-c", "user.email=user@example.org",
		"commit-tree", nextTree, "-p", f.head, "-m", "next landing", "-m", "Gitslice-Commit: sha256:n4")
	gitIn(t, f.repo, nil, "update-ref", projectedBranch, nextHead, f.head)
	if next := push(); next.Exported != 1 || rev("main^") != marker || rev("main^{tree}") != rev(head+"~1^{tree}") {
		t.Fatalf("next landing did not fast-forward the marker: %+v", next)
	}
}
