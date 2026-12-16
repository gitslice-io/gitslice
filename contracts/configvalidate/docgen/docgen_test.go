package docgen

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestExtractConfigDocs(t *testing.T) {
	protoDir := filepath.Join("..", "..", "..", "proto", "config", "v1")
	files, err := Extract(protoDir)
	if err != nil {
		t.Fatalf("Extract(%s): %v", protoDir, err)
	}

	bySlug := map[string]ConfigFileDocData{}
	for _, f := range files {
		bySlug[f.Slug] = f
	}

	if len(files) != 2 || files[0].Filename != "config.yaml" || files[1].Filename != "slices/<slice>.yaml" {
		t.Fatalf("expected [config.yaml, slices/<slice>.yaml] in extracted docs, got %+v", files)
	}

	for _, slug := range []string{"config", "slice"} {
		if _, ok := bySlug[slug]; !ok {
			t.Fatalf("missing generated config file for slug %q", slug)
		}
	}

	cfgDoc := bySlug["config"]
	cfgTopKeys := fieldKeys(cfgDoc.Objects[0].Fields)
	for _, want := range []string{"version", "owners", "merge", "cache", "hooks", "agent", "schemas", "defaults", "services", "checks", "automations"} {
		if !slices.Contains(cfgTopKeys, want) {
			t.Errorf("ConfigFile missing expected top-level YAML key %q (got %v)", want, cfgTopKeys)
		}
	}

	// Internal post-parse fields must never leak into YAML docs.
	forbiddenKeys := []string{"dir", "timeout_ms", "ready_timeout_ms", "timeout_explicit", "has_default", "secret_bindings", "kind", "default_value", "if_condition"}
	for _, f := range files {
		for _, obj := range f.Objects {
			for _, field := range obj.Fields {
				if slices.Contains(forbiddenKeys, field.Key) {
					t.Errorf("%s (%s): forbidden internal/raw proto key %q leaked into YAML docs", f.Filename, obj.MessageName, field.Key)
				}
			}
		}
	}

	// ConfigFile nested objects: Action should inline uses + with, Step should inline Action without steps, MergeRule should use lowercase strategy names.
	objByName := map[string]ConfigObjectDocData{}
	for _, obj := range cfgDoc.Objects {
		objByName[obj.MessageName] = obj
	}

	actionKeys := fieldKeys(objByName["Action"].Fields)
	for _, want := range []string{"http", "worker", "bash", "uses", "with", "steps"} {
		if !slices.Contains(actionKeys, want) {
			t.Errorf("Action missing expected YAML key %q (got %v)", want, actionKeys)
		}
	}

	stepKeys := fieldKeys(objByName["Step"].Fields)
	for _, want := range []string{"id", "if", "timeout", "http", "worker", "bash", "uses", "with"} {
		if !slices.Contains(stepKeys, want) {
			t.Errorf("Step missing expected YAML key %q (got %v)", want, stepKeys)
		}
	}
	if slices.Contains(stepKeys, "steps") {
		t.Errorf("Step must exclude nested 'steps' key (got %v)", stepKeys)
	}
	if _, hasUsesObj := objByName["UsesAction"]; hasUsesObj {
		t.Errorf("UsesAction should be inlined into Action/Step, not emitted as a standalone table")
	}

	// MergeRule.merge should use lowercase YAML strategy names.
	var mergeField *ConfigFieldDocData
	for _, obj := range cfgDoc.Objects {
		if obj.MessageName == "MergeRule" {
			for i := range obj.Fields {
				if obj.Fields[i].Key == "merge" {
					mergeField = &obj.Fields[i]
				}
			}
		}
	}
	if mergeField == nil {
		t.Fatal("MergeRule.merge field not found")
	}
	if !slices.Contains(mergeField.AllowedValues, "regenerate:<check>") || !slices.Contains(mergeField.AllowedValues, "union") {
		t.Errorf("MergeRule.merge allowed values = %v", mergeField.AllowedValues)
	}
}

func fieldKeys(fields []ConfigFieldDocData) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.Key)
	}
	return out
}
