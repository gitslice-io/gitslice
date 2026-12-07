package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// IsCaseInsensitiveDir probes whether dir resides on a case-insensitive
// filesystem (such as stock macOS APFS or Windows NTFS) by creating a
// lowercase temp file and checking whether its uppercase name resolves.
func IsCaseInsensitiveDir(dir string) bool {
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	tag := hex.EncodeToString(suffix[:])
	lower := filepath.Join(dir, ".gs-case-probe-"+tag+"-a")
	upper := filepath.Join(dir, ".gs-case-probe-"+tag+"-A")
	f, err := os.OpenFile(lower, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_ = f.Close()
	defer os.Remove(lower)
	_, err = os.Lstat(upper)
	return err == nil
}

// FindCaseCollisions groups distinct paths that collapse to the same
// lower-cased path on case-insensitive filesystems (e.g. ipt_TTL.h and
// ipt_ttl.h). Returned groups and paths within each group are sorted.
func FindCaseCollisions(paths []string) [][]string {
	if len(paths) < 2 {
		return nil
	}
	groups := make(map[string][]string, len(paths))
	for _, p := range paths {
		key := strings.ToLower(p)
		groups[key] = append(groups[key], p)
	}
	var out [][]string
	for _, list := range groups {
		if len(list) < 2 {
			continue
		}
		sort.Strings(list)
		uniq := list[:0]
		for _, p := range list {
			if len(uniq) == 0 || uniq[len(uniq)-1] != p {
				uniq = append(uniq, p)
			}
		}
		if len(uniq) >= 2 {
			out = append(out, uniq)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i][0] < out[j][0]
	})
	return out
}
