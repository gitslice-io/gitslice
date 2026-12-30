package service

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

// Golden wire-contract vectors shared with workers/edge-cache (edge-cache/src/token.ts).
// Any change here MUST stay byte-identical with the Cloudflare Worker test vectors.
const (
	goldenEdgeSecretsKey     = "golden-edge-secrets-key-v1"
	goldenEdgeDerivedKeyHex  = "a0b80a8f530a1f6a328b8c084731e25e714a59dd73eaf963cb3e69dd97ac48e2"
	goldenEdgeDerivedKeyB64  = "oLgKj1MKH2oyi4wIRzHiXnFKWd1z6vljyz5p3ZesSOI="
	goldenEdgeFullClaimsJSON = `{"v":1,"sub":"user_alice","acct":"acme","slc":"payment","sid":"slice_acme_payment","cid":"cmt_01","rtid":"sha256:1111111111111111111111111111111111111111111111111111111111111111","kind":"blobs","objs":["sha256:2222222222222222222222222222222222222222222222222222222222222222","sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"],"iat":1900000000,"exp":1900000600}`
	goldenEdgeFullToken      = "gse1.eyJ2IjoxLCJzdWIiOiJ1c2VyX2FsaWNlIiwiYWNjdCI6ImFjbWUiLCJzbGMiOiJwYXltZW50Iiwic2lkIjoic2xpY2VfYWNtZV9wYXltZW50IiwiY2lkIjoiY210XzAxIiwicnRpZCI6InNoYTI1NjoxMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExIiwia2luZCI6ImJsb2JzIiwib2JqcyI6WyJzaGEyNTY6MjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMiIsInNoYTI1NjphYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFhIl0sImlhdCI6MTkwMDAwMDAwMCwiZXhwIjoxOTAwMDAwNjAwfQ.7Wix2VgPS89c4MjI1a27fku01lQ7XRuLTTz1rCyz6gQ"
	goldenEdgeMinClaimsJSON  = `{"v":1,"acct":"acme","sid":"slice_acme_payment","kind":"all","iat":1900000000,"exp":1900000300}`
	goldenEdgeMinToken       = "gse1.eyJ2IjoxLCJhY2N0IjoiYWNtZSIsInNpZCI6InNsaWNlX2FjbWVfcGF5bWVudCIsImtpbmQiOiJhbGwiLCJpYXQiOjE5MDAwMDAwMDAsImV4cCI6MTkwMDAwMDMwMH0.jqowAbZTaq3bpwjmqPD-XRC8FJlQ57EGBp1PXprfd2k"
)

func TestEdgeCacheWireContractGoldenVectors(t *testing.T) {
	key := DeriveEdgeTokenKey(goldenEdgeSecretsKey)
	if gotHex := hex.EncodeToString(key); gotHex != goldenEdgeDerivedKeyHex {
		t.Fatalf("DeriveEdgeTokenKey hex = %q, want %q", gotHex, goldenEdgeDerivedKeyHex)
	}
	if gotB64 := base64.StdEncoding.EncodeToString(key); gotB64 != goldenEdgeDerivedKeyB64 {
		t.Fatalf("DeriveEdgeTokenKey b64 = %q, want %q", gotB64, goldenEdgeDerivedKeyB64)
	}

	now := time.Unix(1900000000, 0).UTC()

	// Full claims vector (with unsorted/duplicate AllowedObjects to verify deterministic canonicalization).
	fullTok, fullSigned, err := MintReadToken(key, EdgeReadClaims{
		SubjectID:  "user_alice",
		Account:    "acme",
		Slice:      "payment",
		SliceID:    "slice_acme_payment",
		CommitID:   "cmt_01",
		RootTreeID: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Kind:       EdgeObjectKindBlobs,
		AllowedObjects: []string{
			"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"sha256:2222222222222222222222222222222222222222222222222222222222222222",
			"sha256:2222222222222222222222222222222222222222222222222222222222222222",
		},
		ExpiresAt: 1900000600,
	}, now)
	if err != nil {
		t.Fatalf("MintReadToken(full): %v", err)
	}
	if fullTok != goldenEdgeFullToken {
		t.Fatalf("MintReadToken(full) = %q, want %q", fullTok, goldenEdgeFullToken)
	}
	parts := strings.Split(fullTok, ".")
	rawPayload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || string(rawPayload) != goldenEdgeFullClaimsJSON {
		t.Fatalf("decoded full claims = %q (err=%v), want %q", string(rawPayload), err, goldenEdgeFullClaimsJSON)
	}
	if fullSigned.Version != 1 || fullSigned.IssuedAt != 1900000000 || fullSigned.ExpiresAt != 1900000600 {
		t.Fatalf("unexpected signed full claims: %+v", fullSigned)
	}

	// VerifyReadToken boundary checks on golden full token.
	gotFull, err := VerifyReadToken(key, goldenEdgeFullToken, time.Unix(1900000599, 0).UTC())
	if err != nil {
		t.Fatalf("VerifyReadToken(exp-1s): %v", err)
	}
	if !gotFull.AllowsKind(EdgeObjectKindBlobs) || gotFull.AllowsKind(EdgeObjectKindTrees) {
		t.Fatalf("kind scope mismatch: %+v", gotFull)
	}
	if !gotFull.AllowsObjectID("sha256:2222222222222222222222222222222222222222222222222222222222222222") {
		t.Fatal("expected allowed object to pass")
	}
	if gotFull.AllowsObjectID("sha256:3333333333333333333333333333333333333333333333333333333333333333") {
		t.Fatal("expected unlisted object to be denied")
	}
	if _, err := VerifyReadToken(key, goldenEdgeFullToken, time.Unix(1900000600, 0).UTC()); !errors.Is(err, ErrEdgeTokenExpired) {
		t.Fatalf("VerifyReadToken(at exp) err = %v, want ErrEdgeTokenExpired", err)
	}
	if _, err := VerifyReadToken(key, goldenEdgeFullToken, time.Unix(1900000000-61, 0).UTC()); !errors.Is(err, ErrEdgeTokenInvalid) {
		t.Fatalf("VerifyReadToken(before iat-60s) err = %v, want ErrEdgeTokenInvalid", err)
	}

	// Minimal claims vector.
	minTok, _, err := MintReadToken(key, EdgeReadClaims{
		Account:   "acme",
		SliceID:   "slice_acme_payment",
		Kind:      EdgeObjectKindAll,
		ExpiresAt: 1900000300,
	}, now)
	if err != nil {
		t.Fatalf("MintReadToken(min): %v", err)
	}
	if minTok != goldenEdgeMinToken {
		t.Fatalf("MintReadToken(min) = %q, want %q", minTok, goldenEdgeMinToken)
	}
	minParts := strings.Split(minTok, ".")
	minPayload, err := base64.RawURLEncoding.DecodeString(minParts[1])
	if err != nil || string(minPayload) != goldenEdgeMinClaimsJSON {
		t.Fatalf("decoded min claims = %q (err=%v), want %q", string(minPayload), err, goldenEdgeMinClaimsJSON)
	}
	gotMin, err := VerifyReadToken(key, goldenEdgeMinToken, now)
	if err != nil {
		t.Fatalf("VerifyReadToken(min): %v", err)
	}
	if !gotMin.AllowsKind(EdgeObjectKindBlobs) || !gotMin.AllowsKind(EdgeObjectKindTrees) {
		t.Fatalf("min token should allow both blobs and trees: %+v", gotMin)
	}
}
