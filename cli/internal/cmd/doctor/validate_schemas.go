package doctor

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/fileschema"
	"gitslice.io/gitslice/contracts/gitslicecfg"
)

type discoveredSchemaConfig struct {
	absPath   string
	ownerDir  string
	isUnified bool
}

// ValidateWorkspaceFileSchemas walks rootDir for every folder declaring schema
// rules — resolving unified .gitslice/config.yaml (schemas: section) first with
// transitional fallback to legacy .gitslice/schemas.yaml — and validates
// matching JSON, YAML, and Markdown frontmatter files in each folder's subtree.
func ValidateWorkspaceFileSchemas(rootDir string) ([]ConfigValidateFileOutput, error) {
	var gitsliceDirs []string
	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == ".gs" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			if name == ".gitslice" {
				gitsliceDirs = append(gitsliceDirs, p)
				return filepath.SkipDir
			}
			return nil
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(gitsliceDirs)

	var results []ConfigValidateFileOutput
	for _, gsDir := range gitsliceDirs {
		ownerDir := filepath.Dir(gsDir)
		unifiedAbs := filepath.Join(gsDir, gitslicecfg.UnifiedConfigName)
		legacyAbs := filepath.Join(ownerDir, filepath.FromSlash(fileschema.ConfigPath))

		var chosen *discoveredSchemaConfig
		var parsedCfg *fileschema.Config

		if raw, rerr := os.ReadFile(unifiedAbs); rerr == nil {
			cfg, present, perr := fileschema.ParseUnifiedConfig(raw)
			if perr != nil {
				// Report parse failure only if unified config actually declares schemas;
				// envelope errors are already reported by configvalidate on config.yaml.
				if env, eerr := gitslicecfg.ParseUnifiedEnvelope(raw); eerr == nil && env.Schemas != nil {
					relCfg, _ := filepath.Rel(rootDir, unifiedAbs)
					displayCfg := filepath.ToSlash(relCfg)
					results = append(results, ConfigValidateFileOutput{
						Path:           displayCfg,
						Kind:           "config",
						Valid:          false,
						LocalValidated: true,
						Issues: []ConfigValidateIssueOutput{{
							Path:     displayCfg,
							Kind:     "schemas",
							Code:     "schema_config_invalid",
							Severity: "error",
							Message:  perr.Error(),
							Source:   "local",
						}},
					})
					continue
				}
			} else if present {
				chosen = &discoveredSchemaConfig{
					absPath:   unifiedAbs,
					ownerDir:  ownerDir,
					isUnified: true,
				}
				parsedCfg = cfg
			}
		}

		if chosen == nil {
			if _, serr := os.Stat(legacyAbs); serr == nil {
				chosen = &discoveredSchemaConfig{
					absPath:   legacyAbs,
					ownerDir:  ownerDir,
					isUnified: false,
				}
			}
		}
		if chosen == nil {
			continue
		}

		relCfg, _ := filepath.Rel(rootDir, chosen.absPath)
		displayCfg := filepath.ToSlash(relCfg)
		kindLabel := "schemas"
		if chosen.isUnified {
			kindLabel = "config"
		}

		if parsedCfg == nil {
			raw, rerr := os.ReadFile(chosen.absPath)
			if rerr != nil {
				results = append(results, ConfigValidateFileOutput{
					Path:           displayCfg,
					Kind:           kindLabel,
					Valid:          false,
					LocalValidated: true,
					Issues: []ConfigValidateIssueOutput{{
						Path:     displayCfg,
						Kind:     "schemas",
						Code:     "read_error",
						Severity: "error",
						Message:  rerr.Error(),
						Source:   "local",
					}},
				})
				continue
			}
			var perr error
			parsedCfg, perr = fileschema.ParseConfig(raw)
			if perr != nil {
				results = append(results, ConfigValidateFileOutput{
					Path:           displayCfg,
					Kind:           kindLabel,
					Valid:          false,
					LocalValidated: true,
					Issues: []ConfigValidateIssueOutput{{
						Path:     displayCfg,
						Kind:     "schemas",
						Code:     "schema_config_invalid",
						Severity: "error",
						Message:  perr.Error(),
						Source:   "local",
					}},
				})
				continue
			}
		}

		fileOut := ConfigValidateFileOutput{
			Path:           displayCfg,
			Kind:           kindLabel,
			Valid:          true,
			EntryCount:     int32(len(parsedCfg.Rules)),
			LocalValidated: true,
		}
		// Walk files under ownerDir and validate any file matched by parsedCfg.Rules.
		_ = filepath.WalkDir(chosen.ownerDir, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() {
				if d != nil && d.IsDir() {
					n := d.Name()
					if n == ".git" || n == ".gs" || n == ".gitslice" || n == "node_modules" || n == "vendor" {
						return filepath.SkipDir
					}
				}
				return nil
			}
			rel, rerr := filepath.Rel(chosen.ownerDir, p)
			if rerr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			rules := parsedCfg.MatchingRules(relSlash)
			if len(rules) == 0 {
				return nil
			}
			content, ferr := os.ReadFile(p)
			if ferr != nil {
				return nil
			}
			displayTarget := relSlash
			if fullRel, err := filepath.Rel(rootDir, p); err == nil {
				displayTarget = filepath.ToSlash(fullRel)
			}
			for _, rule := range rules {
				schemaRef := rule.Schema
				if schemaRef == "" {
					schemaRef = rule.FrontmatterSchema
				}
				confinedSchema, cerr := fileschema.ResolveConfinedSchemaPath("/", schemaRef)
				if cerr != nil {
					fileOut.Valid = false
					fileOut.Issues = append(fileOut.Issues, ConfigValidateIssueOutput{
						Path:     displayTarget,
						Kind:     "schemas",
						Code:     "schema_invalid_path",
						Severity: "error",
						Message:  cerr.Error(),
						Source:   "local",
					})
					continue
				}
				schemaAbs := filepath.Join(chosen.ownerDir, filepath.FromSlash(strings.TrimPrefix(confinedSchema, "/")))
				schemaBytes, serr := os.ReadFile(schemaAbs)
				if serr != nil {
					fileOut.Valid = false
					fileOut.Issues = append(fileOut.Issues, ConfigValidateIssueOutput{
						Path:     displayTarget,
						Kind:     "schemas",
						Code:     "schema_missing",
						Severity: "error",
						Message:  fmt.Sprintf("schema %s not found: %v", schemaRef, serr),
						Source:   "local",
					})
					continue
				}
				for _, v := range fileschema.ValidateFile(rule, schemaBytes, displayTarget, content) {
					fileOut.Valid = false
					msg := v.Message
					if v.Field != "" {
						msg = v.Field + ": " + msg
					}
					fileOut.Issues = append(fileOut.Issues, ConfigValidateIssueOutput{
						Path:     displayTarget,
						Kind:     "schemas",
						Entry:    v.Field,
						Code:     "file_schema_violation",
						Severity: "error",
						Message:  msg,
						Source:   "local",
					})
				}
			}
			return nil
		})
		results = append(results, fileOut)
	}
	return results, nil
}
