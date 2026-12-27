package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/model"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	scopeLegacyUpward         = "legacy_upward"
	scopeAccountCatalog       = "account_catalog"
	scopeSliceRelated         = "slice_related"
	scopeFolderDefined        = "folder_defined"
	scopeFolderEffectiveCheck = "folder_effective_checks"

	defaultCatalogPageSize = 50
	maxCatalogPageSize     = 200
)

type catalogCursor struct {
	AfterID string `json:"after_id"`
}

func encodeCatalogCursor(afterID string) string {
	if strings.TrimSpace(afterID) == "" {
		return ""
	}
	raw, err := json.Marshal(catalogCursor{AfterID: afterID})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCatalogCursor(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, "invalid cursor")
	}
	var c catalogCursor
	if err := json.Unmarshal(decoded, &c); err != nil || strings.TrimSpace(c.AfterID) == "" {
		return "", status.Error(codes.InvalidArgument, "invalid cursor")
	}
	return c.AfterID, nil
}

type runsCursor struct {
	CreatedAt string `json:"created_at"`
	ID        string `json:"id"`
}

func encodeRunsCursor(createdAt time.Time, id string) string {
	if createdAt.IsZero() || strings.TrimSpace(id) == "" {
		return ""
	}
	raw, err := json.Marshal(runsCursor{
		CreatedAt: createdAt.UTC().Format(time.RFC3339Nano),
		ID:        strings.TrimSpace(id),
	})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeRunsCursor(raw string) (time.Time, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, "", nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return time.Time{}, "", status.Error(codes.InvalidArgument, "invalid cursor")
	}
	var c runsCursor
	if err := json.Unmarshal(decoded, &c); err != nil || strings.TrimSpace(c.ID) == "" || strings.TrimSpace(c.CreatedAt) == "" {
		return time.Time{}, "", status.Error(codes.InvalidArgument, "invalid cursor")
	}
	ts, err := time.Parse(time.RFC3339Nano, c.CreatedAt)
	if err != nil {
		return time.Time{}, "", status.Error(codes.InvalidArgument, "invalid cursor timestamp")
	}
	return ts.UTC(), strings.TrimSpace(c.ID), nil
}

func normalizeCatalogPageSize(requested int32) int {
	if requested <= 0 {
		return defaultCatalogPageSize
	}
	if requested > maxCatalogPageSize {
		return maxCatalogPageSize
	}
	return int(requested)
}

func (s *AutomationService) resolveListScope(req *corev1.ListAutomationsRequest) (string, error) {
	scope := strings.ToLower(strings.TrimSpace(req.GetScope()))
	switch scope {
	case "":
		switch {
		case strings.TrimSpace(req.GetPath()) != "" && strings.TrimSpace(req.GetAccount()) == "" && strings.TrimSpace(req.GetSlice()) == "":
			return scopeLegacyUpward, nil
		case strings.TrimSpace(req.GetSlice()) != "":
			return scopeSliceRelated, nil
		case strings.TrimSpace(req.GetAccount()) != "":
			return scopeAccountCatalog, nil
		default:
			return "", status.Error(codes.InvalidArgument, "pass path, account, or slice")
		}
	case scopeLegacyUpward, scopeAccountCatalog, scopeSliceRelated, scopeFolderDefined, scopeFolderEffectiveCheck:
		return scope, nil
	default:
		return "", status.Errorf(codes.InvalidArgument, "unsupported scope %q (use account_catalog, slice_related, folder_defined, folder_effective_checks, or legacy_upward)", req.GetScope())
	}
}

func (s *AutomationService) listAutomationsLegacyOrFolder(ctx context.Context, req *corev1.ListAutomationsRequest, scope string) (*corev1.ListAutomationsResponse, error) {
	var (
		subjectID string
		err       error
	)
	if scope == scopeLegacyUpward {
		subjectID, err = requireSubject(ctx)
		if err != nil {
			return nil, err
		}
	} else {
		subjectID = optionalSubject(ctx)
	}

	folder, err := gspaths.CanonicalPrefix(strings.TrimSpace(req.GetPath()))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "path: %v", err)
	}
	account := strings.Split(strings.Trim(folder, "/"), "/")[0]
	if reqAcct := strings.TrimSpace(req.GetAccount()); reqAcct != "" && !strings.EqualFold(reqAcct, account) {
		return nil, status.Errorf(codes.InvalidArgument, "path %q does not belong to account %q", folder, reqAcct)
	}
	if err := s.ensureAutomationFolderAccess(ctx, subjectID, account, folder, authz.ActionRead); err != nil {
		return nil, err
	}
	ref, err := resolveAccountTargetRef(ctx, s.Auth, account, req.GetRef())
	if err != nil {
		return nil, err
	}
	head, err := s.Repository.GetRef(ctx, ref)
	if err != nil {
		return nil, grpcError(err)
	}
	tree, err := s.Repository.RootTreeForCommit(ctx, head.GetCommitId())
	if err != nil {
		return nil, grpcError(err)
	}

	var (
		matches  []automations.Match
		problems []automations.Problem
	)
	if scope == scopeFolderDefined {
		matches, problems, err = automations.ListFolderDirect(ctx, s.Tree, tree, account, folder, req.GetIncludeDisabled())
	} else {
		matches, problems, err = automations.ListWithOptions(ctx, s.Tree, tree, account, folder, req.GetIncludeDisabled())
	}
	if err != nil {
		return nil, grpcError(err)
	}

	folderPrefix := ""
	if rawPrefix := strings.TrimSpace(req.GetFolderPrefix()); rawPrefix != "" {
		folderPrefix, err = gspaths.CanonicalPrefix(rawPrefix)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "folder_prefix: %v", err)
		}
	}
	afterID, err := decodeCatalogCursor(req.GetCursor())
	if err != nil {
		return nil, err
	}

	visibleFolders := map[string]bool{folder: true}
	isVisibleFolder := func(f string) bool {
		if scope == scopeLegacyUpward {
			return true
		}
		if v, ok := visibleFolders[f]; ok {
			return v
		}
		allowed := s.ensureAutomationFolderAccess(ctx, subjectID, account, f, authz.ActionRead) == nil
		visibleFolders[f] = allowed
		return allowed
	}

	var filtered []*corev1.AutomationDefinition
	for _, m := range matches {
		if !isVisibleFolder(m.Folder) {
			continue
		}
		isCheck := automations.IsCheckProducer(m.Automation)
		if scope == scopeFolderEffectiveCheck && !isCheck {
			continue
		}
		m = s.enrichAutomationMatch(ctx, account, head.GetCommitId(), tree, m)
		pb := automationDefinitionProto(m)
		pb.DefinitionCommit = head.GetCommitId()
		if scope == scopeFolderEffectiveCheck && strings.TrimRight(m.Folder, "/") != strings.TrimRight(folder, "/") {
			pb.InheritedFrom = m.Folder
		}
		if !matchesDefinitionRequestFilters(pb, isCheck, req, folderPrefix) {
			continue
		}
		filtered = append(filtered, pb)
	}

	paginating := req.GetPageSize() > 0 || req.GetCursor() != ""
	if paginating || scope != scopeLegacyUpward {
		sort.Slice(filtered, func(i, j int) bool {
			return filtered[i].GetId() < filtered[j].GetId()
		})
	}
	if afterID != "" {
		trimmed := filtered[:0]
		for _, pb := range filtered {
			if pb.GetId() > afterID {
				trimmed = append(trimmed, pb)
			}
		}
		filtered = trimmed
	}

	nextCursor := ""
	if paginating {
		pageSize := normalizeCatalogPageSize(req.GetPageSize())
		if len(filtered) > pageSize {
			nextCursor = encodeCatalogCursor(filtered[pageSize-1].GetId())
			filtered = filtered[:pageSize]
		}
	}

	if scope != scopeLegacyUpward {
		s.attachAuthorizedLastRuns(ctx, subjectID, account, filtered)
	}

	out := &corev1.ListAutomationsResponse{
		Automations:      filtered,
		CommitId:         head.GetCommitId(),
		NextCursor:       nextCursor,
		SourceRef:        ref,
		ProjectionStatus: "direct",
	}
	for _, p := range problems {
		if !isVisibleFolder(p.Folder) {
			continue
		}
		out.Problems = append(out.Problems, &corev1.AutomationFileProblem{
			Folder:  p.Folder,
			File:    p.File,
			Name:    p.Name,
			Message: p.Message,
		})
	}
	return out, nil
}

func (s *AutomationService) listAutomationsCatalog(ctx context.Context, req *corev1.ListAutomationsRequest, scope string) (*corev1.ListAutomationsResponse, error) {
	subjectID := optionalSubject(ctx)
	afterID, err := decodeCatalogCursor(req.GetCursor())
	if err != nil {
		return nil, err
	}
	pageSize := normalizeCatalogPageSize(req.GetPageSize())

	var (
		account      string
		targetSlice  *corev1.Slice
		sliceHandle  string
		folderPrefix string
	)
	if rawPrefix := strings.TrimSpace(req.GetFolderPrefix()); rawPrefix != "" {
		folderPrefix, err = gspaths.CanonicalPrefix(rawPrefix)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "folder_prefix: %v", err)
		}
	}

	if scope == scopeSliceRelated {
		targetSlice, err = s.resolveAuthorizedSliceArg(ctx, subjectID, req.GetAccount(), req.GetSlice())
		if err != nil {
			return nil, err
		}
		account = strings.TrimSpace(targetSlice.GetRef().GetAccount())
		sliceHandle = model.FormatSliceRef(account, targetSlice.GetRef().GetSlice())
	} else {
		account = strings.TrimSpace(req.GetAccount())
		if account == "" && folderPrefix != "" {
			account = strings.Split(strings.Trim(folderPrefix, "/"), "/")[0]
		}
		if account == "" && strings.TrimSpace(req.GetPath()) != "" {
			p, perr := gspaths.CanonicalPrefix(strings.TrimSpace(req.GetPath()))
			if perr != nil {
				return nil, status.Errorf(codes.InvalidArgument, "path: %v", perr)
			}
			account = strings.Split(strings.Trim(p, "/"), "/")[0]
			if folderPrefix == "" {
				folderPrefix = p
			}
		}
		if account == "" {
			return nil, status.Error(codes.InvalidArgument, "account is required for account_catalog")
		}
		account, err = svckit.NormalizeSlug(account, "account")
		if err != nil {
			return nil, err
		}
		if s.Auth != nil {
			if _, aerr := s.Auth.AccountKind(ctx, account); aerr != nil {
				return nil, grpcError(aerr)
			}
		}
	}

	if folderPrefix != "" {
		prefixAcct := strings.Split(strings.Trim(folderPrefix, "/"), "/")[0]
		if !strings.EqualFold(prefixAcct, account) {
			return nil, status.Errorf(codes.InvalidArgument, "folder_prefix %q does not belong to account %q", folderPrefix, account)
		}
	}

	ref, err := resolveAccountTargetRef(ctx, s.Auth, account, req.GetRef())
	if err != nil {
		return nil, err
	}
	headCommit := ""
	if s.Repository != nil {
		if head, herr := s.Repository.GetRef(ctx, ref); herr == nil && head != nil {
			headCommit = head.GetCommitId()
		}
	}

	projCommit, projStatus, projUpdatedAt := s.projectionFreshness(ctx, ref, headCommit)

	// Determine whether caller has unrestricted read access across all folders in account.
	_, scopedKey := svckit.SliceScopedPrincipal(ctx, subjectID)
	fullAccountReader := false
	if subjectID != "" && !scopedKey && s.Auth != nil {
		if ok, cerr := canAuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead); cerr == nil && ok {
			fullAccountReader = true
		}
	}

	visibleFolders := map[string]bool{}
	folderVisible := func(folder string) bool {
		if fullAccountReader {
			return true
		}
		if allowed, cached := visibleFolders[folder]; cached {
			return allowed
		}
		allowed := s.ensureAutomationFolderAccess(ctx, subjectID, account, folder, authz.ActionRead) == nil
		visibleFolders[folder] = allowed
		return allowed
	}

	// Optional explicit slice filter inside account_catalog.
	filterSliceID := ""
	filterSliceHandle := ""
	if scope == scopeAccountCatalog && strings.TrimSpace(req.GetSlice()) != "" {
		sl, serr := s.resolveAuthorizedSliceArg(ctx, subjectID, account, req.GetSlice())
		if serr != nil {
			return nil, serr
		}
		filterSliceID = sl.GetId()
		filterSliceHandle = model.FormatSliceRef(sl.GetRef().GetAccount(), sl.GetRef().GetSlice())
	}

	baseFilter := storage.AutomationDefinitionFilter{
		Account:           account,
		FolderPrefix:      folderPrefix,
		TargetSliceID:     filterSliceID,
		TargetSliceHandle: filterSliceHandle,
		Trigger:           strings.TrimSpace(req.GetTrigger()),
		Query:             strings.TrimSpace(req.GetQuery()),
		IncludeDisabled:   req.GetIncludeDisabled(),
	}
	if req.HasSchedule != nil {
		v := req.GetHasSchedule()
		baseFilter.HasSchedule = &v
	}
	if req.HasManual != nil {
		v := req.GetHasManual()
		baseFilter.HasManual = &v
	}
	if req.IsCheck != nil {
		v := req.GetIsCheck()
		baseFilter.IsCheck = &v
	}

	// Filter unauthorized folders (and slice_related matching) BEFORE counting
	// toward pageSize and computing next_cursor!
	batchSize := pageSize * 2
	if batchSize < 100 {
		batchSize = 100
	}
	if batchSize > 500 {
		batchSize = 500
	}

	cursorID := afterID
	var (
		accepted []*corev1.AutomationDefinition
		hasMore  bool
	)
	for {
		batchFilter := baseFilter
		batchFilter.AfterAutomationID = cursorID
		batchFilter.Limit = batchSize
		rows, lerr := s.Automations.ListAutomationDefinitions(ctx, batchFilter)
		if lerr != nil {
			return nil, grpcError(lerr)
		}
		if len(rows) == 0 {
			break
		}
		for _, rec := range rows {
			cursorID = rec.AutomationID
			if !folderVisible(rec.Folder) {
				continue
			}
			inheritedFrom := ""
			if scope == scopeSliceRelated {
				matched, inh := sliceRelatedMatch(rec, targetSlice, sliceHandle)
				if !matched {
					continue
				}
				inheritedFrom = inh
			}
			if len(accepted) == pageSize {
				hasMore = true
				break
			}
			pb := catalogRecordToProto(rec)
			if inheritedFrom != "" {
				pb.InheritedFrom = inheritedFrom
			}
			accepted = append(accepted, pb)
		}
		if hasMore || len(rows) < batchSize {
			break
		}
	}

	nextCursor := ""
	if hasMore && len(accepted) == pageSize {
		nextCursor = encodeCatalogCursor(accepted[pageSize-1].GetId())
	}

	// Hydrate lightweight last_run summaries ONLY for authorized returned definitions
	// whose folder passes run-read authorization.
	s.attachAuthorizedLastRuns(ctx, subjectID, account, accepted)

	var outProblems []*corev1.AutomationFileProblem
	if probs, perr := s.Automations.ListAutomationDefinitionProblems(ctx, account, "", folderPrefix); perr == nil {
		for _, p := range probs {
			if !folderVisible(p.Folder) {
				continue
			}
			if scope == scopeSliceRelated && !folderOverlapsSlicePaths(p.Folder, targetSlice.GetDefinition().GetIncludedPaths()) {
				continue
			}
			outProblems = append(outProblems, &corev1.AutomationFileProblem{
				Folder:  p.Folder,
				File:    p.ConfigFile,
				Name:    p.Name,
				Message: p.Message,
			})
		}
	}

	return &corev1.ListAutomationsResponse{
		Automations:         accepted,
		Problems:            outProblems,
		CommitId:            headCommit,
		NextCursor:          nextCursor,
		SourceRef:           ref,
		ProjectionCommitId:  projCommit,
		ProjectionStatus:    projStatus,
		ProjectionUpdatedAt: projUpdatedAt,
	}, nil
}

func (s *AutomationService) resolveAuthorizedSliceArg(ctx context.Context, subjectID, rawAccount, rawSlice string) (*corev1.Slice, error) {
	if s.Slices == nil {
		return nil, status.Error(codes.Unavailable, "slice store is not configured")
	}
	rawSlice = strings.TrimSpace(rawSlice)
	if rawSlice == "" {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	var (
		sl  *corev1.Slice
		err error
	)
	if acct, slug, ok := model.SplitSliceHandle(rawSlice); ok {
		if rawAccount != "" && !strings.EqualFold(strings.TrimSpace(rawAccount), acct) {
			return nil, status.Errorf(codes.InvalidArgument, "slice %q does not belong to account %q", rawSlice, rawAccount)
		}
		sl, err = s.Slices.Resolve(ctx, &corev1.SliceRef{Account: acct, Slice: slug})
	} else if rawAccount != "" && !strings.HasPrefix(rawSlice, "sl_") {
		sl, err = s.Slices.Resolve(ctx, &corev1.SliceRef{Account: strings.TrimSpace(rawAccount), Slice: rawSlice})
	} else {
		sl, err = s.Slices.Get(ctx, rawSlice)
	}
	if err != nil {
		return nil, grpcError(err)
	}
	if err := authorize(ctx, s.Auth, subjectID, sl, authz.ActionRead); err != nil {
		return nil, err
	}
	return sl, nil
}

func (s *AutomationService) projectionFreshness(ctx context.Context, ref, headCommit string) (commitID, statusStr, updatedAt string) {
	if s.Projectors == nil {
		return "", "unavailable", ""
	}
	cp, err := s.Projectors.GetProjectorCheckpoint(ctx, automations.TriggerProjectorName, ref)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return "", "backfilling", ""
		}
		return "", "unavailable", ""
	}
	commitID = cp.LastCommitID
	updatedAt = formatTime(cp.UpdatedAt)
	if cp.SchemaVersion < automations.TriggerProjectorVersion {
		return commitID, "backfilling", updatedAt
	}
	if headCommit != "" && cp.LastCommitID == headCommit && strings.TrimSpace(cp.LastError) == "" {
		return commitID, "fresh", updatedAt
	}
	return commitID, "stale", updatedAt
}

func sliceRelatedMatch(rec storage.AutomationDefinitionRecord, sl *corev1.Slice, sliceHandle string) (matched bool, inheritedFrom string) {
	if sl == nil {
		return false, ""
	}
	// 1. Explicit target_slice match.
	if rec.TargetSliceID != "" && rec.TargetSliceID == sl.GetId() {
		return true, ""
	}
	if rec.TargetSliceHandle != "" && strings.EqualFold(rec.TargetSliceHandle, sliceHandle) {
		return true, ""
	}
	// 2. Explicit filter.slices match.
	if filterHasSlice(rec.FilterJSON, sliceHandle) {
		return true, ""
	}
	// 3. Defined inside or equal to one of the slice's included paths.
	included := sl.GetDefinition().GetIncludedPaths()
	for _, inc := range included {
		if gspaths.Contains(inc, rec.Folder) {
			return true, ""
		}
	}
	// 4. Governing ancestor check (ancestor of an included path AND check producer).
	if rec.IsCheckProducer {
		for _, inc := range included {
			if gspaths.Contains(rec.Folder, inc) {
				return true, rec.Folder
			}
		}
	}
	return false, ""
}

func folderOverlapsSlicePaths(folder string, included []string) bool {
	for _, inc := range included {
		if gspaths.Contains(inc, folder) {
			return true
		}
	}
	return false
}

func filterHasSlice(filterJSON, sliceHandle string) bool {
	filterJSON = strings.TrimSpace(filterJSON)
	if filterJSON == "" || filterJSON == "{}" || sliceHandle == "" {
		return false
	}
	var f automationspec.EventFilter
	if err := json.Unmarshal([]byte(filterJSON), &f); err != nil {
		return false
	}
	for _, s := range f.Slices {
		if strings.EqualFold(strings.TrimSpace(s), sliceHandle) {
			return true
		}
	}
	return false
}

func (s *AutomationService) attachAuthorizedLastRuns(ctx context.Context, subjectID, account string, defs []*corev1.AutomationDefinition) {
	if len(defs) == 0 || s.Automations == nil {
		return
	}
	runAllowedFolders := map[string]bool{}
	var ids []string
	for _, def := range defs {
		f := def.GetFolder()
		allowed, cached := runAllowedFolders[f]
		if !cached {
			allowed = s.ensureAutomationFolderRunReadAccess(ctx, subjectID, account, f) == nil
			runAllowedFolders[f] = allowed
		}
		if allowed {
			ids = append(ids, def.GetId())
		}
	}
	if len(ids) == 0 {
		return
	}
	summaries, err := s.Automations.LatestAutomationRunSummaries(ctx, account, ids)
	if err != nil || len(summaries) == 0 {
		return
	}
	for _, def := range defs {
		if !runAllowedFolders[def.GetFolder()] {
			continue
		}
		if sum, ok := summaries[def.GetId()]; ok {
			def.LastRun = &corev1.AutomationRunSummary{
				Id:              sum.ID,
				Status:          sum.Status,
				EventKind:       sum.EventKind,
				Action:          sum.Action,
				ChangesetId:     sum.ChangesetID,
				CommitId:        sum.CommitID,
				TriggeredBy:     sum.TriggeredBy,
				TriggeredByKind: sum.TriggeredByKind,
				Error:           sum.Error,
				CreatedAt:       formatTime(sum.CreatedAt),
				StartedAt:       formatTime(sum.StartedAt),
				FinishedAt:      formatTime(sum.FinishedAt),
				IsPreview:       sum.IsPreview,
			}
		}
	}
}

func catalogRecordToProto(rec storage.AutomationDefinitionRecord) *corev1.AutomationDefinition {
	enabled := rec.Enabled
	out := &corev1.AutomationDefinition{
		Id:               rec.AutomationID,
		Name:             rec.Name,
		Folder:           rec.Folder,
		ConfigFile:       rec.ConfigFile,
		SourceOrigin:     rec.SourceOrigin,
		DisplayName:      rec.DisplayName,
		Description:      rec.Description,
		TargetSlice:      rec.TargetSliceHandle,
		TargetSliceId:    rec.TargetSliceID,
		BindingStatus:    rec.BindingStatus,
		Enabled:          &enabled,
		Required:         rec.IsRequired,
		RunsOn:           append([]string(nil), rec.RunsOn...),
		On:               append([]string(nil), rec.Triggers...),
		Paths:            append([]string(nil), rec.Paths...),
		Refs:             append([]string(nil), rec.Refs...),
		Concurrency:      rec.Concurrency,
		TimeoutMs:        rec.TimeoutMs,
		Retry:            int32(rec.Retry),
		Action:           rec.ActionKind,
		HasInputs:        rec.HasInputs,
		DefinitionCommit: rec.DefinitionCommit,
	}
	for _, chk := range rec.Checks {
		out.Checks = append(out.Checks, chk.CheckName)
	}
	if strings.TrimSpace(rec.FilterJSON) != "" && strings.TrimSpace(rec.FilterJSON) != "{}" {
		var f automationspec.EventFilter
		if err := json.Unmarshal([]byte(rec.FilterJSON), &f); err == nil {
			if len(f.Labels) > 0 || len(f.Slices) > 0 || len(f.ActorRoles) > 0 {
				out.Filter = &corev1.AutomationEventFilter{
					Labels:     append([]string(nil), f.Labels...),
					Slices:     append([]string(nil), f.Slices...),
					ActorRoles: append([]string(nil), f.ActorRoles...),
				}
			}
		}
	}
	if rec.HasSchedule || rec.CronExpr != "" {
		out.Schedule = &corev1.AutomationScheduleInfo{
			Cron:        rec.CronExpr,
			Timezone:    rec.Timezone,
			NextFireAt:  formatTime(rec.NextFireAt),
			LastFiredAt: formatTime(rec.LastFiredAt),
		}
	}
	return out
}

func matchesDefinitionRequestFilters(def *corev1.AutomationDefinition, isCheck bool, req *corev1.ListAutomationsRequest, folderPrefix string) bool {
	if folderPrefix != "" {
		f := strings.TrimRight(def.GetFolder(), "/")
		p := strings.TrimRight(folderPrefix, "/")
		if f != p && !strings.HasPrefix(f, p+"/") {
			return false
		}
	}
	if trig := strings.TrimSpace(req.GetTrigger()); trig != "" {
		found := false
		for _, ev := range def.GetOn() {
			if ev == trig {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if req.HasSchedule != nil {
		has := def.GetSchedule() != nil && strings.TrimSpace(def.GetSchedule().GetCron()) != ""
		if has != req.GetHasSchedule() {
			return false
		}
	}
	if req.HasManual != nil {
		has := false
		for _, ev := range def.GetOn() {
			if ev == automations.EventManual {
				has = true
				break
			}
		}
		if has != req.GetHasManual() {
			return false
		}
	}
	if req.IsCheck != nil {
		if isCheck != req.GetIsCheck() {
			return false
		}
	}
	if q := strings.ToLower(strings.TrimSpace(req.GetQuery())); q != "" {
		if !strings.Contains(strings.ToLower(def.GetId()), q) &&
			!strings.Contains(strings.ToLower(def.GetDisplayName()), q) &&
			!strings.Contains(strings.ToLower(def.GetDescription()), q) &&
			!strings.Contains(strings.ToLower(def.GetFolder()), q) {
			return false
		}
	}
	return true
}

// authorizedRunFolderPrefixes returns the deduplicated slice included_paths in
// account for which subjectID satisfies EnsureFolderRunReadAccess (shared
// private slices with ActionRead or public slices with ActionUseSecrets),
// allowing ListAutomationRuns to push folder visibility down before LIMIT.
func (s *AutomationService) authorizedRunFolderPrefixes(ctx context.Context, subjectID, account string) ([]string, error) {
	if subjectID == "" || s.Slices == nil {
		return nil, nil
	}
	account = strings.TrimSpace(account)
	seen := map[string]struct{}{}
	addSlice := func(sl *corev1.Slice) {
		if sl == nil || sl.GetRef() == nil || !strings.EqualFold(strings.TrimSpace(sl.GetRef().GetAccount()), account) {
			return
		}
		need := authz.ActionRead
		if strings.EqualFold(strings.TrimSpace(sl.GetDefinition().GetVisibility()), "public") {
			need = authz.ActionUseSecrets
		}
		if authorize(ctx, s.Auth, subjectID, sl, need) != nil {
			return
		}
		for _, inc := range sl.GetDefinition().GetIncludedPaths() {
			inc = strings.TrimRight(strings.TrimSpace(inc), "/")
			if inc != "" {
				seen[inc] = struct{}{}
			}
		}
	}

	if p, scoped := svckit.SliceScopedPrincipal(ctx, subjectID); scoped {
		for _, sliceID := range p.SliceIDs {
			sl, err := s.Slices.Get(ctx, sliceID)
			if err != nil {
				if errors.Is(err, storage.ErrNotFound) {
					continue
				}
				return nil, grpcError(err)
			}
			addSlice(sl)
		}
	} else {
		shared, err := s.Slices.ListShared(ctx, subjectID)
		if err != nil {
			return nil, grpcError(err)
		}
		for _, entry := range shared {
			addSlice(entry.Slice)
		}
	}

	out := make([]string, 0, len(seen))
	for prefix := range seen {
		out = append(out, prefix)
	}
	sort.Strings(out)
	return out, nil
}
