package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectstore"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

const (
	maxWorkflowFileBytes = 512 << 10
	workflowActorPrefix  = "workflow:"
)

// TreeFiles exposes Gitslice repository trees and object blobs to the v2
// workflowspec compiler and template resolver.
type TreeFiles struct {
	Repository storage.RepositoryStore
	Objects    ObjectStore
}

// ReadFile implements workflowspec.TreeReader.
func (t TreeFiles) ReadFile(ctx context.Context, rootTreeID, filePath string) ([]byte, error) {
	if t.Repository == nil || t.Objects == nil || strings.TrimSpace(rootTreeID) == "" {
		return nil, workflowspec.ErrNotFound
	}
	entry, err := t.Repository.GetFileAtTree(ctx, rootTreeID, filePath)
	if errors.Is(err, storage.ErrNotFound) || entry == nil {
		return nil, workflowspec.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if entry.Size > maxWorkflowFileBytes {
		return nil, fmt.Errorf("file %s exceeds %d byte workflow config limit", filePath, maxWorkflowFileBytes)
	}
	rc, err := t.Objects.Get(ctx, objectstore.BlobKey(entry.ContentHash), 0, 0)
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, os.ErrNotExist) || (err != nil && strings.Contains(strings.ToLower(err.Error()), "not found")) {
		return nil, workflowspec.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxWorkflowFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxWorkflowFileBytes {
		return nil, fmt.Errorf("file %s exceeds %d byte workflow config limit", filePath, maxWorkflowFileBytes)
	}
	return data, nil
}

// ListDir implements workflowspec.DirLister.
func (t TreeFiles) ListDir(ctx context.Context, rootTreeID, dirPath string) ([]string, error) {
	if t.Repository == nil || strings.TrimSpace(rootTreeID) == "" {
		return nil, workflowspec.ErrNotFound
	}
	entries, err := t.Repository.ListDirectoryAtTree(ctx, rootTreeID, dirPath)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, workflowspec.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Kind == "directory" || entry.Kind == "dir" || entry.Kind == "tree" {
			continue
		}
		if p := strings.TrimSpace(entry.Path); p != "" {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

// sliceTemplateLoader implements workflowspec.TemplateLoader against the
// repository tree and immutable slice tags, enforcing cross-account public
// slice readability and immutable pin requirements.
type sliceTemplateLoader struct {
	Repository storage.RepositoryStore
	Slices     storage.SliceStore
	Auth       storage.RoleLookupStore
	Tree       TreeFiles
	// Optional caller live tree override for same-account unpinned references.
	CallerCommitID   string
	CallerRootTreeID string
}

// LoadAndAuthorize implements workflowspec.TemplateLoader.
func (l *sliceTemplateLoader) LoadAndAuthorize(ctx context.Context, callerAccount, _ string, ref workflowspec.UsesRef) (*workflowspec.ResolvedTemplateSource, error) {
	if l == nil || l.Repository == nil {
		return nil, fmt.Errorf("%w: repository unavailable", storage.ErrInvalid)
	}
	sameAccount := strings.EqualFold(strings.TrimSpace(ref.Account), strings.TrimSpace(callerAccount))
	if !sameAccount && ref.Pin == "" {
		return nil, fmt.Errorf("%w: cross-account uses %s must be pinned with @<tag> or @sha256:<commit>", storage.ErrInvalid, ref.Raw)
	}

	var readableSliceIDs []string
	tagCommits := map[string]string{}
	if l.Slices != nil {
		covering, err := l.Slices.CoveringIDsByPath(ctx, []string{ref.Folder})
		if err != nil {
			return nil, err
		}
		for _, sliceID := range covering[ref.Folder] {
			slice, err := l.Slices.Get(ctx, sliceID)
			if err != nil {
				if errors.Is(err, storage.ErrNotFound) {
					continue
				}
				return nil, err
			}
			isPublic := strings.EqualFold(strings.TrimSpace(slice.GetDefinition().GetVisibility()), "public")
			if !sameAccount && !isPublic {
				continue
			}
			readableSliceIDs = append(readableSliceIDs, sliceID)
			tags, err := l.Slices.ListTags(ctx, sliceID)
			if err != nil {
				continue
			}
			for _, t := range tags {
				name := strings.TrimSpace(t.Name)
				if name != "" && tagCommits[name] == "" {
					tagCommits[name] = t.CommitID
				}
			}
		}
	}
	if !sameAccount && len(readableSliceIDs) == 0 {
		return nil, fmt.Errorf("%w: template %s is not in a public slice readable by %s", storage.ErrUnauthorized, ref.Raw, callerAccount)
	}

	var commitID, treeID string
	switch ref.PinKind {
	case "":
		if l.CallerRootTreeID != "" && sameAccount {
			commitID = l.CallerCommitID
			treeID = l.CallerRootTreeID
		} else {
			targetRef := storage.DefaultTargetRef
			if resolved, rerr := resolveAccountTargetRef(ctx, l.Auth, ref.Account, ""); rerr == nil && resolved != "" {
				targetRef = resolved
			}
			head, err := l.Repository.GetRef(ctx, targetRef)
			if err != nil {
				return nil, err
			}
			commitID = head.GetCommitId()
			treeID, err = l.Repository.RootTreeForCommit(ctx, commitID)
			if err != nil {
				return nil, err
			}
		}
	case "commit":
		commitID = ref.Pin
		var err error
		treeID, err = l.Repository.RootTreeForCommit(ctx, commitID)
		if err != nil {
			return nil, err
		}
	case "tag":
		commitID = tagCommits[ref.Pin]
		if commitID == "" {
			return nil, fmt.Errorf("%w: tag %q not found on any readable slice covering %s", storage.ErrNotFound, ref.Pin, ref.Folder)
		}
		var err error
		treeID, err = l.Repository.RootTreeForCommit(ctx, commitID)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: unsupported pin kind %q", storage.ErrInvalid, ref.PinKind)
	}

	candidates := []string{
		ref.Folder + "/" + ref.Name + ".yaml",
		ref.Folder + "/" + ref.Name + ".yml",
	}
	var yamlBytes []byte
	var filePath string
	for _, cand := range candidates {
		data, err := l.Tree.ReadFile(ctx, treeID, cand)
		if err == nil {
			yamlBytes = data
			filePath = cand
			break
		}
		if !errors.Is(err, workflowspec.ErrNotFound) {
			return nil, err
		}
	}
	if filePath == "" {
		return nil, fmt.Errorf("%w: template %s not found at %s", storage.ErrNotFound, ref.Raw, ref.Folder)
	}

	scriptBytes := map[string][]byte{}
	if tpl, err := workflowspec.ParseTemplate(yamlBytes); err == nil && tpl != nil {
		loadRel := func(rel string) {
			rel = strings.TrimSpace(rel)
			if rel == "" {
				return
			}
			full := path.Clean(path.Join(ref.Folder, rel))
			if !pathWithinFolder(full, ref.Folder) {
				return
			}
			if b, rerr := l.Tree.ReadFile(ctx, treeID, full); rerr == nil {
				scriptBytes[rel] = b
			}
		}
		if tpl.Bash != nil && tpl.Bash.Script != "" {
			loadRel(tpl.Bash.Script)
		}
		if tpl.Worker != nil && tpl.Worker.Entry != "" {
			loadRel(tpl.Worker.Entry)
		}
		if tpl.Agent != nil && tpl.Agent.PromptFile != "" {
			loadRel(tpl.Agent.PromptFile)
		}
	}

	return &workflowspec.ResolvedTemplateSource{
		CommitID:    commitID,
		TreeID:      treeID,
		FilePath:    filePath,
		YAMLBytes:   yamlBytes,
		ScriptBytes: scriptBytes,
	}, nil
}

// availableTemplateTags collects sorted immutable tag names from readable slices covering folder.
func availableTemplateTags(ctx context.Context, slices storage.SliceStore, account, folder string, sameAccount bool) []string {
	if slices == nil {
		return nil
	}
	covering, err := slices.CoveringIDsByPath(ctx, []string{folder})
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, sliceID := range covering[folder] {
		sl, err := slices.Get(ctx, sliceID)
		if err != nil || sl == nil {
			continue
		}
		isPublic := strings.EqualFold(strings.TrimSpace(sl.GetDefinition().GetVisibility()), "public")
		if !sameAccount && !isPublic {
			continue
		}
		tags, err := slices.ListTags(ctx, sliceID)
		if err != nil {
			continue
		}
		for _, t := range tags {
			name := strings.TrimSpace(t.Name)
			if name != "" && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}

func folderOfWorkflowID(account, workflowID string) string {
	acct := strings.Trim(strings.TrimSpace(account), "/")
	id := strings.Trim(strings.TrimSpace(workflowID), "/")
	if acct == "" {
		return "/"
	}
	if !strings.Contains(id, "/") {
		return "/" + acct
	}
	dir := path.Dir(id)
	if dir == "." || dir == "/" || dir == "" {
		return "/" + acct
	}
	return "/" + acct + "/" + strings.Trim(dir, "/")
}

func normalizeSliceCheckoutPrefixes(account string, includedPaths []string) ([]string, error) {
	acctRoot := "/" + strings.Trim(strings.TrimSpace(account), "/")
	seen := map[string]struct{}{}
	out := make([]string, 0, len(includedPaths))
	for _, raw := range includedPaths {
		canon, err := gspaths.CanonicalPrefix(raw)
		if err != nil {
			return nil, err
		}
		if !gspaths.Contains(acctRoot, canon) {
			return nil, fmt.Errorf("slice path %q escapes account %s", raw, account)
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}
	sort.Strings(out)
	return out, nil
}

func computeCheckoutScopeHash(prefixes []string) string {
	cp := append([]string(nil), prefixes...)
	sort.Strings(cp)
	raw, _ := json.Marshal(cp)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func pathWithinPrefixes(candidate string, prefixes []string) bool {
	canon := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(candidate), "/"))
	for _, p := range prefixes {
		base := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(p), "/"))
		if base == "/" || canon == base || strings.HasPrefix(canon, base+"/") {
			return true
		}
	}
	return false
}

func canonicalCleanPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	cleaned := path.Clean("/" + strings.TrimLeft(trimmed, "/"))
	return cleaned
}

func pathsOverlap(a, b string) bool {
	ca := canonicalCleanPath(a)
	cb := canonicalCleanPath(b)
	if ca == "" || cb == "" {
		return false
	}
	if ca == "/" || cb == "/" || ca == cb {
		return true
	}
	return strings.HasPrefix(ca, cb+"/") || strings.HasPrefix(cb, ca+"/")
}

func pathWithinFolder(filePath, folder string) bool {
	cf := canonicalCleanPath(filePath)
	cdir := canonicalCleanPath(folder)
	if cf == "" || cdir == "" {
		return false
	}
	if cdir == "/" {
		return true
	}
	return cf == cdir || strings.HasPrefix(cf, cdir+"/")
}

func touchesGitslice(filePath string) bool {
	return gitslicecfg.FirstGitslicePath([]string{filePath}) != ""
}

func collectPatchsetEditedPaths(ps *corev1.Patchset) []string {
	if ps == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(raw string) {
		c := canonicalCleanPath(raw)
		if c == "" || c == "/" {
			return
		}
		if _, dup := seen[c]; dup {
			return
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	for _, p := range ps.GetChangedPaths() {
		add(p)
	}
	for _, e := range ps.GetFileEdits() {
		if e == nil {
			continue
		}
		add(e.GetPath())
		if e.GetOldPath() != "" {
			add(e.GetOldPath())
		}
	}
	sort.Strings(out)
	return out
}

// folderRequiredChecksForPaths compiles v2 checks/workflows along the folder
// spine of editedPaths at commitID and returns the sorted canonical check keys
// required for those paths.
func (s *ChangesetService) folderRequiredChecksForPaths(ctx context.Context, account, commitID string, editedPaths []string) ([]string, error) {
	if s == nil || s.Repository == nil || s.ObjectStore == nil || strings.TrimSpace(account) == "" || strings.TrimSpace(commitID) == "" || len(editedPaths) == 0 {
		return nil, nil
	}
	commit, err := s.Repository.GetCommit(ctx, commitID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	folderSet := map[string]struct{}{}
	for _, ep := range editedPaths {
		for _, dir := range gitslicecfg.FolderSpine(account, ep) {
			folderSet[dir] = struct{}{}
		}
	}
	folders := make([]string, 0, len(folderSet))
	for dir := range folderSet {
		folders = append(folders, dir)
	}
	sort.Strings(folders)

	tree := TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}
	seen := map[string]struct{}{}
	var required []string
	for _, dir := range folders {
		cf, loadErr := workflowspec.LoadFolder(ctx, tree, commit.GetRootTreeId(), account, dir, workflowspec.ErrNotFound)
		if loadErr != nil || cf == nil {
			continue
		}
		for _, wf := range cf.Workflows {
			if !wf.Enabled || len(wf.Checks) == 0 {
				continue
			}
			if !workflowMatchesPaths(wf, editedPaths) {
				continue
			}
			for _, ck := range wf.Checks {
				if !ck.Required {
					continue
				}
				if _, dup := seen[ck.Key]; !dup {
					seen[ck.Key] = struct{}{}
					required = append(required, ck.Key)
				}
			}
		}
	}
	sort.Strings(required)
	return required, nil
}

func validateSliceIncludePaths(account, sliceHandle string, boundPrefixes, includes []string) error {
	if len(includes) == 0 {
		return nil
	}
	acctRoot := "/" + strings.Trim(strings.TrimSpace(account), "/")
	for _, raw := range includes {
		target := strings.TrimSpace(raw)
		if target == "" {
			continue
		}
		if !strings.HasPrefix(target, "/") {
			target = path.Join(acctRoot, target)
		}
		canon, err := gspaths.CanonicalPrefix(target)
		if err != nil {
			return fmt.Errorf("include path %q: %w", raw, err)
		}
		if !pathWithinPrefixes(canon, boundPrefixes) {
			return fmt.Errorf("include path %q escapes slice %s checkout scope", raw, sliceHandle)
		}
	}
	return nil
}

func computeWorkflowAuthorityDigest(wf *workflowspec.CompiledWorkflow, sliceID string, sliceVersion int64, checkoutScopeHash string) string {
	revDigest := wf.RevisionDigest
	if revDigest == "" {
		revDigest = workflowspec.ComputeRevisionDigest(wf)
	}
	var resolvedServices []workflowspec.ServiceSpec
	if wf.Bash != nil && wf.Bash.Container != nil {
		for _, svc := range wf.Bash.Container.ResolvedServices {
			resolvedServices = append(resolvedServices, svc)
		}
	}
	in := workflowspec.AuthorityDigestInput{
		RevisionDigest:     revDigest,
		TargetSliceID:      sliceID,
		TargetSliceVersion: sliceVersion,
		CheckoutScopeHash:  checkoutScopeHash,
		Secrets:            append([]string(nil), wf.Secrets...),
		SecretBindings:     wf.SecretBindings,
		Reveal:             append([]string(nil), wf.Reveal...),
		Network:            append([]string(nil), wf.Network...),
		Egress:             wf.Egress,
		Capabilities:       append([]string(nil), wf.Capabilities...),
		RunsOn:             wf.RunsOn,
		ResolvedServices:   resolvedServices,
		TemplatePins:       append([]workflowspec.TemplatePin(nil), wf.TemplatePins...),
	}
	if wf.Agent != nil {
		in.AgentRole = wf.Agent.Role
		in.AgentWritePaths = append([]string(nil), wf.Agent.WritePaths...)
		in.AgentAllowedTools = append([]string(nil), wf.Agent.AllowedTools...)
		in.AgentSandbox = wf.Agent.Sandbox
		in.AgentMaxChangesets = wf.Agent.MaxChangesets
	}
	return workflowspec.ComputeAuthorityDigest(in)
}

func compiledWorkflowToProto(wf workflowspec.CompiledWorkflow, def storage.WorkflowDefinitionRecord, authzTier string, actions *corev1.AllowedActions) *corev1.WorkflowDefinition {
	on := make([]string, 0, len(wf.Triggers))
	var paths, changes, refs []string
	var filter *corev1.WorkflowEventFilter
	var sched *corev1.WorkflowScheduleInfo
	var manual *corev1.WorkflowManualPolicy
	for _, tr := range wf.Triggers {
		on = append(on, tr.Event)
		paths = append(paths, tr.Paths...)
		changes = append(changes, tr.Changes...)
		refs = append(refs, tr.Refs...)
		if tr.Filter != nil && filter == nil {
			filter = &corev1.WorkflowEventFilter{
				Labels:     append([]string(nil), tr.Filter.Labels...),
				Slices:     append([]string(nil), tr.Filter.Slices...),
				ActorRoles: append([]string(nil), tr.Filter.ActorRoles...),
			}
		}
		if tr.Event == "schedule" && sched == nil {
			sched = &corev1.WorkflowScheduleInfo{
				Cron:         tr.Cron,
				Timezone:     tr.Timezone,
				MissedPolicy: tr.MissedPolicy,
			}
		}
		if tr.Event == "manual" && manual == nil {
			manual = &corev1.WorkflowManualPolicy{
				Roles:        append([]string(nil), tr.ManualRoles...),
				RequireHuman: tr.RequireHuman,
				Confirm:      tr.Confirm,
			}
		}
	}

	checks := make([]*corev1.WorkflowCheckDeclaration, 0, len(wf.Checks))
	requiredAny := false
	checkKeys := make([]string, 0, len(wf.Checks))
	for k := range wf.Checks {
		checkKeys = append(checkKeys, k)
	}
	sort.Strings(checkKeys)
	for _, k := range checkKeys {
		c := wf.Checks[k]
		if c.Required {
			requiredAny = true
		}
		mode := string(c.ProducerMode)
		if c.ProducerMode == workflowspec.ProducerStep && c.ProducerStepID != "" {
			mode = "steps." + c.ProducerStepID
		}
		checks = append(checks, &corev1.WorkflowCheckDeclaration{
			CheckKey:     c.Key,
			Name:         c.LocalName,
			ProducerMode: mode,
			Required:     c.Required,
			LocalCi:      string(c.LocalCI),
		})
	}

	inputs := make([]*corev1.WorkflowInputSpec, 0, len(wf.Inputs))
	inNames := make([]string, 0, len(wf.Inputs))
	for k := range wf.Inputs {
		inNames = append(inNames, k)
	}
	sort.Strings(inNames)
	for _, k := range inNames {
		spec := wf.Inputs[k]
		inputs = append(inputs, &corev1.WorkflowInputSpec{
			Name:         k,
			Type:         spec.Type,
			Description:  spec.Description,
			Required:     spec.Required,
			DefaultValue: spec.Default,
			Options:      append([]string(nil), spec.Options...),
			Pattern:      spec.Pattern,
		})
	}

	var runsOnList []string
	execTarget := "hosted"
	if wf.RunsOn != nil {
		switch wf.RunsOn.TrustClass {
		case workflowspec.TrustClassHosted:
			execTarget = "hosted"
			runsOnList = []string{"hosted"}
		case workflowspec.TrustClassPool:
			execTarget = "runner"
			if wf.RunsOn.Pool != "" {
				runsOnList = append(runsOnList, "pool:"+wf.RunsOn.Pool)
			} else {
				runsOnList = append(runsOnList, "pool")
			}
			runsOnList = append(runsOnList, wf.RunsOn.Labels...)
		case workflowspec.TrustClassSelfHosted:
			execTarget = "runner"
			runsOnList = append(runsOnList, wf.RunsOn.Targets...)
		}
	} else if wf.ExecutorKind == workflowspec.ExecutorHTTP || wf.ExecutorKind == workflowspec.ExecutorSteps {
		execTarget = "server"
	}

	pb := &corev1.WorkflowDefinition{
		Id:               wf.ID,
		Name:             wf.LocalName,
		Folder:           wf.Folder,
		ConfigFile:       wf.ConfigFile,
		SourceOrigin:     def.SourceOrigin,
		DisplayName:      wf.Name,
		Description:      wf.Description,
		On:               on,
		Paths:            uniqueNonEmptyStrings(paths...),
		Changes:          uniqueNonEmptyStrings(changes...),
		Refs:             uniqueNonEmptyStrings(refs...),
		Egress:           string(wf.Egress),
		Checks:           checks,
		TimeoutMs:        wf.TimeoutMS,
		MaxAttempts:      int32(wf.Retry.MaxAttempts),
		Action:           string(wf.ExecutorKind),
		Inputs:           inputs,
		Manual:           manual,
		TargetSlice:      firstNonEmptyString(def.TargetSliceHandle, wf.Slice),
		TargetSliceId:    def.TargetSliceID,
		BindingStatus:    def.BindingStatus,
		Enabled:          wf.Enabled,
		Required:         requiredAny,
		ExecutionTarget:  execTarget,
		RunsOn:           runsOnList,
		Filter:           filter,
		Schedule:         sched,
		HasInputs:        len(inputs) > 0,
		DefinitionCommit: def.DefinitionCommit,
		RevisionDigest:   firstNonEmptyString(def.CurrentRevisionDigest, wf.RevisionDigest),
		AuthzTier:        authzTier,
		AllowedActions:   actions,
	}
	if pb.SourceOrigin == "" {
		if wf.SourceOrigin == "checks_sugar" {
			pb.SourceOrigin = "config_checks"
		} else {
			pb.SourceOrigin = "workflow_file"
		}
	}
	if wf.Concurrency != nil {
		pb.ConcurrencyGroup = wf.Concurrency.Group
		pb.ConcurrencyMode = wf.Concurrency.Policy
	}

	// Tiered authz projection: only reveal execution body / secrets metadata to authorized tiers.
	if authzTier == "authorized_details" || authzTier == "admin_security" {
		pb.Network = append([]string(nil), wf.Network...)
		if wf.Bash != nil {
			img := ""
			if wf.Bash.Container != nil {
				img = wf.Bash.Container.Image
			}
			hostExec := wf.RunsOn != nil && wf.RunsOn.HostExec
			pb.Bash = &corev1.WorkflowBashAction{
				Run:        wf.Bash.Run,
				Script:     wf.Bash.Script,
				Runtime:    wf.Bash.Runtime,
				Size:       wf.Bash.Size,
				Checkout:   wf.Bash.Checkout,
				Include:    append([]string(nil), wf.Bash.Include...),
				WorkingDir: wf.Bash.WorkingDir,
				Env:        wf.Bash.Env,
				Image:      img,
				HostExec:   hostExec,
			}
		}
		if wf.Worker != nil {
			pb.Worker = wf.Worker.Entry
		}
		if wf.HTTP != nil {
			pb.HttpUrl = wf.HTTP.URL
		}
		if wf.Uses != nil {
			pb.Uses = &corev1.WorkflowUsesAction{
				Ref:  wf.Uses.Ref.Raw,
				With: wf.Uses.With,
			}
		}
		if wf.Agent != nil {
			var ro []string
			if wf.RunsOn != nil {
				ro = append([]string(nil), wf.RunsOn.Targets...)
			}
			pb.Agent = &corev1.WorkflowAgentAction{
				RunsOn:                ro,
				Harness:               wf.Agent.Harness,
				Model:                 wf.Agent.Model,
				Slice:                 wf.Slice,
				Role:                  wf.Agent.Role,
				WritePaths:            append([]string(nil), wf.Agent.WritePaths...),
				AllowedTools:          append([]string(nil), wf.Agent.AllowedTools...),
				MaxChangesets:         int32(wf.Agent.MaxChangesets),
				MaxTurns:              int32(wf.Agent.MaxTurns),
				Prompt:                wf.Agent.Prompt,
				PromptFile:            wf.Agent.PromptFile,
				AllowUntrustedTrigger: wf.Agent.AllowUntrustedTrigger,
				Env:                   wf.Agent.Env,
			}
		}
		for _, st := range wf.Steps {
			stepPB := &corev1.WorkflowStepDefinition{
				Id:        st.ID,
				Name:      st.Name,
				Condition: st.Condition,
				Action:    string(st.ExecutorKind),
				TimeoutMs: st.TimeoutMS,
			}
			if st.Uses != nil {
				stepPB.Uses = &corev1.WorkflowUsesAction{Ref: st.Uses.Ref.Raw, With: st.Uses.With}
			}
			if st.Worker != nil {
				stepPB.Worker = st.Worker.Entry
			}
			if st.HTTP != nil {
				stepPB.HttpUrl = st.HTTP.URL
			}
			if st.Bash != nil {
				img := ""
				if st.Bash.Container != nil {
					img = st.Bash.Container.Image
				}
				stepPB.Bash = &corev1.WorkflowBashAction{
					Run:        st.Bash.Run,
					Script:     st.Bash.Script,
					Runtime:    st.Bash.Runtime,
					Size:       st.Bash.Size,
					Checkout:   st.Bash.Checkout,
					Include:    append([]string(nil), st.Bash.Include...),
					WorkingDir: st.Bash.WorkingDir,
					Env:        st.Bash.Env,
					Image:      img,
					HostExec:   st.RunsOn != nil && st.RunsOn.HostExec,
				}
			}
			pb.Steps = append(pb.Steps, stepPB)
		}
	}
	if authzTier == "admin_security" {
		pb.Secrets = append([]string(nil), wf.Secrets...)
		pb.Reveal = append([]string(nil), wf.Reveal...)
		pb.SecretBindings = wf.SecretBindings
	}
	return pb
}

// workflowRunRecordToProto converts a storage.WorkflowRunRecord into its v2 proto representation.
func workflowRunRecordToProto(run storage.WorkflowRunRecord, inv *storage.WorkflowInvocationRecord, outputs map[string]string, children []storage.WorkflowRunRecord) *corev1.WorkflowRun {
	pb := &corev1.WorkflowRun{
		Id:                 run.ID,
		Account:            run.AccountID,
		WorkflowId:         run.WorkflowID,
		InvocationId:       run.InvocationID,
		Folder:             run.Folder,
		Action:             run.Action,
		EventId:            run.EventID,
		EventKind:          run.EventKind,
		ChangesetId:        run.ChangesetID,
		PatchsetId:         run.PatchsetID,
		SubjectId:          run.SubjectID,
		CommitId:           run.CommitID,
		TargetRef:          run.TargetRef,
		DefinitionCommitId: run.DefinitionCommitID,
		AuthorityDigest:    run.AuthorityDigest,
		Phase:              run.Phase,
		WaitingReason:      run.WaitingReason,
		Conclusion:         run.Conclusion,
		Reason:             run.Reason,
		ExecutionTarget:    run.ExecutionTarget,
		TrustClass:         run.TrustClass,
		AssignedRunnerId:   run.AssignedRunnerID,
		Attempt:            int32(run.Attempt),
		ExecutionEpoch:     int32(run.ExecutionEpoch),
		ParentRunId:        run.ParentRunID,
		RootRunId:          run.RootRunID,
		ScopeKey:           run.ScopeKey,
		StepKey:            run.StepKey,
		StepIndex:          int32(run.StepIndex),
		IsRoot:             run.IsRoot,
		RerunOf:            run.RerunOf,
		SupersededByRunId:  run.SupersededByRunID,
		Error:              run.ErrorMessage,
		ResponseStatus:     int32(run.ResponseStatus),
		DetailsUrl:         run.DetailsURL,
		QueueReason:        run.QueueReason,
		TriggeredBy:        run.TriggeredBy,
		TriggeredByKind:    run.TriggeredByKind,
		Outputs:            outputs,
		ConfigFile:         run.ConfigFile,
		TemplateId:         run.TemplateID,
		TemplateCommitId:   run.TemplateCommitID,
		TargetSliceId:      run.TargetSliceID,
		TargetSliceHandle:  run.TargetSliceHandle,
		TargetSliceVersion: run.TargetSliceVersion,
		CheckoutScopeHash:  run.CheckoutScopeHash,
		PinnedCommitId:     run.PinnedCommitID,
		MinRetainedSeq:     run.MinRetainedSeq,
		LogArchivedSeq:     run.LogArchivedSeq,
		CreatedAt:          formatTime(run.CreatedAt),
	}
	if run.ExitCode != nil {
		pb.ExitCode = int32(*run.ExitCode)
	}
	if run.StartedAt != nil {
		pb.StartedAt = formatTime(*run.StartedAt)
	}
	if run.FinishedAt != nil {
		pb.FinishedAt = formatTime(*run.FinishedAt)
	}
	if run.Deadline != nil {
		pb.Deadline = formatTime(*run.Deadline)
	}
	if strings.TrimSpace(run.InputsJSON) != "" {
		var inputs map[string]string
		if json.Unmarshal([]byte(run.InputsJSON), &inputs) == nil {
			pb.Inputs = inputs
		}
	}
	if strings.TrimSpace(run.CheckoutPrefixesJSON) != "" {
		var prefixes []string
		if json.Unmarshal([]byte(run.CheckoutPrefixesJSON), &prefixes) == nil {
			pb.CheckoutPrefixes = prefixes
		}
	}
	if strings.TrimSpace(run.MetricsJSON) != "" {
		var m corev1.RunMetrics
		if json.Unmarshal([]byte(run.MetricsJSON), &m) == nil {
			pb.Metrics = &m
		}
	}
	if inv != nil {
		pb.RevisionDigest = inv.RevisionDigest
		pb.MaxAttempts = int32(inv.MaxAttempts)
		pb.IsPreview = inv.IsPreview
		pb.PreviewChangesetId = inv.PreviewChangesetID
		pb.PreviewPatchsetId = inv.PreviewPatchsetID
	}
	if len(children) > 0 {
		steps := make([]*corev1.WorkflowPipelineStep, 0, len(children))
		for _, ch := range children {
			steps = append(steps, &corev1.WorkflowPipelineStep{
				Index:      int32(ch.StepIndex),
				Id:         ch.StepKey,
				Name:       ch.StepKey,
				Phase:      ch.Phase,
				Conclusion: ch.Conclusion,
				ChildRunId: ch.ID,
				Action:     ch.Action,
			})
		}
		sort.Slice(steps, func(i, j int) bool { return steps[i].Index < steps[j].Index })
		pb.PipelineSteps = steps
	}
	return pb
}

func workflowRunSummaryProto(run storage.WorkflowRunRecord, isPreview bool) *corev1.WorkflowRunSummary {
	s := &corev1.WorkflowRunSummary{
		Id:              run.ID,
		InvocationId:    run.InvocationID,
		Phase:           run.Phase,
		Conclusion:      run.Conclusion,
		Reason:          run.Reason,
		EventKind:       run.EventKind,
		Action:          run.Action,
		ChangesetId:     run.ChangesetID,
		PatchsetId:      run.PatchsetID,
		CommitId:        run.CommitID,
		TriggeredBy:     run.TriggeredBy,
		TriggeredByKind: run.TriggeredByKind,
		Error:           run.ErrorMessage,
		CreatedAt:       formatTime(run.CreatedAt),
		IsPreview:       isPreview,
	}
	if run.StartedAt != nil {
		s.StartedAt = formatTime(*run.StartedAt)
	}
	if run.FinishedAt != nil {
		s.FinishedAt = formatTime(*run.FinishedAt)
	}
	return s
}

func checkEvidenceToProto(ev *storage.CheckEvidenceRecord) *corev1.CheckEvidence {
	if ev == nil || ev.ID == "" {
		return nil
	}
	pb := &corev1.CheckEvidence{
		Id:                  ev.ID,
		SubjectId:           ev.SubjectID,
		RequirementSetId:    ev.RequirementSetID,
		CheckKey:            ev.CheckKey,
		EvidenceKind:        ev.EvidenceKind,
		ReportedStatus:      ev.ReportedStatus,
		Conclusion:          ev.Conclusion,
		Reason:              ev.Reason,
		InvocationId:        ev.InvocationID,
		RunId:               ev.RunID,
		Summary:             ev.Summary,
		DetailsUrl:          ev.DetailsURL,
		HasLog:              strings.TrimSpace(ev.LogObjectKey) != "",
		LocalProofJson:      ev.LocalProofJSON,
		EvidenceFingerprint: ev.EvidenceFingerprint,
		ReusedFromSubjectId: ev.ReusedFromSubjectID,
		ActorSubjectId:      ev.ActorSubjectID,
		OverrideReason:      ev.OverrideReason,
		CreatedAt:           formatTime(ev.CreatedAt),
	}
	if ev.ExecutionEpoch != nil {
		pb.ExecutionEpoch = int32(*ev.ExecutionEpoch)
	}
	if strings.TrimSpace(ev.AnnotationsJSON) != "" {
		var anns []*corev1.CheckAnnotation
		if json.Unmarshal([]byte(ev.AnnotationsJSON), &anns) == nil {
			pb.Annotations = anns
		}
	}
	return pb
}

func checkVerdictToProto(
	subj storage.ValidationSubjectRecord,
	req storage.CheckRequirementRecord,
	verdict *storage.CheckVerdictRecord,
	activeEv *storage.CheckEvidenceRecord,
	overrideEv *storage.CheckEvidenceRecord,
	historyCount int,
	canOverride bool,
	canApproveAttestation bool,
) *corev1.CheckVerdict {
	mode := req.ProducerMode
	if req.ProducerMode == string(workflowspec.ProducerStep) && req.ProducerStepID != "" {
		mode = "steps." + req.ProducerStepID
	}
	status := "pending"
	if req.Applicability == "not_applicable" {
		status = "not_applicable"
	}
	var gen int64
	var updatedAt string
	if verdict != nil && verdict.Status != "" {
		status = verdict.Status
		gen = int64(verdict.VerdictGeneration)
		updatedAt = formatTime(verdict.UpdatedAt)
	}
	return &corev1.CheckVerdict{
		CheckKey:              req.CheckKey,
		RequirementSetId:      req.RequirementSetID,
		SubjectId:             subj.ID,
		ChangesetId:           subj.ChangesetID,
		PatchsetId:            subj.PatchsetID,
		Status:                status,
		Required:              req.Required,
		LocalCi:               req.LocalCI,
		Applicability:         req.Applicability,
		ApplicabilityReason:   req.ApplicabilityReason,
		ProducerWorkflowId:    req.ProducerWorkflowID,
		ProducerMode:          mode,
		VerdictGeneration:     gen,
		ActiveEvidence:        checkEvidenceToProto(activeEv),
		OverrideEvidence:      checkEvidenceToProto(overrideEv),
		EvidenceHistoryCount:  int32(historyCount),
		UpdatedAt:             updatedAt,
		CanOverride:           canOverride,
		CanApproveAttestation: canApproveAttestation,
	}
}

func sliceGrantRecordToProto(g storage.WorkflowSliceGrantRecord, sl *corev1.Slice, prefixes []string) *corev1.WorkflowSliceGrant {
	handle := ""
	if sl != nil && sl.GetRef() != nil {
		handle = model.FormatSliceRef(sl.GetRef().GetAccount(), sl.GetRef().GetSlice())
	}
	revoked := ""
	if g.RevokedAt != nil {
		revoked = formatTime(*g.RevokedAt)
	}
	return &corev1.WorkflowSliceGrant{
		Account:            g.AccountID,
		WorkflowId:         g.WorkflowID,
		DefiningFolder:     g.DefiningFolder,
		TargetSliceId:      g.TargetSliceID,
		TargetSliceHandle:  handle,
		TargetSliceVersion: g.TargetSliceVersion,
		CheckoutScopeHash:  g.CheckoutScopeHash,
		AuthorityDigest:    g.AuthorityDigest,
		CheckoutPrefixes:   append([]string(nil), prefixes...),
		ApprovedBy:         g.ApprovedBySubjectID,
		ApprovedAt:         formatTime(g.ApprovedAt),
		RevokedAt:          revoked,
		Active:             g.RevokedAt == nil,
	}
}
