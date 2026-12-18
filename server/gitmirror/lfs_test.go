package gitmirror

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/storage/memory"
)

func makeLFSPointerBytes(data []byte) ([]byte, LFSPointer) {
	sum := sha256.Sum256(data)
	oid := hex.EncodeToString(sum[:])
	ptr := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(data))
	return []byte(ptr), LFSPointer{OID: oid, Size: int64(len(data))}
}

func TestParseLFSPointerAndConfig(t *testing.T) {
	payload := []byte("fake-onnx-model-weights-binary-\x00\x01\x02")
	rawPtr, want := makeLFSPointerBytes(payload)

	got, ok := ParseLFSPointer(rawPtr)
	if !ok || got != want {
		t.Fatalf("ParseLFSPointer valid = (%+v, %v), want (%+v, true)", got, ok, want)
	}

	// CRLF variant is also accepted.
	crlf := bytes.ReplaceAll(rawPtr, []byte("\n"), []byte("\r\n"))
	if got, ok := ParseLFSPointer(crlf); !ok || got != want {
		t.Fatalf("ParseLFSPointer CRLF = (%+v, %v), want (%+v, true)", got, ok, want)
	}

	// Invalid cases return false.
	invalids := [][]byte{
		nil,
		[]byte("package main\nfunc main() {}\n"),
		[]byte("version https://git-lfs.github.com/spec/v2\noid sha256:" + want.OID + "\nsize 5\n"),
		[]byte("version https://git-lfs.github.com/spec/v1\noid sha256:SHORT\nsize 5\n"),
		[]byte("version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.ToUpper(want.OID) + "\nsize 5\n"),
		[]byte("version https://git-lfs.github.com/spec/v1\noid sha256:" + want.OID + "\nsize -1\n"),
		[]byte("version https://git-lfs.github.com/spec/v1\noid sha256:" + want.OID + "\n"),
		bytes.Repeat([]byte("a"), MaxLFSPointerBytes+1),
	}
	for i, bad := range invalids {
		if ptr, ok := ParseLFSPointer(bad); ok {
			t.Errorf("case %d: expected invalid pointer, got %+v", i, ptr)
		}
	}

	// .lfsconfig parsing and endpoint derivation.
	cfg := []byte("# comment\n[lfs]\n\turl = https://lfs.example.com/custom/repo\n")
	if u := ParseLFSConfigURL(cfg); u != "https://lfs.example.com/custom/repo" {
		t.Fatalf("ParseLFSConfigURL = %q", u)
	}
	if ep, ok := LFSEndpointURL("https://github.com/acme/app", ""); !ok || ep != "https://github.com/acme/app.git/info/lfs/objects/batch" {
		t.Fatalf("LFSEndpointURL default = (%q, %v)", ep, ok)
	}
	if ep, ok := LFSEndpointURL("https://github.com/acme/app.git", "https://lfs.example.com/custom"); !ok || ep != "https://lfs.example.com/custom/objects/batch" {
		t.Fatalf("LFSEndpointURL override = (%q, %v)", ep, ok)
	}
}

func TestHydrateLFSBatchHTTPDedupeAndVerification(t *testing.T) {
	ctx := context.Background()
	realData := []byte("real binary asset content\x00\xff\x01\x02")
	_, ptr := makeLFSPointerBytes(realData)

	var batchCalls atomic.Int32
	var dlCalls atomic.Int32
	tamper := false

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/acme/app.git/info/lfs/objects/batch":
			batchCalls.Add(1)
			if r.Header.Get("Accept") != lfsMediaType || r.Header.Get("Content-Type") != lfsMediaType {
				http.Error(w, "bad media type", http.StatusUnsupportedMediaType)
				return
			}
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") {
				http.Error(w, "missing auth", http.StatusUnauthorized)
				return
			}
			var req lfsBatchRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			resp := lfsBatchResponse{Transfer: "basic"}
			for _, obj := range req.Objects {
				resp.Objects = append(resp.Objects, lfsBatchObjResult{
					OID:  obj.OID,
					Size: obj.Size,
					Actions: &lfsBatchActions{
						Download: &lfsBatchAction{
							Href:   srv.URL + "/dl/" + obj.OID,
							Header: map[string]string{"X-Download-Token": "signed"},
						},
					},
				})
			}
			w.Header().Set("Content-Type", lfsMediaType)
			_ = json.NewEncoder(w).Encode(resp)
		case "/dl/" + ptr.OID:
			dlCalls.Add(1)
			if r.Header.Get("X-Download-Token") != "signed" {
				http.Error(w, "missing download header", http.StatusForbidden)
				return
			}
			if tamper {
				_, _ = w.Write(bytes.Repeat([]byte("X"), len(realData)))
				return
			}
			_, _ = w.Write(realData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mem := memory.New()
	objStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := LFSHydrateConfig{
		Target: Target{
			URL:        srv.URL + "/acme/app.git",
			Username:   "x-access-token",
			Token:      "ghp_secret",
			AllowLocal: true,
		},
		Policy:  outbound.Policy{AllowPrivate: true},
		SliceID: "slc_1",
		Blobs:   mem.Blobs,
		Objects: objStore,
	}

	// First hydration downloads and verifies the binary.
	hydrated, err := HydrateLFS(ctx, cfg, []LFSPointer{ptr, ptr})
	if err != nil {
		t.Fatalf("HydrateLFS: %v", err)
	}
	if batchCalls.Load() != 1 || dlCalls.Load() != 1 {
		t.Fatalf("calls = (batch=%d, dl=%d), want (1, 1)", batchCalls.Load(), dlCalls.Load())
	}
	h := hydrated[ptr.OID]
	if h.ContentHash != ptr.ContentHash() || h.Size != ptr.Size || h.BlobID == "" {
		t.Fatalf("hydrated metadata = %+v", h)
	}
	rc, err := objStore.Get(ctx, objectstore.BlobKey(h.ContentHash), 0, 0)
	if err != nil {
		t.Fatalf("objStore.Get: %v", err)
	}
	storedBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(storedBytes, realData) {
		t.Fatalf("stored LFS bytes mismatch: %q vs %q", storedBytes, realData)
	}

	// Second call hits Gitslice's BlobStore with ZERO HTTP requests!
	hydrated2, err := HydrateLFS(ctx, cfg, []LFSPointer{ptr})
	if err != nil {
		t.Fatalf("second HydrateLFS: %v", err)
	}
	if batchCalls.Load() != 1 || dlCalls.Load() != 1 {
		t.Fatalf("expected 0 extra HTTP requests on cached LFS OID, got batch=%d dl=%d", batchCalls.Load(), dlCalls.Load())
	}
	if hydrated2[ptr.OID].BlobID != h.BlobID {
		t.Fatalf("cached BlobID = %q, want %q", hydrated2[ptr.OID].BlobID, h.BlobID)
	}

	// Oversized object rejected before any HTTP call.
	cfgSmallCap := cfg
	cfgSmallCap.MaxObjectSz = 4
	if _, err := HydrateLFS(ctx, cfgSmallCap, []LFSPointer{{OID: strings.Repeat("a", 64), Size: 100}}); err == nil {
		t.Fatal("expected error for oversized LFS object")
	}

	// Tampered download bytes rejected on SHA-256 verification.
	tamper = true
	memFresh := memory.New()
	cfgTamper := cfg
	cfgTamper.Blobs = memFresh.Blobs
	if _, err := HydrateLFS(ctx, cfgTamper, []LFSPointer{ptr}); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got %v", err)
	}
}

func TestHydrateLFSLocalBareRepo(t *testing.T) {
	ctx := context.Background()
	remote := t.TempDir()
	data := []byte("local bare repo LFS binary payload")
	_, ptr := makeLFSPointerBytes(data)

	objPath := filepath.Join(remote, "lfs", "objects", ptr.OID[:2], ptr.OID[2:4], ptr.OID)
	if err := os.MkdirAll(filepath.Dir(objPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	mem := memory.New()
	objStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hydrated, err := HydrateLFS(ctx, LFSHydrateConfig{
		Target:  Target{URL: remote, AllowLocal: true},
		Policy:  outbound.Policy{AllowPrivate: true},
		SliceID: "slc_local",
		Blobs:   mem.Blobs,
		Objects: objStore,
	}, []LFSPointer{ptr})
	if err != nil {
		t.Fatalf("local HydrateLFS: %v", err)
	}
	if hydrated[ptr.OID].ContentHash != ptr.ContentHash() {
		t.Fatalf("hydrated = %+v", hydrated)
	}
}

func TestHydrateLFSDoesNotLeakCredentialsToCrossOriginLFSConfig(t *testing.T) {
	ctx := context.Background()
	data := []byte("cross-origin public LFS payload")
	_, ptr := makeLFSPointerBytes(data)

	var seenBatchAuth string
	var seenDownloadAuth string
	var external *httptest.Server
	external = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lfs/objects/batch":
			seenBatchAuth = r.Header.Get("Authorization")
			resp := lfsBatchResponse{
				Transfer: "basic",
				Objects: []lfsBatchObjResult{{
					OID:  ptr.OID,
					Size: ptr.Size,
					Actions: &lfsBatchActions{
						Download: &lfsBatchAction{Href: external.URL + "/dl/" + ptr.OID},
					},
				}},
			}
			w.Header().Set("Content-Type", lfsMediaType)
			_ = json.NewEncoder(w).Encode(resp)
		case "/dl/" + ptr.OID:
			seenDownloadAuth = r.Header.Get("Authorization")
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	defer external.Close()

	mem := memory.New()
	objStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hydrated, err := HydrateLFS(ctx, LFSHydrateConfig{
		Target: Target{
			URL:        "https://github.com/acme/app.git",
			Username:   "x-access-token",
			Token:      "ghp_super_secret_mirror_pat",
			AllowLocal: true,
		},
		LFSConfigURL: external.URL + "/lfs",
		Policy:       outbound.Policy{AllowPrivate: true},
		SliceID:      "slc_cross",
		Blobs:        mem.Blobs,
		Objects:      objStore,
	}, []LFSPointer{ptr})
	if err != nil {
		t.Fatalf("HydrateLFS cross-origin: %v", err)
	}
	if hydrated[ptr.OID].ContentHash != ptr.ContentHash() {
		t.Fatalf("hydrated = %+v", hydrated)
	}
	if seenBatchAuth != "" {
		t.Fatalf("cross-origin .lfsconfig batch request received Authorization header %q, want empty", seenBatchAuth)
	}
	if seenDownloadAuth != "" {
		t.Fatalf("cross-origin .lfsconfig download request received Authorization header %q, want empty", seenDownloadAuth)
	}
}

func TestHydrateLFSBlocksCrossTenantBlobAdoption(t *testing.T) {
	ctx := context.Background()
	victimData := []byte("victim-private-lfs-binary-payload\x00\x01\x02")
	_, ptr := makeLFSPointerBytes(victimData)

	var victimBatchCalls atomic.Int32
	var victimSrv *httptest.Server
	victimSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/victim/repo.git/info/lfs/objects/batch":
			victimBatchCalls.Add(1)
			resp := lfsBatchResponse{
				Transfer: "basic",
				Objects: []lfsBatchObjResult{{
					OID:  ptr.OID,
					Size: ptr.Size,
					Actions: &lfsBatchActions{
						Download: &lfsBatchAction{Href: victimSrv.URL + "/dl/" + ptr.OID},
					},
				}},
			}
			w.Header().Set("Content-Type", lfsMediaType)
			_ = json.NewEncoder(w).Encode(resp)
		case "/dl/" + ptr.OID:
			_, _ = w.Write(victimData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer victimSrv.Close()

	// Attacker's LFS server does NOT have the victim's bytes (returns 404).
	var attackerBatchCalls atomic.Int32
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerBatchCalls.Add(1)
		http.NotFound(w, r)
	}))
	defer attackerSrv.Close()

	mem := memory.New()
	objStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Victim hydrates the LFS object into slc_victim.
	victimCfg := LFSHydrateConfig{
		Target:  Target{URL: victimSrv.URL + "/victim/repo.git", AllowLocal: true},
		Policy:  outbound.Policy{AllowPrivate: true},
		SliceID: "slc_victim",
		Blobs:   mem.Blobs,
		Objects: objStore,
	}
	if _, err := HydrateLFS(ctx, victimCfg, []LFSPointer{ptr}); err != nil {
		t.Fatalf("victim HydrateLFS: %v", err)
	}
	if victimBatchCalls.Load() != 1 {
		t.Fatalf("victimBatchCalls = %d, want 1", victimBatchCalls.Load())
	}

	// Attacker's follower slice (slc_attacker) presents a pointer with the victim's
	// OID (with either exact or forged size). HydrateLFS MUST NOT adopt the
	// global blob from slc_victim; it must query the attacker's LFS server and fail.
	attackerCfg := LFSHydrateConfig{
		Target:  Target{URL: attackerSrv.URL + "/attacker/repo.git", AllowLocal: true},
		Policy:  outbound.Policy{AllowPrivate: true},
		SliceID: "slc_attacker",
		Blobs:   mem.Blobs,
		Objects: objStore,
	}
	if _, err := HydrateLFS(ctx, attackerCfg, []LFSPointer{ptr}); err == nil {
		t.Fatal("attacker HydrateLFS succeeded by adopting foreign slice blob, want error")
	}
	if attackerBatchCalls.Load() == 0 {
		t.Fatal("attacker HydrateLFS skipped remote LFS server (cross-tenant fast-path hit)")
	}
	assoc, err := mem.Blobs.SliceAssociations(ctx, "slc_attacker", []string{ptr.ContentHash()})
	if err != nil {
		t.Fatal(err)
	}
	if assoc[ptr.ContentHash()] {
		t.Fatal("victim blob was associated with slc_attacker without proof of possession")
	}

	// Even on the same slice, a pointer with a mismatched size must not bypass
	// verification via the fast path.
	forgedSizePtr := LFSPointer{OID: ptr.OID, Size: 0}
	if _, err := HydrateLFS(ctx, victimCfg, []LFSPointer{forgedSizePtr}); err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("mismatched pointer size on same slice = %v, want size mismatch error", err)
	}
}
