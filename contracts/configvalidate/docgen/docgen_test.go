package docgen

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestExtractConfigDocs(t *testing.T) {
	protoDir := filepath.Join("..", "..", "..", "proto", "config", "v2")
	files, err := Extract(protoDir)
	if err != nil {
		t.Fatalf("Extract(%s): %v", protoDir, err)
	}

	bySlug := map[string]ConfigFileDocData{}
	for _, f := range files {
		bySlug[f.Slug] = f
	}

	wantOrder := []string{"config.yaml", "workflows/<name>.yaml", "<dir>/<name>.yaml", "slices/<slice>.yaml"}
	gotOrder := make([]string, 0, len(files))
	for _, f := range files {
		gotOrder = append(gotOrder, f.Filename)
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("extracted filenames = %v, want %v", gotOrder, wantOrder)
	}

	for _, slug := range []string{"config", "workflows", "templates", "slice"} {
		if _, ok := bySlug[slug]; !ok {
			t.Fatalf("missing generated config file for slug %q", slug)
		}
	}

	cfgDoc := bySlug["config"]
	cfgTopKeys := fieldKeys(cfgDoc.Objects[0].Fields)
	for _, want := range []string{"version", "owners", "merge", "cache", "hooks", "agent", "schemas", "defaults", "services", "checks"} {
		if !slices.Contains(cfgTopKeys, want) {
			t.Errorf("ConfigFile missing expected top-level YAML key %q (got %v)", want, cfgTopKeys)
		}
	}
	if slices.Contains(cfgTopKeys, "automations") {
		t.Errorf("ConfigFile must not expose retired 'automations' key (got %v)", cfgTopKeys)
	}

	// Verify v2 WorkflowFile top-level keys inline ExecutionBody fields (bash, worker, http, agent, uses) directly without an action wrapper.
	wfDoc := bySlug["workflows"]
	wfTopKeys := fieldKeys(wfDoc.Objects[0].Fields)
	for _, want := range []string{"version", "name", "slice", "inherit_defaults", "on", "checks", "concurrency", "retry", "timeout", "runs_on", "bash", "worker", "http", "agent", "uses", "steps"} {
		if !slices.Contains(wfTopKeys, want) {
			t.Errorf("WorkflowFile missing expected top-level YAML key %q (got %v)", want, wfTopKeys)
		}
	}
	if slices.Contains(wfTopKeys, "action") {
		t.Errorf("WorkflowFile must not expose retired 'action' wrapper (got %v)", wfTopKeys)
	}

	// Verify v2 TemplateFile top-level keys include version, kind, inputs, outputs, and inlined execution bodies.
	tmplDoc := bySlug["templates"]
	tmplTopKeys := fieldKeys(tmplDoc.Objects[0].Fields)
	for _, want := range []string{"version", "kind", "inputs", "outputs", "runs_on", "bash", "worker", "http", "agent", "uses"} {
		if !slices.Contains(tmplTopKeys, want) {
			t.Errorf("TemplateFile missing expected top-level YAML key %q (got %v)", want, tmplTopKeys)
		}
	}

	// Internal post-parse fields must never leak into YAML docs.
	forbiddenKeys := []string{"dir", "timeout_ms", "ready_timeout_ms", "has_default", "secret_bindings", "default_value", "retention_seconds", "account"}
	for _, f := range files {
		for _, obj := range f.Objects {
			if obj.Description == "" {
				t.Errorf("%s (%s): empty object description", f.Filename, obj.MessageName)
			}
			for _, field := range obj.Fields {
				if field.Description == "" {
					t.Errorf("%s (%s.%s): empty field description", f.Filename, obj.MessageName, field.Key)
				}
				if slices.Contains(forbiddenKeys, field.Key) {
					t.Errorf("%s (%s): forbidden internal/raw proto key %q leaked into YAML docs", f.Filename, obj.MessageName, field.Key)
				}
			}
		}
	}

	// ConfigFile nested objects must include both v2 workflow types and referenced v1 section types.
	objByName := map[string]ConfigObjectDocData{}
	for _, obj := range cfgDoc.Objects {
		objByName[obj.MessageName] = obj
	}
	for _, wantObj := range []string{"WorkflowDefaults", "CheckShorthand", "ServiceSpec", "OwnersSection", "OwnerRule", "MergeSection", "MergeRule", "CacheSection", "CacheMount", "HookSpec", "AgentSection", "SchemasSection", "FileSchemaRule"} {
		if _, ok := objByName[wantObj]; !ok {
			t.Errorf("ConfigFile missing expected nested object table %q", wantObj)
		}
	}

	// MergeRule.merge should still expose lowercase YAML strategy names from v1 section proto.
	mergeObj := objByName["MergeRule"]
	var mergeField *ConfigFieldDocData
	for i := range mergeObj.Fields {
		if mergeObj.Fields[i].Key == "merge" {
			mergeField = &mergeObj.Fields[i]
		}
	}
	if mergeField == nil {
		t.Fatal("MergeRule.merge field not found")
	}
	if !slices.Contains(mergeField.AllowedValues, "regenerate:<check>") || !slices.Contains(mergeField.AllowedValues, "union") {
		t.Errorf("MergeRule.merge allowed values = %v", mergeField.AllowedValues)
	}

	// StepSpec in WorkflowFile should inline ExecutionBody (bash, worker, http, agent, uses) and map condition -> if.
	wfObjByName := map[string]ConfigObjectDocData{}
	for _, obj := range wfDoc.Objects {
		wfObjByName[obj.MessageName] = obj
	}
	stepKeys := fieldKeys(wfObjByName["StepSpec"].Fields)
	for _, want := range []string{"id", "if", "timeout", "runs_on", "bash", "worker", "http", "agent", "uses"} {
		if !slices.Contains(stepKeys, want) {
			t.Errorf("StepSpec missing expected YAML key %q (got %v)", want, stepKeys)
		}
	}
	if _, hasExecObj := wfObjByName["ExecutionBody"]; hasExecObj {
		t.Errorf("ExecutionBody should be inlined into WorkflowFile/StepSpec, not emitted as a standalone table")
	}
}

func fieldKeys(fields []ConfigFieldDocData) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.Key)
	}
	return out
}
