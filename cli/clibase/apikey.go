package clibase

import (
	"slices"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// APIKeyOutput is the JSON output representation of an API key.
type APIKeyOutput struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	CreatedAt          string   `json:"created_at"`
	LastUsedAt         string   `json:"last_used_at,omitempty"`
	ExpiresAt          string   `json:"expires_at,omitempty"`
	RevokedAt          string   `json:"revoked_at,omitempty"`
	Active             bool     `json:"active"`
	SliceIDs           []string `json:"slice_ids,omitempty"`
	Slices             []string `json:"slices,omitempty"`
	WritePaths         []string `json:"write_paths,omitempty"`
	MaxChangesets      int32    `json:"max_changesets,omitempty"`
	ChangesetsUsed     int32    `json:"changesets_used,omitempty"`
	DelegatorSubjectID string   `json:"delegator_subject_id,omitempty"`
	MaxRole            string   `json:"max_role,omitempty"`
	ParentKeyID        string   `json:"parent_key_id,omitempty"`
	Purpose            string   `json:"purpose,omitempty"`
	DaemonID           string   `json:"daemon_id,omitempty"`
	ConversationID     string   `json:"conversation_id,omitempty"`
}

// APIKeyToOutput converts a proto ApiKey into APIKeyOutput.
func APIKeyToOutput(key *corev1.ApiKey) APIKeyOutput {
	out := APIKeyOutput{
		ID:                 key.GetId(),
		Name:               key.GetName(),
		CreatedAt:          key.GetCreatedAt(),
		LastUsedAt:         key.GetLastUsedAt(),
		ExpiresAt:          key.GetExpiresAt(),
		RevokedAt:          key.GetRevokedAt(),
		SliceIDs:           slices.Clone(key.GetSliceIds()),
		Slices:             slices.Clone(key.GetSlices()),
		WritePaths:         slices.Clone(key.GetWritePaths()),
		MaxChangesets:      key.GetMaxChangesets(),
		ChangesetsUsed:     key.GetChangesetsUsed(),
		DelegatorSubjectID: key.GetDelegatorSubjectId(),
		MaxRole:            key.GetMaxRole(),
		ParentKeyID:        key.GetParentKeyId(),
		Purpose:            key.GetPurpose(),
		DaemonID:           key.GetDaemonId(),
		ConversationID:     key.GetConversationId(),
	}
	out.Active = out.RevokedAt == ""
	if out.Active && out.ExpiresAt != "" {
		if expires, err := time.Parse(time.RFC3339, out.ExpiresAt); err == nil && !time.Now().Before(expires) {
			out.Active = false
		}
	}
	return out
}
