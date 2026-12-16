package service

import (
	"context"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/owners"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GetFolderPolicy returns the effective folder policy at a canonical folder:
// nearest governing owners config (.gitslice/config.yaml or legacy
// .gitslice/owners.yaml), inherited checks/automations (.gitslice/config.yaml,
// .gitslice/automations/*.yaml, or legacy .gitslice/automations.yaml),
// effective folder secrets (scoped by caller authorization), and the account's
// default CI runner pool.
func (s *AutomationService) GetFolderPolicy(ctx context.Context, req *corev1.GetFolderPolicyRequest) (*corev1.FolderPolicyResponse, error) {
	if s == nil || s.Repository == nil || s.Tree.Objects == nil {
		return nil, status.Error(codes.Unavailable, "folder policy inspection is not configured on this server")
	}
	subjectID := optionalSubject(ctx)
	folder, err := gspaths.CanonicalPrefix(strings.TrimSpace(req.GetPath()))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "path: %v", err)
	}
	account := strings.Split(strings.Trim(folder, "/"), "/")[0]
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

	out := &corev1.FolderPolicyResponse{
		Folder:   folder,
		Account:  account,
		CommitId: head.GetCommitId(),
	}

	// 1. Nearest governing owners config (.gitslice/config.yaml first, legacy .gitslice/owners.yaml fallback).
	ownerReader := newGitsliceTreeReader(s.Repository, s.Tree.Objects, maxAutomationFileBytes, "", automations.ErrNotFound)
	for _, dir := range gitslicecfg.FolderSpine(account, folder+"/_") {
		unifiedPath := gitslicecfg.ConfigPathForDir(dir, gitslicecfg.UnifiedConfigPath)
		data, exists, readErr := ownerReader.ReadConfig(ctx, tree, unifiedPath)
		if readErr != nil {
			return nil, grpcError(readErr)
		}
		if exists {
			parsed, present, parseErr := owners.ParseConfig(dir, data)
			if parseErr != nil {
				out.Problems = append(out.Problems, &corev1.FolderPolicyProblem{
					Kind:    "owners",
					Folder:  dir,
					File:    unifiedPath,
					Message: parseErr.Error(),
				})
				break
			}
			if present && parsed != nil {
				out.OwnerConfigPath = unifiedPath
				out.OwnerSourceFolder = dir
				for _, rule := range parsed.Rules {
					out.OwnerRules = append(out.OwnerRules, &corev1.FolderOwnerRule{
						Paths:        append([]string(nil), rule.Paths...),
						Owners:       append([]string(nil), rule.Owners...),
						Require:      int32(rule.Require),
						RequireHuman: int32(rule.RequireHuman),
					})
				}
				break
			}
		}

		legacyPath := gitslicecfg.ConfigPathForDir(dir, owners.ConfigName)
		legacyData, legacyExists, legacyReadErr := ownerReader.ReadConfig(ctx, tree, legacyPath)
		if legacyReadErr != nil {
			return nil, grpcError(legacyReadErr)
		}
		if !legacyExists {
			continue
		}
		parsed, parseErr := owners.Parse(dir, legacyData)
		if parseErr != nil {
			out.Problems = append(out.Problems, &corev1.FolderPolicyProblem{
				Kind:    "owners",
				Folder:  dir,
				File:    legacyPath,
				Message: parseErr.Error(),
			})
			break
		}
		out.OwnerConfigPath = legacyPath
		out.OwnerSourceFolder = dir
		for _, rule := range parsed.Rules {
			out.OwnerRules = append(out.OwnerRules, &corev1.FolderOwnerRule{
				Paths:        append([]string(nil), rule.Paths...),
				Owners:       append([]string(nil), rule.Owners...),
				Require:      int32(rule.Require),
				RequireHuman: int32(rule.RequireHuman),
			})
		}
		break
	}

	// 2. Automations along ancestor chain from /<account> down to folder,
	// projecting CI check automations into out.Checks for policy display.
	matches, trigProblems, err := automations.List(ctx, s.Tree, tree, account, folder)
	if err != nil {
		return nil, grpcError(err)
	}
	for _, m := range matches {
		m = s.enrichAutomationMatch(ctx, account, head.GetCommitId(), tree, m)
		out.Automations = append(out.Automations, automationDefinitionProto(m))
		cfgPath := m.ConfigFile
		if cfgPath == "" {
			cfgPath = strings.TrimSuffix(m.Folder, "/") + "/" + automations.FileName
		}
		runCmd := ""
		if m.Automation.Action.Bash != nil {
			runCmd = m.Automation.Action.Bash.Run
			if runCmd == "" {
				runCmd = m.Automation.Action.Bash.Script
			}
		}
		switch {
		case len(m.Automation.Checks) > 0:
			for _, localCheck := range m.Automation.Checks {
				out.Checks = append(out.Checks, &corev1.FolderCheckDefinition{
					Id:         automations.CheckID(m.ID, localCheck),
					Name:       localCheck,
					Folder:     m.Folder,
					ConfigPath: cfgPath,
					Run:        runCmd,
					Paths:      append([]string(nil), m.Automation.Paths...),
					StartedBy:  "automation",
					Required:   m.Automation.Required,
				})
			}
		case m.Automation.Action.Bash != nil && m.Automation.Action.Bash.UsesDaemonContainer():
			out.Checks = append(out.Checks, &corev1.FolderCheckDefinition{
				Id:         m.ID,
				Name:       m.Name,
				Folder:     m.Folder,
				ConfigPath: cfgPath,
				Run:        runCmd,
				Paths:      append([]string(nil), m.Automation.Paths...),
				StartedBy:  "automation",
				Required:   m.Automation.Required,
			})
		}
	}
	for _, p := range trigProblems {
		out.Problems = append(out.Problems, &corev1.FolderPolicyProblem{
			Kind:    "triggers",
			Folder:  p.Folder,
			File:    p.File,
			Message: p.Message,
		})
	}

	// 4. Effective secrets applying at folder (metadata only, authorized by role).
	if s.Slices != nil && subjectID != "" {
		isAdmin, adminErr := canAuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin)
		if adminErr != nil {
			return nil, adminErr
		}
		canSeeSecretNames := isAdmin
		if !canSeeSecretNames {
			canSeeSecretNames = s.ensureAutomationFolderAccess(ctx, subjectID, account, folder, authz.ActionUseSecrets) == nil
		}
		if canSeeSecretNames {
			out.CanManageSecrets = isAdmin
			allSecrets, secErr := s.Slices.ListSecrets(ctx, account)
			if secErr != nil {
				return nil, grpcError(secErr)
			}
			type effectiveSecret struct {
				secret       storage.Secret
				sourceFolder string
			}
			byName := map[string]effectiveSecret{}
			for _, sec := range allSecrets {
				at, ok := storage.SecretAppliesAt(sec.Paths, folder)
				if !ok {
					continue
				}
				if prev, exists := byName[sec.Name]; !exists || len(at) > len(prev.sourceFolder) {
					byName[sec.Name] = effectiveSecret{secret: sec, sourceFolder: at}
				}
			}
			names := make([]string, 0, len(byName))
			for name := range byName {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				eff := byName[name]
				entry := &corev1.FolderSecretEntry{Name: name}
				if isAdmin {
					entry.SecretId = eff.secret.ID
					entry.SourceFolder = eff.sourceFolder
					entry.Paths = append([]string(nil), eff.secret.Paths...)
				}
				out.Secrets = append(out.Secrets, entry)
			}
		}

		// 5. Account CI runner pool for account members.
		if authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead) == nil {
			ids, names, poolErr := s.Slices.AccountCIDaemons(ctx, account)
			if poolErr == nil {
				out.CiDaemonIds = ids
				out.CiDaemonNames = names
			}
		}
	}

	return out, nil
}
