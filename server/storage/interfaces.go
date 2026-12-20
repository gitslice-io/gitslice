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
	List(ctx context.Context, filter ChangesetListFilter) ([]*corev1.Changeset, string, error)
	AuthoringSlicesForTree(ctx context.Context, rootTreeID string) ([]*corev1.SliceRef, error)
	AddPatchset(ctx context.Context, changesetID, expectedCurrentPatchsetID string, patchset *corev1.Patchset) (*corev1.Patchset, error)
	Approve(ctx context.Context, changesetID, subjectID string) (*corev1.ApproveChangesetResponse, error)
	CopyApprovals(ctx context.Context, changesetID, fromPatchsetID, toPatchsetID string) error
	ApprovalSubjects(ctx context.Context, changesetID, patchsetID string) ([]string, error)
	ReportCheckResult(ctx context.Context, changesetID, subjectID, checkName, status string) (*corev1.ReportCheckResultResponse, error)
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
	UnresolvedThreads int32
	ChangesRequested  int32
}

// ChangesetReviewStore persists inline/general review threads, comments, and
// formal review verdicts (approved, changes_requested, commented).
type ChangesetReviewStore interface {
	ListReviewThreads(ctx context.Context, changesetID, status string) ([]*corev1.ReviewThread, error)
	CreateReviewThread(ctx context.Context, in CreateReviewThreadInput) (*corev1.ReviewThread, error)
	ReplyReviewThread(ctx context.Context, in ReplyReviewThreadInput) (*corev1.ReviewComment, error)
	SetReviewThreadStatus(ctx context.Context, changesetID, threadID, status, actorSubjectID string) (*corev1.ReviewThread, error)
	SubmitChangesetReview(ctx context.Context, in SubmitReviewInput) (*corev1.ChangesetReview, error)
	ListChangesetReviews(ctx context.Context, changesetID string) ([]*corev1.ChangesetReview, error)
	ReviewSummaryCountsByChangesets(ctx context.Context, refs []ChangesetPatchsetRef) (map[string]ChangesetReviewCounts, error)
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
	SetCIDaemons(ctx context.Context, sliceID string, daemonIDs []string) (*corev1.Slice, error)
	ListByCIDaemon(ctx context.Context, daemonIDs []string) ([]*corev1.Slice, error)
	AccountCIDaemons(ctx context.Context, account string) (daemonIDs []string, daemonNames []string, err error)
	SetAccountCIDaemons(ctx context.Context, account string, daemonIDs []string) (ids []string, names []string, err error)
	ListAccountsByCIDaemon(ctx context.Context, daemonIDs []string) (map[string][]string, error)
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

type CheckStore interface {
	CreateCheckRun(ctx context.Context, in CheckRunInput) (*corev1.CheckRun, error)
	GetCheckRun(ctx context.Context, runID string) (*corev1.CheckRun, error)
	ListCheckRuns(ctx context.Context, changesetID, patchsetID string) ([]*corev1.CheckRun, error)
	ListRunsByDaemonStatus(ctx context.Context, daemonID, status string) ([]*corev1.CheckRun, error)
	ListDaemonCheckRunsSince(ctx context.Context, daemonIDs []string, since time.Time, limit int) ([]*corev1.CheckRun, error)
	CancelOpenCheckRunsBeforePatchset(ctx context.Context, changesetID, currentPatchsetID string) ([]*corev1.CheckRun, error)
	UpdateCheckRunStatus(ctx context.Context, runID, status string, exitCode int32, summary string) (*corev1.CheckRun, error)
	SetCheckRunMetrics(ctx context.Context, runID string, metrics *corev1.RunMetrics) error
	AppendCheckRunLog(ctx context.Context, runID string, seq int64, stream, chunk string) (inserted bool, err error)
	ListCheckRunLogs(ctx context.Context, runID string, afterSeq int64) ([]*corev1.CheckRunLog, error)
	SetCheckRunDetails(ctx context.Context, runID string, details CheckRunDetails) (*corev1.CheckRun, error)
	AllowPatchsetSecrets(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (allowance PatchsetSecretAllowance, created bool, err error)
	GetPatchsetSecretAllowance(ctx context.Context, changesetID, patchsetID string) (PatchsetSecretAllowance, error)
	ApprovePatchsetCI(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (allowance PatchsetCIAllowance, created bool, err error)
	GetPatchsetCIAllowance(ctx context.Context, changesetID, patchsetID string) (PatchsetCIAllowance, error)
	ClaimCheckRuns(ctx context.Context, daemonID, instance string, limit int, lease time.Duration) ([]*corev1.CheckRun, error)
	ListClaimedCheckRuns(ctx context.Context, instance string) ([]*corev1.CheckRun, error)
	RenewCheckRunClaim(ctx context.Context, runID, instance string, lease time.Duration) error
	RenewCheckRunClaims(ctx context.Context, instance string, lease time.Duration) error
	ReleaseCheckRunClaims(ctx context.Context, instance string) error
	CountUnclaimedCheckRuns(ctx context.Context, daemonID string) (int, error)
	HasPendingCheckRuns(ctx context.Context, daemonID, instance string) (bool, error)
	TakeLapsedCheckRuns(ctx context.Context, limit int) ([]*corev1.CheckRun, error)
	ListStrandedCheckRuns(ctx context.Context, minAge time.Duration) ([]*corev1.CheckRun, error)
	ReassignCheckRun(ctx context.Context, runID, fromDaemon, toDaemon string) (bool, error)
}

// CheckRunStatusRow is the minimal per-check projection needed to build a
// ChangesetCheckSummary for list views without scanning logs or annotations.
type CheckRunStatusRow struct {
	PatchsetID string
	CheckName  string
	Status     string
	Provenance string
}

// BatchCheckRunSummaryStore is optionally implemented by CheckStore backends to
// fetch non-superseded check run statuses for many patchsets in one query.
type BatchCheckRunSummaryStore interface {
	ListCheckRunStatusesByPatchsets(ctx context.Context, patchsetIDs []string) (map[string][]CheckRunStatusRow, error)
}

type AgentStore interface {
	RegisterDaemon(ctx context.Context, in AgentDaemonInput) (*corev1.AgentDaemon, error)
	SetDaemonStatus(ctx context.Context, daemonID, status string) error
	SetDaemonStandby(ctx context.Context, daemonID string, until time.Time) error
	GetDaemon(ctx context.Context, daemonID string) (*corev1.AgentDaemon, error)
	GetDaemonsByIDs(ctx context.Context, daemonIDs []string) (map[string]*corev1.AgentDaemon, error)
	ListDaemons(ctx context.Context, subjectID string) ([]*corev1.AgentDaemon, error)
	ListDaemonsForAccounts(ctx context.Context, accounts []string) ([]*corev1.AgentDaemon, error)
	DaemonSubject(ctx context.Context, daemonID string) (string, error)
	DaemonSubjects(ctx context.Context, daemonIDs []string) (map[string]string, error)
	RenameDaemon(ctx context.Context, daemonID, displayName string) (*corev1.AgentDaemon, error)
	SetDaemonLabels(ctx context.Context, daemonID string, labels []string) (*corev1.AgentDaemon, error)
	ExposeDaemon(ctx context.Context, daemonID, sliceID, exposedBy string) error
	UnexposeDaemon(ctx context.Context, daemonID, sliceID string) error
	DaemonExposedTo(ctx context.Context, daemonID, sliceID string) (bool, error)
	ListDaemonExposures(ctx context.Context, daemonIDs []string) (map[string][]string, error)
	ListDaemonsExposedToSlice(ctx context.Context, sliceID string) ([]*corev1.AgentDaemon, error)
	ListDaemonsExposedToSlices(ctx context.Context, sliceIDs []string) ([]*corev1.AgentDaemon, error)
}

// ObjectGCBackend is optionally implemented by storage backends that support
// online reachable-graph mark-and-sweep garbage collection over the object store.
type ObjectGCBackend interface {
	RunObjectGC(ctx context.Context, objects objectstore.Store, opts ObjectGCOptions) (ObjectGCStats, error)
}
