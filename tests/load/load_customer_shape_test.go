//go:build load

package load_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/postgres"
	"gitslice.io/gitslice/server/storage"
)

// TestLoadCustomerShape100kTo1MScale benchmarks realistic large-monorepo scale
// points (100,000 -> 500,000 -> 1,000,000 files) on real PostgreSQL + real
// treestore + real gRPC server, measuring:
//   - batch tree import / initial commit duration
//   - single-file ReadFile latency (p50/p95)
//   - slice-scoped ListFiles latency (1,000-file service inside the monorepo)
//   - end-to-end disjoint Create + Update + Submit + Publish latency on top of
//     the 100k-1M file tree
//
// Configure scale points with GITSLICE_LOAD_SCALE_FILES (default "100000,500000,1000000").
func TestLoadCustomerShape100kTo1MScale(t *testing.T) {
	scales := parseScaleList(os.Getenv("GITSLICE_LOAD_SCALE_FILES"), []int{100_000, 500_000, 1_000_000})
	reportPath := strings.TrimSpace(os.Getenv("GITSLICE_LOAD_REPORT_JSON"))

	type scaleResult struct {
		Files              int     `json:"files"`
		Directories        int     `json:"directories"`
		SeedSeconds        float64 `json:"seed_seconds"`
		ReadFileP50MS      float64 `json:"read_file_p50_ms"`
		ReadFileP95MS      float64 `json:"read_file_p95_ms"`
		SliceListFilesMS   float64 `json:"slice_list_files_ms"`
		SliceListFileCount int     `json:"slice_list_file_count"`
		LandingCount       int     `json:"landing_count"`
		LandingWallSeconds float64 `json:"landing_wall_seconds"`
		LandingsPerSec     float64 `json:"landings_per_sec"`
		LandingP50MS       float64 `json:"landing_p50_ms"`
		LandingP95MS       float64 `json:"landing_p95_ms"`
	}

	results := make([]scaleResult, 0, len(scales))
	for _, totalFiles := range scales {
		t.Run(fmt.Sprintf("%d_files", totalFiles), func(t *testing.T) {
			ts := startLoadServer(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
			defer cancel()

			conn := dialLoadGRPC(t, ts.addr)
			defer conn.Close()
			clients := newLoadCoreClients(t, ctx, ts, conn)

			db, err := postgres.Open(ctx, databaseURLWithSearchPath(t, ts.databaseURL, ts.schema))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			objectStore, err := filesystem.New(ts.objectRoot)
			if err != nil {
				t.Fatal(err)
			}
			db.SetTreeStore(treestore.New(objectStore))

			sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
			slice, err := db.Slices().Resolve(ctx, sliceRef)
			if err != nil {
				t.Fatalf("resolve slice: %v", err)
			}

			// Seed totalFiles files organized realistically into packages of 100 files
			// (1,000 dirs at 100k, 5,000 dirs at 500k, 10,000 dirs at 1M) reusing a small
			// pool of realistic uploaded blobs so seeding stays bounded in RAM.
			const filesPerDir = 100
			numDirs := (totalFiles + filesPerDir - 1) / filesPerDir
			const blobPoolSize = 32
			type seededBlob struct {
				id   string
				hash string
			}
			pool := make([]seededBlob, blobPoolSize)
			for i := range blobPoolSize {
				payload := []byte(fmt.Sprintf("package svc%02d\n\n// Realistic source module %d\nfunc Compute%d(x int) int { return x*31 + %d }\n", i, i, i, i))
				up, err := clients.blob.UploadBlob(clients.ctx, &corev1.UploadBlobRequest{
					ContentHash: objectid.RawContentHash(payload),
					Data:        payload,
					Slice:       sliceRef,
				})
				if err != nil {
					t.Fatalf("seed blob %d: %v", i, err)
				}
				pool[i] = seededBlob{id: up.BlobId, hash: up.ContentHash}
			}

			seedStart := time.Now()
			// Batch in chunks of 50,000 files per PublishGitImportBatch commit to keep
			// per-tx memory bounded even at 1,000,000 files on a 4 GiB VM.
			const batchFiles = 50_000
			written := 0
			batchIdx := 0
			var samplePaths []string
			for written < totalFiles {
				end := written + batchFiles
				if end > totalFiles {
					end = totalFiles
				}
				n := end - written
				edits := make([]*corev1.FileEdit, 0, n)
				changed := make([]string, 0, n)
				for idx := written; idx < end; idx++ {
					dirIdx := idx / filesPerDir
					fileIdx := idx % filesPerDir
					p := fmt.Sprintf("/acme/payment/services/svc-%05d/file_%03d.go", dirIdx, fileIdx)
					b := pool[idx%blobPoolSize]
					edits = append(edits, &corev1.FileEdit{
						Op:          "upsert",
						Path:        p,
						BlobId:      b.id,
						ContentHash: b.hash,
						Mode:        0o100644,
					})
					changed = append(changed, p)
					if len(samplePaths) < 40 && idx%(max(1, totalFiles/40)) == 0 {
						samplePaths = append(samplePaths, p)
					}
				}
				batchIdx++
				if _, err := db.Changesets().PublishGitImportBatch(ctx, storage.GitImportBatchInput{
					SubjectID: clients.subjectID,
					SliceID:   slice.GetId(),
					TargetRef: storage.DefaultTargetRef,
					Commits: []storage.GitImportCommitSpec{{
						GitCommitID:  fmt.Sprintf("%040x", batchIdx),
						Position:     batchIdx,
						Title:        fmt.Sprintf("seed customer-shape monorepo batch %d (%d..%d)", batchIdx, written, end),
						AuthorName:   "bench",
						AuthorEmail:  "bench@example.com",
						AuthoredAt:   time.Now().UTC().Format(time.RFC3339),
						ChangedPaths: changed,
						FileEdits:    edits,
					}},
				}); err != nil {
					t.Fatalf("PublishGitImportBatch(%d..%d): %v", written, end, err)
				}
				written = end
			}
			seedDur := time.Since(seedStart)

			ref, err := clients.repo.GetRef(clients.ctx, &corev1.GetRefRequest{RefName: postgres.DefaultTargetRef})
			if err != nil {
				t.Fatal(err)
			}

			// Measure single-file ReadFile latency across 40 spread paths.
			readDurs := make([]time.Duration, 0, len(samplePaths))
			for _, p := range samplePaths {
				t0 := time.Now()
				if _, err := clients.repo.ReadFile(clients.ctx, &corev1.ReadFileRequest{
					CommitId: ref.CommitId,
					Path:     p,
				}); err != nil {
					t.Fatalf("ReadFile(%s): %v", p, err)
				}
				readDurs = append(readDurs, time.Since(t0))
			}
			sortDurations(readDurs)

			// Measure slice-scoped ListFiles for a 1,000-file service group (10 packages x 100 files)
			// inside the 100k-1M file repository.
			listStart := time.Now()
			var sliceFilesCount int
			for d := 0; d < 10; d++ {
				entries, err := db.Repository().ListFiles(ctx, ref.CommitId, fmt.Sprintf("/acme/payment/services/svc-%05d", d))
				if err != nil {
					t.Fatalf("ListFiles(svc-%05d): %v", d, err)
				}
				sliceFilesCount += len(entries)
			}
			listDur := time.Since(listStart)

			// Measure 24 concurrent disjoint landings on top of the 100k-1M file tree.
			landingCount := envInt("GITSLICE_LOAD_SCALE_LANDINGS", 24)
			landWorkers := envInt("GITSLICE_LOAD_SCALE_WORKERS", 8)
			jobs := make(chan int, landingCount)
			for i := 0; i < landingCount; i++ {
				jobs <- i
			}
			close(jobs)
			landDurs := make(chan time.Duration, landingCount)
			landErrs := make(chan error, landingCount)
			var wg sync.WaitGroup
			landStart := time.Now()
			for w := 0; w < landWorkers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for op := range jobs {
						p := fmt.Sprintf("/acme/payment/services/svc-%05d/file_000.go", op%numDirs)
						edit, err := loadUploadFileEdit(clients, p, []byte(fmt.Sprintf("package svc\nconst LandedOp = %d\n", op)))
						if err != nil {
							landErrs <- err
							return
						}
						_, dur, err := submitLoadEdits(clients, sliceRef, fmt.Sprintf("scale landing %d", op), []*corev1.FileEdit{edit})
						if err != nil {
							landErrs <- err
							return
						}
						landDurs <- dur
					}
				}()
			}
			wg.Wait()
			landWall := time.Since(landStart)
			close(landDurs)
			close(landErrs)
			for err := range landErrs {
				if err != nil {
					t.Fatal(err)
				}
			}
			landSamples := drainDurations(landDurs)
			sortDurations(landSamples)

			res := scaleResult{
				Files:              totalFiles,
				Directories:        numDirs,
				SeedSeconds:        round3(seedDur.Seconds()),
				ReadFileP50MS:      round3(durationMS(percentileDuration(readDurs, 50))),
				ReadFileP95MS:      round3(durationMS(percentileDuration(readDurs, 95))),
				SliceListFilesMS:   round3(durationMS(listDur)),
				SliceListFileCount: sliceFilesCount,
				LandingCount:       len(landSamples),
				LandingWallSeconds: round3(landWall.Seconds()),
				LandingsPerSec:     round3(float64(len(landSamples)) / landWall.Seconds()),
				LandingP50MS:       round3(durationMS(percentileDuration(landSamples, 50))),
				LandingP95MS:       round3(durationMS(percentileDuration(landSamples, 95))),
			}
			results = append(results, res)
			t.Logf("customer_shape_scale files=%d dirs=%d seed=%.2fs read_p50=%.2fms read_p95=%.2fms list_1000=%.2fms landings=%d wall=%.2fs rate=%.2f/s land_p50=%.2fms land_p95=%.2fms",
				res.Files, res.Directories, res.SeedSeconds, res.ReadFileP50MS, res.ReadFileP95MS,
				res.SliceListFilesMS, res.LandingCount, res.LandingWallSeconds, res.LandingsPerSec,
				res.LandingP50MS, res.LandingP95MS)
		})
	}

	if reportPath != "" {
		writeBenchJSON(t, reportPath, map[string]any{
			"benchmark": "customer_shape_100k_to_1m_scale",
			"results":   results,
		})
	}
}

// TestLoadCustomerShapeHotLockfileLandings simulates a customer landing workload
// on a 100,000-file repository where 25% of landings mutate a shared hot
// lockfile (`pnpm-lock.yaml`, non-overlapping lines) while 75% touch disjoint
// service files.
//
// It compares:
//  1. Strict base check (merge_on_submit=false)
//  2. Server auto-merge + hot-file merge rule (`merge: recheck` on pnpm-lock.yaml)
//
// Verifies:
//   - 75% disjoint landings have 0 conflicts and 0 lockfile recheck triggers
//   - 100% of overlapping lockfile merges are caught by the hot-file rule
//     (0 silent unverified text merges of the lockfile)
//   - Final repository passes full VerifyIntegrity check.
func TestLoadCustomerShapeHotLockfileLandings(t *testing.T) {
	ts := startLoadServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	conn := dialLoadGRPC(t, ts.addr)
	defer conn.Close()
	clients := newLoadCoreClients(t, ctx, ts, conn)

	db, err := postgres.Open(ctx, databaseURLWithSearchPath(t, ts.databaseURL, ts.schema))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rawStore, err := filesystem.New(ts.objectRoot)
	if err != nil {
		t.Fatal(err)
	}
	objectStore := packed.New(rawStore, db.PackedObjects())
	db.SetTreeStore(treestore.New(objectStore))

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	slice, err := db.Slices().Resolve(ctx, sliceRef)
	if err != nil {
		t.Fatalf("resolve slice: %v", err)
	}

	// Seed a 100,000-file repository + realistic lockfile + .gitslice/config.yaml.
	totalFiles := envInt("GITSLICE_LOAD_HOT_REPO_FILES", 100_000)
	landings := envInt("GITSLICE_LOAD_HOT_LANDINGS", 160)
	workers := envInt("GITSLICE_LOAD_HOT_CONCURRENCY", 12)
	const hotEvery = 4 // 25% touch the shared lockfile

	// Build a realistic 1,000-line pnpm-lock.yaml with spaced package stanzas so
	// concurrent bumps to distinct packages produce a clean 3-way text merge
	// (the exact failure mode the customer warned about!).
	var lockSeed strings.Builder
	lockSeed.WriteString("lockfileVersion: '9.0'\npackages:\n")
	for i := 0; i < 250; i++ {
		fmt.Fprintf(&lockSeed, "  pkg-%04d:\n    version: 1.0.0\n    integrity: sha512-seed-%04d\n    resolution: {tarball: https://registry.example/pkg-%04d-1.0.0.tgz}\n", i, i, i)
	}
	initialLock := lockSeed.String()

	mergeYAML := `version: 2
merge:
  rules:
    - paths: ["pnpm-lock.yaml"]
      merge: recheck
      recheck: ["payment/lockfile-verify"]
`

	// Seed the 100k background files in 2 batches.
	upSeed, err := clients.blob.UploadBlob(clients.ctx, &corev1.UploadBlobRequest{
		ContentHash: objectid.RawContentHash([]byte("package svc\nfunc Ping() bool { return true }\n")),
		Data:        []byte("package svc\nfunc Ping() bool { return true }\n"),
		Slice:       sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	const filesPerDir = 100
	seedStart := time.Now()
	for written, batchIdx := 0, 0; written < totalFiles; {
		end := written + 50_000
		if end > totalFiles {
			end = totalFiles
		}
		edits := make([]*corev1.FileEdit, 0, end-written)
		changed := make([]string, 0, end-written)
		for idx := written; idx < end; idx++ {
			p := fmt.Sprintf("/acme/payment/services/svc-%04d/file_%03d.go", idx/filesPerDir, idx%filesPerDir)
			edits = append(edits, &corev1.FileEdit{
				Op:          "upsert",
				Path:        p,
				BlobId:      upSeed.BlobId,
				ContentHash: upSeed.ContentHash,
				Mode:        0o100644,
			})
			changed = append(changed, p)
		}
		batchIdx++
		if _, err := db.Changesets().PublishGitImportBatch(ctx, storage.GitImportBatchInput{
			SubjectID: clients.subjectID,
			SliceID:   slice.GetId(),
			TargetRef: storage.DefaultTargetRef,
			Commits: []storage.GitImportCommitSpec{{
				GitCommitID:  fmt.Sprintf("%040x", 1000+batchIdx),
				Position:     batchIdx,
				Title:        fmt.Sprintf("seed 100k repo batch %d", batchIdx),
				AuthorName:   "bench",
				AuthorEmail:  "bench@example.com",
				AuthoredAt:   time.Now().UTC().Format(time.RFC3339),
				ChangedPaths: changed,
				FileEdits:    edits,
			}},
		}); err != nil {
			t.Fatalf("seed 100k batch %d: %v", batchIdx, err)
		}
		written = end
	}
	seedDur := time.Since(seedStart)

	lockEdit, err := loadUploadFileEdit(clients, "/acme/payment/pnpm-lock.yaml", []byte(initialLock))
	if err != nil {
		t.Fatal(err)
	}
	mergeEdit, err := loadUploadFileEdit(clients, "/acme/payment/.gitslice/config.yaml", []byte(mergeYAML))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitLoadEdits(clients, sliceRef, "seed lockfile and hot-file merge rules", []*corev1.FileEdit{
		{Op: "mkdir", Path: "/acme/payment/.gitslice"},
		lockEdit,
		mergeEdit,
	}); err != nil {
		t.Fatalf("seed lockfile/rules: %v", err)
	}

	type passMetrics struct {
		Mode                     string  `json:"mode"`
		RepoFiles                int     `json:"repo_files"`
		TotalLandings            int     `json:"total_landings"`
		DisjointLandings         int     `json:"disjoint_landings"`
		HotLockfileLandings      int     `json:"hot_lockfile_landings"`
		Concurrency              int     `json:"concurrency"`
		WallSeconds              float64 `json:"wall_seconds"`
		LandingsPerSec           float64 `json:"landings_per_sec"`
		ProjectedLandingsPerDay  int     `json:"projected_landings_per_day"`
		DisjointP50MS            float64 `json:"disjoint_p50_ms"`
		DisjointP95MS            float64 `json:"disjoint_p95_ms"`
		HotP50MS                 float64 `json:"hot_p50_ms"`
		HotP95MS                 float64 `json:"hot_p95_ms"`
		DisjointRetries          int64   `json:"disjoint_retries"`
		HotClientRetries         int64   `json:"hot_client_retries"`
		HotRuleRechecksTriggered int64   `json:"hot_rule_rechecks_triggered"`
		SilentUnverifiedMerges   int64   `json:"silent_unverified_merges"`
	}

	runPass := func(modeName string, mergeOnSubmit bool, opOffset int) passMetrics {
		if _, err := db.Slices().SetMergeOnSubmit(ctx, slice.GetId(), mergeOnSubmit); err != nil {
			t.Fatalf("SetMergeOnSubmit(%v): %v", mergeOnSubmit, err)
		}
		// Ensure all workers start from a common base snapshot before the burst so
		// concurrent lockfile landings actually race and require merges/rechecks!
		commonRef, err := clients.repo.GetRef(clients.ctx, &corev1.GetRefRequest{RefName: postgres.DefaultTargetRef})
		if err != nil {
			t.Fatal(err)
		}
		commonLockResp, err := clients.repo.ReadFile(clients.ctx, &corev1.ReadFileRequest{
			CommitId: commonRef.CommitId,
			Path:     "/acme/payment/pnpm-lock.yaml",
		})
		if err != nil {
			t.Fatal(err)
		}
		commonLock := string(commonLockResp.Data)

		jobs := make(chan int, landings)
		for i := 0; i < landings; i++ {
			jobs <- i
		}
		close(jobs)

		var (
			disjointDurs   = make(chan time.Duration, landings)
			hotDurs        = make(chan time.Duration, landings)
			errs           = make(chan error, landings)
			disjointRetry  atomic.Int64
			hotRetry       atomic.Int64
			recheckTrigger atomic.Int64
			silentMerges   atomic.Int64
			hotMergedOnce  atomic.Int64
		)

		start := time.Now()
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(workerID int) {
				defer wg.Done()
				for op := range jobs {
					isHot := (op % hotEvery) == 0
					svcPath := fmt.Sprintf("/acme/payment/services/svc-%04d/file_000.go", (opOffset*2+op)%(totalFiles/filesPerDir))
					pkgIdx := (opOffset + op/hotEvery) % 250
					begin := time.Now()

					if !isHot {
						// Disjoint landing: never touches pnpm-lock.yaml; starts from commonRef!
						edit, err := loadUploadFileEdit(clients, svcPath, []byte(fmt.Sprintf("package svc\nconst Op = %d\n", opOffset+op)))
						if err != nil {
							errs <- err
							return
						}
						cs, err := clients.changeset.CreateChangeset(clients.ctx, &corev1.CreateChangesetRequest{
							AuthoringSlice: sliceRef,
							TargetRef:      postgres.DefaultTargetRef,
							BaseCommitId:   commonRef.CommitId,
							Title:          fmt.Sprintf("disjoint op %d", opOffset+op),
						})
						if err != nil {
							errs <- err
							return
						}
						ps, err := clients.changeset.UpdateChangeset(clients.ctx, &corev1.UpdateChangesetRequest{
							ChangesetId:  cs.Id,
							BaseCommitId: commonRef.CommitId,
							FileEdits:    []*corev1.FileEdit{edit},
						})
						if err != nil {
							errs <- err
							return
						}
						if _, err := clients.changeset.SubmitChangeset(clients.ctx, &corev1.SubmitChangesetRequest{
							ChangesetId:               cs.Id,
							ExpectedCurrentPatchsetId: ps.Id,
						}); err != nil {
							disjointRetry.Add(1)
							errs <- fmt.Errorf("disjoint op %d unexpected submit err: %w", op, err)
							return
						}
						if _, err := waitForRPCSubmittedWithTimeout(clients.ctx, clients.changeset, cs.Id, 2*time.Minute); err != nil {
							errs <- err
							return
						}
						disjointDurs <- time.Since(begin)
						continue
					}

					// Hot lockfile landing (25% of landings): starts from commonRef and
					// bumps its own package stanza in pnpm-lock.yaml + its service file.
					targetLine := fmt.Sprintf("  pkg-%04d:\n    version: 1.0.0", pkgIdx)
					replacementLine := fmt.Sprintf("  pkg-%04d:\n    version: 2.%d.0", pkgIdx, opOffset+op)
					updatedLock := strings.Replace(commonLock, targetLine, replacementLine, 1)
					if updatedLock == commonLock {
						errs <- fmt.Errorf("hot op %d failed to find %q in pnpm-lock.yaml", op, targetLine)
						return
					}

					svcEdit, err := loadUploadFileEdit(clients, svcPath, []byte(fmt.Sprintf("package svc\nconst HotOp = %d\n", opOffset+op)))
					if err != nil {
						errs <- err
						return
					}
					lockUp, err := loadUploadFileEdit(clients, "/acme/payment/pnpm-lock.yaml", []byte(updatedLock))
					if err != nil {
						errs <- err
						return
					}
					cs, err := clients.changeset.CreateChangeset(clients.ctx, &corev1.CreateChangesetRequest{
						AuthoringSlice: sliceRef,
						TargetRef:      postgres.DefaultTargetRef,
						BaseCommitId:   commonRef.CommitId,
						Title:          fmt.Sprintf("hot lockfile op %d (pkg-%04d)", opOffset+op, pkgIdx),
					})
					if err != nil {
						errs <- err
						return
					}
					ps, err := clients.changeset.UpdateChangeset(clients.ctx, &corev1.UpdateChangesetRequest{
						ChangesetId:  cs.Id,
						BaseCommitId: commonRef.CommitId,
						FileEdits:    []*corev1.FileEdit{svcEdit, lockUp},
					})
					if err != nil {
						errs <- err
						return
					}

					// Submit loop:
					// - In strict mode (mergeOnSubmit=false): stale lockfile base fails with conflict;
					//   client re-reads HEAD lockfile, updates patchset, and retries.
					// - In mergeOnSubmit=true + merge.yaml recheck mode: server performs clean 3-way merge
					//   onto latest lockfile, creates submit_merge patchset, and BLOCKS landing until
					//   `payment/lockfile-verify` reports passed (no silent unverified lockfile merge!).
					expectedPS := ps.Id
					lastVerifiedPS := ""
					landed := false
					for attempt := 0; attempt < 200; attempt++ {
						_, subErr := clients.changeset.SubmitChangeset(clients.ctx, &corev1.SubmitChangesetRequest{
							ChangesetId:               cs.Id,
							ExpectedCurrentPatchsetId: expectedPS,
						})
						if subErr == nil {
							if mergeOnSubmit {
								// Verify no server submit_merge patchset ever landed without
								// payment/lockfile-verify having been enforced and passed on it.
								afterCS, getErr := clients.changeset.GetChangeset(clients.ctx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
								if getErr == nil && len(afterCS.Patchsets) > 1 && lastVerifiedPS != afterCS.CurrentPatchsetId {
									silentMerges.Add(1)
								}
							}
							if _, err := waitForRPCSubmittedWithTimeout(clients.ctx, clients.changeset, cs.Id, 2*time.Minute); err != nil {
								errs <- err
								return
							}
							hotMergedOnce.Add(1)
							landed = true
							break
						}

						if mergeOnSubmit && strings.Contains(subErr.Error(), "payment/lockfile-verify") {
							recheckTrigger.Add(1)
							// Refresh current patchset ID (server created submit_merge patchset) and report check passed.
							curCS, err := clients.changeset.GetChangeset(clients.ctx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
							if err != nil {
								errs <- err
								return
							}
							expectedPS = curCS.CurrentPatchsetId
							if _, err := clients.check.ReportCheck(clients.ctx, &corev1.ReportExternalCheckRequest{
								ChangesetId:    cs.Id,
								PatchsetId:     expectedPS,
								CheckKey:       "payment/lockfile-verify",
								Status:         "passed",
								AdminOverride:  true,
								OverrideReason: "load test lockfile verify",
							}); err != nil {
								errs <- fmt.Errorf("ReportCheck(op %d): %w", op, err)
								return
							}
							lastVerifiedPS = expectedPS
							continue
						}

						if isConflictError(subErr) {
							hotRetry.Add(1)
							time.Sleep(time.Duration((workerID+attempt)%9+2) * time.Millisecond)
							latestRef, err := clients.repo.GetRef(clients.ctx, &corev1.GetRefRequest{RefName: postgres.DefaultTargetRef})
							if err != nil {
								errs <- err
								return
							}
							latestLockResp, err := clients.repo.ReadFile(clients.ctx, &corev1.ReadFileRequest{
								CommitId: latestRef.CommitId,
								Path:     "/acme/payment/pnpm-lock.yaml",
							})
							if err != nil {
								errs <- err
								return
							}
							rebasedLock := strings.Replace(string(latestLockResp.Data), targetLine, replacementLine, 1)
							rebasedEdit, err := loadUploadFileEdit(clients, "/acme/payment/pnpm-lock.yaml", []byte(rebasedLock))
							if err != nil {
								errs <- err
								return
							}
							newPS, err := clients.changeset.UpdateChangeset(clients.ctx, &corev1.UpdateChangesetRequest{
								ChangesetId:               cs.Id,
								ExpectedCurrentPatchsetId: expectedPS,
								BaseCommitId:              latestRef.CommitId,
								FileEdits:                 []*corev1.FileEdit{svcEdit, rebasedEdit},
							})
							if err != nil {
								errs <- err
								return
							}
							expectedPS = newPS.Id
							continue
						}

						errs <- fmt.Errorf("hot op %d unexpected submit err: %w", op, subErr)
						return
					}
					if !landed {
						errs <- fmt.Errorf("hot op %d did not land within 200 attempts", op)
						return
					}
					hotDurs <- time.Since(begin)
				}
			}(w)
		}
		wg.Wait()
		wall := time.Since(start)
		close(disjointDurs)
		close(hotDurs)
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}

		disjointSamples := drainDurations(disjointDurs)
		hotSamples := drainDurations(hotDurs)
		sortDurations(disjointSamples)
		sortDurations(hotSamples)

		rate := float64(len(disjointSamples)+len(hotSamples)) / wall.Seconds()
		m := passMetrics{
			Mode:                     modeName,
			RepoFiles:                totalFiles,
			TotalLandings:            len(disjointSamples) + len(hotSamples),
			DisjointLandings:         len(disjointSamples),
			HotLockfileLandings:      len(hotSamples),
			Concurrency:              workers,
			WallSeconds:              round3(wall.Seconds()),
			LandingsPerSec:           round3(rate),
			ProjectedLandingsPerDay:  int(rate * 86400),
			DisjointP50MS:            round3(durationMS(percentileDuration(disjointSamples, 50))),
			DisjointP95MS:            round3(durationMS(percentileDuration(disjointSamples, 95))),
			HotP50MS:                 round3(durationMS(percentileDuration(hotSamples, 50))),
			HotP95MS:                 round3(durationMS(percentileDuration(hotSamples, 95))),
			DisjointRetries:          disjointRetry.Load(),
			HotClientRetries:         hotRetry.Load(),
			HotRuleRechecksTriggered: recheckTrigger.Load(),
			SilentUnverifiedMerges:   silentMerges.Load(),
		}
		t.Logf("customer_shape_hot_pass mode=%s repo_files=%d landings=%d (disjoint=%d hot=%d) wall=%.2fs rate=%.2f/s disjoint_p50=%.1fms disjoint_p95=%.1fms hot_p50=%.1fms hot_p95=%.1fms disjoint_retries=%d hot_client_retries=%d hot_rule_rechecks=%d silent_unverified=%d",
			m.Mode, m.RepoFiles, m.TotalLandings, m.DisjointLandings, m.HotLockfileLandings,
			m.WallSeconds, m.LandingsPerSec, m.DisjointP50MS, m.DisjointP95MS, m.HotP50MS, m.HotP95MS,
			m.DisjointRetries, m.HotClientRetries, m.HotRuleRechecksTriggered, m.SilentUnverifiedMerges)
		if m.DisjointRetries != 0 {
			t.Fatalf("%s: expected 0 disjoint retries, got %d", modeName, m.DisjointRetries)
		}
		if mergeOnSubmit {
			if m.SilentUnverifiedMerges != 0 {
				t.Fatalf("%s: expected 0 silent unverified lockfile merges, got %d", modeName, m.SilentUnverifiedMerges)
			}
			if m.HotRuleRechecksTriggered == 0 {
				t.Fatalf("%s: expected hot-file recheck rule to trigger on concurrent lockfile merges, got 0", modeName)
			}
		}
		return m
	}

	strict := runPass("strict_base_no_merge", false, 0)
	hotRule := runPass("merge_on_submit_with_hot_file_recheck_rule", true, 100)

	// Verify every single landed hot lockfile update is preserved in the final lockfile!
	finalRef, err := clients.repo.GetRef(clients.ctx, &corev1.GetRefRequest{RefName: postgres.DefaultTargetRef})
	if err != nil {
		t.Fatal(err)
	}
	finalLockResp, err := clients.repo.ReadFile(clients.ctx, &corev1.ReadFileRequest{
		CommitId: finalRef.CommitId,
		Path:     "/acme/payment/pnpm-lock.yaml",
	})
	if err != nil {
		t.Fatal(err)
	}
	finalLock := string(finalLockResp.Data)
	expectedHotOps := landings / hotEvery
	for i := 0; i < expectedHotOps; i++ {
		want := fmt.Sprintf("version: 2.%d.0", 100+i*hotEvery)
		if !strings.Contains(finalLock, want) {
			t.Fatalf("final pnpm-lock.yaml missing landed update %q", want)
		}
	}

	if report, err := db.VerifyIntegrity(ctx, objectStore); err != nil {
		t.Fatalf("integrity verification failed: %v\nreport: %#v", err, report)
	} else {
		t.Logf("integrity ref_count=%d commit_count=%d blob_count=%d tree_count=%d tree_file_count=%d path_head_count=%d",
			report.RefCount, report.CommitCount, report.BlobCount, report.TreeCount, report.TreeFileCount, report.PathHeadCount)
	}

	if reportPath := strings.TrimSpace(os.Getenv("GITSLICE_LOAD_HOT_REPORT_JSON")); reportPath != "" {
		writeBenchJSON(t, reportPath, map[string]any{
			"benchmark":    "customer_shape_hot_lockfile_landings",
			"seed_seconds": round3(seedDur.Seconds()),
			"passes":       []passMetrics{strict, hotRule},
		})
	}
}

func percentileDuration(sorted []time.Duration, pct int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := (len(sorted)*pct + 99) / 100
	if idx < 1 {
		idx = 1
	}
	if idx > len(sorted) {
		idx = len(sorted)
	}
	return sorted[idx-1]
}

func parseScaleList(raw string, defaults []int) []int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaults
	}
	parts := strings.Split(raw, ",")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err == nil && v > 0 {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return defaults
	}
	return out
}

func durationMS(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

func round3(v float64) float64 {
	return float64(int(v*1000+0.5)) / 1000
}

func writeBenchJSON(t *testing.T, path string, payload any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir report dir: %v", err)
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		t.Fatalf("write report %s: %v", path, err)
	}
	t.Logf("wrote JSON report to %s", path)
}
