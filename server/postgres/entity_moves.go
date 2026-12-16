package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"math"
	"path"
	"sort"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"golang.org/x/sync/errgroup"
)

const (
	maxSimilarityMoveCandidates = 64
	maxSimilarityBlobBytes      = 512 << 10 // 512 KiB
	similarityCacheMaxBlobBytes = 4 << 20   // 4 MiB: match cache.Store full-object caching threshold
	similarityFetchConcurrency  = 8
	minMoveSimilarity           = 0.50
	minExactCopyBytes           = 128
)

type inferredMove struct {
	OldPath     string
	Path        string
	Entity      pathEntity
	ContentHash string
	Mode        uint32
	Source      string
	Confidence  int
}

type inferredCopy struct {
	Path         string
	SourcePath   string
	SourceEntity pathEntity
}

type moveDeleteCandidate struct {
	path   string
	entity pathEntity
}

type moveUpsertCandidate struct {
	path        string
	contentHash string
	mode        uint32
}

func (s *ChangesetStore) inferMovesTx(ctx context.Context, tx *sql.Tx, stage *entityHistoryStage, edits []*corev1.FileEdit) ([]inferredMove, error) {
	var allDeletes []moveDeleteCandidate
	var allUpserts []moveUpsertCandidate
	deletesByHash := map[string][]int{}
	upsertsByHash := map[string][]int{}

	for _, edit := range edits {
		if edit == nil {
			continue
		}
		switch edit.Op {
		case "delete":
			entity, err := stage.ensurePathEntity(ctx, tx, edit.Path)
			if err != nil {
				return nil, err
			}
			if entity == nil || entity.Kind != "file" || entity.ContentHash == "" {
				continue
			}
			idx := len(allDeletes)
			allDeletes = append(allDeletes, moveDeleteCandidate{path: edit.Path, entity: *entity})
			deletesByHash[entity.ContentHash] = append(deletesByHash[entity.ContentHash], idx)
		case "upsert", "add", "update":
			if edit.ContentHash == "" {
				continue
			}
			entity, err := stage.ensurePathEntity(ctx, tx, edit.Path)
			if err != nil {
				return nil, err
			}
			if entity != nil {
				continue
			}
			mode := edit.Mode
			if mode == 0 {
				mode = 0o100644
			}
			idx := len(allUpserts)
			allUpserts = append(allUpserts, moveUpsertCandidate{path: edit.Path, contentHash: edit.ContentHash, mode: mode})
			upsertsByHash[edit.ContentHash] = append(upsertsByHash[edit.ContentHash], idx)
		}
	}

	usedDelete := make([]bool, len(allDeletes))
	usedUpsert := make([]bool, len(allUpserts))
	var out []inferredMove

	// Pass 1: exact content-hash matches (zero blob reads).
	hashes := make([]string, 0, len(deletesByHash))
	for h := range deletesByHash {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)
	for _, h := range hashes {
		delIdxs := deletesByHash[h]
		upsIdxs := upsertsByHash[h]
		if len(upsIdxs) == 0 {
			continue
		}
		if len(delIdxs) == 1 && len(upsIdxs) == 1 {
			di, ui := delIdxs[0], upsIdxs[0]
			usedDelete[di] = true
			usedUpsert[ui] = true
			out = append(out, inferredMove{
				OldPath:     allDeletes[di].path,
				Path:        allUpserts[ui].path,
				Entity:      allDeletes[di].entity,
				ContentHash: allUpserts[ui].contentHash,
				Mode:        allUpserts[ui].mode,
				Source:      "exact_content_match",
				Confidence:  100,
			})
			continue
		}
		// Tie-break duplicate-content moves (e.g. moving a directory containing
		// identical files) by unambiguous longest common path suffix.
		type suffixPair struct {
			di, ui int
			score  int
		}
		var pairs []suffixPair
		for _, di := range delIdxs {
			for _, ui := range upsIdxs {
				if sc := commonPathSuffixSegments(allDeletes[di].path, allUpserts[ui].path); sc > 0 {
					pairs = append(pairs, suffixPair{di: di, ui: ui, score: sc})
				}
			}
		}
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i].score != pairs[j].score {
				return pairs[i].score > pairs[j].score
			}
			if allDeletes[pairs[i].di].path != allDeletes[pairs[j].di].path {
				return allDeletes[pairs[i].di].path < allDeletes[pairs[j].di].path
			}
			return allUpserts[pairs[i].ui].path < allUpserts[pairs[j].ui].path
		})
		for _, p := range pairs {
			if usedDelete[p.di] || usedUpsert[p.ui] {
				continue
			}
			// Skip if another unused candidate ties at the exact same suffix depth.
			ambiguous := false
			for _, other := range pairs {
				if other.score != p.score || (other.di == p.di && other.ui == p.ui) {
					continue
				}
				if usedDelete[other.di] || usedUpsert[other.ui] {
					continue
				}
				if other.di == p.di || other.ui == p.ui {
					ambiguous = true
					break
				}
			}
			if ambiguous {
				continue
			}
			usedDelete[p.di] = true
			usedUpsert[p.ui] = true
			out = append(out, inferredMove{
				OldPath:     allDeletes[p.di].path,
				Path:        allUpserts[p.ui].path,
				Entity:      allDeletes[p.di].entity,
				ContentHash: allUpserts[p.ui].contentHash,
				Mode:        allUpserts[p.ui].mode,
				Source:      "exact_content_match",
				Confidence:  100,
			})
		}
	}

	// Pass 2: bounded content-similarity match for move + edit commits.
	if s.objects == nil {
		return out, nil
	}
	var remDeletes []int
	for i := range allDeletes {
		if !usedDelete[i] {
			remDeletes = append(remDeletes, i)
		}
	}
	var remUpserts []int
	for i := range allUpserts {
		if !usedUpsert[i] {
			remUpserts = append(remUpserts, i)
		}
	}
	if len(remDeletes) == 0 || len(remUpserts) == 0 {
		return out, nil
	}
	if len(remDeletes) > maxSimilarityMoveCandidates {
		remDeletes = remDeletes[:maxSimilarityMoveCandidates]
	}
	if len(remUpserts) > maxSimilarityMoveCandidates {
		remUpserts = remUpserts[:maxSimilarityMoveCandidates]
	}

	neededHashes := make([]string, 0, len(remDeletes)+len(remUpserts))
	for _, di := range remDeletes {
		neededHashes = append(neededHashes, allDeletes[di].entity.ContentHash)
	}
	for _, ui := range remUpserts {
		neededHashes = append(neededHashes, allUpserts[ui].contentHash)
	}
	blobsByHash, err := s.readSimilarityBlobsTx(ctx, tx, neededHashes)
	if err != nil {
		// Similarity move inference is best-effort; never fail publish/outbox on blob read errors.
		return out, nil
	}

	deleteFeatures := make(map[int]similarityFingerprint, len(remDeletes))
	for _, di := range remDeletes {
		if data, ok := blobsByHash[allDeletes[di].entity.ContentHash]; ok {
			if fp, ok := buildSimilarityFingerprint(data); ok {
				deleteFeatures[di] = fp
			}
		}
	}
	upsertFeatures := make(map[int]similarityFingerprint, len(remUpserts))
	for _, ui := range remUpserts {
		if data, ok := blobsByHash[allUpserts[ui].contentHash]; ok {
			if fp, ok := buildSimilarityFingerprint(data); ok {
				upsertFeatures[ui] = fp
			}
		}
	}
	if len(deleteFeatures) == 0 || len(upsertFeatures) == 0 {
		return out, nil
	}

	type simPair struct {
		di         int
		ui         int
		rawSim     float64
		rankedSim  float64
		confidence int
	}
	var simPairs []simPair
	for _, di := range remDeletes {
		dfp, ok := deleteFeatures[di]
		if !ok {
			continue
		}
		for _, ui := range remUpserts {
			ufp, ok := upsertFeatures[ui]
			if !ok {
				continue
			}
			// Keep move inference within the same account boundary.
			if accountSlugFromPath(allDeletes[di].path) != accountSlugFromPath(allUpserts[ui].path) {
				continue
			}
			rawSim := computeFingerprintSimilarity(dfp, ufp)
			if rawSim < minMoveSimilarity {
				continue
			}
			ranked := rawSim
			if path.Base(allDeletes[di].path) == path.Base(allUpserts[ui].path) {
				ranked = math.Min(0.999, ranked+0.02)
			}
			conf := int(math.Round(rawSim * 100))
			if conf < 50 {
				conf = 50
			}
			if conf > 99 {
				conf = 99
			}
			simPairs = append(simPairs, simPair{
				di:         di,
				ui:         ui,
				rawSim:     rawSim,
				rankedSim:  ranked,
				confidence: conf,
			})
		}
	}
	sort.Slice(simPairs, func(i, j int) bool {
		if simPairs[i].rankedSim != simPairs[j].rankedSim {
			return simPairs[i].rankedSim > simPairs[j].rankedSim
		}
		if allDeletes[simPairs[i].di].path != allDeletes[simPairs[j].di].path {
			return allDeletes[simPairs[i].di].path < allDeletes[simPairs[j].di].path
		}
		return allUpserts[simPairs[i].ui].path < allUpserts[simPairs[j].ui].path
	})
	for _, p := range simPairs {
		if usedDelete[p.di] || usedUpsert[p.ui] {
			continue
		}
		ambiguous := false
		for _, other := range simPairs {
			if other.di == p.di && other.ui == p.ui {
				continue
			}
			if usedDelete[other.di] || usedUpsert[other.ui] {
				continue
			}
			if (other.di == p.di || other.ui == p.ui) && math.Abs(other.rankedSim-p.rankedSim) < 0.001 {
				ambiguous = true
				break
			}
		}
		if ambiguous {
			continue
		}
		usedDelete[p.di] = true
		usedUpsert[p.ui] = true
		out = append(out, inferredMove{
			OldPath:     allDeletes[p.di].path,
			Path:        allUpserts[p.ui].path,
			Entity:      allDeletes[p.di].entity,
			ContentHash: allUpserts[p.ui].contentHash,
			Mode:        allUpserts[p.ui].mode,
			Source:      "content_similarity",
			Confidence:  p.confidence,
		})
	}
	return out, nil
}

// inferExactCopiesTx detects plain upsert additions that duplicate an existing
// live file in the same account with the same basename, identical content hash,
// and size >= minExactCopyBytes (e.g. two-phase slice extraction via cp).
// Only unambiguous (single live source match) copies are linked.
func (s *ChangesetStore) inferExactCopiesTx(
	ctx context.Context,
	tx *sql.Tx,
	stage *entityHistoryStage,
	edits []*corev1.FileEdit,
	matchedOld map[string]struct{},
	matchedNew map[string]struct{},
) (map[string]inferredCopy, error) {
	type addCand struct {
		path        string
		accountID   string
		contentHash string
		baseName    string
	}
	deletedInCommit := map[string]struct{}{}
	for p := range matchedOld {
		deletedInCommit[p] = struct{}{}
	}
	for _, edit := range edits {
		if edit != nil && (edit.Op == "delete" || edit.Op == "rename") {
			if edit.Op == "delete" && edit.Path != "" {
				deletedInCommit[edit.Path] = struct{}{}
			}
			if edit.Op == "rename" && edit.OldPath != "" {
				deletedInCommit[edit.OldPath] = struct{}{}
			}
		}
	}

	var adds []addCand
	hashes := make([]string, 0)
	for _, edit := range edits {
		if edit == nil || edit.ContentHash == "" {
			continue
		}
		switch edit.Op {
		case "upsert", "add", "update":
		default:
			continue
		}
		if _, ok := matchedNew[edit.Path]; ok {
			continue
		}
		entity, err := stage.ensurePathEntity(ctx, tx, edit.Path)
		if err != nil {
			return nil, err
		}
		if entity != nil {
			continue
		}
		accountID, err := stage.accountIDForPath(ctx, tx, edit.Path)
		if err != nil {
			return nil, err
		}
		adds = append(adds, addCand{
			path:        edit.Path,
			accountID:   accountID,
			contentHash: edit.ContentHash,
			baseName:    path.Base(edit.Path),
		})
		hashes = append(hashes, edit.ContentHash)
	}
	if len(adds) == 0 {
		return nil, nil
	}

	hashes = uniqueSortedStrings(hashes)
	// Filter out tiny/empty blobs (< minExactCopyBytes) so boilerplate placeholders never link.
	eligibleHashes := map[string]bool{}
	err := sqldb.ChunkSlice(hashes, 500, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := tx.QueryContext(ctx, `
			select content_hash, max(size)
			from blobs
			where content_hash in (`+inSQL+`)
			group by content_hash
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var h string
			var sz int64
			if err := rows.Scan(&h, &sz); err != nil {
				return err
			}
			if sz >= minExactCopyBytes {
				eligibleHashes[h] = true
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	var queryHashes []string
	for h := range eligibleHashes {
		queryHashes = append(queryHashes, h)
	}
	if len(queryHashes) == 0 {
		return nil, nil
	}
	sort.Strings(queryHashes)

	type liveSourceKey struct {
		accountID   string
		contentHash string
		baseName    string
	}
	sourcesByKey := map[liveSourceKey][]pathEntity{}
	err = sqldb.ChunkSlice(queryHashes, 500, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{stage.targetRef}, inArgs...)
		rows, err := tx.QueryContext(ctx, `
			select path, account_id, entity_id, kind, coalesce(content_hash, ''), coalesce(mode, 0)
			from current_path_entities
			where target_ref = $1
			  and kind = 'file'
			  and content_hash in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e pathEntity
			var mode int
			if err := rows.Scan(&e.Path, &e.AccountID, &e.EntityID, &e.Kind, &e.ContentHash, &mode); err != nil {
				return err
			}
			if mode > 0 {
				e.Mode = uint32(mode)
			}
			if _, deleted := deletedInCommit[e.Path]; deleted {
				continue
			}
			k := liveSourceKey{
				accountID:   e.AccountID,
				contentHash: e.ContentHash,
				baseName:    path.Base(e.Path),
			}
			sourcesByKey[k] = append(sourcesByKey[k], e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	out := map[string]inferredCopy{}
	for _, add := range adds {
		if !eligibleHashes[add.contentHash] {
			continue
		}
		k := liveSourceKey{
			accountID:   add.accountID,
			contentHash: add.contentHash,
			baseName:    add.baseName,
		}
		matches := sourcesByKey[k]
		if len(matches) != 1 {
			continue
		}
		if matches[0].Path == add.path {
			continue
		}
		out[add.path] = inferredCopy{
			Path:         add.path,
			SourcePath:   matches[0].Path,
			SourceEntity: matches[0],
		}
	}
	return out, nil
}

func (s *ChangesetStore) readSimilarityBlobsTx(ctx context.Context, tx *sql.Tx, hashes []string) (map[string][]byte, error) {
	hashes = uniqueSortedStrings(hashes)
	if len(hashes) == 0 || s.objects == nil {
		return nil, nil
	}
	type blobTarget struct {
		hash string
		loc  string
		size int64
	}
	locations := make(map[string]blobTarget, len(hashes))
	err := sqldb.ChunkSlice(hashes, 500, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := tx.QueryContext(ctx, `
			select content_hash, storage_location, size
			from blobs
			where content_hash in (`+inSQL+`)
			order by created_at desc
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var h, loc string
			var sz int64
			if err := rows.Scan(&h, &loc, &sz); err != nil {
				return err
			}
			if _, seen := locations[h]; seen {
				continue
			}
			if sz <= 0 || sz > maxSimilarityBlobBytes || strings.TrimSpace(loc) == "" {
				continue
			}
			locations[h] = blobTarget{hash: h, loc: loc, size: sz}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if len(locations) == 0 {
		return map[string][]byte{}, nil
	}

	targets := make([]blobTarget, 0, len(locations))
	for _, h := range hashes {
		if t, ok := locations[h]; ok {
			targets = append(targets, t)
		}
	}

	fetched := make([][]byte, len(targets))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(similarityFetchConcurrency)
	for i, target := range targets {
		i, target := i, target
		g.Go(func() error {
			if gctx.Err() != nil {
				return nil
			}
			readLen := int64(maxSimilarityBlobBytes)
			if target.size <= similarityCacheMaxBlobBytes {
				readLen = 0
			}
			rc, err := s.objects.Get(gctx, target.loc, 0, readLen)
			if err != nil {
				return nil
			}
			data, err := io.ReadAll(io.LimitReader(rc, maxSimilarityBlobBytes+1))
			_ = rc.Close()
			if err != nil || len(data) == 0 || len(data) > maxSimilarityBlobBytes {
				return nil
			}
			if bytes.IndexByte(data, 0) >= 0 {
				return nil // skip binary blobs
			}
			fetched[i] = data
			return nil
		})
	}
	_ = g.Wait()

	out := make(map[string][]byte, len(targets))
	for i, target := range targets {
		if fetched[i] != nil {
			out[target.hash] = fetched[i]
		}
	}
	return out, nil
}

type similarityFingerprint struct {
	lines    map[string]int
	lineCnt  int
	shingles map[uint32]int
	shingCnt int
}

func buildSimilarityFingerprint(data []byte) (similarityFingerprint, bool) {
	if len(data) == 0 {
		return similarityFingerprint{}, false
	}
	fp := similarityFingerprint{
		lines: map[string]int{},
	}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fp.lines[line]++
		fp.lineCnt++
	}
	if fp.lineCnt < 3 {
		// Fall back to 4-byte sliding shingles for very short files.
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) < 4 {
			return similarityFingerprint{}, false
		}
		fp.shingles = make(map[uint32]int, len(trimmed)-3)
		for i := 0; i+4 <= len(trimmed); i++ {
			k := uint32(trimmed[i])<<24 | uint32(trimmed[i+1])<<16 | uint32(trimmed[i+2])<<8 | uint32(trimmed[i+3])
			fp.shingles[k]++
			fp.shingCnt++
		}
	}
	return fp, fp.lineCnt >= 3 || fp.shingCnt > 0
}

func computeFingerprintSimilarity(a, b similarityFingerprint) float64 {
	if a.lineCnt >= 3 && b.lineCnt >= 3 {
		shared := 0
		for line, ac := range a.lines {
			if bc := b.lines[line]; bc > 0 {
				if ac < bc {
					shared += ac
				} else {
					shared += bc
				}
			}
		}
		return float64(2*shared) / float64(a.lineCnt+b.lineCnt)
	}
	if a.shingCnt > 0 && b.shingCnt > 0 {
		shared := 0
		for k, ac := range a.shingles {
			if bc := b.shingles[k]; bc > 0 {
				if ac < bc {
					shared += ac
				} else {
					shared += bc
				}
			}
		}
		return float64(2*shared) / float64(a.shingCnt+b.shingCnt)
	}
	return 0
}

func commonPathSuffixSegments(a, b string) int {
	sa := strings.Split(strings.Trim(a, "/"), "/")
	sb := strings.Split(strings.Trim(b, "/"), "/")
	i, j := len(sa)-1, len(sb)-1
	matched := 0
	for i >= 0 && j >= 0 && sa[i] == sb[j] {
		matched++
		i--
		j--
	}
	return matched
}
