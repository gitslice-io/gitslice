// Pure SCIP declaration matching, deterministic impact ranking, directory
// rollups, and conflict ordering helpers.
package codeintel

import (
	"path"
	"sort"
	"strings"
)

// MatchDeclarationToSCIP locates the unambiguous non-local SCIP definition
// symbol in shard corresponding to nameRange and declName. Rejects ambiguous
// multi-definition lines rather than guessing the first occurrence.
func MatchDeclarationToSCIP(shard *FileShard, nameRange SourceRange, declName string) (string, bool) {
	if shard == nil || len(shard.Occurrences) == 0 || nameRange.StartLine < 1 || declName == "" {
		return "", false
	}
	var (
		exactMatches   []string
		overlapMatches []string
	)
	seenExact := make(map[string]struct{})
	seenOverlap := make(map[string]struct{})

	for _, occ := range shard.Occurrences {
		if !occ.IsDefinition() || IsLocalSCIPSymbol(occ.Symbol) {
			continue
		}
		if occ.StartLine != nameRange.StartLine {
			continue
		}
		if !scipSymbolMatchesName(occ.Symbol, declName) {
			continue
		}
		// Exact column containment / match on the identifier span.
		if nameRange.StartCol >= 1 && nameRange.EndCol > nameRange.StartCol {
			if occ.StartCol == nameRange.StartCol && occ.EndCol == nameRange.EndCol {
				if _, dup := seenExact[occ.Symbol]; !dup {
					seenExact[occ.Symbol] = struct{}{}
					exactMatches = append(exactMatches, occ.Symbol)
				}
				continue
			}
			// Ranges overlap on the same line (handles minor UTF-8/UTF-16 col skew).
			if occ.StartCol < nameRange.EndCol && nameRange.StartCol < occ.EndCol {
				if _, dup := seenOverlap[occ.Symbol]; !dup {
					seenOverlap[occ.Symbol] = struct{}{}
					overlapMatches = append(overlapMatches, occ.Symbol)
				}
			}
		}
	}

	if len(exactMatches) == 1 {
		return exactMatches[0], true
	}
	if len(exactMatches) == 0 && len(overlapMatches) == 1 {
		return overlapMatches[0], true
	}
	return "", false
}

func scipSymbolMatchesName(scipSymbol, declName string) bool {
	dn := strings.TrimSpace(SCIPDisplayName("", scipSymbol))
	if dn == "" {
		return false
	}
	if dn == declName {
		return true
	}
	// Strip method/type prefixes like `Type.Method` or `pkg::Func` or `func()`.
	clean := strings.TrimSuffix(dn, "()")
	if clean == declName {
		return true
	}
	if idx := strings.LastIndexAny(clean, ".:#"); idx >= 0 && clean[idx+1:] == declName {
		return true
	}
	return false
}

// ChangeKindRank orders changes by review risk (lower ranks first).
func ChangeKindRank(changeKind, visibility string) int {
	pub := IsPublicOrRestricted(visibility)
	switch changeKind {
	case ChangeDeleted:
		if pub {
			return 0
		}
		return 3
	case ChangeSignatureChanged:
		if pub {
			return 1
		}
		return 4
	case ChangeAdded:
		if pub {
			return 2
		}
		return 6
	case ChangeImplementationChanged:
		if pub {
			return 5
		}
		return 7
	default:
		return 8
	}
}

// PrecisionRank orders precision labels from highest to lowest fidelity.
func PrecisionRank(precision string) int {
	switch strings.ToLower(strings.TrimSpace(precision)) {
	case "precise":
		return 0
	case "precise_mapped":
		return 1
	case "mixed":
		return 2
	case "heuristic":
		return 3
	default:
		return 4
	}
}

// SeverityRank orders conflict severities from highest to lowest risk.
func SeverityRank(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "high":
		return 0
	case "medium":
		return 1
	case "low":
		return 2
	default:
		return 3
	}
}

// DirectoryRollupInput describes one external reference site for directory rollup.
type DirectoryRollupInput struct {
	Path       string
	SymbolName string
}

// DirectoryRollupEntry aggregates external references per canonical directory.
type DirectoryRollupEntry struct {
	DirPath                string
	ExternalReferenceCount int32
	AffectedFileCount      int32
	SampleSymbols          []string
}

// BuildDirectoryRollup aggregates authorized external reference sites by parent
// directory, deterministically sorted by reference count desc, file count desc,
// and path asc.
func BuildDirectoryRollup(refs []DirectoryRollupInput, maxDirs, maxSamples int) []DirectoryRollupEntry {
	if len(refs) == 0 {
		return nil
	}
	if maxDirs <= 0 {
		maxDirs = 20
	}
	if maxSamples <= 0 {
		maxSamples = 5
	}
	type agg struct {
		count   int32
		files   map[string]struct{}
		symbols map[string]struct{}
	}
	byDir := make(map[string]*agg)
	for _, r := range refs {
		if r.Path == "" {
			continue
		}
		dir := path.Dir(r.Path)
		if dir == "." || dir == "" {
			dir = "/"
		}
		a, ok := byDir[dir]
		if !ok {
			a = &agg{
				files:   make(map[string]struct{}),
				symbols: make(map[string]struct{}),
			}
			byDir[dir] = a
		}
		a.count++
		a.files[r.Path] = struct{}{}
		if r.SymbolName != "" {
			a.symbols[r.SymbolName] = struct{}{}
		}
	}

	out := make([]DirectoryRollupEntry, 0, len(byDir))
	for dir, a := range byDir {
		samples := make([]string, 0, len(a.symbols))
		for s := range a.symbols {
			samples = append(samples, s)
		}
		sort.Strings(samples)
		if len(samples) > maxSamples {
			samples = samples[:maxSamples]
		}
		out = append(out, DirectoryRollupEntry{
			DirPath:                dir,
			ExternalReferenceCount: a.count,
			AffectedFileCount:      int32(len(a.files)),
			SampleSymbols:          samples,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ExternalReferenceCount != out[j].ExternalReferenceCount {
			return out[i].ExternalReferenceCount > out[j].ExternalReferenceCount
		}
		if out[i].AffectedFileCount != out[j].AffectedFileCount {
			return out[i].AffectedFileCount > out[j].AffectedFileCount
		}
		return out[i].DirPath < out[j].DirPath
	})
	if len(out) > maxDirs {
		out = out[:maxDirs]
	}
	return out
}
