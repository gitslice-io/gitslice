// Package workflows implements the Gitslice v2 unified workflow execution
// engine, capability token authority, PK-fenced deadline scheduler, event
// router, local attestation verifier, semantic carryover, and regeneration
// writeback guards (docs/design/34_workflows_and_checks.md).
package workflows

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CapabilityOp identifies one operation authorized by a scoped run token (H17, H19).
type CapabilityOp string

const (
	OpHeartbeat      CapabilityOp = "heartbeat"
	OpAppendLog      CapabilityOp = "append_log"
	OpSetOutput      CapabilityOp = "set_output"
	OpSetDetailsURL  CapabilityOp = "set_details_url"
	OpReportCheck    CapabilityOp = "report_check"
	OpFinishRun      CapabilityOp = "finish_run"
	OpReadTree       CapabilityOp = "read_tree"
	OpReadState      CapabilityOp = "read_state"
	OpWriteState     CapabilityOp = "write_state"
	OpStageArtifact  CapabilityOp = "stage_artifact"
	OpReadCache      CapabilityOp = "read_cache"
	OpWriteCache     CapabilityOp = "write_cache"
	OpStageCodeIntel CapabilityOp = "stage_codeintel"
	OpRegenWriteback CapabilityOp = "regen_writeback"
)

var (
	ErrInvalidToken    = errors.New("invalid workflow capability token")
	ErrExpiredToken    = errors.New("expired workflow capability token")
	ErrCapabilityDeny  = errors.New("operation not permitted by run capability token")
	ErrCheckNotAllowed = errors.New("check key not authorized by run capability token")
)

const tokenPrefix = "gswv2_"

// RunTokenClaims binds a run credential to a single execution epoch, step,
// account, and narrow operation/check allowlist (H17, H19).
type RunTokenClaims struct {
	RunID            string         `json:"r"`
	InvocationID     string         `json:"i"`
	Attempt          int            `json:"a"`
	ExecutionEpoch   int            `json:"e"`
	StepID           string         `json:"s,omitempty"`
	AccountID        string         `json:"ac"`
	SubjectID        string         `json:"sb,omitempty"`
	RequirementSetID string         `json:"rs,omitempty"`
	AllowedOps       []CapabilityOp `json:"ops"`
	AllowedChecks    []string       `json:"chk,omitempty"`
	IsPreview        bool           `json:"pv,omitempty"`
	TrustLevel       string         `json:"tl"`
	ExpiresAtUnix    int64          `json:"exp"`
}

// MintRunToken centrally enforces capability ceilings (stripping forbidden ops
// for preview or untrusted runs) and signs the scoped token with HMAC-SHA256.
func MintRunToken(secret []byte, claims RunTokenClaims) (string, error) {
	if len(secret) == 0 {
		return "", fmt.Errorf("token signing secret is empty")
	}
	if claims.RunID == "" || claims.AccountID == "" || claims.ExecutionEpoch <= 0 {
		return "", fmt.Errorf("run_id, account_id, and positive execution_epoch are required")
	}
	claims.AllowedOps = enforceCapabilityCeilings(claims.AllowedOps, claims.IsPreview, claims.TrustLevel)
	if claims.IsPreview {
		claims.AllowedChecks = nil
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString(payload)
	mac := signHMAC(secret, enc)
	return tokenPrefix + enc + "." + mac, nil
}

// enforceCapabilityCeilings centrally guarantees preview and untrusted runs
// can never hold privileged write capabilities (H17).
func enforceCapabilityCeilings(ops []CapabilityOp, isPreview bool, trustLevel string) []CapabilityOp {
	out := make([]CapabilityOp, 0, len(ops))
	seen := map[CapabilityOp]bool{}
	for _, op := range ops {
		if seen[op] {
			continue
		}
		if isPreview {
			switch op {
			case OpReportCheck, OpWriteCache, OpStageCodeIntel, OpRegenWriteback:
				continue
			}
		}
		if trustLevel != "trusted" {
			switch op {
			case OpWriteCache, OpStageCodeIntel, OpRegenWriteback:
				continue
			}
		}
		seen[op] = true
		out = append(out, op)
	}
	return out
}

// VerifyRunToken validates signature, expiry, required operation, and (when
// checkKey != "") check ownership authorization.
func VerifyRunToken(secret []byte, raw string, now time.Time, requiredOp CapabilityOp, checkKey string) (RunTokenClaims, error) {
	if !strings.HasPrefix(raw, tokenPrefix) {
		return RunTokenClaims{}, ErrInvalidToken
	}
	body := strings.TrimPrefix(raw, tokenPrefix)
	enc, sig, ok := strings.Cut(body, ".")
	if !ok || enc == "" || sig == "" {
		return RunTokenClaims{}, ErrInvalidToken
	}
	expected := signHMAC(secret, enc)
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return RunTokenClaims{}, ErrInvalidToken
	}
	payload, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return RunTokenClaims{}, ErrInvalidToken
	}
	var claims RunTokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return RunTokenClaims{}, ErrInvalidToken
	}
	if claims.ExpiresAtUnix > 0 && now.UTC().Unix() > claims.ExpiresAtUnix {
		return RunTokenClaims{}, ErrExpiredToken
	}
	if requiredOp != "" && !claims.HasOp(requiredOp) {
		return RunTokenClaims{}, ErrCapabilityDeny
	}
	if checkKey != "" && !claims.CanReportCheck(checkKey) {
		return RunTokenClaims{}, ErrCheckNotAllowed
	}
	return claims, nil
}

// HasOp reports whether claims authorizes op.
func (c RunTokenClaims) HasOp(op CapabilityOp) bool {
	for _, allowed := range c.AllowedOps {
		if allowed == op {
			return true
		}
	}
	return false
}

// CanReportCheck reports whether claims authorizes reporting verdicts for checkKey.
func (c RunTokenClaims) CanReportCheck(checkKey string) bool {
	if c.IsPreview || !c.HasOp(OpReportCheck) {
		return false
	}
	for _, k := range c.AllowedChecks {
		if k == checkKey {
			return true
		}
	}
	return false
}

// MintCallbackTokenHash derives a single-use HMAC token bound to (run_id, epoch, nonce)
// for waiting external callbacks (H19). Store only the SHA-256 hash server-side.
func MintCallbackTokenHash(secret []byte, runID string, epoch int, nonce string) (rawToken string, tokenHash string) {
	msg := fmt.Sprintf("cb:%s:%d:%s", runID, epoch, nonce)
	rawToken = signHMAC(secret, msg)
	sum := sha256.Sum256([]byte(rawToken))
	return rawToken, "sha256:" + hex.EncodeToString(sum[:])
}

// VerifyCallbackTokenHash verifies an incoming callback token against its stored hash.
func VerifyCallbackTokenHash(rawToken, storedHash string) bool {
	sum := sha256.Sum256([]byte(rawToken))
	actual := "sha256:" + hex.EncodeToString(sum[:])
	return hmac.Equal([]byte(actual), []byte(storedHash))
}

func signHMAC(secret []byte, msg string) string {
	h := hmac.New(sha256.New, secret)
	_, _ = h.Write([]byte(msg))
	return hex.EncodeToString(h.Sum(nil))
}
