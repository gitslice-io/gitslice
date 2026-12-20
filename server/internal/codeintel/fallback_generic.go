package codeintel

import (
	"context"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"gitslice.io/gitslice/contracts/codesearch"
)

func extractGenericHeuristicOccurrences(filePath string, src []byte) []FileOccurrence {
	analysis := codesearch.AnalyzeFileWithLimits(filePath, src, codesearch.AnalysisLimits{
		MaxSymbols:       1024,
		MaxImports:       256,
		MaxRefsPerFile:   4096,
		MaxRefsPerSymbol: 64,
	})
	lines := splitLines(src)
	occs := make([]FileOccurrence, 0, len(analysis.Symbols)+len(analysis.References))
	for _, sym := range analysis.Symbols {
		if sym.Line < 1 || sym.Line > len(lines) || sym.Name == "" {
			continue
		}
		sc, ec := findIdentSpanOnLine(lines[sym.Line-1], sym.Name)
		occs = append(occs, FileOccurrence{
			StartLine:   int32(sym.Line),
			StartCol:    sc,
			EndLine:     int32(sym.Line),
			EndCol:      ec,
			Symbol:      "heuristic:" + sym.Name,
			SymbolRoles: RoleDefinition,
		})
	}
	for _, ref := range analysis.References {
		if ref.Line < 1 || ref.Line > len(lines) || ref.Name == "" {
			continue
		}
		sc := int32(ref.Column)
		if sc < 1 {
			sc, _ = findIdentSpanOnLine(lines[ref.Line-1], ref.Name)
		}
		ec := sc + int32(utf8.RuneCountInString(ref.Name))
		occs = append(occs, FileOccurrence{
			StartLine: int32(ref.Line),
			StartCol:  sc,
			EndLine:   int32(ref.Line),
			EndCol:    ec,
			Symbol:    "heuristic:" + ref.Name,
		})
	}
	sortFileOccurrences(occs)
	return occs
}

type importedBinding struct {
	localName    string
	originalName string
	moduleTarget string
}

var (
	tsNamedImportRe   = regexp.MustCompile(`^\s*import\s+(?:type\s+)?\{([^}]+)\}\s+from\s+["']([^"']+)["']`)
	tsDefaultImportRe = regexp.MustCompile(`^\s*import\s+(?:type\s+)?([A-Za-z_$][A-Za-z0-9_$]*)\s+from\s+["']([^"']+)["']`)
	tsStarImportRe    = regexp.MustCompile(`^\s*import\s+\*\s+as\s+([A-Za-z_$][A-Za-z0-9_$]*)\s+from\s+["']([^"']+)["']`)
	pyFromAliasRe     = regexp.MustCompile(`^\s*from\s+(\.*[A-Za-z0-9_.]*)\s+import\s+(.+)$`)
	rsUseSimpleRe     = regexp.MustCompile(`^\s*(?:pub(?:\s*\([^)]*\))?\s+)?use\s+([A-Za-z0-9_:]+)(?:\s+as\s+([A-Za-z0-9_]+))?\s*;`)
	ktImportAliasRe   = regexp.MustCompile(`^\s*import\s+([A-Za-z0-9_.]+)(?:\s+as\s+([A-Za-z_][A-Za-z0-9_]*))?\s*;?$`)
)

func resolveGenericHeuristic(
	ctx context.Context,
	filePath, ext string,
	src []byte,
	line, col int32,
	symbolHint string,
	refLimit int,
	env FallbackEnv,
) *HeuristicResult {
	lines := splitLines(src)
	identName := strings.TrimSpace(symbolHint)
	qualifier := ""
	if line >= 1 && int(line) <= len(lines) {
		extracted, qual := extractIdentifierAt(lines[line-1], col)
		if extracted != "" {
			identName = extracted
			qualifier = qual
		}
	}
	if identName == "" {
		return nil
	}

	// Parse aliased imports from this file.
	bindings := parseGenericImportBindings(ext, lines)
	searchName := identName
	var preferredFiles []string
	for _, b := range bindings {
		if qualifier != "" && b.localName == qualifier && b.originalName == "*" {
			// Namespace import: `import * as ns from "./foo"` -> `ns.Bar`
			preferredFiles = append(preferredFiles, resolveGenericImportPaths(ctx, filePath, ext, b.moduleTarget, env)...)
		} else if b.localName == identName {
			if b.originalName != "" && b.originalName != "*" {
				searchName = b.originalName
			}
			preferredFiles = append(preferredFiles, resolveGenericImportPaths(ctx, filePath, ext, b.moduleTarget, env)...)
		}
	}

	// 1. Check definitions in directly imported target files first (if ident is an imported binding).
	if len(preferredFiles) > 0 && env.ReadFile != nil {
		for _, targetPath := range preferredFiles {
			data, ok := env.ReadFile(ctx, targetPath)
			if !ok || len(data) == 0 {
				continue
			}
			syms := codesearch.ExtractSymbols(targetPath, data)
			tLines := splitLines(data)
			var defs []SymbolLocation
			var kind, hover string
			for _, sym := range syms {
				if sym.Name == searchName {
					sc, ec := int32(1), int32(1+utf8.RuneCountInString(sym.Name))
					if sym.Line >= 1 && sym.Line <= len(tLines) {
						sc, ec = findIdentSpanOnLine(tLines[sym.Line-1], sym.Name)
					}
					defs = append(defs, SymbolLocation{
						Path:      targetPath,
						StartLine: int32(sym.Line),
						StartCol:  sc,
						EndLine:   int32(sym.Line),
						EndCol:    ec,
					})
					if kind == "" {
						kind = sym.Kind
					}
					if hover == "" && sym.Signature != "" {
						hover = formatHeuristicHover(ext, sym.Signature)
					}
				}
			}
			if len(defs) > 0 {
				refs, totalRefs := collectHeuristicReferences(ctx, searchName, refLimit, env)
				return &HeuristicResult{
					Symbol:          "heuristic:" + targetPath + "#" + searchName,
					DisplayName:     searchName,
					Kind:            kind,
					HoverMarkdown:   hover,
					Definitions:     defs,
					References:      refs,
					TotalReferences: totalRefs,
				}
			}
		}
	}

	// 2. Check same-file declarations.
	sameFileSyms := codesearch.ExtractSymbols(filePath, src)
	var sameDefs []SymbolLocation
	var sameKind, sameHover string
	for _, sym := range sameFileSyms {
		if sym.Name == searchName {
			sc, ec := int32(1), int32(1+utf8.RuneCountInString(sym.Name))
			if sym.Line >= 1 && sym.Line <= len(lines) {
				sc, ec = findIdentSpanOnLine(lines[sym.Line-1], sym.Name)
			}
			sameDefs = append(sameDefs, SymbolLocation{
				Path:      filePath,
				StartLine: int32(sym.Line),
				StartCol:  sc,
				EndLine:   int32(sym.Line),
				EndCol:    ec,
			})
			if sameKind == "" {
				sameKind = sym.Kind
			}
			if sameHover == "" && sym.Signature != "" {
				sameHover = formatHeuristicHover(ext, sym.Signature)
			}
		}
	}
	if len(sameDefs) > 0 {
		refs, totalRefs := collectHeuristicReferences(ctx, searchName, refLimit, env)
		return &HeuristicResult{
			Symbol:          "heuristic:" + filePath + "#" + searchName,
			DisplayName:     searchName,
			Kind:            sameKind,
			HoverMarkdown:   sameHover,
			Definitions:     sameDefs,
			References:      refs,
			TotalReferences: totalRefs,
		}
	}

	// 3. Repo-wide symbol query ranked by imported files / same directory.
	prefSet := make(map[string]bool, len(preferredFiles))
	for _, pf := range preferredFiles {
		prefSet[pf] = true
	}
	sameDir := path.Dir(filePath)
	if env.QueryDeclarations != nil {
		syms, err := env.QueryDeclarations(ctx, searchName, 100)
		if err == nil && len(syms) > 0 {
			type ranked struct {
				sym  codesearch.Symbol
				rank int
			}
			var candidates []ranked
			for _, s := range syms {
				if s.Name != searchName {
					continue
				}
				r := 30
				if prefSet[s.Path] {
					r = 0
				} else if path.Dir(s.Path) == sameDir {
					r = 10
				}
				candidates = append(candidates, ranked{sym: s, rank: r})
			}
			sort.Slice(candidates, func(i, j int) bool {
				if candidates[i].rank != candidates[j].rank {
					return candidates[i].rank < candidates[j].rank
				}
				if candidates[i].sym.Path != candidates[j].sym.Path {
					return candidates[i].sym.Path < candidates[j].sym.Path
				}
				return candidates[i].sym.Line < candidates[j].sym.Line
			})
			if len(candidates) > 0 {
				topRank := candidates[0].rank
				var defs []SymbolLocation
				for _, c := range candidates {
					if topRank <= 10 && c.rank > topRank+5 {
						break
					}
					if len(defs) >= 16 {
						break
					}
					defs = append(defs, symbolToLocation(c.sym))
				}
				best := candidates[0].sym
				refs, totalRefs := collectHeuristicReferences(ctx, searchName, refLimit, env)
				return &HeuristicResult{
					Symbol:          "heuristic:" + best.Name,
					DisplayName:     best.Name,
					Kind:            best.Kind,
					HoverMarkdown:   formatHeuristicHover(ext, best.Signature),
					Definitions:     defs,
					References:      refs,
					TotalReferences: totalRefs,
				}
			}
		}
	}

	refs, totalRefs := collectHeuristicReferences(ctx, searchName, refLimit, env)
	return &HeuristicResult{
		Symbol:          "heuristic:" + searchName,
		DisplayName:     searchName,
		Kind:            "symbol",
		References:      refs,
		TotalReferences: totalRefs,
	}
}

func parseGenericImportBindings(ext string, lines []string) []importedBinding {
	var out []importedBinding
	switch ext {
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		for _, line := range lines {
			if m := tsNamedImportRe.FindStringSubmatch(line); len(m) == 3 {
				target := m[2]
				for _, part := range strings.Split(m[1], ",") {
					part = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(part), "type "))
					if part == "" {
						continue
					}
					fields := strings.Fields(part)
					if len(fields) >= 3 && fields[1] == "as" {
						out = append(out, importedBinding{localName: fields[2], originalName: fields[0], moduleTarget: target})
					} else if len(fields) >= 1 {
						out = append(out, importedBinding{localName: fields[0], originalName: fields[0], moduleTarget: target})
					}
				}
			} else if m := tsStarImportRe.FindStringSubmatch(line); len(m) == 3 {
				out = append(out, importedBinding{localName: m[1], originalName: "*", moduleTarget: m[2]})
			} else if m := tsDefaultImportRe.FindStringSubmatch(line); len(m) == 3 {
				out = append(out, importedBinding{localName: m[1], originalName: m[1], moduleTarget: m[2]})
			}
		}
	case ".py":
		for _, line := range lines {
			if m := pyFromAliasRe.FindStringSubmatch(line); len(m) == 3 {
				target := m[1]
				items := strings.Trim(strings.TrimSpace(m[2]), "()")
				for _, part := range strings.Split(items, ",") {
					part = strings.TrimSpace(part)
					if part == "" || part == "*" {
						continue
					}
					fields := strings.Fields(part)
					if len(fields) >= 3 && fields[1] == "as" {
						out = append(out, importedBinding{localName: fields[2], originalName: fields[0], moduleTarget: target})
					} else if len(fields) >= 1 {
						out = append(out, importedBinding{localName: fields[0], originalName: fields[0], moduleTarget: target})
					}
				}
			}
		}
	case ".rs":
		for _, line := range lines {
			if m := rsUseSimpleRe.FindStringSubmatch(line); len(m) == 3 {
				full := m[1]
				alias := m[2]
				parts := strings.Split(full, "::")
				if len(parts) < 2 {
					continue
				}
				orig := parts[len(parts)-1]
				local := orig
				if alias != "" {
					local = alias
				}
				mod := strings.Join(parts[:len(parts)-1], "::")
				out = append(out, importedBinding{localName: local, originalName: orig, moduleTarget: mod})
			}
		}
	case ".kt", ".kts":
		for _, line := range lines {
			if m := ktImportAliasRe.FindStringSubmatch(line); len(m) >= 2 {
				full := m[1]
				alias := ""
				if len(m) >= 3 {
					alias = strings.TrimSpace(m[2])
				}
				parts := strings.Split(full, ".")
				if len(parts) < 2 {
					continue
				}
				orig := parts[len(parts)-1]
				if orig == "*" || orig == "" {
					continue
				}
				local := orig
				if alias != "" {
					local = alias
				}
				out = append(out, importedBinding{localName: local, originalName: orig, moduleTarget: full})
			}
		}
	}
	return out
}

func resolveGenericImportPaths(ctx context.Context, filePath, ext, target string, env FallbackEnv) []string {
	if env.ReadFile == nil || strings.TrimSpace(target) == "" {
		return nil
	}
	dir := path.Dir(filePath)
	var candidates []string

	switch ext {
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		if strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") {
			base := path.Clean(path.Join(dir, target))
			baseNoExt := strings.TrimSuffix(strings.TrimSuffix(base, ".js"), ".mjs")
			for _, suffix := range []string{"", ".ts", ".tsx", ".mts", ".js", ".jsx", "/index.ts", "/index.tsx", "/index.js"} {
				p := baseNoExt + suffix
				if _, ok := env.ReadFile(ctx, p); ok {
					candidates = append(candidates, p)
				}
			}
		}
	case ".py":
		rel := target
		baseDir := dir
		if strings.HasPrefix(rel, ".") {
			dots := 0
			for dots < len(rel) && rel[dots] == '.' {
				dots++
			}
			for i := 1; i < dots; i++ {
				baseDir = path.Dir(baseDir)
			}
			rel = strings.ReplaceAll(rel[dots:], ".", "/")
			candBase := path.Clean(path.Join(baseDir, rel))
			for _, p := range []string{candBase + ".py", path.Join(candBase, "__init__.py")} {
				if _, ok := env.ReadFile(ctx, p); ok {
					candidates = append(candidates, p)
				}
			}
		} else {
			relPath := strings.ReplaceAll(rel, ".", "/")
			// Walk up to find python package root.
			cur := dir
			for depth := 0; depth < 8 && cur != "" && cur != "."; depth++ {
				candBase := path.Clean(path.Join(cur, relPath))
				for _, p := range []string{candBase + ".py", path.Join(candBase, "__init__.py")} {
					if _, ok := env.ReadFile(ctx, p); ok {
						candidates = append(candidates, p)
					}
				}
				if len(candidates) > 0 {
					break
				}
				parent := path.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
			}
		}
	case ".rs":
		rel := target
		baseDir := dir
		if strings.HasPrefix(rel, "super::") {
			baseDir = path.Dir(dir)
			rel = strings.TrimPrefix(rel, "super::")
		} else if strings.HasPrefix(rel, "self::") {
			rel = strings.TrimPrefix(rel, "self::")
		} else if strings.HasPrefix(rel, "crate::") {
			rel = strings.TrimPrefix(rel, "crate::")
			// Walk up to locate src/ directory.
			cur := dir
			for depth := 0; depth < 8 && cur != "" && cur != "."; depth++ {
				if path.Base(cur) == "src" {
					baseDir = cur
					break
				}
				parent := path.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
			}
		}
		relPath := strings.ReplaceAll(rel, "::", "/")
		candBase := path.Clean(path.Join(baseDir, relPath))
		for _, p := range []string{candBase + ".rs", path.Join(candBase, "mod.rs")} {
			if _, ok := env.ReadFile(ctx, p); ok {
				candidates = append(candidates, p)
			}
		}
	case ".kt", ".kts":
		// Resolve `import com.pkg.Symbol` by walking up to the nearest
		// kotlin/ or java/ source root and probing both <pkg>/<Symbol>.kt and
		// sibling .kt files in <pkg>/ (Kotlin allows multiple top-level types
		// in a file whose name differs from the symbol, e.g. AssistantFailure.kt).
		parts := strings.Split(target, ".")
		if len(parts) < 2 {
			break
		}
		relFile := path.Join(parts...) + ".kt"
		relPkgDir := path.Join(parts[:len(parts)-1]...)
		seen := map[string]bool{}
		addIfExists := func(p string) {
			if seen[p] {
				return
			}
			if _, ok := env.ReadFile(ctx, p); ok {
				seen[p] = true
				candidates = append(candidates, p)
			}
		}
		cur := dir
		for depth := 0; depth < 12 && cur != "" && cur != "."; depth++ {
			base := path.Base(cur)
			if base == "kotlin" || base == "java" {
				addIfExists(path.Clean(path.Join(cur, relFile)))
				if env.ListDirFiles != nil {
					pkgDir := path.Clean(path.Join(cur, relPkgDir))
					if files, err := env.ListDirFiles(ctx, pkgDir); err == nil {
						for _, f := range files {
							if strings.HasSuffix(strings.ToLower(f), ".kt") && !seen[f] {
								seen[f] = true
								candidates = append(candidates, f)
							}
						}
					}
				}
				if len(candidates) > 0 {
					break
				}
			}
			parent := path.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return candidates
}
