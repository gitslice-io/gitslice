// Declaration matching, delta classification, and per-file impact analysis.
package codeintel

import (
	"bytes"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/codesearch"
)

// ChangedDeclaration describes one added, deleted, signature-changed, or
// implementation-changed declaration in a single file.
type ChangedDeclaration struct {
	Name         string
	Kind         string
	Path         string
	Receiver     string
	Visibility   string
	ChangeKind   string
	OldLine      int32
	NewLine      int32
	OldNameRange SourceRange
	NewNameRange SourceRange
	OldSignature string
	NewSignature string
}

// FileImpactDelta summarizes the semantic delta of one changed file.
type FileImpactDelta struct {
	Path                 string
	EditKind             string // "added", "modified", "deleted"
	ImpactKind           string // FileImpact* constant
	Language             string
	Limitation           string
	ChangedDeclarations  []ChangedDeclaration
	PublicAPIChangeCount int
}

type declGroupKey struct {
	kind     string
	receiver string
	name     string
}

// AnalyzeFileDelta compares old and new snapshots of canonicalPath with explicit
// FileReadState handling so missing, oversized, binary, and unreadable files are
// never conflated into fabricated additions or deletions.
func AnalyzeFileDelta(
	canonicalPath string,
	oldState FileReadState,
	oldBytes []byte,
	newState FileReadState,
	newBytes []byte,
) FileImpactDelta {
	lang := detectDeclLanguage(canonicalPath)
	if lang == "" {
		lang = codesearch.DetectLanguage(canonicalPath)
	}

	editKind := "modified"
	switch {
	case oldState == FileStateAbsent && newState != FileStateAbsent:
		editKind = "added"
	case oldState != FileStateAbsent && newState == FileStateAbsent:
		editKind = "deleted"
	}

	res := FileImpactDelta{
		Path:     canonicalPath,
		EditKind: editKind,
		Language: lang,
	}

	// Non-code and config/build files classify before size/parse checks so they
	// are reported accurately instead of as parse errors.
	if IsConfigOrBuildPath(canonicalPath) {
		res.ImpactKind = FileImpactConfigOrBuild
		return res
	}
	if IsNonCodePath(canonicalPath) {
		res.ImpactKind = FileImpactNonCode
		return res
	}

	// Explicit read-state failures never fabricate symbol adds/deletes.
	for _, st := range []FileReadState{oldState, newState} {
		switch st {
		case FileStateOversized:
			res.ImpactKind = FileImpactSkipped
			res.Limitation = "file exceeds 2 MiB analysis limit"
			return res
		case FileStateBinary:
			res.ImpactKind = FileImpactSkipped
			res.Limitation = "binary file skipped"
			return res
		case FileStateUnavailable, FileStateUnknown:
			res.ImpactKind = FileImpactSkipped
			res.Limitation = "file content unavailable"
			return res
		}
	}
	if (oldState == FileStatePresent && IsBinaryContent(oldBytes)) || (newState == FileStatePresent && IsBinaryContent(newBytes)) {
		res.ImpactKind = FileImpactSkipped
		res.Limitation = "binary file skipped"
		return res
	}

	if oldState == FileStatePresent && newState == FileStatePresent && bytes.Equal(oldBytes, newBytes) {
		res.ImpactKind = FileImpactNoSemanticChange
		return res
	}

	if detectDeclLanguage(canonicalPath) == "" {
		res.ImpactKind = FileImpactUnknown
		res.Limitation = "unsupported language for declaration extraction"
		return res
	}

	var (
		oldDecls []FileDeclaration
		newDecls []FileDeclaration
		oldOK    = true
		newOK    = true
	)
	if oldState == FileStatePresent {
		oldDecls, _, oldOK = ExtractFileDeclarations(canonicalPath, oldBytes)
	}
	if newState == FileStatePresent {
		newDecls, _, newOK = ExtractFileDeclarations(canonicalPath, newBytes)
	}
	if !oldOK || !newOK {
		res.ImpactKind = FileImpactUnknown
		res.Limitation = "syntax parse failed"
		return res
	}

	changed := diffDeclarationLists(canonicalPath, oldDecls, newDecls)
	res.ChangedDeclarations = changed

	publicChanges := 0
	for _, cd := range changed {
		if IsPublicOrRestricted(cd.Visibility) && cd.ChangeKind != ChangeImplementationChanged {
			publicChanges++
		}
	}

	// Cross-check with early-cutoff export hash strictly to catch file-level
	// export changes (e.g., `export * from "./mod"` or Go embedded types)
	// without ever suppressing an already-detected declaration change.
	exportSurfaceChanged := false
	if oldState == FileStatePresent && newState == FileStatePresent {
		oldH, supOld := ComputeFileExportHash(canonicalPath, oldBytes)
		newH, supNew := ComputeFileExportHash(canonicalPath, newBytes)
		if supOld && supNew && oldH != newH {
			exportSurfaceChanged = true
		}
	} else if publicChanges > 0 {
		exportSurfaceChanged = true
	}

	res.PublicAPIChangeCount = publicChanges
	switch {
	case publicChanges > 0 || exportSurfaceChanged:
		res.ImpactKind = FileImpactPublicAPIChanged
	case len(changed) > 0:
		res.ImpactKind = FileImpactImplementationOnly
	default:
		res.ImpactKind = FileImpactNoSemanticChange
	}
	return res
}

// diffDeclarationLists matches old and new declarations using overload-safe
// grouped matching: exact (SignatureHash, BodyHash) first, then exact
// SignatureHash, then nearest remaining candidate in the same (kind, receiver,
// name) group, emitting leftovers as added/deleted.
func diffDeclarationLists(canonicalPath string, oldDecls, newDecls []FileDeclaration) []ChangedDeclaration {
	oldGroups := make(map[declGroupKey][]FileDeclaration, len(oldDecls))
	newGroups := make(map[declGroupKey][]FileDeclaration, len(newDecls))
	groupOrder := make([]declGroupKey, 0, len(oldDecls)+len(newDecls))
	seenKeys := make(map[declGroupKey]struct{}, len(oldDecls)+len(newDecls))

	addKey := func(k declGroupKey) {
		if _, ok := seenKeys[k]; !ok {
			seenKeys[k] = struct{}{}
			groupOrder = append(groupOrder, k)
		}
	}
	for _, d := range oldDecls {
		k := declGroupKey{kind: d.Kind, receiver: d.Receiver, name: d.Name}
		oldGroups[k] = append(oldGroups[k], d)
		addKey(k)
	}
	for _, d := range newDecls {
		k := declGroupKey{kind: d.Kind, receiver: d.Receiver, name: d.Name}
		newGroups[k] = append(newGroups[k], d)
		addKey(k)
	}

	var out []ChangedDeclaration
	for _, k := range groupOrder {
		olds := oldGroups[k]
		news := newGroups[k]
		if len(olds) == 0 {
			for _, nd := range news {
				out = append(out, ChangedDeclaration{
					Name:         nd.Name,
					Kind:         nd.Kind,
					Path:         canonicalPath,
					Receiver:     nd.Receiver,
					Visibility:   nd.Visibility,
					ChangeKind:   ChangeAdded,
					NewLine:      nd.NameRange.StartLine,
					NewNameRange: nd.NameRange,
					NewSignature: nd.DisplaySignature,
				})
			}
			continue
		}
		if len(news) == 0 {
			for _, od := range olds {
				out = append(out, ChangedDeclaration{
					Name:         od.Name,
					Kind:         od.Kind,
					Path:         canonicalPath,
					Receiver:     od.Receiver,
					Visibility:   od.Visibility,
					ChangeKind:   ChangeDeleted,
					OldLine:      od.NameRange.StartLine,
					OldNameRange: od.NameRange,
					OldSignature: od.DisplaySignature,
				})
			}
			continue
		}

		oldMatched := make([]bool, len(olds))
		newMatched := make([]bool, len(news))

		// Pass 1: exact identical signature + body + visibility (unchanged).
		for oi, od := range olds {
			for ni, nd := range news {
				if newMatched[ni] {
					continue
				}
				if od.SignatureHash == nd.SignatureHash && od.BodyHash == nd.BodyHash && od.Visibility == nd.Visibility {
					oldMatched[oi] = true
					newMatched[ni] = true
					break
				}
			}
		}

		// Pass 2: identical signature + visibility, changed body (implementation_changed).
		for oi, od := range olds {
			if oldMatched[oi] {
				continue
			}
			for ni, nd := range news {
				if newMatched[ni] {
					continue
				}
				if od.SignatureHash == nd.SignatureHash && od.Visibility == nd.Visibility {
					oldMatched[oi] = true
					newMatched[ni] = true
					out = append(out, ChangedDeclaration{
						Name:         nd.Name,
						Kind:         nd.Kind,
						Path:         canonicalPath,
						Receiver:     nd.Receiver,
						Visibility:   nd.Visibility,
						ChangeKind:   ChangeImplementationChanged,
						OldLine:      od.NameRange.StartLine,
						NewLine:      nd.NameRange.StartLine,
						OldNameRange: od.NameRange,
						NewNameRange: nd.NameRange,
						OldSignature: od.DisplaySignature,
						NewSignature: nd.DisplaySignature,
					})
					break
				}
			}
		}

		// Pass 3: pair remaining unmatched declarations 1:1 in order (handles signature/visibility changes).
		var remOld, remNew []int
		for oi := range olds {
			if !oldMatched[oi] {
				remOld = append(remOld, oi)
			}
		}
		for ni := range news {
			if !newMatched[ni] {
				remNew = append(remNew, ni)
			}
		}
		pairs := len(remOld)
		if len(remNew) < pairs {
			pairs = len(remNew)
		}
		for p := 0; p < pairs; p++ {
			od := olds[remOld[p]]
			nd := news[remNew[p]]
			// Use the broader visibility between old and new so narrowing a public
			// symbol to private (breaking callers!) is still classified as public visibility.
			vis := broaderVisibility(od.Visibility, nd.Visibility)
			out = append(out, ChangedDeclaration{
				Name:         nd.Name,
				Kind:         nd.Kind,
				Path:         canonicalPath,
				Receiver:     nd.Receiver,
				Visibility:   vis,
				ChangeKind:   ChangeSignatureChanged,
				OldLine:      od.NameRange.StartLine,
				NewLine:      nd.NameRange.StartLine,
				OldNameRange: od.NameRange,
				NewNameRange: nd.NameRange,
				OldSignature: od.DisplaySignature,
				NewSignature: nd.DisplaySignature,
			})
		}
		for p := pairs; p < len(remOld); p++ {
			od := olds[remOld[p]]
			out = append(out, ChangedDeclaration{
				Name:         od.Name,
				Kind:         od.Kind,
				Path:         canonicalPath,
				Receiver:     od.Receiver,
				Visibility:   od.Visibility,
				ChangeKind:   ChangeDeleted,
				OldLine:      od.NameRange.StartLine,
				OldNameRange: od.NameRange,
				OldSignature: od.DisplaySignature,
			})
		}
		for p := pairs; p < len(remNew); p++ {
			nd := news[remNew[p]]
			out = append(out, ChangedDeclaration{
				Name:         nd.Name,
				Kind:         nd.Kind,
				Path:         canonicalPath,
				Receiver:     nd.Receiver,
				Visibility:   nd.Visibility,
				ChangeKind:   ChangeAdded,
				NewLine:      nd.NameRange.StartLine,
				NewNameRange: nd.NameRange,
				NewSignature: nd.DisplaySignature,
			})
		}
	}

	sort.Slice(out, func(i, j int) bool {
		li := out[i].NewLine
		if li == 0 {
			li = out[i].OldLine
		}
		lj := out[j].NewLine
		if lj == 0 {
			lj = out[j].OldLine
		}
		if li != lj {
			return li < lj
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].ChangeKind < out[j].ChangeKind
	})
	return out
}

func broaderVisibility(a, b string) string {
	if visibilityRank(a) <= visibilityRank(b) {
		return a
	}
	return b
}

func visibilityRank(v string) int {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case VisibilityPublic:
		return 0
	case VisibilityRestricted:
		return 1
	case VisibilityUnknown:
		return 2
	case VisibilityPrivate:
		return 3
	default:
		return 4
	}
}
