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

	for _, slug := range []string{"agent", "automations", "checks", "hooks", "merge", "owners"} {
		if _, ok := bySlug[slug]; !ok {
			t.Fatalf("missing generated config file for slug %q", slug)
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

	// Automations Action should inline uses + with, and Step should inline Action without steps.
	auto := bySlug["automations"]
	objByName := map[string]ConfigObjectDocData{}
	for _, obj := range auto.Objects {
		objByName[obj.MessageName] = obj
	}

	actionKeys := fieldKeys(objByName["Action"].Fields)
	for _, want := range []string{"http", "worker", "check", "bash", "uses", "with", "steps"} {
		if !slices.Contains(actionKeys, want) {
			t.Errorf("Action missing expected YAML key %q (got %v)", want, actionKeys)
		}
	}

	stepKeys := fieldKeys(objByName["Step"].Fields)
	for _, want := range []string{"id", "if", "timeout", "http", "worker", "check", "bash", "uses", "with"} {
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
	merge := bySlug["merge"]
	var mergeField *ConfigFieldDocData
	for _, obj := range merge.Objects {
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
