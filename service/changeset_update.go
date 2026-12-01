package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"gitslice.io/gitslice/internal/analytics"
	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/authz"
	"gitslice.io/gitslice/internal/paths"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxBundledCheckLogBytes = 4 << 20

func (s *ChangesetService) UpdateChangeset(ctx context.Context, req *corev1.UpdateChangesetRequest) (*corev1.Patchset, error) {
	return s.updateChangeset(ctx, req, false)
}

func (s *ChangesetService) updateChangeset(ctx context.Context, req *corev1.UpdateChangesetRequest, allowMechanicalKind bool) (*corev1.Patchset, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	for _, bundledRun := range req.GetBundledCheckRuns() {
		if len(bundledRun.GetLog()) > maxBundledCheckLogBytes {
			return nil, status.Errorf(codes.InvalidArgument, "bundled check %q log exceeds %d bytes", bundledRun.GetName(), maxBundledCheckLogBytes)
		}
	}
	cs, err := s.getChangesetForAction(ctx, subjectID, req.ChangesetId, authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	slice, err := s.Slices.Resolve(ctx, cs.AuthoringSlice)
	if err != nil {
		return nil, grpcError(err)
	}
	if err := requireEditBlobsAccessible(ctx, s.Blobs, slice, req.FileEdits); err != nil {
		return nil, err
	}
	baseCommitID := req.BaseCommitId
	if baseCommitID == "" {
		baseCommitID = cs.BaseCommitId
	}
	baseKind, basePatchsetID, baseTreeID, err := s.patchsetBaseSource(ctx, cs, req, baseCommitID)
	if err != nil {
		return nil, err
	}
	validation, err := s.validator.validateFileEdits(ctx, slice, baseCommitID, baseTreeID, req.FileEdits, true)
	if err != nil {
		return nil, err
	}
	effectiveEdits := filterNoOpEdits(req.FileEdits, validation.PathBases)
	if len(req.FileEdits) > 0 && len(effectiveEdits) == 0 {
		return nil, status.Error(codes.FailedPrecondition, "no effective changes: all edits match the base tree")
	}
	if len(effectiveEdits) < len(req.FileEdits) {
		validation, err = s.validator.validateFileEdits(ctx, slice, baseCommitID, baseTreeID, effectiveEdits, true)
		if err != nil {
			return nil, err
		}
	}
	if err := s.validateOwnersConfigEdits(ctx, baseTreeID, effectiveEdits); err != nil {
		return nil, err
	}
	priorPS := currentPatchset(cs)
	patchsetKind := req.PatchsetKind
	if !allowMechanicalKind && storage.IsMechanicalPatchsetKind(patchsetKind) {
		patchsetKind = ""
	}
	patchset := &corev1.Patchset{
		BaseCommitId:          baseCommitID,
		Author:                subjectID,
		ChangedPaths:          validation.AffectedPaths,
		FileEdits:             effectiveEdits,
		Coverage:              validation.Coverage,
		SubmitRequirements:    validation.SubmitRequirements,
		PathBases:             validation.PathBases,
		ReadSet:               validation.ReadSet,
		WriteSet:              validation.WriteSet,
		Conflicts:             req.Conflicts,
		Kind:                  patchsetKind,
		BaseKind:              baseKind,
		BasePatchsetId:        basePatchsetID,
		BaseTreeId:            baseTreeID,
		StackParentPatchsetId: basePatchsetID,
	}
	// A clean client sync rebase with identical edits and untouched path bases
	// is mechanically equivalent to a server restack, so preserve mechanical kind.
	if patchset.Kind == "sync" && patchsetEditsAndBasesEquivalent(priorPS, patchset) {
		patchset.Kind = storage.RestackKind
	}
	psAttr := captureActorAttribution(ctx, s.Auth, subjectID)
	if err := s.applyAuthoringConversation(ctx, patchset, slice.Id, req.ConversationId, &psAttr); err != nil {
		return nil, err
	}
	patchset.Attribution = psAttr.ToProto()
	storeCtx := storage.WithActorAttribution(ctx, psAttr)
	priorPatchsetID := cs.CurrentPatchsetId
	patchset, err = s.Changesets.AddPatchset(storeCtx, cs.Id, req.ExpectedCurrentPatchsetId, patchset)
	if err != nil {
		return nil, grpcError(err)
	}
	s.linkMatchingIntents(ctx, slice.GetId(), cs.GetAuthor(), cs.GetId(), cs.GetTitle(), cs.GetDescription(), patchset.GetChangedPaths())
	if subjectID != cs.GetAuthor() {
		s.linkMatchingIntents(ctx, slice.GetId(), subjectID, cs.GetId(), cs.GetTitle(), cs.GetDescription(), patchset.GetChangedPaths())
	}
	createdPatchset := priorPatchsetID == "" || patchset.Id != priorPatchsetID
	if createdPatchset {
		s.carryForwardApprovals(ctx, cs, priorPS, patchset)
		acceptedBundled := s.recordBundledCheckRuns(ctx, cs, slice, patchset, req.BundledCheckRuns)
		if s.dispatcher != nil {
			s.dispatcher.cancelOpenCheckRunsBeforePatchset(ctx, cs.Id, patchset.Id)
		}
		reusedChecks := s.reuseIdenticalTreeChecks(ctx, cs, patchset, acceptedBundled)
		s.dispatchCIChecks(ctx, cs, slice, patchset, acceptedBundled, reusedChecks)
	}
	if patchset.Author != "" && s.Auth != nil {
		username, err := newSubjectDirectory(s.Auth).username(ctx, patchset.Author)
		if err != nil {
			return nil, grpcError(err)
		}
		if username != "" {
			patchset.Author = username
		}
	}
	if err := enrichActorAttributions(ctx, s.Auth, s.Agents, patchset.Attribution); err != nil {
		return nil, grpcError(err)
	}
	if createdPatchset {
		captureAnalytics(ctx, s.Analytics, analytics.EventPatchsetPushed, map[string]any{
			analytics.PropChangesetID: cs.Id,
			analytics.PropPatchsetID:  patchset.Id,
		})
	}
	return patchset, nil
}

// filterNoOpEdits drops normalized edits that are strict no-ops against the
// resolved base tree: single-touch file upserts whose content hash and mode
// already match the base file, and single-touch mkdirs for an already-existing
// base directory. Edits on paths touched multiple times or under a deleted or
// renamed ancestor are kept intact so multi-step sequences preserve semantics.
func filterNoOpEdits(edits []*corev1.FileEdit, pathBases []*corev1.PathBase) []*corev1.FileEdit {
	if len(edits) == 0 {
		return edits
	}
	baseByPath := make(map[string]*corev1.PathBase, len(pathBases))
	for _, base := range pathBases {
		if base != nil {
			baseByPath[base.Path] = base
		}
	}
	touchCount := make(map[string]int, len(edits))
	var structuralPaths []string
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		if edit.Path != "" {
			touchCount[edit.Path]++
		}
		if edit.OldPath != "" {
			touchCount[edit.OldPath]++
		}
		if edit.Op == "delete" || edit.Op == "rename" {
			if edit.Path != "" {
				structuralPaths = append(structuralPaths, edit.Path)
			}
			if edit.OldPath != "" {
				structuralPaths = append(structuralPaths, edit.OldPath)
			}
		}
	}
	hasMutatedAncestor := func(p string) bool {
		for _, anc := range structuralPaths {
			if paths.Contains(anc, p) {
				return true
			}
		}
		return false
	}
	out := make([]*corev1.FileEdit, 0, len(edits))
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		if touchCount[edit.Path] == 1 && !hasMutatedAncestor(edit.Path) {
			base := baseByPath[edit.Path]
			if base != nil && base.Exists {
				switch edit.Op {
				case "upsert":
					if base.EntryKind == "file" && edit.ContentHash != "" && base.ContentHash == edit.ContentHash && effectiveEditFileMode(base.Mode) == effectiveEditFileMode(edit.Mode) {
						continue
					}
				case "mkdir":
					if base.EntryKind == "directory" {
						continue
					}
				}
			}
		}
		out = append(out, edit)
	}
	return out
}

func effectiveEditFileMode(mode uint32) uint32 {
	if mode == 0 {
		return 0o100644
	}
	return mode
}

// requireEditBlobsAccessible rejects edits that reference content hashes the
// authoring slice cannot already access, closing the claim-by-hash hole at
// ingestion. BlobId references are resolved to their content hash first.
func requireEditBlobsAccessible(ctx context.Context, blobs storage.BlobStore, slice *corev1.Slice, edits []*corev1.FileEdit) error {
	type blobReference struct {
		contentHash string
		path        string
	}

	references := make([]blobReference, 0, len(edits))
	hashes := make([]string, 0, len(edits))
	seenHashes := make(map[string]struct{}, len(edits))
	resolvedBlobIDs := make(map[string]string)
	unavailable := func(path string) error {
		return status.Errorf(codes.FailedPrecondition, "content for %s is not available to this slice; upload the blob first", path)
	}
	// Resolve the blob ids in one query; any it misses are looked up (and
	// reported) one by one below.
	var ids []string
	for _, edit := range edits {
		if edit != nil && edit.BlobId != "" {
			ids = append(ids, edit.BlobId)
		}
	}
	if len(ids) > 0 {
		found, err := blobs.GetByIDs(ctx, ids)
		if err != nil {
			return grpcError(err)
		}
		for id, blob := range found {
			resolvedBlobIDs[id] = blob.ContentHash
		}
	}

	for _, edit := range edits {
		if edit == nil {
			continue
		}
		normalized, err := normalizeEdit(edit, false)
		if err != nil {
			// The normal validator reports malformed edits as InvalidArgument.
			// They cannot be ingested, so leave their error precedence unchanged.
			continue
		}
		edit = normalized
		path := edit.Path
		if path == "" {
			path = edit.OldPath
		}

		contentHash := edit.ContentHash
		if edit.BlobId != "" {
			var ok bool
			contentHash, ok = resolvedBlobIDs[edit.BlobId]
			if !ok {
				blob, err := blobs.GetByID(ctx, edit.BlobId)
				if errors.Is(err, storage.ErrNotFound) {
					return unavailable(path)
				}
				if err != nil {
					return grpcError(err)
				}
				contentHash = blob.ContentHash
				resolvedBlobIDs[edit.BlobId] = contentHash
			}
		}
		if contentHash == "" {
			continue
		}
		if _, ok := seenHashes[contentHash]; ok {
			continue
		}
		seenHashes[contentHash] = struct{}{}
		hashes = append(hashes, contentHash)
		references = append(references, blobReference{contentHash: contentHash, path: path})
	}
	if len(hashes) == 0 {
		return nil
	}

	accessible, err := accessibleBlobHashes(ctx, blobs, slice, hashes)
	if err != nil {
		return grpcError(err)
	}
	for _, reference := range references {
		if !accessible[reference.contentHash] {
			return unavailable(reference.path)
		}
	}
	return nil
}

func (s *ChangesetService) recordBundledCheckRuns(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, bundled []*corev1.BundledCheckRun) []*corev1.BundledCheckRun {
	if len(bundled) == 0 || s.Checks == nil || cs == nil || patchset == nil {
		return nil
	}
	changesetID := cs.GetId()
	patchsetID := patchset.GetId()
	hasDaemon := s.hasCIDaemonForSlice(ctx, slice)
	accountPrefix := ""
	if acct := strings.TrimSpace(slice.GetRef().GetAccount()); acct != "" {
		accountPrefix = acct + "/"
	}
	accepted := make([]*corev1.BundledCheckRun, 0, len(bundled))
	for _, bundledRun := range bundled {
		if bundledRun == nil {
			continue
		}
		checkName := strings.TrimSpace(bundledRun.GetName())
		if accountPrefix != "" && strings.HasPrefix(checkName, accountPrefix) {
			checkName = strings.TrimPrefix(checkName, accountPrefix)
		}
		if s.isRequiredCheck(ctx, cs, slice, patchset, checkName) && (hasDaemon || s.isRequiredCheckOwnedByCIOrAutomation(ctx, cs, slice, patchset, checkName)) {
			continue
		}
		accepted = append(accepted, bundledRun)
		run, err := s.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
			ChangesetID: changesetID,
			PatchsetID:  patchsetID,
			CheckName:   checkName,
			Provenance:  "self",
			Status:      "running",
		})
		if err != nil {
			slog.Warn("failed to create bundled check run", "changeset_id", changesetID, "patchset_id", patchsetID, "check", bundledRun.Name, "error", err)
			continue
		}
		status := strings.ToLower(strings.TrimSpace(bundledRun.Status))
		summary := bundledRun.Summary
		if status != "passed" && status != "failed" && status != "errored" && status != "skipped" {
			status = "errored"
			summary = fmt.Sprintf("invalid bundled check status %q", strings.TrimSpace(bundledRun.Status))
		}
		if _, err := s.Checks.UpdateCheckRunStatus(ctx, run.Id, status, bundledRun.ExitCode, summary); err != nil {
			slog.Warn("failed to record bundled check status", "run_id", run.Id, "check", bundledRun.Name, "status", status, "error", err)
		}
		logText := bundledRun.Log
		if len(logText) > maxBundledCheckLogBytes {
			logText = logText[:maxBundledCheckLogBytes]
		}
		if logText != "" {
			if _, err := s.Checks.AppendCheckRunLog(ctx, run.Id, 1, "stdout", logText); err != nil {
				slog.Warn("failed to record bundled check log", "run_id", run.Id, "check", bundledRun.Name, "error", err)
			}
		}
	}
	return accepted
}

// applyAuthoringConversation stamps the agent conversation that produced a
// patchset, recording the conversation's current latest event seq as the cutoff
// so the patchset's exchange is the events in (prevCutoff, seq]. The conversation
// must belong to the same slice as the changeset.
func (s *ChangesetService) applyAuthoringConversation(ctx context.Context, patchset *corev1.Patchset, sliceID, conversationID string, attr *storage.ActorAttribution) error {
	conversationID = strings.TrimSpace(conversationID)
	if p, ok := authctx.PrincipalFrom(ctx); ok && strings.TrimSpace(p.ConversationID) != "" {
		boundConv := strings.TrimSpace(p.ConversationID)
		if conversationID != "" && conversationID != boundConv {
			return status.Error(codes.PermissionDenied, "API key is bound to a different conversation")
		}
		conversationID = boundConv
	}
	if conversationID == "" && attr != nil && attr.ConversationID != "" {
		conversationID = attr.ConversationID
	}
	if conversationID == "" || s.Agents == nil {
		return nil
	}
	conv, err := s.Agents.GetConversation(ctx, conversationID)
	if err != nil {
		return grpcError(err)
	}
	if conv.SliceId != sliceID {
		return status.Error(codes.InvalidArgument, "conversation does not belong to the changeset slice")
	}
	seq, err := s.Agents.LatestEventSeq(ctx, conversationID)
	if err != nil {
		return grpcError(err)
	}
	patchset.AuthoringConversationId = conversationID
	patchset.AuthoringConversationSeq = seq
	if attr != nil {
		attr.ConversationID = conv.GetId()
		if attr.DaemonID == "" && strings.TrimSpace(conv.GetDaemonId()) != "" {
			attr.DaemonID = strings.TrimSpace(conv.GetDaemonId())
		}
	}
	return nil
}

func (s *ChangesetService) patchsetBaseSource(ctx context.Context, cs *corev1.Changeset, req *corev1.UpdateChangesetRequest, baseCommitID string) (baseKind, basePatchsetID, baseTreeID string, err error) {
	baseKind = strings.TrimSpace(req.BaseKind)
	if baseKind == "" {
		if req.BasePatchsetId != "" || cs.ParentChangesetId != "" {
			baseKind = "patchset"
		} else {
			baseKind = "commit"
		}
	}
	switch baseKind {
	case "commit":
		if strings.TrimSpace(cs.ParentChangesetId) != "" {
			return "", "", "", status.Error(codes.FailedPrecondition, "stacked changeset with a parent must use patchset base")
		}
		baseTreeID, err = s.Repository.RootTreeForCommit(ctx, baseCommitID)
		if err != nil {
			return "", "", "", grpcError(err)
		}
		return baseKind, "", baseTreeID, nil
	case "patchset":
		parentID := strings.TrimSpace(cs.ParentChangesetId)
		if parentID == "" {
			return "", "", "", status.Error(codes.InvalidArgument, "patchset base requires a parent changeset")
		}
		parent, err := s.Changesets.Get(ctx, parentID)
		if err != nil {
			return "", "", "", grpcError(err)
		}
		if parent.Status == "abandoned" {
			return "", "", "", status.Error(codes.FailedPrecondition, "parent changeset is abandoned")
		}
		if cs.StackId == "" || parent.StackId != cs.StackId || parent.TargetRef != cs.TargetRef || !sameSliceRef(parent.AuthoringSlice, cs.AuthoringSlice) {
			return "", "", "", status.Error(codes.FailedPrecondition, "parent changeset is not in the same stack")
		}
		currentParentPatchset := currentPatchset(parent)
		if currentParentPatchset == nil {
			return "", "", "", status.Error(codes.FailedPrecondition, "parent changeset has no current patchset")
		}
		basePatchsetID = strings.TrimSpace(req.BasePatchsetId)
		if basePatchsetID == "" {
			basePatchsetID = currentParentPatchset.Id
		}
		if req.ExpectedParentPatchsetId != "" && req.ExpectedParentPatchsetId != basePatchsetID {
			return "", "", "", status.Error(codes.Aborted, "parent patchset changed")
		}
		if basePatchsetID != currentParentPatchset.Id {
			return "", "", "", status.Error(codes.FailedPrecondition, "parent patchset is not current")
		}
		if currentParentPatchset.ResultTreeId == "" {
			return "", "", "", status.Error(codes.FailedPrecondition, "parent patchset has no result tree")
		}
		return baseKind, basePatchsetID, currentParentPatchset.ResultTreeId, nil
	default:
		return "", "", "", status.Errorf(codes.InvalidArgument, "unsupported base kind %q", baseKind)
	}
}
