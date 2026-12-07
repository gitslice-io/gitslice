package shell

import (
	"fmt"
	"path"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func shellScope(app clibase.App, deps Deps, s clibase.Session, sliceRef string) (rootPath, scopeLabel string, workspaceScoped bool, syntheticDirs map[string]*corev1.TreeEntry, mutationSlice *corev1.Slice, err error) {
	if strings.TrimSpace(sliceRef) != "" {
		return explicitShellScope(s, sliceRef)
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		if clibase.IsUserErrorCode(err, "not_in_workspace") {
			scopeLabel, syntheticDirs, slice, err := personalHomeShellScope(deps, s)
			if err != nil {
				return "", "", false, nil, nil, err
			}
			if scopeLabel != "" {
				return "/", scopeLabel, false, syntheticDirs, slice, nil
			}
			return "/", "/", false, nil, nil, nil
		}
		return "", "", false, nil, nil, err
	}
	if len(ws.IncludedPaths) == 0 {
		return "", "", false, nil, nil, fmt.Errorf("workspace has no included paths")
	}
	rootPath, err = canonicalIncludedRoot(ws.IncludedPaths[0])
	if err != nil {
		return "", "", false, nil, nil, err
	}
	slice, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
	})
	if err != nil {
		return "", "", false, nil, nil, err
	}
	return rootPath, ws.Account + ":" + ws.Slice, true, nil, slice, nil
}

func explicitShellScope(s clibase.Session, sliceRef string) (rootPath, scopeLabel string, workspaceScoped bool, syntheticDirs map[string]*corev1.TreeEntry, mutationSlice *corev1.Slice, err error) {
	ref, err := s.ResolveSliceRef(sliceRef, false)
	if err != nil {
		return "", "", false, nil, nil, err
	}
	slice, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{Ref: ref})
	if err != nil {
		return "", "", false, nil, nil, err
	}
	if slice.Definition == nil || len(slice.Definition.IncludedPaths) == 0 {
		return "", "", false, nil, nil, fmt.Errorf("slice %s:%s has no included paths", ref.Account, ref.Slice)
	}
	rootPath = "/"
	return rootPath, ref.Account + ":" + ref.Slice, true, nil, slice, nil
}

func shellProjectionRoots(sliceRef string, slice *corev1.Slice, workspaceScoped bool) ([]string, error) {
	if strings.TrimSpace(sliceRef) == "" && workspaceScoped {
		return nil, nil
	}
	if slice == nil || slice.Definition == nil || len(slice.Definition.IncludedPaths) == 0 {
		return nil, nil
	}
	roots := make([]string, 0, len(slice.Definition.IncludedPaths))
	for _, included := range slice.Definition.IncludedPaths {
		root, err := canonicalIncludedRoot(included)
		if err != nil {
			return nil, err
		}
		roots = append(roots, root)
	}
	return roots, nil
}

func personalHomeShellScope(deps Deps, s clibase.Session) (string, map[string]*corev1.TreeEntry, *corev1.Slice, error) {
	resolveHome := deps.PersonalHomeSlice
	if resolveHome == nil {
		resolveHome = defaultPersonalHomeSlice
	}
	slice, err := resolveHome(s)
	if err != nil {
		if clibase.IsUserErrorCode(err, "no_home_slice") {
			return "", nil, nil, nil
		}
		return "", nil, nil, err
	}
	accountSlug := slice.Ref.Account
	homeRoot := "/" + accountSlug
	if slice.Definition != nil && len(slice.Definition.IncludedPaths) > 0 {
		root, err := workspace.CleanGlobalPath(slice.Definition.IncludedPaths[0])
		if err != nil {
			return "", nil, nil, err
		}
		homeRoot = root
	}
	return accountSlug + ":home", map[string]*corev1.TreeEntry{
		homeRoot: {
			Path: homeRoot,
			Name: path.Base(homeRoot),
			Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY,
		},
	}, slice, nil
}

func defaultPersonalHomeSlice(s clibase.Session) (*corev1.Slice, error) {
	accountSlug, err := s.PersonalAccountSlug()
	if err != nil {
		return nil, err
	}
	slice, err := s.Slice().ResolveSlice(s.Ctx(), &corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{Account: accountSlug, Slice: "home"},
	})
	if err != nil {
		if grpcstatus.Code(err) == codes.NotFound || grpcstatus.Code(err) == codes.PermissionDenied {
			return nil, clibase.UserError("no_home_slice", "personal home slice was not found for "+accountSlug, "Choose a username in the web app to create your account.")
		}
		return nil, err
	}
	return slice, nil
}

func canonicalIncludedRoot(value string) (string, error) {
	cleaned, err := workspace.CleanGlobalPath(value)
	if err != nil {
		return "", err
	}
	if cleaned == "/" {
		return "", fmt.Errorf("workspace included path must not be repository root")
	}
	return cleaned, nil
}
