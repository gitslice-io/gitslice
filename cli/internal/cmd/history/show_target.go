package history

import (
	"errors"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// LooksLikeChangesetID reports whether gs show's argument can only be a
// changeset: a full cs_ id or a /cs/ link.
func LooksLikeChangesetID(arg string) bool {
	arg = strings.TrimSpace(arg)
	return strings.HasPrefix(arg, "cs_") || strings.Contains(arg, "/cs/")
}

// CommitNotFound reports whether resolving gs show's argument as a commit
// found none, so it may name a changeset instead.
func CommitNotFound(err error) bool {
	if clibase.IsUserErrorCode(err, "invalid_commit_id") || clibase.IsUserErrorCode(err, "not_found") {
		return true
	}
	var cmdErr clibase.Error
	if errors.As(err, &cmdErr) && cmdErr.Cause != nil {
		err = cmdErr.Cause
	}
	return grpcstatus.Code(err) == codes.NotFound
}
