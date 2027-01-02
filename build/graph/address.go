package graph

import (
	"fmt"
	"path"
	"strings"
)

// Address identifies a build target inside Gitslice's account-rooted monorepo
// namespace: //<account>/<dir>:<name> (or //<account>:<name> at account root).
type Address struct {
	Account string `json:"account"`
	Dir     string `json:"dir,omitempty"`
	Name    string `json:"name"`
}

// ParseAddress parses a canonical or relative target address.
// Accepted forms:
//   - "//acme/services/billing:test"
//   - "/acme/services/billing:test"
//   - ":test" (resolves against defaultAccount and defaultDir)
//   - "services/billing:test" (resolves against defaultAccount)
func ParseAddress(raw, defaultAccount, defaultDir string) (Address, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Address{}, fmt.Errorf("empty target address")
	}
	colon := strings.LastIndex(s, ":")
	if colon < 0 {
		return Address{}, fmt.Errorf("invalid target address %q: missing :target name", raw)
	}
	pathPart := strings.TrimSpace(s[:colon])
	name := strings.TrimSpace(s[colon+1:])
	if err := validateTargetName(name); err != nil {
		return Address{}, fmt.Errorf("invalid target address %q: %w", raw, err)
	}

	rawSegs := strings.Split(strings.ReplaceAll(pathPart, "\\", "/"), "/")
	for _, seg := range rawSegs {
		if seg == ".." {
			return Address{}, fmt.Errorf("invalid target address %q: path traversal not allowed", raw)
		}
	}

	var account, dir string
	switch {
	case pathPart == "":
		account = strings.TrimSpace(defaultAccount)
		dir = cleanRelDir(defaultDir)
	case strings.HasPrefix(pathPart, "//") || strings.HasPrefix(pathPart, "/"):
		trimmed := strings.TrimLeft(pathPart, "/")
		cleaned := path.Clean("/" + trimmed)
		if cleaned == "/" || strings.HasPrefix(cleaned, "/..") {
			return Address{}, fmt.Errorf("invalid target address %q: missing account", raw)
		}
		parts := strings.SplitN(strings.TrimPrefix(cleaned, "/"), "/", 2)
		account = parts[0]
		if len(parts) == 2 {
			dir = cleanRelDir(parts[1])
		}
	default:
		account = strings.TrimSpace(defaultAccount)
		dir = cleanRelDir(pathPart)
	}

	if err := validateAccountSlug(account); err != nil {
		return Address{}, fmt.Errorf("invalid target address %q: %w", raw, err)
	}
	return Address{Account: account, Dir: dir, Name: name}, nil
}

// Canonical formats the address as //<account>/<dir>:<name> or //<account>:<name>.
func (a Address) Canonical() string {
	if a.Dir == "" || a.Dir == "." {
		return "//" + a.Account + ":" + a.Name
	}
	return "//" + a.Account + "/" + a.Dir + ":" + a.Name
}

func (a Address) String() string {
	return a.Canonical()
}

// MatchesPattern matches a canonical address against common CLI target selectors:
//   - "//..." or "..." or "*" (matches all targets)
//   - "//<account>/<prefix>/..." or "<prefix>/..." (matches directory subtree)
//   - ":<name>" (matches target name in any directory)
//   - exact canonical address or relative "<dir>:<name>"
func (a Address) MatchesPattern(pattern, defaultAccount string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" || p == "*" || p == "//..." || p == "..." || p == "./..." {
		return true
	}
	if strings.HasPrefix(p, ":") {
		return a.Name == strings.TrimPrefix(p, ":")
	}
	if strings.HasSuffix(p, "/...") {
		prefix := strings.TrimSuffix(p, "/...")
		if strings.HasPrefix(prefix, "//") || strings.HasPrefix(prefix, "/") {
			trimmed := strings.TrimPrefix(path.Clean("/"+strings.TrimLeft(prefix, "/")), "/")
			parts := strings.SplitN(trimmed, "/", 2)
			if parts[0] != a.Account {
				return false
			}
			if len(parts) == 1 || parts[1] == "" {
				return true
			}
			wantDir := cleanRelDir(parts[1])
			return a.Dir == wantDir || strings.HasPrefix(a.Dir, wantDir+"/")
		}
		wantDir := cleanRelDir(prefix)
		if wantDir == "" || wantDir == "." {
			return true
		}
		return a.Dir == wantDir || strings.HasPrefix(a.Dir, wantDir+"/")
	}
	if strings.Contains(p, ":") {
		parsed, err := ParseAddress(p, defaultAccount, "")
		if err != nil {
			return false
		}
		return parsed.Canonical() == a.Canonical()
	}
	// Bare directory selector matches all targets directly in or beneath that dir.
	if strings.HasPrefix(p, "//") || strings.HasPrefix(p, "/") {
		trimmed := strings.TrimPrefix(path.Clean("/"+strings.TrimLeft(p, "/")), "/")
		parts := strings.SplitN(trimmed, "/", 2)
		if parts[0] != a.Account {
			return false
		}
		if len(parts) == 1 || parts[1] == "" {
			return true
		}
		wantDir := cleanRelDir(parts[1])
		return a.Dir == wantDir || strings.HasPrefix(a.Dir, wantDir+"/")
	}
	wantDir := cleanRelDir(p)
	if wantDir == "" || wantDir == "." {
		return true
	}
	return a.Dir == wantDir || strings.HasPrefix(a.Dir, wantDir+"/")
}

func cleanRelDir(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	s = strings.TrimPrefix(s, "./")
	s = strings.Trim(s, "/")
	if s == "" || s == "." {
		return ""
	}
	c := path.Clean(s)
	if c == "." {
		return ""
	}
	return c
}

func validateAccountSlug(account string) error {
	if account == "" {
		return fmt.Errorf("missing account")
	}
	for i := 0; i < len(account); i++ {
		c := account[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return fmt.Errorf("invalid account character %q", c)
		}
	}
	return nil
}

func validateTargetName(name string) error {
	if name == "" {
		return fmt.Errorf("missing target name")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return fmt.Errorf("invalid target name character %q", c)
		}
	}
	return nil
}
