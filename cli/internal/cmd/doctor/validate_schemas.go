package doctor

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gitslice.io/gitslice/contracts/fileschema"
)

// ValidateWorkspaceFileSchemas walks rootDir for every .gitslice/schemas.yaml
// file and validates matching JSON, YAML, and Markdown frontmatter files in
// that folder's subtree.
func ValidateWorkspaceFileSchemas(rootDir string) ([]ConfigValidateFileOutput, error) {
	var schemaFiles []string
	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == ".gs" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.ToSlash(p) == filepath.ToSlash(filepath.Join(filepath.Dir(filepath.Dir(p)), fileschema.ConfigPath)) &&
			filepath.Base(p) == "schemas.yaml" && filepath.Base(filepath.Dir(p)) == ".gitslice" {
			schemaFiles = append(schemaFiles, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var results []ConfigValidateFileOutput
	for _, cfgAbs := range schemaFiles {
		ownerDir := filepath.Dir(filepath.Dir(cfgAbs))
		relCfg, _ := filepath.Rel(rootDir, cfgAbs)
		displayCfg := filepath.ToSlash(relCfg)
		raw, rerr := os.ReadFile(cfgAbs)
		if rerr != nil {
			results = append(results, ConfigValidateFileOutput{
				Path:           displayCfg,
				Kind:           "schemas",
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
		cfg, perr := fileschema.ParseConfig(raw)
		if perr != nil {
			results = append(results, ConfigValidateFileOutput{
				Path:           displayCfg,
				Kind:           "schemas",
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

		fileOut := ConfigValidateFileOutput{
			Path:           displayCfg,
			Kind:           "schemas",
			Valid:          true,
			EntryCount:     int32(len(cfg.Rules)),
			LocalValidated: true,
		}
		// Walk files under ownerDir and validate any file matched by cfg.Rules.
		_ = filepath.WalkDir(ownerDir, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() {
				if d != nil && d.IsDir() {
					n := d.Name()
					if n == ".git" || n == ".gs" || n == ".gitslice" || n == "node_modules" || n == "vendor" {
						return filepath.SkipDir
					}
				}
				return nil
			}
			rel, rerr := filepath.Rel(ownerDir, p)
			if rerr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			rules := cfg.MatchingRules(relSlash)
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
				schemaAbs := filepath.Join(ownerDir, filepath.FromSlash(strings.TrimPrefix(confinedSchema, "/")))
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
