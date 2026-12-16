package configvalidate

import (
	"testing"

	configv1 "gitslice.io/gitslice/proto/config/v1"
	"google.golang.org/protobuf/proto"
)

func TestValidateAgentValidAndProtoRoundTrip(t *testing.T) {
	src := []byte(`version: 1
agent:
  harnesses: [claude, codex, agy, opencode, pi]
  guides:
    - docs/architecture.md
  ignore:
    - "**/*.pb.go"
    - "vendor/**"
  verify:
    - name: unit
      run: "go test ./..."
    - "go vet ./..."
  skills:
    - plugins/gitslice/skills/gitslice/SKILL.md
  mcp:
    enabled: true
    endpoint: https://gitslice.io/mcp
    slice: acme/payments
`)
	res := ValidateFile("/acme/payments/.gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, src, Options{IncludeParsed: true})
	if !res.GetValid() {
		t.Fatalf("expected valid config.yaml agent section, got issues: %+v", res.GetIssues())
	}
	if res.GetKind() != configv1.ConfigKind_CONFIG_KIND_CONFIG {
		t.Fatalf("kind = %v, want CONFIG_KIND_CONFIG", res.GetKind())
	}
	cfg := res.GetConfig()
	if cfg == nil || cfg.GetAgent() == nil {
		t.Fatal("expected parsed ConfigFile.Agent proto")
	}
	parsed := cfg.GetAgent()
	if cfg.GetVersion() != 1 || cfg.GetDir() != "/acme/payments" {
		t.Fatalf("version=%d dir=%q", cfg.GetVersion(), cfg.GetDir())
	}
	if len(parsed.GetGuides()) != 1 || parsed.GetGuides()[0] != "docs/architecture.md" {
		t.Fatalf("guides = %v", parsed.GetGuides())
	}
	if len(parsed.GetIgnore()) != 2 {
		t.Fatalf("ignore = %v", parsed.GetIgnore())
	}
	if len(parsed.GetVerify()) != 2 || parsed.GetVerify()[0].GetName() != "unit" {
		t.Fatalf("verify = %+v", parsed.GetVerify())
	}
	if len(parsed.GetSkills()) != 1 {
		t.Fatalf("skills = %v", parsed.GetSkills())
	}
	if parsed.GetMcp() == nil || !parsed.GetMcp().GetEnabled() || parsed.GetMcp().GetEndpoint() != "https://gitslice.io/mcp" {
		t.Fatalf("mcp = %+v", parsed.GetMcp())
	}
	if len(parsed.GetHarnesses()) != 5 {
		t.Fatalf("harnesses = %v", parsed.GetHarnesses())
	}

	raw, err := proto.Marshal(res)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	var roundTrip configv1.FileValidationResult
	if err := proto.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("proto.Unmarshal: %v", err)
	}
	if !proto.Equal(res, &roundTrip) {
		t.Fatalf("proto round-trip mismatch")
	}
}

func TestValidateAgentInvalidRejected(t *testing.T) {
	t.Run("unknown field", func(t *testing.T) {
		res := ValidateFile(".gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte("version: 1\nagent:\n  unknown_key: 123\n"), Options{})
		if res.GetValid() {
			t.Fatal("expected unknown field to fail validation")
		}
		if len(res.GetIssues()) == 0 || res.GetIssues()[0].GetCode() != CodeUnknownField {
			t.Fatalf("issues = %+v, want %s", res.GetIssues(), CodeUnknownField)
		}
	})

	t.Run("invalid harness", func(t *testing.T) {
		res := ValidateFile(".gitslice/config.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, []byte("version: 1\nagent:\n  harnesses: [bogus]\n"), Options{})
		if res.GetValid() {
			t.Fatal("expected invalid harness to fail validation")
		}
		if len(res.GetIssues()) == 0 || res.GetIssues()[0].GetCode() != CodeSchemaError {
			t.Fatalf("issues = %+v, want %s", res.GetIssues(), CodeSchemaError)
		}
	})
}
