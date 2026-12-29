package storage

import (
	"errors"
	"os"
	"path"
	"strings"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
)

type objectGCMarkState struct {
	visitedCommits    map[string]struct{}
	queuedRootTrees   map[string]struct{}
	visitedTrees      map[string]struct{}
	liveTreeIDs       map[string]struct{}
	liveTreeKeys      map[string]struct{}
	liveBlobIDs       map[string]struct{}
	liveContentHashes map[string]struct{}
	liveObjectKeys    map[string]struct{}
	liveChunkKeys     map[string]struct{}
	leafChunkBlobKeys map[string]struct{}
	liveBlobDBSizes   map[string]int64
}

func newObjectGCMarkState() *objectGCMarkState {
	m := &objectGCMarkState{
		visitedCommits:    map[string]struct{}{},
		queuedRootTrees:   map[string]struct{}{},
		visitedTrees:      map[string]struct{}{},
		liveTreeIDs:       map[string]struct{}{},
		liveTreeKeys:      map[string]struct{}{},
		liveBlobIDs:       map[string]struct{}{},
		liveContentHashes: map[string]struct{}{},
		liveObjectKeys:    map[string]struct{}{},
		liveChunkKeys:     map[string]struct{}{},
		leafChunkBlobKeys: map[string]struct{}{},
		liveBlobDBSizes:   map[string]int64{},
	}
	// Always retain the canonical empty root tree object written by EnsureEmptyRoot.
	if emptyKey := treestore.Key(treestore.EmptyRootID()); emptyKey != "" {
		m.liveTreeKeys[emptyKey] = struct{}{}
		m.liveObjectKeys[emptyKey] = struct{}{}
	}
	return m
}

func (m *objectGCMarkState) markTreeID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	m.liveTreeIDs[id] = struct{}{}
	if strings.HasPrefix(id, "trees/") {
		m.liveTreeKeys[id] = struct{}{}
		m.liveObjectKeys[id] = struct{}{}
		return
	}
	if key := treestore.Key(id); key != "" {
		m.liveTreeKeys[key] = struct{}{}
		m.liveObjectKeys[key] = struct{}{}
	}
}

func (m *objectGCMarkState) isTreeKeyLive(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	if _, ok := m.liveTreeKeys[key]; ok {
		return true
	}
	if _, ok := m.liveObjectKeys[key]; ok {
		return true
	}
	if strings.HasPrefix(key, "trees/") {
		suffix := strings.TrimPrefix(key, "trees/")
		if _, ok := m.liveTreeIDs[suffix]; ok {
			return true
		}
	}
	return false
}

func (m *objectGCMarkState) markChunkHash(hash string) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return
	}
	if key := objectstore.ChunkKey(hash); key != "" {
		m.liveChunkKeys[key] = struct{}{}
	}
}

func (m *objectGCMarkState) isChunkKeyLive(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	if _, ok := m.liveChunkKeys[key]; ok {
		return true
	}
	if _, ok := m.liveObjectKeys[key]; ok {
		return true
	}
	return false
}

func (m *objectGCMarkState) recordLiveBlobDBSize(key string, size int64) {
	key = strings.TrimSpace(key)
	if key == "" || size < 0 {
		return
	}
	if prev, ok := m.liveBlobDBSizes[key]; !ok || size > prev {
		m.liveBlobDBSizes[key] = size
	}
}

func (m *objectGCMarkState) markBlobID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	m.liveBlobIDs[id] = struct{}{}
}

func (m *objectGCMarkState) markContentHash(hash string) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return
	}
	m.liveContentHashes[hash] = struct{}{}
	if key := objectstore.BlobKey(hash); key != "" {
		m.liveObjectKeys[key] = struct{}{}
	}
}

func (m *objectGCMarkState) markObjectKey(key string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	m.liveObjectKeys[key] = struct{}{}
	if strings.HasPrefix(key, "trees/") {
		m.liveTreeKeys[key] = struct{}{}
	}
	if strings.HasPrefix(key, "blobs/") {
		suffix := strings.TrimPrefix(key, "blobs/")
		if suffix != "" {
			m.liveContentHashes[suffix] = struct{}{}
			if !strings.HasPrefix(suffix, "sha256:") && !strings.HasPrefix(suffix, "cdc:") {
				m.liveContentHashes["sha256:"+suffix] = struct{}{}
			}
		}
	}
}

func (m *objectGCMarkState) isCandidateLive(c ObjectGCCandidate) bool {
	if id := strings.TrimSpace(c.BlobID); id != "" {
		if _, ok := m.liveBlobIDs[id]; ok {
			return true
		}
	}
	if h := strings.TrimSpace(c.ContentHash); h != "" {
		if _, ok := m.liveContentHashes[h]; ok {
			return true
		}
		if key := objectstore.BlobKey(h); key != "" {
			if _, ok := m.liveObjectKeys[key]; ok {
				return true
			}
		}
	}
	if loc := strings.TrimSpace(c.StorageLocation); loc != "" {
		if m.isObjectKeyLive(loc) {
			return true
		}
	}
	return false
}

func (m *objectGCMarkState) isObjectKeyLive(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	if _, ok := m.liveObjectKeys[key]; ok {
		return true
	}
	if strings.HasPrefix(key, "blobs/") {
		suffix := strings.TrimPrefix(key, "blobs/")
		if _, ok := m.liveContentHashes[suffix]; ok {
			return true
		}
		if _, ok := m.liveContentHashes["sha256:"+suffix]; ok {
			return true
		}
		if _, ok := m.liveBlobIDs[suffix]; ok {
			return true
		}
		if _, ok := m.liveBlobIDs["sha256:"+suffix]; ok {
			return true
		}
	}
	return false
}

func (m *objectGCMarkState) closeOverCandidates(candidates []ObjectGCCandidate) {
	for m.closeOverCandidatesPass(candidates) {
	}
}

func (m *objectGCMarkState) closeOverCandidatesPass(candidates []ObjectGCCandidate) bool {
	changed := false
	for _, c := range candidates {
		if !m.isCandidateLive(c) {
			continue
		}
		if id := strings.TrimSpace(c.BlobID); id != "" {
			if _, ok := m.liveBlobIDs[id]; !ok {
				m.liveBlobIDs[id] = struct{}{}
				changed = true
			}
		}
		if h := strings.TrimSpace(c.ContentHash); h != "" {
			if _, ok := m.liveContentHashes[h]; !ok {
				m.liveContentHashes[h] = struct{}{}
				changed = true
			}
			if key := objectstore.BlobKey(h); key != "" {
				if _, ok := m.liveObjectKeys[key]; !ok {
					m.liveObjectKeys[key] = struct{}{}
					changed = true
				}
			}
		}
		if loc := strings.TrimSpace(c.StorageLocation); loc != "" {
			if _, ok := m.liveObjectKeys[loc]; !ok {
				m.liveObjectKeys[loc] = struct{}{}
				changed = true
			}
		}
	}
	return changed
}

func isDirectObjectKeyPrefix(s string) bool {
	return strings.HasPrefix(s, "blobs/") ||
		strings.HasPrefix(s, "trees/") ||
		strings.HasPrefix(s, "chunks/") ||
		strings.HasPrefix(s, "cache/")
}

// isSafeObjectKey rejects empty, absolute, backslash, control-character, or
// path-traversal object keys before passing them to objectstore.Store.Delete.
func isSafeObjectKey(key string) bool {
	if key == "" || strings.HasPrefix(key, "/") || strings.ContainsAny(key, "\\\x00") {
		return false
	}
	for _, r := range key {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	cleaned := path.Clean(key)
	if cleaned != key || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") || strings.HasSuffix(cleaned, "/..") {
		return false
	}
	return true
}

// isSafeSweepableLooseBlobKey permits only canonical loose whole-blob keys
// under "blobs/" and excludes FastCDC chunk storage under "blobs/chunks/".
func isSafeSweepableLooseBlobKey(key string) bool {
	if !isSafeObjectKey(key) {
		return false
	}
	if !strings.HasPrefix(key, "blobs/") || len(key) <= len("blobs/") {
		return false
	}
	if strings.HasPrefix(key, "blobs/chunks/") {
		return false
	}
	return true
}

// isSafeSweepableChunkKey permits only canonical FastCDC chunk keys under
// "blobs/chunks/".
func isSafeSweepableChunkKey(key string) bool {
	if !isSafeObjectKey(key) {
		return false
	}
	return strings.HasPrefix(key, "blobs/chunks/") && len(key) > len("blobs/chunks/")
}

// isSafeSweepableTreeKey permits only safe object keys under "trees/".
func isSafeSweepableTreeKey(key string) bool {
	if !isSafeObjectKey(key) {
		return false
	}
	return strings.HasPrefix(key, "trees/") && len(key) > len("trees/")
}

// isSafeSweepableTreePackKey permits only safe ".pack" object keys under
// "packs/trees/".
func isSafeSweepableTreePackKey(key string) bool {
	if !isSafeObjectKey(key) {
		return false
	}
	return strings.HasPrefix(key, "packs/trees/") &&
		strings.HasSuffix(key, ".pack") &&
		len(key) > len("packs/trees/")+len(".pack")
}

func isObjectDeleteNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, os.ErrNotExist)
}
