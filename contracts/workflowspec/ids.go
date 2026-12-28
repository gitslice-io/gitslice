package workflowspec

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

var (
	localNamePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	stepIDPattern      = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	serviceNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	secretNamePattern  = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
	inputNamePattern   = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$`)
	outputKeyPattern   = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$`)
	labelPattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	groupPattern       = regexp.MustCompile(`^@[a-z0-9][a-z0-9_-]{0,63}/[a-z0-9][a-z0-9._-]{0,63}$`)
	runnerIDPattern    = regexp.MustCompile(`^(?:runner|agent)_[0-9a-f]{8,64}$`)
	commitPinPattern   = regexp.MustCompile(`^sha256:[0-9a-f]{8,64}$`)
	tagPinPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	sliceHandlePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}/[a-z0-9][a-z0-9._-]{0,63}$`)
)

// ValidateLocalName checks that a workflow or check local name matches
// lowercase ASCII [a-z0-9][a-z0-9._-]{0,63}.
func ValidateLocalName(name string) error {
	if !localNamePattern.MatchString(name) {
		return fmt.Errorf("invalid name %q: must match ^[a-z0-9][a-z0-9._-]{0,63}$", name)
	}
	return nil
}

// ValidOutputKey reports whether key is a valid named output key.
func ValidOutputKey(key string) bool {
	return outputKeyPattern.MatchString(strings.TrimSpace(key))
}

// NormalizeFolder normalizes a canonical folder path (e.g. "//acme/backend/" -> "/acme/backend").
func NormalizeFolder(folder string) (account string, canonical string, err error) {
	f := strings.TrimSpace(folder)
	if f == "" {
		return "", "", fmt.Errorf("folder path is empty")
	}
	if strings.HasPrefix(f, "//") {
		f = "/" + strings.TrimPrefix(f, "//")
	}
	if !strings.HasPrefix(f, "/") {
		return "", "", fmt.Errorf("folder %q must be canonical (/<account>[/...])", folder)
	}
	f = strings.TrimRight(f, "/")
	if f == "" {
		return "", "", fmt.Errorf("folder %q must include an account root", folder)
	}
	segs := strings.Split(strings.TrimPrefix(f, "/"), "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", fmt.Errorf("folder %q contains invalid path segment %q", folder, seg)
		}
	}
	return segs[0], "/" + strings.Join(segs, "/"), nil
}

// QualifyID returns the canonical folder-qualified ID ("<rel_folder>/<name>"
// relative to the account root, or "<name>" at the account root).
// This applies uniformly to both Workflow IDs and Check keys (H1).
func QualifyID(account, folder, localName string) (string, error) {
	if err := ValidateLocalName(localName); err != nil {
		return "", err
	}
	acct, canonFolder, err := NormalizeFolder(folder)
	if err != nil {
		return "", err
	}
	account = strings.Trim(strings.TrimSpace(account), "/")
	if account != "" && account != acct {
		return "", fmt.Errorf("folder %q does not belong to account %q", folder, account)
	}
	root := "/" + acct
	if canonFolder == root {
		return localName, nil
	}
	rel := strings.TrimPrefix(canonFolder, root+"/")
	if rel == "" {
		return localName, nil
	}
	return rel + "/" + localName, nil
}

// ValidateRelativePath ensures a script, worker, Dockerfile, or prompt path is
// relative, normalized, and cannot traverse outside its root directory.
func ValidateRelativePath(raw, field string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%s is empty", field)
	}
	if strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("%s %q must be a relative POSIX path", field, raw)
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%s %q escapes its root directory", field, raw)
	}
	return cleaned, nil
}

// ValidateSliceHandle validates "<account>/<slice>" and ensures same-account binding.
func ValidateSliceHandle(raw, definingAccount string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if !sliceHandlePattern.MatchString(s) {
		return "", fmt.Errorf("slice %q must match <account>/<slice>", raw)
	}
	targetAccount, _, _ := strings.Cut(s, "/")
	if definingAccount != "" && targetAccount != definingAccount {
		return "", fmt.Errorf("slice %q crosses account boundary (defining account is %q)", raw, definingAccount)
	}
	return s, nil
}
