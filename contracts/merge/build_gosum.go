package merge

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
)

// ===========================================================================
// 1. go.sum / go.work.sum
// ===========================================================================

type gosumKey struct {
	module  string
	version string
}

type gosumEntry struct {
	key  gosumKey
	hash string
}

type parsedGoSum struct {
	entries         map[gosumKey]string
	hasDuplicate    bool
	hasHashConflict bool
	conflictKey     gosumKey
	trailingNewline bool
}

func parseGoSum(data []byte, allowIdenticalDup bool) (*parsedGoSum, bool) {
	s, trailingNL, ok := buildNormalizeText(data)
	if !ok {
		return nil, false
	}
	res := &parsedGoSum{
		entries:         map[gosumKey]string{},
		trailingNewline: trailingNL || len(bytes.TrimSpace(data)) == 0,
	}
	lines := buildSplitLines(s, trailingNL)
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			// Blank lines are not standard in go.sum; allow empty file only.
			if len(lines) == 1 {
				continue
			}
			return nil, false
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, false
		}
		mod, ver, hash := fields[0], fields[1], fields[2]
		if !gosumValidModule(mod) || !gosumValidVersion(ver) || !gosumValidHash(hash) {
			return nil, false
		}
		k := gosumKey{module: mod, version: ver}
		if prev, exists := res.entries[k]; exists {
			res.hasDuplicate = true
			if prev != hash {
				res.hasHashConflict = true
				res.conflictKey = k
				return res, false
			}
			if !allowIdenticalDup {
				return res, false
			}
			continue
		}
		res.entries[k] = hash
	}
	return res, true
}

func gosumValidModule(m string) bool {
	if m == "" {
		return false
	}
	for i := 0; i < len(m); i++ {
		if m[i] <= ' ' || m[i] == 0x7f {
			return false
		}
	}
	return true
}

func gosumValidVersion(v string) bool {
	if len(v) < 2 || v[0] != 'v' {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] <= ' ' || v[i] == 0x7f {
			return false
		}
	}
	return true
}

func gosumValidHash(h string) bool {
	if !strings.HasPrefix(h, "h1:") || len(h) <= 3 {
		return false
	}
	for i := 3; i < len(h); i++ {
		c := h[i]
		isB64 := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' || c == '-' || c == '_'
		if !isB64 {
			return false
		}
	}
	return true
}

func mergeGoSum(base, ours, theirs []byte) ([]byte, bool) {
	b, ok := parseGoSum(base, false)
	if !ok {
		return nil, false
	}
	o, ok := parseGoSum(ours, false)
	if !ok {
		return nil, false
	}
	t, ok := parseGoSum(theirs, false)
	if !ok {
		return nil, false
	}

	keys := make(map[gosumKey]struct{}, len(b.entries)+len(o.entries)+len(t.entries))
	for k := range b.entries {
		keys[k] = struct{}{}
	}
	for k := range o.entries {
		keys[k] = struct{}{}
	}
	for k := range t.entries {
		keys[k] = struct{}{}
	}

	var merged []gosumEntry
	for k := range keys {
		bh, inB := b.entries[k]
		oh, inO := o.entries[k]
		th, inT := t.entries[k]

		switch {
		case inB && !inO && !inT:
			continue
		case inB && !inO && inT:
			if th != bh {
				return nil, false
			}
		case inB && inO && !inT:
			if oh != bh {
				return nil, false
			}
		case inB && inO && inT:
			// Security-critical: never silently accept conflicting checksums for
			// the same (module, version) across branches.
			if oh != th {
				return nil, false
			}
			merged = append(merged, gosumEntry{key: k, hash: oh})
		case !inB && inO && inT:
			if oh != th {
				return nil, false
			}
			merged = append(merged, gosumEntry{key: k, hash: oh})
		case !inB && inO && !inT:
			merged = append(merged, gosumEntry{key: k, hash: oh})
		case !inB && !inO && inT:
			merged = append(merged, gosumEntry{key: k, hash: th})
		}
	}

	sort.Slice(merged, func(i, j int) bool {
		if merged[i].key.module != merged[j].key.module {
			return merged[i].key.module < merged[j].key.module
		}
		return merged[i].key.version < merged[j].key.version
	})

	var buf bytes.Buffer
	for _, e := range merged {
		buf.WriteString(e.key.module)
		buf.WriteByte(' ')
		buf.WriteString(e.key.version)
		buf.WriteByte(' ')
		buf.WriteString(e.hash)
		buf.WriteByte('\n')
	}
	out := buf.Bytes()
	if _, ok := parseGoSum(out, false); !ok {
		return nil, false
	}
	return out, true
}

func validateGoSumMerged(base, merged []byte) (string, bool) {
	b, bOK := parseGoSum(base, true)
	if !bOK {
		return "", true
	}
	m, mOK := parseGoSum(merged, true)
	if !mOK {
		if m != nil && m.hasHashConflict {
			return fmt.Sprintf("go.sum: conflicting checksums for %s %s", m.conflictKey.module, m.conflictKey.version), false
		}
		return "go.sum: merged output has malformed checksum line", false
	}
	if !b.hasDuplicate && m.hasDuplicate {
		return "go.sum: merged output contains duplicate module/version entry", false
	}
	return "", true
}
