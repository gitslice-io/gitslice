package svckit

import (
	"context"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
)

const defaultReadableSliceBatchSize = 200

// AccountVisibilityStore is the minimal AuthStore subset required to validate
// account existence and resolve caller visibility over an account's slices.
type AccountVisibilityStore interface {
	storage.RoleLookupStore
	AccountKind(ctx context.Context, accountSlug string) (string, error)
}

// AccountSliceVisibility describes how a caller may enumerate slices in an
// account, including whether a slice-scoped API key restricts the result set.
type AccountSliceVisibility struct {
	Account        string
	AccountKind    string
	VisibilityMode string
	Scoped         bool
	Principal      authctx.Principal
}

// SliceScopedPrincipal returns the caller's principal and true when ctx
// authenticates subjectID using a slice-scoped API key.
func SliceScopedPrincipal(ctx context.Context, subjectID string) (authctx.Principal, bool) {
	p, ok := authctx.PrincipalFrom(ctx)
	if !ok || p.KeyID == "" || p.SubjectID != subjectID || !p.HasSliceScope {
		return authctx.Principal{}, false
	}
	return p, true
}

// ResolveAccountSliceVisibility normalizes rawAccount, verifies the account
// exists, and computes the visibility mode ("all", "visible", or "public") and
// slice-scoped API key metadata for subjectID.
func ResolveAccountSliceVisibility(
	ctx context.Context,
	auth AccountVisibilityStore,
	subjectID, rawAccount string,
) (AccountSliceVisibility, error) {
	account, err := NormalizeSlug(rawAccount, "account")
	if err != nil {
		return AccountSliceVisibility{}, err
	}
	kind, err := auth.AccountKind(ctx, account)
	if err != nil {
		return AccountSliceVisibility{}, GRPCError(err)
	}
	p, scoped := SliceScopedPrincipal(ctx, subjectID)
	member := false
	if subjectID != "" {
		memberCtx := ctx
		if scoped {
			// A slice-scoped key may only list slices inside its scope that the
			// underlying subject is allowed to read (including private slices of its
			// own account), never unrelated slices of the account.
			memberCtx = authctx.WithPrincipal(ctx, authctx.Principal{SubjectID: subjectID})
		}
		if member, err = CanAuthorizeAccount(memberCtx, auth, subjectID, account, authz.ActionRead); err != nil {
			return AccountSliceVisibility{}, err
		}
	}
	visibilityMode := "public"
	switch {
	case member:
		visibilityMode = "all"
	case subjectID != "":
		visibilityMode = "visible"
	}
	return AccountSliceVisibility{
		Account:        account,
		AccountKind:    kind,
		VisibilityMode: visibilityMode,
		Scoped:         scoped,
		Principal:      p,
	}, nil
}

// ListReadableAccountSlices enumerates all readable slices (including archived)
// for rawAccount under visibilityMode, enforcing slice-scoped API key bounds
// when scoped is true.
func ListReadableAccountSlices(
	ctx context.Context,
	auth storage.RoleLookupStore,
	slices storage.SliceStore,
	subjectID, rawAccount, visibilityMode string,
	scoped bool,
	p authctx.Principal,
	batchSize int,
) ([]*corev1.Slice, error) {
	account, err := NormalizeSlug(rawAccount, "account")
	if err != nil {
		return nil, err
	}
	if scoped && len(p.SliceIDs) == 0 {
		return nil, nil
	}
	if batchSize <= 0 {
		batchSize = defaultReadableSliceBatchSize
	}
	authorizer := authz.New(auth)
	var (
		out   []*corev1.Slice
		after = ""
	)
	for {
		batch, next, err := slices.ListSorted(ctx, account, visibilityMode, subjectID, after, batchSize, true, "")
		if err != nil {
			return nil, GRPCError(err)
		}
		for _, sl := range batch {
			if sl == nil {
				continue
			}
			if scoped && (!p.AllowsSlice(sl.GetId()) || authorizer.Authorize(ctx, subjectID, sl, authz.ActionRead) != nil) {
				continue
			}
			out = append(out, sl)
		}
		if next == "" || next == after {
			break
		}
		after = next
	}
	return out, nil
}
