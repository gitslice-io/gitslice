package postgres

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
)

const blameSnapshotFetchConcurrency = 8

// BlameStore keeps blame snapshots (design/27_blame.md).
type BlameStore struct {
	db       *sql.DB
	readPool *sql.DB
	objects  objectstore.Store
}

func (s *BlameStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

// blameSnapshotData is a snapshot as stored: owners as runs of lines, each
// naming a commit by its index in Commits.
type blameSnapshotData struct {
	ContentHash string   `json:"h"`
	Truncated   bool     `json:"t,omitempty"`
	Lines       int      `json:"n"`
	Commits     []string `json:"c"`
	// Runs are [line count, commit index] pairs, in line order.
	Runs [][2]int `json:"r"`
}

func encodeBlameSnapshot(snapshot storage.BlameSnapshot) ([]byte, error) {
	data := blameSnapshotData{ContentHash: snapshot.ContentHash, Truncated: snapshot.Truncated, Lines: len(snapshot.Owners)}
	index := map[string]int{}
	for i := 0; i < len(snapshot.Owners); {
		owner := snapshot.Owners[i]
		j := i
		for j < len(snapshot.Owners) && snapshot.Owners[j] == owner {
			j++
		}
		k, ok := index[owner]
		if !ok {
			k = len(data.Commits)
			index[owner] = k
			data.Commits = append(data.Commits, owner)
		}
		data.Runs = append(data.Runs, [2]int{j - i, k})
		i = j
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeBlameSnapshot(commitID, p string, stored []byte) (*storage.BlameSnapshot, error) {
	zr, err := gzip.NewReader(bytes.NewReader(stored))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	var data blameSnapshotData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	owners := make([]string, 0, data.Lines)
	for _, run := range data.Runs {
		if run[1] < 0 || run[1] >= len(data.Commits) {
			return nil, fmt.Errorf("blame snapshot %s %s: bad commit index", commitID, p)
		}
		for i := 0; i < run[0]; i++ {
			owners = append(owners, data.Commits[run[1]])
		}
	}
	if len(owners) != data.Lines {
		return nil, fmt.Errorf("blame snapshot %s %s: %d lines, want %d", commitID, p, len(owners), data.Lines)
	}
	return &storage.BlameSnapshot{CommitID: commitID, Path: p, ContentHash: data.ContentHash, Truncated: data.Truncated, Owners: owners}, nil
}

type rawBlameSnapshotRow struct {
	commitID  string
	path      string
	objectKey string
	data      []byte
}

func (s *BlameStore) decodeRow(ctx context.Context, row rawBlameSnapshotRow) *storage.BlameSnapshot {
	data := row.data
	if row.objectKey != "" && s.objects != nil {
		rc, err := s.objects.Get(ctx, row.objectKey, 0, 0)
		if err != nil {
			// A snapshot that cannot be read is recomputed, not an error.
			return nil
		}
		fetched, readErr := io.ReadAll(rc)
		closeErr := rc.Close()
		if readErr != nil || closeErr != nil || len(fetched) == 0 {
			return nil
		}
		data = fetched
	}
	if len(data) == 0 {
		return nil
	}
	snapshot, err := decodeBlameSnapshot(row.commitID, row.path, data)
	if err != nil {
		// A snapshot that cannot be read is recomputed, not an error.
		return nil
	}
	return snapshot
}

func (s *BlameStore) hydrateRows(ctx context.Context, rows []rawBlameSnapshotRow) map[string]map[string]*storage.BlameSnapshot {
	out := make(map[string]map[string]*storage.BlameSnapshot, len(rows))
	if len(rows) == 0 {
		return out
	}
	if len(rows) == 1 {
		if snap := s.decodeRow(ctx, rows[0]); snap != nil {
			out[snap.CommitID] = map[string]*storage.BlameSnapshot{snap.Path: snap}
		}
		return out
	}
	var mu sync.Mutex
	var group errgroup.Group
	group.SetLimit(blameSnapshotFetchConcurrency)
	for _, row := range rows {
		row := row
		group.Go(func() error {
			snap := s.decodeRow(ctx, row)
			if snap == nil {
				return nil
			}
			mu.Lock()
			if out[snap.CommitID] == nil {
				out[snap.CommitID] = map[string]*storage.BlameSnapshot{}
			}
			out[snap.CommitID][snap.Path] = snap
			mu.Unlock()
			return nil
		})
	}
	_ = group.Wait()
	return out
}

func scanBlameSnapshotRows(rows *sql.Rows) ([]rawBlameSnapshotRow, error) {
	defer rows.Close()
	var scanned []rawBlameSnapshotRow
	for rows.Next() {
		var row rawBlameSnapshotRow
		if err := rows.Scan(&row.commitID, &row.path, &row.objectKey, &row.data); err != nil {
			return nil, err
		}
		scanned = append(scanned, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return scanned, nil
}

func (s *BlameStore) BlameSnapshots(ctx context.Context, commitIDs []string) (map[string]map[string]*storage.BlameSnapshot, error) {
	return s.BlameSnapshotsForPaths(ctx, commitIDs, nil)
}

func (s *BlameStore) BlameSnapshotsForPaths(ctx context.Context, commitIDs, paths []string) (map[string]map[string]*storage.BlameSnapshot, error) {
	out := map[string]map[string]*storage.BlameSnapshot{}
	if len(commitIDs) == 0 {
		return out, nil
	}
	inSQL, inArgs := inClauseStrings(1, commitIDs)
	query := `select commit_id, path, object_key, data from blame_snapshots where commit_id in (` + inSQL + `)`
	args := inArgs
	if len(paths) > 0 {
		pathSQL, pathArgs := inClauseStrings(len(args)+1, paths)
		query += ` and path in (` + pathSQL + `)`
		args = append(args, pathArgs...)
	}
	rows, err := s.readDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	scanned, err := scanBlameSnapshotRows(rows)
	if err != nil {
		return nil, err
	}
	return s.hydrateRows(ctx, scanned), nil
}

func (s *BlameStore) BlameSnapshot(ctx context.Context, commitID, p string) (*storage.BlameSnapshot, error) {
	if commitID == "" || p == "" {
		return nil, nil
	}
	var row rawBlameSnapshotRow
	row.commitID = commitID
	row.path = p
	err := s.readDB().QueryRowContext(ctx, `
		select object_key, data
		from blame_snapshots
		where commit_id = $1 and path = $2
	`, commitID, p).Scan(&row.objectKey, &row.data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.decodeRow(ctx, row), nil
}

func (s *BlameStore) PutBlameSnapshot(ctx context.Context, snapshot storage.BlameSnapshot) error {
	data, err := encodeBlameSnapshot(snapshot)
	if err != nil {
		return err
	}
	objectKey := ""
	storedData := data
	if s.objects != nil {
		key := storage.BlameSnapshotObjectKey(snapshot.CommitID, snapshot.Path)
		if err := s.objects.Put(ctx, key, bytes.NewReader(data)); err != nil {
			slog.Warn("blame snapshot object-store write failed; falling back to SQL",
				"commit_id", snapshot.CommitID, "path", snapshot.Path, "error", err)
		} else {
			objectKey = key
			storedData = []byte{}
		}
	}
	_, err = s.db.ExecContext(ctx, upsertDoNothingValuesSQL(
		dialectForDB(s.db),
		"blame_snapshots",
		[]string{"commit_id", "path", "object_key", "data"},
		[]string{"$1", "$2", "$3", "$4"},
		[]string{"commit_id", "path"},
	), snapshot.CommitID, snapshot.Path, objectKey, storedData)
	return err
}
