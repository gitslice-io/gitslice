package storage

import (
	"context"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type AuthStore interface {
	RoleLookupStore
	APIKeyStore
	AccountGroupStore
	GitHubIdentityStore

	StartCliLogin(ctx context.Context) (code string, expiresAt time.Time, err error)
	CompleteCliLogin(ctx context.Context, code, subjectID string) error
	PollCliLogin(ctx context.Context, code string) (status, token, subjectID string, err error)
	CreateSession(ctx context.Context, subjectID string, ttl time.Duration) (token string, expiresAt time.Time, err error)
	RevokeSession(ctx context.Context, token string) error
	EnsureExternalSubject(ctx context.Context, provider, externalID, email string) (string, error)
	ExternalIdentity(ctx context.Context, subjectID string) (provider, externalID string, err error)
	SetVerifiedEmails(ctx context.Context, subjectID, source string, emails []string) error
	VerifiedEmails(ctx context.Context, subjectID string) ([]string, error)
	ListPendingClaims(ctx context.Context, subjectID string) ([]PendingClaim, error)
	AcceptClaim(ctx context.Context, subjectID, agentSubjectID string) (account string, err error)
	ListOwnedAgents(ctx context.Context, subjectID string) ([]OwnedAgent, error)
	UsernameAvailable(ctx context.Context, username string) (available bool, normalized string, reason string, err error)
	ChooseUsername(ctx context.Context, subjectID, username string) (account string, err error)
	UsernamesForSubjects(ctx context.Context, subjectIDs []string) (map[string]string, error)
	RegisterAgent(ctx context.Context, in RegisterAgentInput) (*RegisteredAgent, error)
	CreateDelegatedAgent(ctx context.Context, in CreateDelegatedAgentInput) (*CreateDelegatedAgentResult, error)
	EnrollAgent(ctx context.Context, in EnrollAgentInput) (*EnrollAgentResult, error)
	CreateAgentInvite(ctx context.Context, in CreateAgentInviteInput) (*CreateAgentInviteResult, error)
	ListAgentInvites(ctx context.Context, actorID string) ([]AgentInvite, error)
	RevokeAgentInvite(ctx context.Context, actorID, inviteID string) error
	JoinAgentInvite(ctx context.Context, in JoinAgentInviteInput) (*JoinAgentInviteResult, error)
	EnsureAccountMember(ctx context.Context, subjectID, accountSlug string) error
	ListSubjectAccountSlugs(ctx context.Context, subjectID string) ([]string, error)
	SubjectIDForUsername(ctx context.Context, username string) (string, error)
	SubjectsByIDs(ctx context.Context, subjectIDs []string) (map[string]Subject, error)
	AccountKind(ctx context.Context, accountSlug string) (string, error)
	AccountDefaultTargetRef(ctx context.Context, accountSlug string) (string, error)
	CreateOrganization(ctx context.Context, slug string, ownerSubjectIDs []string, createdBy string) error
	ListAccountMembers(ctx context.Context, accountSlug string) ([]AccountMember, error)
	SetAccountMemberRole(ctx context.Context, accountSlug, subjectID, role string) error
	RemoveAccountMember(ctx context.Context, accountSlug, subjectID string) error
	CountOrganizationsCreatedBy(ctx context.Context, subjectID string) (int, error)
	UpsertAccountInvitation(ctx context.Context, accountSlug, subjectID, role, invitedBy string) (*AccountInvitation, error)
	ListAccountInvitations(ctx context.Context, accountSlug string) ([]AccountInvitation, error)
	ListSubjectInvitations(ctx context.Context, subjectID string) ([]AccountInvitation, error)
	GetAccountInvitation(ctx context.Context, accountSlug, subjectID string) (*AccountInvitation, error)
	AcceptAccountInvitation(ctx context.Context, accountSlug, subjectID string) (string, error)
	DeleteAccountInvitation(ctx context.Context, accountSlug, subjectID string) error
	GetAccountProfile(ctx context.Context, accountSlug string) (*AccountProfile, error)
	UpdateAccountProfile(ctx context.Context, accountSlug string, profile AccountProfile) (*AccountProfile, error)
	SetAccountAvatar(ctx context.Context, accountSlug, avatarKey string) (string, error)
}

type BlobStore interface {
	Upsert(ctx context.Context, blobID, contentHash string, size int64, storageLocation string) error
	UpsertMany(ctx context.Context, blobs []BlobUpsert) error
	GetByID(ctx context.Context, blobID string) (*corev1.BlobRecord, error)
	GetByIDs(ctx context.Context, blobIDs []string) (map[string]*corev1.BlobRecord, error)
	GetByContentHash(ctx context.Context, hashes []string) ([]*corev1.BlobRecord, error)
	AssociateSlices(ctx context.Context, sliceID string, contentHashes []string) error
	SliceAssociations(ctx context.Context, sliceID string, contentHashes []string) (map[string]bool, error)
	PathsByContentHash(ctx context.Context, contentHashes []string) (map[string][]string, error)
	SetGitBlobIDs(ctx context.Context, ids map[string]string) error
	GitBlobIDs(ctx context.Context, contentHashes []string) (map[string]string, error)
	ListMissingGitBlobIDs(ctx context.Context, limit int) ([]*corev1.BlobRecord, error)
	BlobsByGitIDs(ctx context.Context, gitBlobIDs []string) (map[string]*corev1.BlobRecord, error)
}

type ChangesetStore interface {
	StackStore
	ChangesetReviewStore

	Create(ctx context.Context, subjectID string, req *corev1.CreateChangesetRequest) (*corev1.Changeset, error)
	Get(ctx context.Context, changesetID string) (*corev1.Changeset, error)
	// AuthoringSlicesByIDs resolves authoring slices for canonical changeset IDs
	// without hydrating patchsets, object-store payloads, conversation summaries,
	// or approvals. Missing IDs are omitted; existing changesets with no
	// authoring slice map to nil.
	AuthoringSlicesByIDs(ctx context.Context, changesetIDs []string) (map[string]*corev1.SliceRef, error)
	List(ctx context.Context, filter ChangesetListFilter) ([]*corev1.Changeset, string, error)
	AuthoringSlicesForTree(ctx context.Context, rootTreeID string) ([]*corev1.SliceRef, error)
	AddPatchset(ctx context.Context, changesetID, expectedCurrentPatchsetID string, patchset *corev1.Patchset) (*corev1.Patchset, error)
	Approve(ctx context.Context, changesetID, subjectID string) (*corev1.ApproveChangesetResponse, error)
	CopyApprovals(ctx context.Context, changesetID, fromPatchsetID, toPatchsetID string) error
	ApprovalSubjects(ctx context.Context, changesetID, patchsetID string) ([]string, error)
	Submit(ctx context.Context, changesetID, expectedCurrentPatchsetID string) (*corev1.SubmitChangesetResponse, error)
	SubmitChangeset(ctx context.Context, in SubmitInput) (*corev1.SubmitChangesetResponse, error)
	RecordSubmitBlockedReason(ctx context.Context, changesetID, expectedCurrentPatchsetID, reason string) error
	PublishPending(ctx context.Context, limit int) (int, error)
	PublishPendingForRef(ctx context.Context, targetRef string, limit int) (int, error)
	ListPendingPublishRefs(ctx context.Context, limit int) ([]string, error)
	PublishGitImportBatch(ctx context.Context, in GitImportBatchInput) ([]GitImportPublishedCommit, error)
	PendingPublishDepth(ctx context.Context) (int, error)
	MarkSubmittedFromExternal(ctx context.Context, changesetID, commitID string) (bool, error)
	Abandon(ctx context.Context, changesetID string) error
	UpdateInfo(ctx context.Context, changesetID string, title, description *string) (*corev1.Changeset, error)
	AddCollaborator(ctx context.Context, changesetID, subjectID, addedBy string) (*corev1.Changeset, error)
	RemoveCollaborator(ctx context.Context, changesetID, subjectID string) (*corev1.Changeset, error)
	Handoff(ctx context.Context, changesetID, newAuthorSubjectID string) (*corev1.Changeset, error)
	UpsertPatchsetConversation(ctx context.Context, rec PatchsetConversationRecord) (*corev1.PatchsetConversationSummary, error)
	GetPatchsetConversationRecord(ctx context.Context, changesetID, patchsetID string) (*PatchsetConversationRecord, error)
	DeletePatchsetConversation(ctx context.Context, changesetID, patchsetID string) error
}

type CreateReviewThreadInput struct {
	ChangesetID     string
	PatchsetID      string
	Path            string
	Side            string
	StartLine       int32
	EndLine         int32
	AuthorSubjectID string
	Body            string
	Suggestion      string
	Severity        string
	ReproPatch      string
}

type ReplyReviewThreadInput struct {
	ChangesetID     string
	ThreadID        string
	AuthorSubjectID string
	Body            string
	Suggestion      string
}

type SubmitReviewInput struct {
	ChangesetID string
	SubjectID   string
	Verdict     string // "approved", "changes_requested", or "commented"
	Body        string
}

type ChangesetPatchsetRef struct {
	ChangesetID string
	PatchsetID  string
}

type ChangesetReviewCounts struct {
	TotalThreads      int32
	UnresolvedThreads int32
	TotalReviews      int32
	ChangesRequested  int32
}

// ChangesetReviewLoop persists autonomous multi-agent review loop state for a changeset.
type ChangesetReviewLoop struct {
	ChangesetID            string
	Status                 string // active | paused | converged | escalated | stopped
	Round                  int32
	MaxRounds              int32
	SeverityGate           string // p0 | p1 | p2 | all
	LastReviewedPatchsetID string
	AuthorWorkflowID       string
	ReviewerWorkflowIDs    []string
	EscalationReason       string
	StartedBySubjectID     string
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// ChangesetReviewStore persists inline/general review threads, comments,
// formal review verdicts, turn-taking state, and autonomous review loops.
type ChangesetReviewStore interface {
	ListReviewThreads(ctx context.Context, changesetID, status string) ([]*corev1.ReviewThread, error)
	CreateReviewThread(ctx context.Context, in CreateReviewThreadInput) (*corev1.ReviewThread, error)
	ReplyReviewThread(ctx context.Context, in ReplyReviewThreadInput) (*corev1.ReviewComment, error)
	SetReviewThreadStatus(ctx context.Context, changesetID, threadID, status, actorSubjectID, addressedInPatchsetID string) (*corev1.ReviewThread, error)
	SubmitChangesetReview(ctx context.Context, in SubmitReviewInput) (*corev1.ChangesetReview, error)
	ListChangesetReviews(ctx context.Context, changesetID string) ([]*corev1.ChangesetReview, error)
	ReviewSummaryCountsByChangesets(ctx context.Context, refs []ChangesetPatchsetRef) (map[string]ChangesetReviewCounts, error)
	UpsertReviewLoop(ctx context.Context, loop ChangesetReviewLoop) (*ChangesetReviewLoop, error)
	GetReviewLoop(ctx context.Context, changesetID string) (*ChangesetReviewLoop, error)
	SetChangesetTurnState(ctx context.Context, changesetID, waitingOn string, requestedReviewers []string) error
}

// DiffChangesetLoader is optionally implemented by ChangesetStore backends to
// load a changeset for DiffChangeset while hydrating offloaded patchset
// payloads only for the selected diff endpoints (skipping approvals,
// conversation summaries, and unrelated patchsets).
type DiffChangesetLoader interface {
	GetForDiff(ctx context.Context, changesetID, fromSelector, toSelector string) (*corev1.Changeset, error)
}

type DerivedIndexStore interface {
	ProcessOutbox(ctx context.Context, limit int) (OutboxProcessResult, error)
	OutboxDepth(ctx context.Context) (int, error)
	WaitForOutboxDrain(ctx context.Context) error
	RebuildDerivedIndexes(ctx context.Context, targetRef string) error
}

type RepositoryStore interface {
	GetRef(ctx context.Context, name string) (*corev1.Ref, error)
	EnsureAccountRef(ctx context.Context, account string) (targetRef string, headCommitID string, err error)
	ListUnprocessedOutboxRefs(ctx context.Context, limit int) ([]string, error)
	RootTreeForCommit(ctx context.Context, commitID string) (string, error)
	HasCommitWithRootTree(ctx context.Context, rootTreeID string) (bool, error)
	GetFileAtTree(ctx context.Context, rootTreeID, p string) (*FileEntry, error)
	GetEntryAtTree(ctx context.Context, rootTreeID, p string) (*TreeEntry, error)
	ListDirectoryAtTree(ctx context.Context, rootTreeID, p string) ([]TreeEntry, error)
	ListTreeAtTree(ctx context.Context, rootTreeID, p string) ([]TreeEntry, error)
	WalkTreeAtTree(ctx context.Context, rootTreeID, prefix, afterPath string, visit func(TreeEntry) (bool, error)) error
	ReadSubtreeAtTree(ctx context.Context, rootTreeID, p string, opts SubtreeOptions) (*SubtreeResult, error)
	DiffTreeAtTree(ctx context.Context, oldRootTreeID, newRootTreeID, p string) (changed []TreeEntry, removed []string, err error)
	GetOrCreateGitImport(ctx context.Context, subjectID, source, mountPath string, sliceRef *corev1.SliceRef, sliceID, targetRef, mode string, totalCommits int) (*GitImportRecord, error)
	GetGitImport(ctx context.Context, source, mountPath, sliceID, targetRef, mode string) (*GitImportRecord, error)
	GetGitImportByID(ctx context.Context, importID string) (*GitImportRecord, error)
	ListGitImportsByMount(ctx context.Context, mountPath, targetRef string) ([]GitImportRecord, error)
	ResumeGitImport(ctx context.Context, importID string, totalCommits int) (*GitImportRecord, error)
	ListGitImportCommits(ctx context.Context, importID string) ([]GitImportedCommitRecord, error)
	RecordGitImportCommit(ctx context.Context, record GitImportedCommitRecord) error
	GitImportsForCommits(ctx context.Context, nativeCommitIDs []string) (map[string]GitImportedCommitRecord, error)
	ChangesetsForCommits(ctx context.Context, commitIDs []string) (map[string]string, error)
	CompleteGitImport(ctx context.Context, importID, finalNativeCommitID string) error
	FailGitImport(ctx context.Context, importID string) error
	GetCommit(ctx context.Context, commitID string) (*corev1.Commit, error)
	GetCommits(ctx context.Context, commitIDs []string) (map[string]*corev1.Commit, error)
	ResolveCommitCandidates(ctx context.Context, filter CommitResolveFilter) ([]*corev1.Commit, error)
	ListCommitPage(ctx context.Context, refName string, limit int, pageToken string) (*CommitListPage, error)
	ListCommitChain(ctx context.Context, refName, stopCommitID string, prefixes []string) (*CommitChain, error)
	CommitAncestry(ctx context.Context, startCommitID string, limit int) ([]string, error)
	ListCommitPageByPathPrefixes(ctx context.Context, refName string, prefixes []string, limit int, pageToken string) (*CommitListPage, error)
	ListCommitPageByEntityRefs(ctx context.Context, refName string, refs []HistoryEntityRef, limit int, pageToken string) (*CommitListPage, error)
	ListCommitPageByEntityRefsOrPathPrefixes(ctx context.Context, refName string, refs []HistoryEntityRef, prefixes []string, limit int, pageToken string) (*CommitListPage, error)
	CurrentPathEntitiesByPrefixes(ctx context.Context, refName string, prefixes []string) ([]CurrentPathEntity, error)
	CurrentPathEntitiesByPrefixesLimited(ctx context.Context, refName string, prefixes []string, limit int) ([]CurrentPathEntity, error)
	CurrentPathEntitiesByPaths(ctx context.Context, refName string, paths []string) ([]CurrentPathEntity, error)
	ExpandEntityLineage(ctx context.Context, refs []HistoryEntityRef, maxDepth int) ([]HistoryEntityRef, error)
	FileChanges(ctx context.Context, refName string, commitIDs []string) ([]FileChange, error)
	GetFile(ctx context.Context, commitID, p string) (*FileEntry, error)
	GetEntry(ctx context.Context, commitID, p string) (*TreeEntry, error)
	ListDirectory(ctx context.Context, commitID, p string) ([]TreeEntry, error)
	ListFiles(ctx context.Context, commitID, prefix string) ([]FileEntry, error)
	EnsureDirectories(ctx context.Context, subjectID string, dirPaths []string, message string) ([]string, error)
}

type SliceStore interface {
	SliceSecretStore
	SliceMemberStore
	SliceTagStore

	Create(ctx context.Context, subjectID string, ref *corev1.SliceRef, includedPaths []string, visibility string, requiredApprovals int32) (*corev1.Slice, error)
	CreateDefinition(ctx context.Context, subjectID string, ref *corev1.SliceRef, definition *corev1.SliceDefinition) (*corev1.Slice, error)
	ValidateSliceDefinition(ref *corev1.SliceRef, definition *corev1.SliceDefinition) (*corev1.SliceDefinition, error)
	Get(ctx context.Context, sliceID string) (*corev1.Slice, error)
	ListSorted(ctx context.Context, account, visibilityMode, subjectID, afterCursor string, limit int, includeArchived bool, sortOrder SliceSort) (slices []*corev1.Slice, nextCursor string, err error)
	ListDefinitionVersions(ctx context.Context, sliceID string, limit int) ([]*corev1.SliceDefinitionVersion, error)
	UpdateDefinition(ctx context.Context, subjectID, sliceID, expectedHash string, definition *corev1.SliceDefinition) (*corev1.SliceDefinition, error)
	Delete(ctx context.Context, sliceID string) error
	Retire(ctx context.Context, sliceID string) error
	ChangesetCounts(ctx context.Context, sliceID string) (total, open int, err error)
	ResolveRetired(ctx context.Context, ref *corev1.SliceRef) (*corev1.Slice, error)
	Rename(ctx context.Context, sliceID, newName string) (*corev1.Slice, error)
	SetArchived(ctx context.Context, sliceID string, archived bool) (*corev1.Slice, error)
	SetDescription(ctx context.Context, sliceID, description string) (*corev1.Slice, error)
	SetMergeOnSubmit(ctx context.Context, sliceID string, enabled bool) (*corev1.Slice, error)
	SetMergeQueueMode(ctx context.Context, sliceID, mode string) (*corev1.Slice, error)
	CoveringIDsByPath(ctx context.Context, paths []string) (map[string][]string, error)
}

// AllSliceLister is optionally implemented by SliceStore backends to enumerate
// every slice across all accounts (used by server-side migrations).
type AllSliceLister interface {
	ListAllSlices(ctx context.Context, includeArchived bool) ([]*corev1.Slice, error)
}

type RunnerStore interface {
	RegisterRunner(ctx context.Context, in RunnerInput) (*corev1.Runner, error)
	SetRunnerStatus(ctx context.Context, runnerID, status string) error
	SetRunnerStandby(ctx context.Context, runnerID string, until time.Time) error
	GetRunner(ctx context.Context, runnerID string) (*corev1.Runner, error)
	GetRunnersByIDs(ctx context.Context, runnerIDs []string) (map[string]*corev1.Runner, error)
	ListRunners(ctx context.Context, subjectID string) ([]*corev1.Runner, error)
	ListRunnersForAccounts(ctx context.Context, accounts []string) ([]*corev1.Runner, error)
	RunnerSubject(ctx context.Context, runnerID string) (string, error)
	RunnerSubjects(ctx context.Context, runnerIDs []string) (map[string]string, error)
	RenameRunner(ctx context.Context, runnerID, displayName string) (*corev1.Runner, error)
	SetRunnerLabels(ctx context.Context, runnerID string, labels []string) (*corev1.Runner, error)
	ExposeRunner(ctx context.Context, runnerID, sliceID, exposedBy string) error
	UnexposeRunner(ctx context.Context, runnerID, sliceID string) error
	RunnerExposedTo(ctx context.Context, runnerID, sliceID string) (bool, error)
	ListRunnerExposures(ctx context.Context, runnerIDs []string) (map[string][]string, error)
	ListRunnersExposedToSlice(ctx context.Context, sliceID string) ([]*corev1.Runner, error)
	ListRunnersExposedToSlices(ctx context.Context, sliceIDs []string) ([]*corev1.Runner, error)
	GetAccountRunnerPool(ctx context.Context, account string) (runnerIDs []string, runnerNames []string, err error)
	SetAccountRunnerPool(ctx context.Context, account string, runnerIDs []string) (ids []string, names []string, err error)
	ListAccountsByRunnerPool(ctx context.Context, runnerIDs []string) (map[string][]string, error)
	GetSliceRunnerPool(ctx context.Context, sliceID string) (runnerIDs []string, runnerNames []string, err error)
	SetSliceRunnerPool(ctx context.Context, sliceID string, runnerIDs []string) (ids []string, names []string, err error)
	ListSliceIDsByRunnerPool(ctx context.Context, runnerIDs []string) (map[string][]string, error)
}

// ObjectGCBackend is optionally implemented by storage backends that support
// online reachable-graph mark-and-sweep garbage collection over the object store.
type ObjectGCBackend interface {
	RunObjectGC(ctx context.Context, objects objectstore.Store, opts ObjectGCOptions) (ObjectGCStats, error)
}
