package service

import (
	"context"

	"gitslice.io/gitslice/server/service/internal/svckit"
)

type subjectUsernameStore = svckit.SubjectUsernameStore
type subjectLookupStore = svckit.SubjectLookupStore
type roleAndSubjectStore = svckit.RoleAndSubjectStore

// subjectDirectory centralizes single-subject and batch username resolution
// across service handlers.
type subjectDirectory struct {
	dir svckit.SubjectDirectory
}

func newSubjectDirectory(auth subjectUsernameStore) subjectDirectory {
	return subjectDirectory{dir: svckit.NewSubjectDirectory(auth)}
}

func (d subjectDirectory) usernames(ctx context.Context, subjectIDs ...string) (map[string]string, error) {
	return d.dir.Usernames(ctx, subjectIDs...)
}

func (d subjectDirectory) username(ctx context.Context, subjectID string) (string, error) {
	return d.dir.Username(ctx, subjectID)
}

func (d subjectDirectory) usernameOrID(ctx context.Context, subjectID string) (string, error) {
	return d.dir.UsernameOrID(ctx, subjectID)
}

func (d subjectDirectory) bestEffortUsername(ctx context.Context, subjectID string) string {
	return d.dir.BestEffortUsername(ctx, subjectID)
}

func (d subjectDirectory) bestEffortUsernames(ctx context.Context, subjectIDs ...string) map[string]string {
	return d.dir.BestEffortUsernames(ctx, subjectIDs...)
}
