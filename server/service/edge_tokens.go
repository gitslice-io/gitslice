package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// EdgeReadTokenPrefix identifies v1 HMAC-SHA256 edge read capability tokens.
	EdgeReadTokenPrefix = "gse1"

	// DefaultEdgeReadTokenTTL is the default validity window for minted read tokens.
	DefaultEdgeReadTokenTTL = 10 * time.Minute
	// MinEdgeReadTokenTTL is the minimum TTL clamped for HTTP token mint requests.
	MinEdgeReadTokenTTL = 30 * time.Second
	// MaxEdgeReadTokenTTL is the hard ceiling on edge read token lifetime.
	MaxEdgeReadTokenTTL = 15 * time.Minute

	// MaxEdgeAllowedObjects caps the explicit object allowlist embedded in a token.
	MaxEdgeAllowedObjects = 256

	maxEdgeTokenPayloadBytes = 32 << 10
	maxEdgeTokenClockSkewSec = 60
	maxSnapshotCacheEntries  = 256
	maxSliceSnapshotCache    = maxSnapshotCacheEntries
	snapshotWalkTimeout      = 30 * time.Second
	edgeTokenKeyDomain       = "gitslice edge read tokens v1"
)

var (
	// ErrEdgeTokenKeyMissing indicates the server has no signing key configured.
	ErrEdgeTokenKeyMissing = errors.New("edge read token signing key is not configured")
	// ErrEdgeTokenInvalid indicates a malformed, tampered, or semantically invalid token.
	ErrEdgeTokenInvalid = errors.New("edge read token is invalid")
	// ErrEdgeTokenExpired indicates a syntactically valid token past its expiry.
	ErrEdgeTokenExpired = errors.New("edge read token has expired")
	// ErrEdgeTokenScopeDenied indicates a valid token does not authorize the requested object or kind.
	ErrEdgeTokenScopeDenied = errors.New("edge read token scope does not allow this request")
)

// EdgeObjectKind restricts which object endpoints a read capability token may access.
type EdgeObjectKind string

const (
	EdgeObjectKindAll   EdgeObjectKind = "all"
	EdgeObjectKindBlobs EdgeObjectKind = "blobs"
	EdgeObjectKindTrees EdgeObjectKind = "trees"
)

// EdgeReadClaims holds the signed capability claims embedded in an edge read token.
type EdgeReadClaims struct {
	Version        int            `json:"v"`
	SubjectID      string         `json:"sub,omitempty"`
	Account        string         `json:"acct"`
	Slice          string         `json:"slc,omitempty"`
	SliceID        string         `json:"sid"`
	CommitID       string         `json:"cid,omitempty"`
	RootTreeID     string         `json:"rtid,omitempty"`
	Kind           EdgeObjectKind `json:"kind"`
	AllowedObjects []string       `json:"objs,omitempty"`
	IssuedAt       int64          `json:"iat"`
	ExpiresAt      int64          `json:"exp"`
}

// AllowsKind reports whether the token permits reading objects of kind.
func (c EdgeReadClaims) AllowsKind(kind EdgeObjectKind) bool {
	if c.Kind == EdgeObjectKindAll {
		return kind == EdgeObjectKindBlobs || kind == EdgeObjectKindTrees || kind == EdgeObjectKindAll
	}
	return c.Kind == kind
}

// AllowsObjectID reports whether id is permitted by the token's optional object allowlist.
func (c EdgeReadClaims) AllowsObjectID(id string) bool {
	if len(c.AllowedObjects) == 0 {
		return true
	}
	_, ok := slices.BinarySearch(c.AllowedObjects, id)
	return ok
}

// DeriveEdgeTokenKey derives a dedicated 32-byte HMAC-SHA256 key from the
// server's GITSLICE_SECRETS_KEY. Returns nil when secretsKey is empty so callers
// fail closed.
func DeriveEdgeTokenKey(secretsKey string) []byte {
	secret := strings.TrimSpace(secretsKey)
	if secret == "" {
		return nil
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(edgeTokenKeyDomain))
	return mac.Sum(nil)
}

// ValidateEdgeObjectID enforces canonical "sha256:<64-lowercase-hex>" formatting.
func ValidateEdgeObjectID(id string) error {
	if len(id) != 71 || !strings.HasPrefix(id, "sha256:") {
		return fmt.Errorf("object id must have format sha256:<64-hex>")
	}
	for i := 7; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("object id must contain lowercase hex digits")
		}
	}
	return nil
}

// ValidateEdgeObjectKind validates and normalizes an object kind (defaulting empty to "all").
func ValidateEdgeObjectKind(kind EdgeObjectKind) (EdgeObjectKind, error) {
	trimmed := EdgeObjectKind(strings.ToLower(strings.TrimSpace(string(kind))))
	if trimmed == "" {
		return EdgeObjectKindAll, nil
	}
	switch trimmed {
	case EdgeObjectKindAll, EdgeObjectKindBlobs, EdgeObjectKindTrees:
		return trimmed, nil
	default:
		return "", fmt.Errorf("%w: unsupported object kind %q", ErrEdgeTokenInvalid, kind)
	}
}

// MintReadToken signs a compact HMAC-SHA256 base64url edge read capability token.
// Fails closed with ErrEdgeTokenKeyMissing if key is empty.
func MintReadToken(key []byte, claims EdgeReadClaims, now time.Time) (string, EdgeReadClaims, error) {
	if len(key) == 0 {
		return "", EdgeReadClaims{}, ErrEdgeTokenKeyMissing
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	claims.Version = 1
	claims.SubjectID = strings.TrimSpace(claims.SubjectID)
	claims.Account = strings.TrimSpace(claims.Account)
	claims.Slice = strings.TrimSpace(claims.Slice)
	claims.SliceID = strings.TrimSpace(claims.SliceID)
	claims.CommitID = strings.TrimSpace(claims.CommitID)
	claims.RootTreeID = strings.TrimSpace(claims.RootTreeID)

	if claims.Account == "" || claims.SliceID == "" {
		return "", EdgeReadClaims{}, fmt.Errorf("%w: account and slice_id are required", ErrEdgeTokenInvalid)
	}
	kind, err := ValidateEdgeObjectKind(claims.Kind)
	if err != nil {
		return "", EdgeReadClaims{}, err
	}
	claims.Kind = kind

	if claims.RootTreeID != "" {
		if err := ValidateEdgeObjectID(claims.RootTreeID); err != nil {
			// Allow synthetic tree IDs only if non-empty; wait: enforce no control chars.
			if strings.ContainsAny(claims.RootTreeID, "\r\n\x00") {
				return "", EdgeReadClaims{}, fmt.Errorf("%w: invalid root_tree_id", ErrEdgeTokenInvalid)
			}
		}
	}

	if len(claims.AllowedObjects) > 0 {
		if len(claims.AllowedObjects) > MaxEdgeAllowedObjects {
			return "", EdgeReadClaims{}, fmt.Errorf("%w: allowed_objects exceeds limit of %d", ErrEdgeTokenInvalid, MaxEdgeAllowedObjects)
		}
		dedup := make([]string, 0, len(claims.AllowedObjects))
		for _, id := range claims.AllowedObjects {
			id = strings.TrimSpace(id)
			if err := ValidateEdgeObjectID(id); err != nil {
				return "", EdgeReadClaims{}, fmt.Errorf("%w: invalid allowed object id: %v", ErrEdgeTokenInvalid, err)
			}
			dedup = append(dedup, id)
		}
		slices.Sort(dedup)
		claims.AllowedObjects = slices.Compact(dedup)
	}

	claims.IssuedAt = now.Unix()
	if claims.ExpiresAt <= 0 {
		claims.ExpiresAt = now.Add(DefaultEdgeReadTokenTTL).Unix()
	}
	ttlSec := claims.ExpiresAt - claims.IssuedAt
	if ttlSec <= 0 {
		return "", EdgeReadClaims{}, fmt.Errorf("%w: expires_at must be in the future", ErrEdgeTokenInvalid)
	}
	if ttlSec > int64(MaxEdgeReadTokenTTL/time.Second) {
		return "", EdgeReadClaims{}, fmt.Errorf("%w: token ttl exceeds max %s", ErrEdgeTokenInvalid, MaxEdgeReadTokenTTL)
	}

	payload, err := json.Marshal(claims)
	if err != nil {
		return "", EdgeReadClaims{}, fmt.Errorf("marshal edge token claims: %w", err)
	}
	if len(payload) > maxEdgeTokenPayloadBytes {
		return "", EdgeReadClaims{}, fmt.Errorf("%w: token payload exceeds maximum size", ErrEdgeTokenInvalid)
	}

	encodedPayload := base64.RawURLEncoding.EncodeToString(payload)
	signingInput := EdgeReadTokenPrefix + "." + encodedPayload
	sig := computeEdgeTokenMAC(key, signingInput)
	token := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	return token, claims, nil
}

// VerifyReadToken verifies the HMAC-SHA256 signature, format, and expiry of an
// edge read capability token. Fails closed if key is empty.
func VerifyReadToken(key []byte, token string, now time.Time) (EdgeReadClaims, error) {
	if len(key) == 0 {
		return EdgeReadClaims{}, ErrEdgeTokenKeyMissing
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != EdgeReadTokenPrefix || parts[1] == "" || parts[2] == "" {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}
	if base64.RawURLEncoding.DecodedLen(len(parts[1])) > maxEdgeTokenPayloadBytes {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}

	strictEnc := base64.RawURLEncoding.Strict()
	sig, err := strictEnc.DecodeString(parts[2])
	if err != nil || len(sig) != sha256.Size {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}

	signingInput := parts[0] + "." + parts[1]
	expected := computeEdgeTokenMAC(key, signingInput)
	if !hmac.Equal(sig, expected) {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}

	payload, err := strictEnc.DecodeString(parts[1])
	if err != nil || len(payload) > maxEdgeTokenPayloadBytes {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}

	var claims EdgeReadClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}

	if claims.Version != 1 || strings.TrimSpace(claims.Account) == "" || strings.TrimSpace(claims.SliceID) == "" {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}
	switch claims.Kind {
	case EdgeObjectKindAll, EdgeObjectKindBlobs, EdgeObjectKindTrees:
	default:
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}
	if claims.IssuedAt <= 0 || claims.ExpiresAt <= claims.IssuedAt {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}
	if claims.ExpiresAt-claims.IssuedAt > int64(MaxEdgeReadTokenTTL/time.Second) {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}
	if len(claims.AllowedObjects) > MaxEdgeAllowedObjects {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}
	unsorted := false
	for i, id := range claims.AllowedObjects {
		if err := ValidateEdgeObjectID(id); err != nil {
			return EdgeReadClaims{}, ErrEdgeTokenInvalid
		}
		if i > 0 && claims.AllowedObjects[i-1] >= id {
			unsorted = true
		}
	}
	if unsorted {
		slices.Sort(claims.AllowedObjects)
		claims.AllowedObjects = slices.Compact(claims.AllowedObjects)
	}

	nowUnix := now.Unix()
	if claims.IssuedAt > nowUnix+maxEdgeTokenClockSkewSec {
		return EdgeReadClaims{}, ErrEdgeTokenInvalid
	}
	if nowUnix >= claims.ExpiresAt {
		return EdgeReadClaims{}, ErrEdgeTokenExpired
	}
	return claims, nil
}

func computeEdgeTokenMAC(key []byte, signingInput string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signingInput))
	return mac.Sum(nil)
}

// EdgeTokenMintRequest describes a request to mint a short-lived edge read token.
type EdgeTokenMintRequest struct {
	Account        string         `json:"account"`
	Slice          string         `json:"slice"`
	SliceID        string         `json:"slice_id,omitempty"`
	CommitID       string         `json:"commit_id,omitempty"`
	Kind           EdgeObjectKind `json:"kind,omitempty"`
	TTLSeconds     int            `json:"ttl_seconds,omitempty"`
	AllowedObjects []string       `json:"allowed_objects,omitempty"`
}

// EdgeTokenMintResponse is returned by POST /v1/objects/token.
type EdgeTokenMintResponse struct {
	Token      string         `json:"token"`
	ExpiresAt  string         `json:"expires_at"`
	TTLSeconds int            `json:"ttl_seconds"`
	Account    string         `json:"account"`
	Slice      string         `json:"slice"`
	SliceID    string         `json:"slice_id"`
	CommitID   string         `json:"commit_id,omitempty"`
	Kind       EdgeObjectKind `json:"kind"`
}

// EdgeReadService encapsulates capability token minting and slice-scoped object
// read authorization for the immutable HTTP read data plane.
type EdgeReadService struct {
	Auth        storage.RoleLookupStore
	Blobs       storage.BlobStore
	Repository  storage.RepositoryStore
	Slices      storage.SliceStore
	ObjectStore ObjectStore
	TokenKey    []byte
	Now         func() time.Time

	cacheMu       sync.Mutex
	snapshotCache map[string]sliceSnapshotObjects
	snapshotOrder []string
	snapshotGroup singleflight.Group
}

// SnapshotCacheLen returns the number of cached slice snapshot entries.
func (s *EdgeReadService) SnapshotCacheLen() int {
	if s == nil {
		return 0
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return len(s.snapshotCache)
}

type sliceSnapshotObjects struct {
	trees map[string]struct{}
	blobs map[string]struct{}
}

func (s *EdgeReadService) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// MintToken authorizes the authenticated caller against the requested slice and
// mints a short-lived HMAC-SHA256 read capability token.
func (s *EdgeReadService) MintToken(ctx context.Context, req EdgeTokenMintRequest) (*EdgeTokenMintResponse, error) {
	if s == nil || len(s.TokenKey) == 0 {
		return nil, ErrEdgeTokenKeyMissing
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if s.Slices == nil || s.Auth == nil {
		return nil, status.Error(codes.Internal, "slice authorization stores are not configured")
	}

	slice, err := s.resolveAuthorizedSliceForMint(ctx, subjectID, req)
	if err != nil {
		return nil, err
	}

	kind, err := ValidateEdgeObjectKind(req.Kind)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	commitID := strings.TrimSpace(req.CommitID)
	rootTreeID := ""
	if commitID != "" {
		if s.Repository == nil {
			return nil, status.Error(codes.Internal, "repository store is not configured")
		}
		rt, err := s.Repository.RootTreeForCommit(ctx, commitID)
		if err != nil {
			return nil, grpcError(err)
		}
		rootTreeID = strings.TrimSpace(rt)
	}

	ttl := DefaultEdgeReadTokenTTL
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
		if ttl < MinEdgeReadTokenTTL {
			ttl = MinEdgeReadTokenTTL
		}
		if ttl > MaxEdgeReadTokenTTL {
			ttl = MaxEdgeReadTokenTTL
		}
	}

	var allowedObjects []string
	if len(req.AllowedObjects) > 0 {
		if len(req.AllowedObjects) > MaxEdgeAllowedObjects {
			return nil, status.Errorf(codes.InvalidArgument, "allowed_objects exceeds limit of %d", MaxEdgeAllowedObjects)
		}
		dedup := make([]string, 0, len(req.AllowedObjects))
		for _, id := range req.AllowedObjects {
			id = strings.TrimSpace(id)
			if err := ValidateEdgeObjectID(id); err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "invalid allowed object id %q: %v", id, err)
			}
			dedup = append(dedup, id)
		}
		slices.Sort(dedup)
		allowedObjects = slices.Compact(dedup)

		// Pre-verify every explicitly listed object belongs to this slice so
		// origin-signed object allowlists can be trusted directly by edge caches.
		if err := s.verifyAllowedObjectsForSlice(ctx, slice, commitID, rootTreeID, kind, allowedObjects); err != nil {
			return nil, err
		}
	}

	now := s.now()
	claims := EdgeReadClaims{
		Version:        1,
		SubjectID:      subjectID,
		Account:        slice.GetRef().GetAccount(),
		Slice:          slice.GetRef().GetSlice(),
		SliceID:        slice.GetId(),
		CommitID:       commitID,
		RootTreeID:     rootTreeID,
		Kind:           kind,
		AllowedObjects: allowedObjects,
		IssuedAt:       now.Unix(),
		ExpiresAt:      now.Add(ttl).Unix(),
	}
	token, signedClaims, err := MintReadToken(s.TokenKey, claims, now)
	if err != nil {
		return nil, err
	}

	return &EdgeTokenMintResponse{
		Token:      token,
		ExpiresAt:  time.Unix(signedClaims.ExpiresAt, 0).UTC().Format(time.RFC3339),
		TTLSeconds: int(signedClaims.ExpiresAt - signedClaims.IssuedAt),
		Account:    signedClaims.Account,
		Slice:      signedClaims.Slice,
		SliceID:    signedClaims.SliceID,
		CommitID:   signedClaims.CommitID,
		Kind:       signedClaims.Kind,
	}, nil
}

func (s *EdgeReadService) resolveAuthorizedSliceForMint(ctx context.Context, subjectID string, req EdgeTokenMintRequest) (*corev1.Slice, error) {
	sliceID := strings.TrimSpace(req.SliceID)
	account := strings.TrimSpace(req.Account)
	sliceName := strings.TrimSpace(req.Slice)

	if sliceID != "" {
		slice, err := s.Slices.Get(ctx, sliceID)
		if err != nil {
			return nil, grpcError(err)
		}
		if account != "" && !strings.EqualFold(account, slice.GetRef().GetAccount()) {
			return nil, status.Error(codes.InvalidArgument, "account does not match slice_id")
		}
		if sliceName != "" && !strings.EqualFold(sliceName, slice.GetRef().GetSlice()) {
			return nil, status.Error(codes.InvalidArgument, "slice does not match slice_id")
		}
		if err := authorize(ctx, s.Auth, subjectID, slice, authz.ActionRead); err != nil {
			return nil, err
		}
		return slice, nil
	}

	if account == "" || sliceName == "" {
		return nil, status.Error(codes.InvalidArgument, "account and slice (or slice_id) are required")
	}
	ref, err := normalizeServiceSliceRef(&corev1.SliceRef{Account: account, Slice: sliceName})
	if err != nil {
		return nil, err
	}
	return resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, ref, authz.ActionRead)
}

func (s *EdgeReadService) verifyAllowedObjectsForSlice(
	ctx context.Context,
	slice *corev1.Slice,
	commitID string,
	rootTreeID string,
	kind EdgeObjectKind,
	ids []string,
) error {
	var blobOK, treeOK map[string]bool
	var err error
	if kind == EdgeObjectKindBlobs || kind == EdgeObjectKindAll {
		blobOK, err = s.accessibleBlobsForSlice(ctx, slice, commitID, rootTreeID, ids)
		if err != nil {
			return err
		}
	}
	if kind == EdgeObjectKindTrees || kind == EdgeObjectKindAll {
		treeOK, err = s.accessibleTreesForSlice(ctx, slice, commitID, rootTreeID, ids)
		if err != nil {
			return err
		}
	}
	for _, id := range ids {
		if !blobOK[id] && !treeOK[id] {
			return status.Errorf(codes.PermissionDenied, "object %s is not accessible in slice %s/%s", id, slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
		}
	}
	return nil
}

// VerifyToken verifies an edge capability token against the service key.
func (s *EdgeReadService) VerifyToken(token string) (EdgeReadClaims, error) {
	if s == nil || len(s.TokenKey) == 0 {
		return EdgeReadClaims{}, ErrEdgeTokenKeyMissing
	}
	return VerifyReadToken(s.TokenKey, token, s.now())
}

// AuthorizeBlobs checks which requested blob content hashes are authorized under
// claims. Every blobID must be a valid "sha256:<64-hex>" hash.
func (s *EdgeReadService) AuthorizeBlobs(ctx context.Context, claims EdgeReadClaims, blobIDs []string) (map[string]bool, error) {
	if !claims.AllowsKind(EdgeObjectKindBlobs) {
		return nil, ErrEdgeTokenScopeDenied
	}
	for _, id := range blobIDs {
		if err := ValidateEdgeObjectID(id); err != nil {
			return nil, fmt.Errorf("invalid blob id %q: %w", id, err)
		}
	}
	slice, err := s.loadClaimSlice(ctx, claims)
	if err != nil {
		return nil, err
	}

	candidates := make([]string, 0, len(blobIDs))
	for _, id := range blobIDs {
		if claims.AllowsObjectID(id) {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) == 0 {
		return map[string]bool{}, nil
	}
	return s.accessibleBlobsForSlice(ctx, slice, claims.CommitID, claims.RootTreeID, candidates)
}

// AuthorizeTrees checks which requested tree IDs are authorized under claims.
// Only tree nodes at or beneath the slice's IncludedPaths are ever authorized
// (never parent directories above the slice or sibling private slices).
func (s *EdgeReadService) AuthorizeTrees(ctx context.Context, claims EdgeReadClaims, treeIDs []string) (map[string]bool, error) {
	if !claims.AllowsKind(EdgeObjectKindTrees) {
		return nil, ErrEdgeTokenScopeDenied
	}
	for _, id := range treeIDs {
		if err := ValidateEdgeObjectID(id); err != nil {
			return nil, fmt.Errorf("invalid tree id %q: %w", id, err)
		}
	}
	slice, err := s.loadClaimSlice(ctx, claims)
	if err != nil {
		return nil, err
	}

	candidates := make([]string, 0, len(treeIDs))
	for _, id := range treeIDs {
		if claims.AllowsObjectID(id) {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) == 0 {
		return map[string]bool{}, nil
	}
	return s.accessibleTreesForSlice(ctx, slice, claims.CommitID, claims.RootTreeID, candidates)
}

func (s *EdgeReadService) loadClaimSlice(ctx context.Context, claims EdgeReadClaims) (*corev1.Slice, error) {
	if s == nil || s.Slices == nil {
		return nil, status.Error(codes.Internal, "slice store is not configured")
	}
	slice, err := s.Slices.Get(ctx, claims.SliceID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, ErrEdgeTokenScopeDenied
		}
		return nil, err
	}
	if slice.GetRef().GetAccount() != claims.Account {
		return nil, ErrEdgeTokenScopeDenied
	}
	return slice, nil
}

func (s *EdgeReadService) accessibleBlobsForSlice(
	ctx context.Context,
	slice *corev1.Slice,
	commitID string,
	rootTreeID string,
	hashes []string,
) (map[string]bool, error) {
	accessible := make(map[string]bool, len(hashes))
	if s.Blobs != nil {
		found, err := accessibleBlobHashes(ctx, s.Blobs, slice, hashes)
		if err != nil {
			return nil, err
		}
		for h, ok := range found {
			if ok {
				accessible[h] = true
			}
		}
	}

	// Check if any remaining hashes exist in the slice's snapshot tree (covers
	// historical commit tokens and trees stored directly in ObjectStore).
	needSnapshot := false
	for _, h := range hashes {
		if !accessible[h] {
			needSnapshot = true
			break
		}
	}
	if !needSnapshot {
		return accessible, nil
	}

	snap, err := s.resolveSliceSnapshot(ctx, slice, commitID, rootTreeID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return accessible, nil
		}
		return nil, err
	}
	for _, h := range hashes {
		if _, ok := snap.blobs[h]; ok {
			accessible[h] = true
		}
	}
	return accessible, nil
}

func (s *EdgeReadService) accessibleTreesForSlice(
	ctx context.Context,
	slice *corev1.Slice,
	commitID string,
	rootTreeID string,
	treeIDs []string,
) (map[string]bool, error) {
	accessible := make(map[string]bool, len(treeIDs))
	emptyID := treestore.EmptyRootID()
	needSnapshot := false
	for _, id := range treeIDs {
		if id == emptyID {
			accessible[id] = true
		} else {
			needSnapshot = true
		}
	}
	if !needSnapshot {
		return accessible, nil
	}

	snap, err := s.resolveSliceSnapshot(ctx, slice, commitID, rootTreeID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return accessible, nil
		}
		return nil, err
	}
	for _, id := range treeIDs {
		if _, ok := snap.trees[id]; ok {
			accessible[id] = true
		}
	}
	return accessible, nil
}

func (s *EdgeReadService) resolveSliceSnapshot(
	ctx context.Context,
	slice *corev1.Slice,
	commitID string,
	rootTreeID string,
) (sliceSnapshotObjects, error) {
	resolvedRoot := strings.TrimSpace(rootTreeID)
	if resolvedRoot == "" && s.Repository != nil {
		cid := strings.TrimSpace(commitID)
		if cid == "" {
			targetRef, refErr := resolveSliceTargetRef(ctx, s.Auth, slice, "")
			if refErr != nil {
				return sliceSnapshotObjects{}, refErr
			}
			ref, err := s.Repository.GetRef(ctx, targetRef)
			if err != nil {
				return sliceSnapshotObjects{}, err
			}
			cid = strings.TrimSpace(ref.GetCommitId())
		}
		if cid != "" {
			rt, err := s.Repository.RootTreeForCommit(ctx, cid)
			if err != nil {
				return sliceSnapshotObjects{}, err
			}
			resolvedRoot = strings.TrimSpace(rt)
		}
	}
	if resolvedRoot == "" {
		return sliceSnapshotObjects{}, storage.ErrNotFound
	}

	includedPaths := slice.GetDefinition().GetIncludedPaths()
	if len(includedPaths) == 0 {
		return sliceSnapshotObjects{}, nil
	}

	cacheKey := slice.GetId() + "\x00" + strings.Join(includedPaths, "\x1f") + "\x00" + resolvedRoot
	s.cacheMu.Lock()
	if snap, ok := s.snapshotCache[cacheKey]; ok {
		s.cacheMu.Unlock()
		return snap, nil
	}
	s.cacheMu.Unlock()

	ch := s.snapshotGroup.DoChan(cacheKey, func() (any, error) {
		s.cacheMu.Lock()
		if snap, ok := s.snapshotCache[cacheKey]; ok {
			s.cacheMu.Unlock()
			return snap, nil
		}
		s.cacheMu.Unlock()

		// Detach from leader cancellation so one canceled HTTP request never
		// aborts a cold tree walk shared by concurrent peers.
		walkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotWalkTimeout)
		defer cancel()

		snap, err := s.walkSliceSnapshot(walkCtx, includedPaths, resolvedRoot)
		if err != nil {
			return sliceSnapshotObjects{}, err
		}
		s.storeSnapshotCacheEntry(cacheKey, snap)
		return snap, nil
	})

	select {
	case <-ctx.Done():
		return sliceSnapshotObjects{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return sliceSnapshotObjects{}, res.Err
		}
		return res.Val.(sliceSnapshotObjects), nil
	}
}

func (s *EdgeReadService) walkSliceSnapshot(
	ctx context.Context,
	includedPaths []string,
	resolvedRoot string,
) (sliceSnapshotObjects, error) {
	snap := sliceSnapshotObjects{
		trees: make(map[string]struct{}),
		blobs: make(map[string]struct{}),
	}

	// Prefer walking real content-addressed treestore nodes in ObjectStore when
	// the root tree object is present there; otherwise fall back to RepositoryStore.
	walkedObjectStore := false
	if s.ObjectStore != nil && ValidateEdgeObjectID(resolvedRoot) == nil {
		if rc, err := s.ObjectStore.Get(ctx, treestore.Key(resolvedRoot), 0, 0); err == nil {
			_ = rc.Close()
			ts := treestore.New(s.ObjectStore)
			for _, prefix := range includedPaths {
				if entry, err := ts.GetEntry(ctx, resolvedRoot, prefix); err == nil {
					if entry.Kind == "directory" && entry.TreeID != "" {
						snap.trees[entry.TreeID] = struct{}{}
					} else if entry.Kind == "file" && entry.ContentHash != "" {
						snap.blobs[entry.ContentHash] = struct{}{}
					}
				} else if !errors.Is(err, treestore.ErrNotFound) && !errors.Is(err, storage.ErrNotFound) {
					return sliceSnapshotObjects{}, err
				}
				entries, err := ts.ListTree(ctx, resolvedRoot, prefix)
				if err != nil {
					if errors.Is(err, treestore.ErrNotFound) || errors.Is(err, storage.ErrNotFound) {
						continue
					}
					return sliceSnapshotObjects{}, err
				}
				for _, entry := range entries {
					if entry.Kind == "directory" && entry.TreeID != "" {
						snap.trees[entry.TreeID] = struct{}{}
					} else if entry.Kind == "file" && entry.ContentHash != "" {
						snap.blobs[entry.ContentHash] = struct{}{}
					}
				}
			}
			walkedObjectStore = true
		}
	}

	if !walkedObjectStore && s.Repository != nil {
		for _, prefix := range includedPaths {
			if entry, err := s.Repository.GetEntryAtTree(ctx, resolvedRoot, prefix); err == nil {
				if entry.Kind == "directory" && entry.TreeID != "" {
					snap.trees[entry.TreeID] = struct{}{}
				} else if entry.Kind == "file" && entry.ContentHash != "" {
					snap.blobs[entry.ContentHash] = struct{}{}
				}
			} else if !errors.Is(err, storage.ErrNotFound) {
				return sliceSnapshotObjects{}, err
			}
			entries, err := s.Repository.ListTreeAtTree(ctx, resolvedRoot, prefix)
			if err != nil {
				if errors.Is(err, storage.ErrNotFound) {
					continue
				}
				return sliceSnapshotObjects{}, err
			}
			for _, entry := range entries {
				if entry.Kind == "directory" && entry.TreeID != "" {
					snap.trees[entry.TreeID] = struct{}{}
				} else if entry.Kind == "file" && entry.ContentHash != "" {
					snap.blobs[entry.ContentHash] = struct{}{}
				}
			}
		}
	}

	return snap, nil
}

func (s *EdgeReadService) storeSnapshotCacheEntry(cacheKey string, snap sliceSnapshotObjects) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.snapshotCache == nil {
		s.snapshotCache = make(map[string]sliceSnapshotObjects, maxSnapshotCacheEntries)
	}
	if _, exists := s.snapshotCache[cacheKey]; !exists {
		for len(s.snapshotCache) >= maxSnapshotCacheEntries && len(s.snapshotOrder) > 0 {
			oldest := s.snapshotOrder[0]
			copy(s.snapshotOrder, s.snapshotOrder[1:])
			s.snapshotOrder[len(s.snapshotOrder)-1] = ""
			s.snapshotOrder = s.snapshotOrder[:len(s.snapshotOrder)-1]
			delete(s.snapshotCache, oldest)
		}
		if len(s.snapshotCache) >= maxSnapshotCacheEntries {
			clear(s.snapshotCache)
			s.snapshotOrder = s.snapshotOrder[:0]
		}
		s.snapshotOrder = append(s.snapshotOrder, cacheKey)
	}
	s.snapshotCache[cacheKey] = snap
}
