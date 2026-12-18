package gitmirror

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/storage"
)

const (
	// MaxLFSPointerBytes bounds the maximum size of a valid Git LFS pointer file.
	MaxLFSPointerBytes = 1024

	// MaxLFSObjectBytes bounds any single LFS binary hydrated in follower mode
	// (matches the server's streaming blob upload limit of 256 MiB).
	MaxLFSObjectBytes int64 = 256 << 20

	lfsSpecVersion     = "https://git-lfs.github.com/spec/v1"
	lfsMediaType       = "application/vnd.git-lfs+json"
	lfsBatchChunkSize  = 100
	lfsBatchTimeout    = 30 * time.Second
	lfsDownloadTimeout = 5 * time.Minute
	lfsMaxRedirects    = 3
)

// LFSPointer describes a parsed Git LFS v1 pointer file.
type LFSPointer struct {
	// OID is the lowercase 64-character SHA-256 hex digest of the binary content.
	OID string
	// Size is the exact byte length of the binary content.
	Size int64
}

// ContentHash returns Gitslice's canonical content hash ("sha256:<oid>"), which
// matches Git LFS's SHA-256 OID directly.
func (p LFSPointer) ContentHash() string {
	return "sha256:" + p.OID
}

// ParseLFSPointer parses a Git LFS v1 pointer file per the Git LFS pointer
// specification. Ordinary text or binary files return (_, false).
func ParseLFSPointer(data []byte) (LFSPointer, bool) {
	if len(data) == 0 || len(data) > MaxLFSPointerBytes {
		return LFSPointer{}, false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return LFSPointer{}, false
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) < 3 {
		return LFSPointer{}, false
	}
	if strings.TrimSpace(lines[0]) != "version "+lfsSpecVersion {
		return LFSPointer{}, false
	}
	var ptr LFSPointer
	hasOID := false
	hasSize := false
	for _, line := range lines[1:] {
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, " ")
		if !ok || k == "" || v == "" {
			return LFSPointer{}, false
		}
		switch k {
		case "oid":
			hexPart, ok := strings.CutPrefix(v, "sha256:")
			if !ok || len(hexPart) != 64 || hexPart != strings.ToLower(hexPart) {
				return LFSPointer{}, false
			}
			if _, err := hex.DecodeString(hexPart); err != nil {
				return LFSPointer{}, false
			}
			ptr.OID = hexPart
			hasOID = true
		case "size":
			sz, err := strconv.ParseInt(v, 10, 64)
			if err != nil || sz < 0 {
				return LFSPointer{}, false
			}
			ptr.Size = sz
			hasSize = true
		}
	}
	if !hasOID || !hasSize {
		return LFSPointer{}, false
	}
	return ptr, true
}

// ParseLFSConfigURL extracts an optional explicit [lfs] url = ... override from
// a repository's .lfsconfig file.
func ParseLFSConfigURL(data []byte) string {
	inLFS := false
	for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			inLFS = section == "lfs"
			continue
		}
		if !inLFS {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "url") {
			val := strings.Trim(strings.TrimSpace(v), `"`)
			if val != "" {
				return val
			}
		}
	}
	return ""
}

// LFSEndpointURL derives the Git LFS Batch API endpoint URL for remoteURL
// (honoring an optional .lfsconfig url override). Returns ("", false) for
// non-HTTP(S) remotes.
func LFSEndpointURL(remoteURL, lfsConfigURL string) (string, bool) {
	base := strings.TrimSpace(lfsConfigURL)
	if base != "" {
		base = strings.TrimRight(base, "/")
		if strings.HasPrefix(base, "https://") || strings.HasPrefix(base, "http://") {
			if strings.HasSuffix(base, "/objects/batch") {
				return base, true
			}
			return base + "/objects/batch", true
		}
		return "", false
	}
	remoteURL = strings.TrimRight(strings.TrimSpace(remoteURL), "/")
	u, err := url.Parse(remoteURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", false
	}
	if !strings.HasSuffix(remoteURL, ".git") {
		remoteURL += ".git"
	}
	return remoteURL + "/info/lfs/objects/batch", true
}

// LFSBlobPutter is the minimal object-store write contract used by LFS hydration.
type LFSBlobPutter interface {
	Put(ctx context.Context, key string, r io.Reader) error
}

// HydratedLFSObject records the stored Gitslice blob metadata for an LFS OID.
type HydratedLFSObject struct {
	BlobID      string
	ContentHash string
	Size        int64
}

// LFSHydrateConfig configures resolving and storing a batch of Git LFS pointers.
type LFSHydrateConfig struct {
	Target       Target
	LFSConfigURL string
	Policy       outbound.Policy
	SliceID      string
	Blobs        storage.BlobStore
	Objects      LFSBlobPutter
	MaxObjectSz  int64
}

type lfsBatchRequest struct {
	Operation string            `json:"operation"`
	Transfers []string          `json:"transfers,omitempty"`
	Objects   []lfsBatchObjSpec `json:"objects"`
}

type lfsBatchObjSpec struct {
	OID  string `json:"oid"`
	Size int64  `json:"size"`
}

type lfsBatchResponse struct {
	Transfer string              `json:"transfer"`
	Objects  []lfsBatchObjResult `json:"objects"`
}

type lfsBatchObjResult struct {
	OID     string            `json:"oid"`
	Size    int64             `json:"size"`
	Actions *lfsBatchActions  `json:"actions,omitempty"`
	Error   *lfsBatchObjError `json:"error,omitempty"`
}

type lfsBatchActions struct {
	Download *lfsBatchAction `json:"download,omitempty"`
}

type lfsBatchAction struct {
	Href   string            `json:"href"`
	Header map[string]string `json:"header,omitempty"`
}

type lfsBatchObjError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// HydrateLFS resolves every pointer in pointers into Gitslice's object and blob
// stores, skipping any OID already stored (since Git LFS SHA-256 OIDs match
// Gitslice's RawContentHash). Returns a map keyed by lowercase OID.
func HydrateLFS(ctx context.Context, cfg LFSHydrateConfig, pointers []LFSPointer) (map[string]HydratedLFSObject, error) {
	if len(pointers) == 0 {
		return nil, nil
	}
	if cfg.Blobs == nil || cfg.Objects == nil {
		return nil, errors.New("LFS hydration requires blob store and object store")
	}
	maxBytes := cfg.MaxObjectSz
	if maxBytes <= 0 {
		maxBytes = MaxLFSObjectBytes
	}

	// Deduplicate by OID and check size limits up front.
	unique := make([]LFSPointer, 0, len(pointers))
	seen := make(map[string]struct{}, len(pointers))
	hashes := make([]string, 0, len(pointers))
	for _, ptr := range pointers {
		if ptr.OID == "" {
			continue
		}
		if ptr.Size > maxBytes {
			return nil, fmt.Errorf("LFS object %s is %d bytes, exceeds %d byte follower limit", ptr.OID, ptr.Size, maxBytes)
		}
		if _, dup := seen[ptr.OID]; dup {
			continue
		}
		seen[ptr.OID] = struct{}{}
		unique = append(unique, ptr)
		hashes = append(hashes, ptr.ContentHash())
	}
	if len(unique) == 0 {
		return nil, nil
	}

	out := make(map[string]HydratedLFSObject, len(unique))

	// Fast path: reuse only LFS binaries already associated with this exact
	// slice (and matching the pointer's declared size). Never adopt unassociated
	// global blobs by hash alone, or an untrusted LFS pointer could exfiltrate
	// another tenant's private blob without proving possession of its bytes.
	if cfg.SliceID != "" {
		associated, err := cfg.Blobs.SliceAssociations(ctx, cfg.SliceID, hashes)
		if err != nil {
			return nil, fmt.Errorf("check existing LFS slice associations: %w", err)
		}
		ptrByHash := make(map[string]LFSPointer, len(unique))
		associatedHashes := make([]string, 0, len(associated))
		for _, ptr := range unique {
			h := ptr.ContentHash()
			ptrByHash[h] = ptr
			if associated[h] {
				associatedHashes = append(associatedHashes, h)
			}
		}
		if len(associatedHashes) > 0 {
			existing, err := cfg.Blobs.GetByContentHash(ctx, associatedHashes)
			if err != nil {
				return nil, fmt.Errorf("check existing LFS blobs: %w", err)
			}
			for _, rec := range existing {
				if rec == nil || rec.GetContentHash() == "" {
					continue
				}
				ptr, ok := ptrByHash[rec.GetContentHash()]
				if !ok || rec.GetSize() != ptr.Size {
					continue
				}
				out[ptr.OID] = HydratedLFSObject{
					BlobID:      rec.GetId(),
					ContentHash: rec.GetContentHash(),
					Size:        rec.GetSize(),
				}
			}
		}
	}

	var missing []LFSPointer
	for _, ptr := range unique {
		if _, ok := out[ptr.OID]; !ok {
			missing = append(missing, ptr)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}

	// Support local bare repositories with an on-disk lfs/objects directory when AllowLocal is enabled.
	if cfg.Target.AllowLocal && filepath.IsAbs(cfg.Target.URL) {
		for _, ptr := range missing {
			hydrated, err := hydrateLocalLFSObject(ctx, cfg, ptr)
			if err != nil {
				return nil, err
			}
			out[ptr.OID] = hydrated
		}
		return out, nil
	}

	endpoint, ok := LFSEndpointURL(cfg.Target.URL, cfg.LFSConfigURL)
	if !ok {
		return nil, fmt.Errorf("cannot determine Git LFS endpoint for remote %q", cfg.Target.URL)
	}
	policy := cfg.Policy
	if cfg.Target.AllowLocal {
		policy.AllowPrivate = true
	}
	validatedEndpoint, err := policy.ValidateURL(endpoint)
	if err != nil {
		return nil, fmt.Errorf("LFS endpoint %s: %w", endpoint, err)
	}

	batchClient := policy.NewClient()
	batchClient.Timeout = lfsBatchTimeout
	downloadClient := newLFSDownloadClient(policy)

	// Process in batches of up to lfsBatchChunkSize objects.
	for start := 0; start < len(missing); start += lfsBatchChunkSize {
		end := start + lfsBatchChunkSize
		if end > len(missing) {
			end = len(missing)
		}
		chunk := missing[start:end]
		if err := hydrateLFSBatchChunk(ctx, cfg, policy, batchClient, downloadClient, validatedEndpoint, chunk, maxBytes, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func newLFSDownloadClient(policy outbound.Policy) *http.Client {
	base := policy.NewClient()
	base.Timeout = lfsDownloadTimeout
	base.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= lfsMaxRedirects {
			return errors.New("too many redirects downloading LFS object")
		}
		if _, err := policy.ValidateURL(req.URL.String()); err != nil {
			return fmt.Errorf("LFS download redirect blocked: %w", err)
		}
		// Never carry credentials across host redirects.
		if len(via) > 0 && !strings.EqualFold(via[len(via)-1].URL.Host, req.URL.Host) {
			req.Header.Del("Authorization")
		}
		return nil
	}
	return base
}

func hydrateLFSBatchChunk(
	ctx context.Context,
	cfg LFSHydrateConfig,
	policy outbound.Policy,
	batchClient, downloadClient *http.Client,
	endpoint string,
	chunk []LFSPointer,
	maxBytes int64,
	out map[string]HydratedLFSObject,
) error {
	reqBody := lfsBatchRequest{
		Operation: "download",
		Transfers: []string{"basic"},
		Objects:   make([]lfsBatchObjSpec, len(chunk)),
	}
	wantByOID := make(map[string]LFSPointer, len(chunk))
	for i, ptr := range chunk {
		reqBody.Objects[i] = lfsBatchObjSpec{OID: ptr.OID, Size: ptr.Size}
		wantByOID[ptr.OID] = ptr
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", lfsMediaType)
	req.Header.Set("Content-Type", lfsMediaType)
	// Never send the mirror's token to a cross-origin LFS server configured
	// via repository-controlled .lfsconfig.
	if cfg.Target.Token != "" && sameCredentialOrigin(cfg.Target.URL, endpoint, policy.AllowPrivate) {
		user := cfg.Target.Username
		if user == "" {
			user = "x-access-token"
		}
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+cfg.Target.Token)))
	}

	resp, err := batchClient.Do(req)
	if err != nil {
		return fmt.Errorf("Git LFS batch request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("Git LFS batch returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	var batchResp lfsBatchResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&batchResp); err != nil {
		return fmt.Errorf("decode Git LFS batch response: %w", err)
	}

	for _, obj := range batchResp.Objects {
		ptr, wanted := wantByOID[obj.OID]
		if !wanted {
			continue
		}
		if obj.Error != nil {
			return fmt.Errorf("Git LFS object %s error (%d): %s", obj.OID, obj.Error.Code, obj.Error.Message)
		}
		if obj.Actions == nil || obj.Actions.Download == nil || strings.TrimSpace(obj.Actions.Download.Href) == "" {
			return fmt.Errorf("Git LFS object %s missing download action", obj.OID)
		}
		dlURL, err := policy.ValidateURL(obj.Actions.Download.Href)
		if err != nil {
			return fmt.Errorf("Git LFS download URL for %s blocked: %w", obj.OID, err)
		}
		hydrated, err := downloadAndStoreLFSObject(ctx, cfg, downloadClient, dlURL, obj.Actions.Download.Header, ptr, maxBytes)
		if err != nil {
			return err
		}
		out[ptr.OID] = hydrated
	}
	for _, ptr := range chunk {
		if _, ok := out[ptr.OID]; !ok {
			return fmt.Errorf("Git LFS batch response omitted object %s", ptr.OID)
		}
	}
	return nil
}

func downloadAndStoreLFSObject(
	ctx context.Context,
	cfg LFSHydrateConfig,
	client *http.Client,
	href string,
	headers map[string]string,
	ptr LFSPointer,
	maxBytes int64,
) (HydratedLFSObject, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, href, nil)
	if err != nil {
		return HydratedLFSObject{}, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return HydratedLFSObject{}, fmt.Errorf("download LFS object %s: %w", ptr.OID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return HydratedLFSObject{}, fmt.Errorf("download LFS object %s returned HTTP %d: %s", ptr.OID, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return streamVerifyAndStoreLFS(ctx, cfg, resp.Body, ptr, maxBytes)
}

func hydrateLocalLFSObject(ctx context.Context, cfg LFSHydrateConfig, ptr LFSPointer) (HydratedLFSObject, error) {
	objPath := filepath.Join(cfg.Target.URL, "lfs", "objects", ptr.OID[:2], ptr.OID[2:4], ptr.OID)
	f, err := os.Open(objPath)
	if err != nil {
		return HydratedLFSObject{}, fmt.Errorf("open local LFS object %s: %w", ptr.OID, err)
	}
	defer f.Close()
	maxBytes := cfg.MaxObjectSz
	if maxBytes <= 0 {
		maxBytes = MaxLFSObjectBytes
	}
	return streamVerifyAndStoreLFS(ctx, cfg, f, ptr, maxBytes)
}

func streamVerifyAndStoreLFS(
	ctx context.Context,
	cfg LFSHydrateConfig,
	r io.Reader,
	ptr LFSPointer,
	maxBytes int64,
) (HydratedLFSObject, error) {
	tmp, err := os.CreateTemp("", "gitslice-lfs-*")
	if err != nil {
		return HydratedLFSObject{}, err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	hasher := objectid.NewBlobHasher()
	limit := ptr.Size
	if limit > maxBytes {
		limit = maxBytes
	}
	written, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(r, limit+1))
	if err != nil {
		return HydratedLFSObject{}, fmt.Errorf("read LFS object %s: %w", ptr.OID, err)
	}
	if written > maxBytes {
		return HydratedLFSObject{}, fmt.Errorf("LFS object %s exceeds %d byte limit", ptr.OID, maxBytes)
	}
	if written != ptr.Size {
		return HydratedLFSObject{}, fmt.Errorf("LFS object %s size mismatch: got %d bytes, pointer declared %d", ptr.OID, written, ptr.Size)
	}
	if hasher.RawContentHash() != ptr.ContentHash() {
		return HydratedLFSObject{}, fmt.Errorf("LFS object %s SHA-256 mismatch: got %s", ptr.OID, hasher.RawContentHash())
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return HydratedLFSObject{}, err
	}

	contentHash := hasher.RawContentHash()
	blobID := hasher.BlobID()
	key := objectstore.BlobKey(contentHash)
	if err := cfg.Objects.Put(ctx, key, tmp); err != nil {
		return HydratedLFSObject{}, fmt.Errorf("store LFS object %s: %w", ptr.OID, err)
	}
	if err := cfg.Blobs.Upsert(ctx, blobID, contentHash, written, key); err != nil {
		return HydratedLFSObject{}, fmt.Errorf("record LFS blob %s: %w", ptr.OID, err)
	}
	if cfg.SliceID != "" {
		if err := cfg.Blobs.AssociateSlices(ctx, cfg.SliceID, []string{contentHash}); err != nil {
			return HydratedLFSObject{}, fmt.Errorf("associate LFS blob %s: %w", ptr.OID, err)
		}
	}
	return HydratedLFSObject{
		BlobID:      blobID,
		ContentHash: contentHash,
		Size:        written,
	}, nil
}
