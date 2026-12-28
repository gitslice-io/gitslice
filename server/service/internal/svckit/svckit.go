// Package svckit holds shared gRPC error mapping, subject extraction,
// account/slice authorization helpers, and subject directory lookups shared by
// server/service and its isolated domain sub-packages.
package svckit

import (
	"context"
	"errors"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GRPCError maps storage sentinel errors and context cancellation errors to
// canonical gRPC status codes.
func GRPCError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, storage.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, storage.ErrAlreadyExists):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, storage.ErrGlobalRefFrozen):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, storage.ErrConflict):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, storage.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, storage.ErrResourceExhausted):
		return status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, storage.ErrUnauthenticated):
		return status.Error(codes.Unauthenticated, err.Error())
	case errors.Is(err, storage.ErrUnauthorized):
		return status.Error(codes.PermissionDenied, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

// RequireSubject returns the authenticated subject ID from ctx or an
// Unauthenticated gRPC error.
func RequireSubject(ctx context.Context) (string, error) {
	subjectID, ok := authctx.SubjectID(ctx)
	if !ok {
		return "", status.Error(codes.Unauthenticated, "missing subject")
	}
	return subjectID, nil
}

// OptionalSubject returns the authenticated subject ID from ctx, or "" when
// unauthenticated.
func OptionalSubject(ctx context.Context) string {
	subjectID, _ := authctx.SubjectID(ctx)
	return subjectID
}

// HasRestrictedKey reports whether ctx authenticates subjectID using a scoped
// or role-capped API key.
func HasRestrictedKey(ctx context.Context, subjectID string) bool {
	p, ok := authctx.PrincipalFrom(ctx)
	return ok && strings.TrimSpace(p.SubjectID) == strings.TrimSpace(subjectID) && p.HasKeyGrant()
}

// RequireUnrestrictedKey rejects scoped or role-capped API keys for
// account-wide operations.
func RequireUnrestrictedKey(ctx context.Context, subjectID string) error {
	if HasRestrictedKey(ctx, subjectID) {
		return status.Error(codes.PermissionDenied, "scoped or role-capped API keys cannot perform account-wide actions")
	}
	return nil
}

// Authorize checks slice-level authorization and converts errors to gRPC status codes.
func Authorize(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice, action authz.Action) error {
	if err := authz.New(auth).Authorize(ctx, subjectID, slice, action); err != nil {
		return GRPCError(err)
	}
	return nil
}

// AuthorizeAllowArchived checks slice-level authorization while permitting archived slices.
func AuthorizeAllowArchived(ctx context.Context, auth storage.RoleLookupStore, subjectID string, slice *corev1.Slice, action authz.Action) error {
	if err := authz.New(auth).AuthorizeAllowArchived(ctx, subjectID, slice, action); err != nil {
		return GRPCError(err)
	}
	return nil
}

// ResolveAuthorizedSlice resolves ref through slices and enforces action via authz.
func ResolveAuthorizedSlice(ctx context.Context, auth storage.RoleLookupStore, slices storage.SliceStore, subjectID string, ref *corev1.SliceRef, action authz.Action) (*corev1.Slice, error) {
	slice, err := slices.Resolve(ctx, ref)
	if err != nil {
		return nil, GRPCError(err)
	}
	if err := Authorize(ctx, auth, subjectID, slice, action); err != nil {
		return nil, err
	}
	return slice, nil
}

// ResolveAuthorizedSliceAllowArchived resolves ref through slices and enforces
// action while permitting archived slices.
func ResolveAuthorizedSliceAllowArchived(ctx context.Context, auth storage.RoleLookupStore, slices storage.SliceStore, subjectID string, ref *corev1.SliceRef, action authz.Action) (*corev1.Slice, error) {
	slice, err := slices.Resolve(ctx, ref)
	if err != nil {
		return nil, GRPCError(err)
	}
	if err := AuthorizeAllowArchived(ctx, auth, subjectID, slice, action); err != nil {
		return nil, err
	}
	return slice, nil
}

// AuthorizeAccount checks account-level authorization and converts errors to gRPC status codes.
func AuthorizeAccount(ctx context.Context, auth storage.RoleLookupStore, subjectID, account string, action authz.Action) error {
	if err := authz.New(auth).AuthorizeAccount(ctx, subjectID, account, action); err != nil {
		return GRPCError(err)
	}
	return nil
}

// CanAuthorizeAccount reports whether subjectID is authorized for action on
// account, returning false without error for unauthorized or missing accounts.
func CanAuthorizeAccount(ctx context.Context, auth storage.RoleLookupStore, subjectID, account string, action authz.Action) (bool, error) {
	err := authz.New(auth).AuthorizeAccount(ctx, subjectID, account, action)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, storage.ErrUnauthorized) || errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return false, GRPCError(err)
}

// SubjectUsernameStore resolves subject IDs to usernames.
type SubjectUsernameStore interface {
	UsernamesForSubjects(ctx context.Context, subjectIDs []string) (map[string]string, error)
}

// SubjectLookupStore resolves subject IDs to usernames and Subject records.
type SubjectLookupStore interface {
	SubjectUsernameStore
	SubjectsByIDs(ctx context.Context, subjectIDs []string) (map[string]storage.Subject, error)
}

// RoleAndSubjectStore combines role lookup and subject lookup interfaces.
type RoleAndSubjectStore interface {
	storage.RoleLookupStore
	SubjectLookupStore
}

// SubjectDirectory centralizes single-subject and batch username resolution
// across service handlers.
type SubjectDirectory struct {
	auth SubjectUsernameStore
}

// NewSubjectDirectory returns a SubjectDirectory backed by auth.
func NewSubjectDirectory(auth SubjectUsernameStore) SubjectDirectory {
	return SubjectDirectory{auth: auth}
}

// Usernames resolves a deduplicated batch of subject IDs to usernames.
func (d SubjectDirectory) Usernames(ctx context.Context, subjectIDs ...string) (map[string]string, error) {
	if d.auth == nil || len(subjectIDs) == 0 {
		return nil, nil
	}
	unique := make([]string, 0, len(subjectIDs))
	seen := make(map[string]struct{}, len(subjectIDs))
	for _, raw := range subjectIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return nil, nil
	}
	return d.auth.UsernamesForSubjects(ctx, unique)
}

// Username resolves a single subject ID to its username (or "" if absent).
func (d SubjectDirectory) Username(ctx context.Context, subjectID string) (string, error) {
	id := strings.TrimSpace(subjectID)
	if id == "" || d.auth == nil {
		return "", nil
	}
	names, err := d.Usernames(ctx, id)
	if err != nil {
		return "", err
	}
	return names[id], nil
}

// UsernameOrID returns the subject's username or falls back to subjectID.
func (d SubjectDirectory) UsernameOrID(ctx context.Context, subjectID string) (string, error) {
	id := strings.TrimSpace(subjectID)
	name, err := d.Username(ctx, id)
	if err != nil {
		return "", err
	}
	if name != "" {
		return name, nil
	}
	return id, nil
}

// BestEffortUsername returns a trimmed username or "" on error.
func (d SubjectDirectory) BestEffortUsername(ctx context.Context, subjectID string) string {
	name, err := d.Username(ctx, subjectID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(name)
}

// BestEffortUsernames returns resolved usernames or nil on error.
func (d SubjectDirectory) BestEffortUsernames(ctx context.Context, subjectIDs ...string) map[string]string {
	names, err := d.Usernames(ctx, subjectIDs...)
	if err != nil {
		return nil
	}
	return names
}
