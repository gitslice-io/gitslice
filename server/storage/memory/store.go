package memory

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

type Stores struct {
	Auth          *AuthStore
	Blobs         *BlobStore
	Changesets    *ChangesetStore
	Repository    *RepositoryStore
	Slices        *SliceStore
	Objects       *ObjectStore
	Agents        *AgentStore
	Checks        *CheckStore
	Events        *EventStore
	DomainEvents  *DomainEventStore
	Automations   *AutomationStore
	Issues        *IssueStore
	Releases      *ReleaseStore
	CodeIntel     *CodeIntelStore
	Notifications *NotificationStore
	Caches        *CacheStore
	Projectors    *ProjectorStore
	Blames        *BlameStore
	GitMirrors    *GitMirrorStore
	Coordinator   *LeaseStore

	backend *backend
}

type backend struct {
	mu   sync.Mutex
	next int64

	subjects         map[string]storage.Subject
	accountMembers   map[string]map[string]string
	personalAccounts map[string]string
	// sliceMembers maps a slice id to its members' roles, by subject.
	sliceMembers map[string]map[string]memSliceMember
	// sliceGroupMembers maps a slice id to its group roles, by group id.
	sliceGroupMembers map[string]map[string]memSliceGroupMember
	accountGroups     map[string]*memAccountGroup
	accountGroupKeys  map[string]string
	issues            map[string]*memIssueRecord
	issueComments     map[string][]*corev1.IssueComment
	issueLinks        []memIssueLink
	releases          map[string]*memReleaseRecord
	releaseAssets     map[string][]*storage.ReleaseAssetRecord
	codeIntelIndexes  map[string]*storage.CodeIntelIndexRecord
	notifications     map[string]storage.Notification
	cacheSnapshots    map[string]*memCacheSnapshot
	// blameSnapshots maps a commit id, then a path, to a blame snapshot.
	blameSnapshots map[string]map[string]storage.BlameSnapshot
	events         []*memEvent
	domainEvents   []storage.DomainEvent
	domainEventSeq int64
	// orgAccounts records which account slugs are organizations.
	orgAccounts map[string]bool
	// orgCreators records who created each organization.
	orgCreators map[string]string
	// invitations holds pending invitations, by account slug then subject.
	invitations map[string]map[string]storage.AccountInvitation
	// profiles holds account profiles by slug (only those set).
	profiles         map[string]storage.AccountProfile
	sessions         map[string]string
	cliLoginSessions map[string]cliLoginSession
	// apiKeys maps a hashed API key to its owning subject.
	apiKeys map[string]string
	// apiKeyRecords describes each key by id; the hash is its key in apiKeys.
	apiKeyRecords map[string]*memoryAPIKey
	// agentRegistrations maps an agent subject id to its registration.
	agentRegistrations map[string]agentRegistration
	enrolledAgentNames map[string]string
	// agentInvites maps invite id -> invite record, and agentInviteByHash maps token hash -> invite id.
	agentInvites      map[string]*memAgentInvite
	agentInviteByHash map[string]string
	// externalIdentities maps a subject id to its identity provider record.
	externalIdentities map[string]externalIdentity
	// verifiedEmails maps subject id -> email -> source.
	verifiedEmails map[string]map[string]string
	// githubIdentities maps subject id -> host -> record with token.
	githubIdentities map[string]map[string]storage.GitHubIdentityWithToken

	blobs      map[string]*corev1.BlobRecord
	blobSlices map[string]map[string]struct{}
	gitBlobIDs map[string]string // content hash → Git blob id
	objects    map[string][]byte

	refs        map[string]*corev1.Ref
	commits     map[string]*corev1.Commit
	commitFiles map[string]map[string]storage.FileEntry
	commitDirs  map[string]map[string]struct{}

	slices                  map[string]*corev1.Slice
	sliceRefs               map[string]string
	sliceAliases            map[string]string // earlier name -> slice id
	retiredSlices           map[string]bool
	sliceDefinitionVersions map[string][]*corev1.SliceDefinitionVersion
	sliceTags               map[string]map[string]storage.SliceTag
	accountCIDaemons        map[string][]string
	secrets                 map[string]*memorySecret

	changesets            map[string]*corev1.Changeset
	patchsetConversations map[string]storage.PatchsetConversationRecord
	reviewThreads         map[string][]*corev1.ReviewThread
	changesetReviews      map[string][]*corev1.ChangesetReview
	submitBlockedCodes    map[string]storage.SubmitBlockCode
	stacks                map[string]*corev1.ChangesetStack
	previewFiles          map[string]map[string]storage.FileEntry
	previewDirs           map[string]map[string]struct{}
	pendingAcceptedAt     map[string]time.Time
	pendingSequence       map[string]int64
	nextPendingSeq        int64
	approvals             map[string]map[string]struct{}
	checkResults          map[string]map[string]string

	imports         map[string]*storage.GitImportRecord
	importsByKey    map[string]string
	importedCommits map[string][]storage.GitImportedCommitRecord

	entitiesByPath map[string]storage.CurrentPathEntity
	entityChanges  map[string][]storage.HistoryEntityRef

	agentDaemons     map[string]*corev1.AgentDaemon
	daemonStandby    map[string]time.Time
	agentDaemonOwner map[string]string          // daemon id -> the subject that registered it
	daemonExposures  map[string]map[string]bool // daemon id -> ids of the slices it is exposed to

	checkRuns               map[string]*corev1.CheckRun
	checkRunClaims          map[string]memoryCheckRunClaim
	checkRunSupersededBy    map[string]string
	checkRunLogs            map[string][]*corev1.CheckRunLog
	patchsetSecretAllowance map[string]storage.PatchsetSecretAllowance
	patchsetCIAllowance     map[string]storage.PatchsetCIAllowance
	workerLeases            map[string]workerLeaseRecord
	perAccountRefs          bool
	freezeGlobalRef         bool
	accountDefaultRefs      map[string]string
}

// SetPerAccountRefs enables or disables automatic per-account ref provisioning
// on newly created accounts.
func (s *Stores) SetPerAccountRefs(enabled bool) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.perAccountRefs = enabled
}

// SetFreezeGlobalRef enables or disables the read-only write freeze on
// physical refs/global/main.
func (s *Stores) SetFreezeGlobalRef(enabled bool) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.freezeGlobalRef = enabled
}

// FreezeGlobalRef reports whether physical refs/global/main is frozen read-only.
func (s *Stores) FreezeGlobalRef() bool {
	if s == nil || s.backend == nil {
		return false
	}
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	return s.backend.freezeGlobalRef
}

func (b *backend) checkGlobalRefFreezeLocked(op, targetRef string) error {
	if b == nil || !b.freezeGlobalRef {
		return nil
	}
	normalized := strings.TrimSpace(targetRef)
	if normalized == "" {
		normalized = storage.DefaultTargetRef
	}
	if normalized != storage.DefaultTargetRef {
		return nil
	}
	return fmt.Errorf("%w: %s cannot mutate %s", storage.ErrGlobalRefFrozen, op, normalized)
}

type cliLoginSession struct {
	status       string
	subjectID    string
	sessionToken string
	expiresAt    time.Time
}

type agentRegistration struct {
	account    string
	ownerEmail string
	createdAt  time.Time
	claimedBy  string
	claimedAt  time.Time
	// registrationTokenHash identifies a retryable registration; empty if the
	// client sent no token.
	registrationTokenHash string
	requestedSliceAccount string
	requestedSliceSlug    string
	requestedSliceRole    string
}

type memAgentInvite struct {
	invite     storage.AgentInvite
	tokenHash  string
	consumedBy string
}

type externalIdentity struct {
	provider   string
	externalID string
}

type AuthStore struct{ b *backend }

type BlobStore struct{ b *backend }

type ChangesetStore struct{ b *backend }

type RepositoryStore struct{ b *backend }

type SliceStore struct{ b *backend }

type ObjectStore struct{ b *backend }

type CheckStore struct{ b *backend }

func New() *Stores {
	b := &backend{
		subjects:                map[string]storage.Subject{},
		accountMembers:          map[string]map[string]string{},
		personalAccounts:        map[string]string{},
		orgAccounts:             map[string]bool{},
		sliceMembers:            map[string]map[string]memSliceMember{},
		sliceGroupMembers:       map[string]map[string]memSliceGroupMember{},
		accountGroups:           map[string]*memAccountGroup{},
		accountGroupKeys:        map[string]string{},
		notifications:           map[string]storage.Notification{},
		blameSnapshots:          map[string]map[string]storage.BlameSnapshot{},
		orgCreators:             map[string]string{},
		invitations:             map[string]map[string]storage.AccountInvitation{},
		profiles:                map[string]storage.AccountProfile{},
		sessions:                map[string]string{},
		cliLoginSessions:        map[string]cliLoginSession{},
		apiKeys:                 map[string]string{},
		apiKeyRecords:           map[string]*memoryAPIKey{},
		agentRegistrations:      map[string]agentRegistration{},
		enrolledAgentNames:      map[string]string{},
		agentInvites:            map[string]*memAgentInvite{},
		agentInviteByHash:       map[string]string{},
		externalIdentities:      map[string]externalIdentity{},
		verifiedEmails:          map[string]map[string]string{},
		githubIdentities:        map[string]map[string]storage.GitHubIdentityWithToken{},
		blobs:                   map[string]*corev1.BlobRecord{},
		blobSlices:              map[string]map[string]struct{}{},
		gitBlobIDs:              map[string]string{},
		objects:                 map[string][]byte{},
		refs:                    map[string]*corev1.Ref{},
		commits:                 map[string]*corev1.Commit{},
		commitFiles:             map[string]map[string]storage.FileEntry{},
		commitDirs:              map[string]map[string]struct{}{},
		slices:                  map[string]*corev1.Slice{},
		sliceRefs:               map[string]string{},
		sliceAliases:            map[string]string{},
		retiredSlices:           map[string]bool{},
		sliceDefinitionVersions: map[string][]*corev1.SliceDefinitionVersion{},
		sliceTags:               map[string]map[string]storage.SliceTag{},
		accountCIDaemons:        map[string][]string{},
		secrets:                 map[string]*memorySecret{},
		changesets:              map[string]*corev1.Changeset{},
		patchsetConversations:   map[string]storage.PatchsetConversationRecord{},
		submitBlockedCodes:      map[string]storage.SubmitBlockCode{},
		stacks:                  map[string]*corev1.ChangesetStack{},
		previewFiles:            map[string]map[string]storage.FileEntry{},
		previewDirs:             map[string]map[string]struct{}{},
		pendingAcceptedAt:       map[string]time.Time{},
		pendingSequence:         map[string]int64{},
		approvals:               map[string]map[string]struct{}{},
		checkResults:            map[string]map[string]string{},
		imports:                 map[string]*storage.GitImportRecord{},
		importsByKey:            map[string]string{},
		importedCommits:         map[string][]storage.GitImportedCommitRecord{},
		entitiesByPath:          map[string]storage.CurrentPathEntity{},
		entityChanges:           map[string][]storage.HistoryEntityRef{},
		agentDaemons:            map[string]*corev1.AgentDaemon{},
		daemonStandby:           map[string]time.Time{},
		agentDaemonOwner:        map[string]string{},
		daemonExposures:         map[string]map[string]bool{},
		checkRuns:               map[string]*corev1.CheckRun{},
		checkRunClaims:          map[string]memoryCheckRunClaim{},
		checkRunSupersededBy:    map[string]string{},
		checkRunLogs:            map[string][]*corev1.CheckRunLog{},
		patchsetSecretAllowance: map[string]storage.PatchsetSecretAllowance{},
		patchsetCIAllowance:     map[string]storage.PatchsetCIAllowance{},
		workerLeases:            map[string]workerLeaseRecord{},
		accountDefaultRefs:      map[string]string{},
	}
	root := &corev1.Commit{
		Id:         "mem_root",
		RootTreeId: "mem_tree_root",
		Message:    "root",
		CreatedAt:  time.Unix(0, 0).UTC().Format(time.RFC3339Nano),
	}
	b.commits[root.Id] = cloneCommit(root)
	b.commitFiles[root.Id] = map[string]storage.FileEntry{}
	b.commitDirs[root.Id] = map[string]struct{}{}
	b.refs[storage.DefaultTargetRef] = &corev1.Ref{Name: storage.DefaultTargetRef, CommitId: root.Id, UpdatedAt: root.CreatedAt}
	eventStore := &EventStore{b: b}
	autoStore := NewAutomationStore()
	autoStore.events = eventStore
	return &Stores{
		Auth:          &AuthStore{b: b},
		Blobs:         &BlobStore{b: b},
		Changesets:    &ChangesetStore{b: b},
		Repository:    &RepositoryStore{b: b},
		Slices:        &SliceStore{b: b},
		Objects:       &ObjectStore{b: b},
		Agents:        &AgentStore{b: b},
		Checks:        &CheckStore{b: b},
		Events:        eventStore,
		DomainEvents:  &DomainEventStore{b: b},
		Automations:   autoStore,
		Issues:        &IssueStore{b: b},
		Releases:      &ReleaseStore{b: b},
		CodeIntel:     &CodeIntelStore{b: b},
		Notifications: &NotificationStore{b: b},
		Caches:        &CacheStore{b: b},
		Projectors:    NewProjectorStore(),
		Blames:        &BlameStore{b: b},
		GitMirrors:    &GitMirrorStore{b: b},
		Coordinator:   &LeaseStore{b: b},
		backend:       b,
	}
}

func (s *Stores) AddAccount(subjectID, accountSlug string) {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.addAccountLocked(subjectID, accountSlug)
}

// AddPersonalAccount gives the subject its own account, as choosing a
// username does.
func (s *Stores) AddPersonalAccount(subjectID, username string) {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.provisionPersonalAccountLocked(subjectID, username, username)
}

func (s *Stores) AddAccountRole(subjectID, accountSlug, role string) {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.addAccountRoleLocked(subjectID, accountSlug, role)
}

func (s *Stores) PutSlice(ref *corev1.SliceRef, includedPaths []string, visibility string) *corev1.Slice {
	return s.PutSliceWithSubmitSettings(ref, includedPaths, visibility, 0)
}

func (s *Stores) PutSliceWithSubmitSettings(ref *corev1.SliceRef, includedPaths []string, visibility string, requiredApprovals int32) *corev1.Slice {
	return s.PutSliceWithHumanApprovals(ref, includedPaths, visibility, requiredApprovals, 0)
}

func (s *Stores) PutSliceWithHumanApprovals(ref *corev1.SliceRef, includedPaths []string, visibility string, requiredApprovals, requiredHumanApprovals int32) *corev1.Slice {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	slice, _ := s.backend.putSliceLocked(ref, includedPaths, visibility, requiredApprovals, requiredHumanApprovals, "", "system")
	return slice
}

func (s *Stores) PutCommitWithFiles(commitID string, files []storage.FileEntry, changedPaths []string) {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.putCommitWithFilesLocked(commitID, files, changedPaths, "memory commit")
}

func (s *Stores) PutCommitOnRef(targetRef, commitID string, files []storage.FileEntry, changedPaths []string) {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.putCommitOnRefWithFilesAndDirsLocked(targetRef, commitID, files, nil, changedPaths, "memory commit")
}

func (s *Stores) SetCommitCreatedAt(commitID string, createdAt time.Time) {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	if c, ok := s.backend.commits[commitID]; ok {
		c.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	}
}

func (s *Stores) PutObject(key string, data []byte) {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.objects[key] = append([]byte(nil), data...)
}

// PutTree stores a standalone immutable tree in memory without attaching it to
// any commit or ref, returning its deterministic tree ID.
func (s *Stores) PutTree(files []storage.FileEntry) string {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	fileMap := map[string]storage.FileEntry{}
	dirSet := map[string]struct{}{"/": {}}
	for _, f := range files {
		p := path.Clean("/" + strings.TrimSpace(f.Path))
		f.Path = p
		fileMap[p] = f
		ensureMemoryParentDirs(dirSet, p)
	}
	treeID := memoryPreviewTreeID(fileMap, dirSet)
	s.backend.previewFiles[treeID] = fileMap
	s.backend.previewDirs[treeID] = dirSet
	return treeID
}

func (b *backend) addAccountLocked(subjectID, accountSlug string) {
	b.addAccountRoleLocked(subjectID, accountSlug, "admin")
}

func (b *backend) addAccountRoleLocked(subjectID, accountSlug, role string) {
	subjectID = strings.TrimSpace(subjectID)
	accountSlug = strings.TrimSpace(accountSlug)
	role = strings.TrimSpace(role)
	if subjectID == "" || accountSlug == "" {
		return
	}
	if role == "" {
		role = "member"
	}
	if _, ok := b.subjects[subjectID]; !ok {
		b.subjects[subjectID] = storage.Subject{
			ID:                  subjectID,
			Kind:                "user",
			ControllerSubjectID: subjectID,
			DisplayName:         strings.TrimPrefix(subjectID, "user_"),
		}
	}
	if b.accountMembers[subjectID] == nil {
		b.accountMembers[subjectID] = map[string]string{}
	}
	b.accountMembers[subjectID][accountSlug] = role
	home := &corev1.SliceRef{Account: accountSlug, Slice: "home"}
	if _, ok := b.sliceRefs[sliceRefKey(home)]; !ok {
		_, _ = b.putSliceLocked(home, []string{"/" + accountSlug}, "private", 0, 0, "", subjectID)
	}
	b.ensureAccountRootDirectoryLocked(accountSlug, subjectID)
}

func (b *backend) putSliceLocked(ref *corev1.SliceRef, includedPaths []string, visibility string, requiredApprovals, requiredHumanApprovals int32, approvers, createdBy string) (*corev1.Slice, error) {
	ref, err := normalizeSliceRef(ref)
	if err != nil {
		return nil, err
	}
	validated, err := validateSliceDefinitionProto(ref, &corev1.SliceDefinition{
		IncludedPaths:          includedPaths,
		Visibility:             visibility,
		RequiredApprovals:      requiredApprovals,
		RequiredHumanApprovals: requiredHumanApprovals,
		Approvers:              approvers,
	})
	if err != nil {
		return nil, err
	}
	id := sliceID(ref.Account, ref.Slice)
	version := int64(1)
	if existing := b.slices[id]; existing != nil && existing.Definition != nil {
		version = existing.Definition.Version + 1
	}
	definitionHash := memoryDefinitionHash(id, version, validated.IncludedPaths, validated.Visibility, validated.RequiredApprovals, validated.RequiredHumanApprovals, validated.Approvers)
	slice := &corev1.Slice{
		Id:             id,
		Ref:            cloneSliceRef(ref),
		DefinitionHash: definitionHash,
		Definition: &corev1.SliceDefinition{
			SliceId:                id,
			Version:                version,
			IncludedPaths:          append([]string(nil), validated.IncludedPaths...),
			Visibility:             validated.Visibility,
			RequiredApprovals:      validated.RequiredApprovals,
			RequiredHumanApprovals: validated.RequiredHumanApprovals,
			Approvers:              validated.Approvers,
		},
	}
	b.slices[id] = cloneSlice(slice)
	b.sliceRefs[sliceRefKey(ref)] = id
	b.appendSliceDefinitionVersionLocked(slice, createdBy)
	return cloneSlice(slice), nil
}

func (b *backend) appendSliceDefinitionVersionLocked(slice *corev1.Slice, createdBy string) {
	if slice == nil || slice.Definition == nil {
		return
	}
	version := &corev1.SliceDefinitionVersion{
		SliceId:                slice.Id,
		Version:                slice.Definition.Version,
		DefinitionHash:         slice.DefinitionHash,
		Visibility:             slice.Definition.Visibility,
		IncludedPaths:          append([]string(nil), slice.Definition.IncludedPaths...),
		RequiredApprovals:      slice.Definition.RequiredApprovals,
		RequiredHumanApprovals: slice.Definition.RequiredHumanApprovals,
		Approvers:              slice.Definition.Approvers,
		CreatedAt:              time.Now().UTC().Format(time.RFC3339Nano),
		CreatedBy:              strings.TrimSpace(createdBy),
	}
	b.sliceDefinitionVersions[slice.Id] = append(b.sliceDefinitionVersions[slice.Id], cloneSliceDefinitionVersion(version))
}

func (b *backend) putCommitWithFilesLocked(commitID string, files []storage.FileEntry, changedPaths []string, message string) {
	b.putCommitWithFilesAndDirsLocked(commitID, files, nil, changedPaths, message)
}

func (b *backend) putCommitWithFilesAndDirsLocked(commitID string, files []storage.FileEntry, dirs map[string]struct{}, changedPaths []string, message string) {
	b.putCommitOnRefWithFilesAndDirsLocked(storage.DefaultTargetRef, commitID, files, dirs, changedPaths, message)
}

func (b *backend) putCommitOnRefWithFilesAndDirsLocked(targetRef, commitID string, files []storage.FileEntry, dirs map[string]struct{}, changedPaths []string, message string) {
	if strings.TrimSpace(targetRef) == "" {
		targetRef = storage.DefaultTargetRef
	}
	if commitID == "" {
		commitID = b.nextIDLocked("commit")
	}
	parent := ""
	if ref := b.refs[targetRef]; ref != nil {
		parent = ref.CommitId
	}
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	commit := &corev1.Commit{
		Id:           commitID,
		RootTreeId:   "mem_tree_" + commitID,
		Message:      message,
		CreatedAt:    createdAt,
		ChangedPaths: append([]string(nil), changedPaths...),
	}
	if parent != "" {
		commit.ParentIds = []string{parent}
	}
	byPath := map[string]storage.FileEntry{}
	if dirs == nil {
		dirs = cloneDirSet(b.commitDirs[parent])
	} else {
		dirs = cloneDirSet(dirs)
	}
	for _, file := range files {
		byPath[file.Path] = file
		for parent := path.Dir(file.Path); parent != "" && parent != "/" && parent != "."; parent = path.Dir(parent) {
			dirs[parent] = struct{}{}
		}
		b.entitiesByPath[file.Path] = storage.CurrentPathEntity{
			Path:        file.Path,
			AccountID:   accountFromPath(file.Path),
			EntityID:    "ent_" + strings.ReplaceAll(strings.Trim(file.Path, "/"), "/", "_"),
			Kind:        "file",
			ContentHash: file.ContentHash,
			Mode:        file.Mode,
		}
	}
	b.commits[commitID] = cloneCommit(commit)
	b.commitFiles[commitID] = byPath
	b.commitDirs[commitID] = dirs
	b.refs[targetRef] = &corev1.Ref{Name: targetRef, CommitId: commitID, UpdatedAt: createdAt, UpdatedBy: "memory"}
}

func (b *backend) ensureAccountRootDirectoryLocked(accountSlug, subjectID string) {
	accountSlug = strings.TrimSpace(accountSlug)
	if accountSlug == "" {
		return
	}
	if b.perAccountRefs || strings.HasPrefix(b.accountDefaultRefs[accountSlug], storage.AccountRefPrefix) {
		b.initPerAccountRefLocked(accountSlug, subjectID)
		return
	}
	ref := b.refs[storage.DefaultTargetRef]
	if ref == nil {
		return
	}
	accountRoot := "/" + accountSlug
	if _, ok := b.commitDirs[ref.CommitId][accountRoot]; ok {
		return
	}
	files := cloneFileMap(b.commitFiles[ref.CommitId])
	dirs := cloneDirSet(b.commitDirs[ref.CommitId])
	dirs[accountRoot] = struct{}{}

	commitID := b.nextIDLocked("commit")
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	commit := &corev1.Commit{
		Id:           commitID,
		ParentIds:    []string{ref.CommitId},
		RootTreeId:   "mem_tree_" + commitID,
		Author:       subjectID,
		Message:      "Create account root " + accountRoot,
		CreatedAt:    createdAt,
		ChangedPaths: []string{accountRoot},
	}
	b.commits[commitID] = cloneCommit(commit)
	b.commitFiles[commitID] = files
	b.commitDirs[commitID] = dirs
	b.refs[storage.DefaultTargetRef] = &corev1.Ref{Name: storage.DefaultTargetRef, CommitId: commitID, UpdatedAt: createdAt, UpdatedBy: subjectID}
	b.entitiesByPath[accountRoot] = storage.CurrentPathEntity{
		Path:      accountRoot,
		AccountID: accountSlug,
		EntityID:  "ent_" + accountSlug,
		Kind:      "directory",
	}
}

func (b *backend) initPerAccountRefLocked(accountSlug, subjectID string) {
	slug, err := storage.NormalizeSlug(accountSlug, "account")
	if err != nil {
		return
	}
	targetRef := storage.AccountMainRef(slug)
	b.accountDefaultRefs[slug] = targetRef
	if existing := b.refs[targetRef]; existing != nil && existing.CommitId != "" {
		return
	}
	accountRoot := "/" + slug
	commitID := b.nextIDLocked("commit")
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	author := strings.TrimSpace(subjectID)
	if author == "" {
		author = "system"
	}
	commit := &corev1.Commit{
		Id:           commitID,
		RootTreeId:   "mem_tree_" + commitID,
		Author:       author,
		Message:      "Create account root " + accountRoot,
		CreatedAt:    createdAt,
		ChangedPaths: []string{accountRoot},
	}
	b.commits[commitID] = cloneCommit(commit)
	b.commitFiles[commitID] = map[string]storage.FileEntry{}
	b.commitDirs[commitID] = map[string]struct{}{accountRoot: {}}
	b.refs[targetRef] = &corev1.Ref{Name: targetRef, CommitId: commitID, UpdatedAt: createdAt, UpdatedBy: author}
	b.entitiesByPath[accountRoot] = storage.CurrentPathEntity{
		Path:      accountRoot,
		AccountID: slug,
		EntityID:  "ent_" + slug,
		Kind:      "directory",
	}
}

func (b *backend) nextIDLocked(prefix string) string {
	b.next++
	return fmt.Sprintf("%s_%d", prefix, b.next)
}

func (b *backend) nextChangesetNumberLocked(sliceID string) int64 {
	var max int64
	for _, cs := range b.changesets {
		if cs == nil {
			continue
		}
		if b.sliceRefs[sliceRefKey(cs.AuthoringSlice)] == sliceID && cs.Number > max {
			max = cs.Number
		}
	}
	return max + 1
}

func memoryDefinitionHash(sliceID string, version int64, included []string, visibility string, requiredApprovals, requiredHumanApprovals int32, approvers string) string {
	return storage.DefinitionHash(sliceID, version, included, visibility, requiredApprovals, requiredHumanApprovals, approvers)
}

func memoryTokenHash(token string) string {
	return storage.TokenHash(token)
}

func (b *backend) resolveChangesetSelectorLocked(selector string) (string, error) {
	if selector != "" && b.changesets[selector] != nil {
		return selector, nil
	}
	prefix, isChangeset := storage.ChangesetIDLookupPrefix(selector)
	commitPrefix, isCommit := storage.CommitIDLookupPrefix(selector)
	if !isChangeset && !isCommit {
		return selector, nil
	}
	var changesetMatches []string
	if isChangeset {
		for id, cs := range b.changesets {
			if cs == nil {
				continue
			}
			if strings.HasPrefix(strings.ToLower(id), prefix) {
				changesetMatches = append(changesetMatches, id)
			}
		}
		sort.Strings(changesetMatches)
		if len(changesetMatches) == 1 {
			return changesetMatches[0], nil
		}
	}
	var commitMatches []string
	if isCommit && len(changesetMatches) == 0 {
		for id, cs := range b.changesets {
			if cs == nil || cs.CommitId == "" || !strings.HasPrefix(cs.CommitId, commitPrefix) {
				continue
			}
			commitMatches = append(commitMatches, id)
		}
		sort.Strings(commitMatches)
	}
	return storage.ResolveChangesetSelectorMatches(selector, isChangeset, isCommit, changesetMatches, commitMatches)
}
