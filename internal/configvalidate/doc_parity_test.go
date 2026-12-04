package configvalidate

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSupportedConfigsAreDocumentedInWebDocs ensures every .gitslice/*.yaml
// config file supported by configvalidate is mentioned in web/src/routes/doc/
// so new config schemas never ship undocumented (see AGENTS.md Feature Surface Checklist).
func TestSupportedConfigsAreDocumentedInWebDocs(t *testing.T) {
	docRoot := filepath.Join("..", "..", "web", "src", "routes", "doc")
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
}
