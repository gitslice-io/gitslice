package configvalidate

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/configvalidate/docgen"
	configv1 "gitslice.io/gitslice/proto/config/v1"
)

// TestSupportedConfigsAreDocumentedInWebDocs ensures every .gitslice/*.yaml
// config file supported by configvalidate is documented in web/src/routes/doc/,
// has proto-generated schema docs in configReferenceData.generated.ts that are
// byte-for-byte up to date, and has a valid YAML example in configExamples.ts.
func TestSupportedConfigsAreDocumentedInWebDocs(t *testing.T) {
	protoDir := filepath.Join("..", "..", "proto", "config", "v1")
	var docRoot string
	for _, candidate := range []string{
		filepath.Join("..", "..", "web", "src", "routes", "doc"),
		filepath.Join("..", "..", "..", "web", "src", "routes", "doc"),
	} {
		if _, err := os.Stat(candidate); err == nil {
			docRoot = candidate
			break
		}
	}
	if docRoot == "" {
		t.Skip("web/src/routes/doc not present in this checkout (narrow contracts slice)")
	}

	// 1. Every supported config filename must appear in web/src/routes/doc/.
	var combined strings.Builder
	err := filepath.WalkDir(docRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := filepath.Ext(p)
		if ext != ".ts" && ext != ".tsx" && ext != ".md" {
			return nil
		}
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			return readErr
		}
		combined.Write(data)
		combined.WriteByte('\n')
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", docRoot, err)
	}
	corpus := combined.String()
	for _, name := range SupportedConfigNames() {
		if !strings.Contains(corpus, name) {
			t.Errorf(".gitslice/%s is supported by configvalidate but not mentioned anywhere under web/src/routes/doc/ (see AGENTS.md Feature Surface Checklist)", name)
		}
	}

	// 2. Extracted proto docs must cover the exact set of supported config files.
	extracted, err := docgen.Extract(protoDir)
	if err != nil {
		t.Fatalf("docgen.Extract(%s): %v", protoDir, err)
	}
	gotNames := make([]string, 0, len(extracted))
	for _, f := range extracted {
		gotNames = append(gotNames, f.Filename)
	}
	wantNames := append([]string(nil), SupportedConfigNames()...)
	sort.Strings(gotNames)
	sort.Strings(wantNames)
	if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("proto (file_doc) configs = %v, want %v", gotNames, wantNames)
	}

	// 3. Generated TypeScript file must be byte-for-byte up to date with proto/config/v1/*.proto.
	wantTS, err := docgen.GenerateTypeScript(protoDir)
	if err != nil {
		t.Fatalf("docgen.GenerateTypeScript: %v", err)
	}
	genPath := filepath.Join(docRoot, "configReferenceData.generated.ts")
	gotTS, err := os.ReadFile(genPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `make proto` or `go generate ./internal/configvalidate`)", genPath, err)
	}
	if !bytes.Equal(gotTS, wantTS) {
		t.Fatalf("%s is out of date with proto/config/v1/*.proto; run `make proto` or `go generate ./internal/configvalidate`", genPath)
	}

	// 4. Every config file's YAML example in configExamples.ts must validate cleanly.
	examplesPath := filepath.Join(docRoot, "configExamples.ts")
	examplesSrc, err := os.ReadFile(examplesPath)
	if err != nil {
		t.Fatalf("read %s: %v", examplesPath, err)
	}
	examples := parseConfigExamplesTS(string(examplesSrc))
	for _, f := range extracted {
		exampleYAML, ok := examples[f.Slug]
		if !ok || strings.TrimSpace(exampleYAML) == "" {
			t.Errorf("missing YAML example for %q in %s", f.Slug, examplesPath)
			continue
		}
		res := ValidateFile(".gitslice/"+f.Filename, configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte(exampleYAML), Options{})
		if !res.GetValid() {
			t.Errorf("configExamples.ts[%q] (.gitslice/%s) failed validation: %+v", f.Slug, f.Filename, res.GetIssues())
		}
	}
}

var reExampleEntry = regexp.MustCompile("(?s)\\b([a-z0-9_-]+):\\s*`([^`]*)`")

func parseConfigExamplesTS(src string) map[string]string {
	out := map[string]string{}
	for _, m := range reExampleEntry.FindAllStringSubmatch(src, -1) {
		out[m[1]] = m[2]
	}
	return out
}
