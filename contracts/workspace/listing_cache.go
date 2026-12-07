package workspace

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// CacheRoot provides the root directory of a client object cache.
type CacheRoot interface {
	Root() string
}

// cacheRootDir returns cache's root directory, treating both untyped nil and
// typed-nil pointer implementations of CacheRoot as disabled.
func cacheRootDir(cache CacheRoot) string {
	if cache == nil {
		return ""
	}
	v := reflect.ValueOf(cache)
	if v.Kind() == reflect.Ptr && v.IsNil() {
		return ""
	}
	return cache.Root()
}

// The listing cache keeps the listing a lazy workspace was made from, per
// slice definition and commit, under the client cache. Each slice keeps its
// newest listingsKeptPerSlice entries.
const (
	listingsKeptPerSlice  = 16
	listingCacheExt       = ".pb"
	legacyListingCacheExt = ".json"
)

var listingCacheUnmarshalHook atomic.Pointer[func()]

// SetListingCacheUnmarshalHookForTest registers a callback invoked each time a
// cached listing is decoded from bytes, and returns a function to restore the
// previous hook. Intended for unit tests.
func SetListingCacheUnmarshalHookForTest(fn func()) func() {
	var next *func()
	if fn != nil {
		next = &fn
	}
	prev := listingCacheUnmarshalHook.Swap(next)
	return func() { listingCacheUnmarshalHook.Store(prev) }
}

func listingCacheKeyPath(cache CacheRoot, slice *corev1.Slice, commitID string) (string, bool) {
	root := cacheRootDir(cache)
	if root == "" || slice == nil || slice.GetId() == "" || commitID == "" {
		return "", false
	}
	key := slice.GetDefinitionHash() + "@" + strings.TrimPrefix(commitID, "sha256:")
	for _, part := range []string{slice.GetId(), key} {
		if strings.ContainsAny(part, `/\`) || strings.Contains(part, "..") {
			return "", false
		}
	}
	return filepath.Join(root, "listings", slice.GetId(), key), true
}

func listingCachePath(cache CacheRoot, slice *corev1.Slice, commitID string) (string, bool) {
	base, ok := listingCacheKeyPath(cache, slice, commitID)
	if !ok {
		return "", false
	}
	return base + listingCacheExt, true
}

func isListingCacheFile(name string) bool {
	return strings.HasSuffix(name, listingCacheExt) || strings.HasSuffix(name, legacyListingCacheExt)
}

func stripListingCacheExt(name string) (string, bool) {
	if strings.HasSuffix(name, listingCacheExt) {
		return strings.TrimSuffix(name, listingCacheExt), true
	}
	if strings.HasSuffix(name, legacyListingCacheExt) {
		return strings.TrimSuffix(name, legacyListingCacheExt), true
	}
	return "", false
}

func unmarshalCachedListing(data []byte) ([]*corev1.TreeEntry, bool) {
	if h := listingCacheUnmarshalHook.Load(); h != nil && *h != nil {
		(*h)()
	}
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	var listing corev1.CheckoutEntries
	if len(trimmed) > 0 && trimmed[0] == '{' {
		if protojson.Unmarshal(data, &listing) == nil {
			return listing.GetEntries(), true
		}
		listing.Reset()
		if proto.Unmarshal(data, &listing) == nil {
			return listing.GetEntries(), true
		}
		return nil, false
	}
	if proto.Unmarshal(data, &listing) == nil {
		return listing.GetEntries(), true
	}
	listing.Reset()
	if protojson.Unmarshal(data, &listing) == nil {
		return listing.GetEntries(), true
	}
	return nil, false
}

func ReadCachedListing(cache CacheRoot, slice *corev1.Slice, commitID string) ([]*corev1.TreeEntry, bool) {
	if os.Getenv("GS_LISTING_CACHE") == "off" {
		return nil, false
	}
	base, ok := listingCacheKeyPath(cache, slice, commitID)
	if !ok {
		return nil, false
	}
	for _, path := range []string{base + listingCacheExt, base + legacyListingCacheExt} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		entries, ok := unmarshalCachedListing(data)
		if !ok {
			continue
		}
		now := time.Now()
		_ = os.Chtimes(path, now, now)
		return entries, true
	}
	return nil, false
}

// WriteCachedListing keeps a listing; failing to keep it is not an error.
func WriteCachedListing(cache CacheRoot, slice *corev1.Slice, commitID string, entries []*corev1.TreeEntry) {
	if os.Getenv("GS_LISTING_CACHE") == "off" {
		return
	}
	base, ok := listingCacheKeyPath(cache, slice, commitID)
	if !ok {
		return
	}
	path := base + listingCacheExt
	data, err := proto.Marshal(&corev1.CheckoutEntries{Entries: entries})
	if err != nil {
		return
	}
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "listing-*")
	if err != nil {
		return
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return
	}
	if tmp.Close() != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
		return
	}
	_ = os.Remove(base + legacyListingCacheExt)
	pruneListingCache(dir)
}

func pruneListingCache(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= listingsKeptPerSlice {
		return
	}
	type aged struct {
		name string
		mod  int64
	}
	files := make([]aged, 0, len(entries))
	for _, e := range entries {
		if info, err := e.Info(); err == nil && isListingCacheFile(e.Name()) {
			files = append(files, aged{e.Name(), info.ModTime().UnixNano()})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod > files[j].mod })
	for _, f := range files[min(len(files), listingsKeptPerSlice):] {
		_ = os.Remove(filepath.Join(dir, f.name))
	}
}

// ListingBase is a cached listing a Checkout can ask for changes since.
type ListingBase struct {
	SliceID        string
	CommitID       string
	DefinitionHash string
	Entries        []*corev1.TreeEntry

	path   string
	loaded bool
}

// Matches reports whether b is the cached listing for slice at commitID.
func (b *ListingBase) Matches(slice *corev1.Slice, commitID string) bool {
	if b == nil || slice == nil || slice.GetId() == "" || commitID == "" {
		return false
	}
	return b.SliceID == slice.GetId() &&
		b.DefinitionHash == slice.GetDefinitionHash() &&
		strings.TrimPrefix(b.CommitID, "sha256:") == strings.TrimPrefix(commitID, "sha256:")
}

// LoadEntries reads and decodes the cached listing file on first call,
// returning the decoded entries on subsequent calls without re-reading disk.
func (b *ListingBase) LoadEntries() ([]*corev1.TreeEntry, bool) {
	if b == nil {
		return nil, false
	}
	if b.loaded {
		return b.Entries, true
	}
	if b.path == "" {
		return nil, false
	}
	data, err := os.ReadFile(b.path)
	if err != nil {
		return nil, false
	}
	entries, ok := unmarshalCachedListing(data)
	if !ok {
		return nil, false
	}
	b.Entries = entries
	b.loaded = true
	return entries, true
}

// Touch refreshes the cached listing file's modification time for LRU pruning.
func (b *ListingBase) Touch() {
	if b == nil || b.path == "" {
		return
	}
	now := time.Now()
	_ = os.Chtimes(b.path, now, now)
}

// Remove deletes the underlying cached listing file (for example, if corrupt).
func (b *ListingBase) Remove() {
	if b == nil || b.path == "" {
		return
	}
	_ = os.Remove(b.path)
}

func listingRefPath(cache CacheRoot, ref *corev1.SliceRef) (string, bool) {
	root := cacheRootDir(cache)
	if root == "" || ref == nil || ref.GetAccount() == "" || ref.GetSlice() == "" {
		return "", false
	}
	name := ref.GetAccount() + "@" + ref.GetSlice()
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", false
	}
	return filepath.Join(root, "listings", "refs", name), true
}

// RememberListingRef records the slice id ref resolved to.
func RememberListingRef(cache CacheRoot, ref *corev1.SliceRef, slice *corev1.Slice) {
	path, ok := listingRefPath(cache, ref)
	if !ok || slice.GetId() == "" || os.Getenv("GS_LISTING_CACHE") == "off" {
		return
	}
	if current, err := os.ReadFile(path); err == nil && string(current) == slice.GetId() {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "ref-*")
	if err != nil {
		return
	}
	_, werr := tmp.WriteString(slice.GetId())
	if tmp.Close() != nil || werr != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
	}
}

// NewestCachedListingMeta returns metadata for the most recently used cached
// listing for ref without reading or unmarshaling its entries from disk. Call
// LoadEntries on the returned ListingBase when its entries are needed.
func NewestCachedListingMeta(cache CacheRoot, ref *corev1.SliceRef) (*ListingBase, bool) {
	if os.Getenv("GS_LISTING_CACHE") == "off" {
		return nil, false
	}
	refPath, ok := listingRefPath(cache, ref)
	if !ok {
		return nil, false
	}
	sliceIDBytes, err := os.ReadFile(refPath)
	sliceID := string(sliceIDBytes)
	if err != nil || len(sliceID) == 0 || strings.ContainsAny(sliceID, `/\`) || strings.Contains(sliceID, "..") {
		return nil, false
	}
	dir := filepath.Join(cacheRootDir(cache), "listings", sliceID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	var newest string
	var newestMod time.Time
	for _, e := range entries {
		if !isListingCacheFile(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		mod := info.ModTime()
		if newest == "" || mod.After(newestMod) || (mod.Equal(newestMod) && strings.HasSuffix(e.Name(), listingCacheExt) && !strings.HasSuffix(newest, listingCacheExt)) {
			newest, newestMod = e.Name(), mod
		}
	}
	key, ok := stripListingCacheExt(newest)
	if !ok {
		return nil, false
	}
	at := strings.LastIndex(key, "@")
	if at <= 0 || at == len(key)-1 {
		return nil, false
	}
	commitID := key[at+1:]
	if !strings.Contains(commitID, ":") {
		commitID = "sha256:" + commitID
	}
	return &ListingBase{
		SliceID:        sliceID,
		CommitID:       commitID,
		DefinitionHash: key[:at],
		path:           filepath.Join(dir, newest),
	}, true
}

// NewestCachedListing returns the most recently used listing the cache has
// for the slice ref names.
func NewestCachedListing(cache CacheRoot, ref *corev1.SliceRef) (*ListingBase, bool) {
	base, ok := NewestCachedListingMeta(cache, ref)
	if !ok {
		return nil, false
	}
	if _, ok := base.LoadEntries(); !ok {
		return nil, false
	}
	return base, true
}

// ApplyListingDelta applies a Checkout delta to the listing it was made
// against: removed paths go with everything under them, then the changed
// entries are added or replace what was there. The result is in path order.
func ApplyListingDelta(base []*corev1.TreeEntry, removed []string, changed []*corev1.TreeEntry) []*corev1.TreeEntry {
	gone := make(map[string]bool, len(removed))
	for _, p := range removed {
		gone[p] = true
	}
	byPath := make(map[string]*corev1.TreeEntry, len(base)+len(changed))
	for _, entry := range base {
		if len(gone) > 0 && removedByDelta(entry.GetPath(), gone) {
			continue
		}
		byPath[entry.GetPath()] = entry
	}
	for _, entry := range changed {
		byPath[entry.GetPath()] = entry
	}
	out := make([]*corev1.TreeEntry, 0, len(byPath))
	for _, entry := range byPath {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetPath() < out[j].GetPath() })
	return out
}

func removedByDelta(p string, gone map[string]bool) bool {
	for {
		if gone[p] {
			return true
		}
		i := strings.LastIndex(p, "/")
		if i <= 0 {
			return false
		}
		p = p[:i]
	}
}
