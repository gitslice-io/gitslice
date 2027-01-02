package graph

import "testing"

func TestActionKeySoundnessAndTrackedEnv(t *testing.T) {
	// Zero-digest sentinel must fail validation.
	bad := ActionKeyInputs{
		Target: "//acme/a:test",
		Kind:   KindTest,
		InputFiles: []FileDigest{
			{Path: "a/a.go", SHA256: "sha256:00000000000000000000000000000000"},
		},
	}
	if err := ValidateActionKeyInputs(bad); err == nil {
		t.Fatal("expected zero-digest sentinel rejection")
	}

	// Explicit presence framing: absent vs empty/different command boundaries must never collide.
	k1 := ComputeActionKey(ActionKeyInputs{
		Account: "acme", Target: "//acme/a:test", Kind: KindTest, Platform: "linux/amd64",
		Command: []string{"ab", "c"},
	})
	k2 := ComputeActionKey(ActionKeyInputs{
		Account: "acme", Target: "//acme/a:test", Kind: KindTest, Platform: "linux/amd64",
		Command: []string{"a", "bc"},
	})
	if k1 == k2 {
		t.Fatalf("length-framed ActionKey collided across arg boundaries: %s", k1)
	}

	// Env drift filter drops untracked ambient vars and retains canonical compiler knobs.
	filtered := FilterTrackedBuildEnv(
		map[string]string{
			"GOOS":          "linux",
			"RUSTFLAGS":     "-C target-cpu=native",
			"TERM":          "xterm-256color",
			"SSH_AUTH_SOCK": "/tmp/agent.sock",
		},
		map[string]string{"CGO_ENABLED": "0"},
	)
	if filtered["GOOS"] != "linux" || filtered["RUSTFLAGS"] != "-C target-cpu=native" || filtered["CGO_ENABLED"] != "0" {
		t.Fatalf("missing tracked env vars: %+v", filtered)
	}
	if _, leaked := filtered["TERM"]; leaked {
		t.Fatalf("untracked ambient env var TERM leaked into ActionKey env")
	}
	if _, leaked := filtered["SSH_AUTH_SOCK"]; leaked {
		t.Fatalf("untracked ambient env var SSH_AUTH_SOCK leaked into ActionKey env")
	}

	// Per-test ActionKey distinguishes tests and reach digests cleanly.
	tk1 := ComputeTestCaseActionKey("//acme/a:test", "linux/amd64", "go1.24", "TestAdd", "sha256:aaa", "pure", nil, nil)
	tk2 := ComputeTestCaseActionKey("//acme/a:test", "linux/amd64", "go1.24", "TestAdd", "sha256:bbb", "pure", nil, nil)
	if tk1 == tk2 {
		t.Fatal("per-test ActionKey did not change when reachDigest changed")
	}
}

func TestEnvAllowlistDisjointAndKeyed(t *testing.T) {
	// Output-affecting locale/include/link/cgo/config/toolchain vars must be
	// keyed in TrackedBuildEnvVars and excluded from unkeyed RuntimeHostEnvVars.
	mustTrack := []string{
		"CARGO_HOME", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS",
		"CPATH", "DEVELOPER_DIR", "DOTNET_ROOT", "GO386", "GOAMD64", "GOARM",
		"GODEBUG", "GOENV", "GOMIPS", "GOMODCACHE", "GOPATH", "GOPPC64", "GORISCV64",
		"GOROOT", "GOTOOLCHAIN", "GOWASM", "GRADLE_USER_HOME", "HOME", "LANG",
		"LC_ALL", "LC_CTYPE", "LIBRARY_PATH", "LOGNAME", "MAVEN_OPTS", "PATH",
		"RUSTUP_HOME", "SDKROOT", "SHELL", "SSL_CERT_DIR", "SSL_CERT_FILE",
		"TEMP", "TMP", "TMPDIR", "USER", "VIRTUAL_ENV", "XDG_CONFIG_HOME",
		"XDG_DATA_HOME",
	}
	for _, k := range mustTrack {
		if !IsTrackedBuildEnvVar(k) {
			t.Errorf("expected %s in TrackedBuildEnvVars", k)
		}
		if IsRuntimeHostEnvVar(k) {
			t.Errorf("output-affecting var %s must not be in unkeyed RuntimeHostEnvVars", k)
		}
	}
	for _, k := range RuntimeHostEnvVars {
		if IsTrackedBuildEnvVar(k) {
			t.Errorf("env var %s must not appear in both TrackedBuildEnvVars and RuntimeHostEnvVars", k)
		}
	}
}

func TestActionResultStrictVerifiedFullPass(t *testing.T) {
	executed := &ActionResult{
		ActionKey:         "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Target:            "//demo/a:test",
		Kind:              KindTest,
		ExitCode:          0,
		Coverage:          CoverageFull,
		Evidence:          EvidenceExecuted,
		InputCompleteness: InputsToolchainStatic,
		Provenance:        "local",
	}
	if !executed.IsVerifiedFullPass() || !executed.IsStrictVerifiedFullPass() {
		t.Fatalf("expected direct executed full pass to satisfy both fast and strict cache policies")
	}

	// Missing or unrecognized InputCompleteness must fail closed.
	missingComp := *executed
	missingComp.InputCompleteness = ""
	if missingComp.IsVerifiedFullPass() || missingComp.IsStrictVerifiedFullPass() {
		t.Fatalf("missing InputCompleteness must be rejected by IsVerifiedFullPass and IsStrictVerifiedFullPass")
	}
	unknownComp := *executed
	unknownComp.InputCompleteness = InputCompleteness("custom_heuristic")
	if unknownComp.IsVerifiedFullPass() || unknownComp.IsStrictVerifiedFullPass() {
		t.Fatalf("unrecognized InputCompleteness must be rejected by IsVerifiedFullPass and IsStrictVerifiedFullPass")
	}

	equiv := &ActionResult{
		ActionKey:         "sha256:2222222222222222222222222222222222222222222222222222222222222222",
		Target:            "//demo/a:test",
		Kind:              KindTest,
		ExitCode:          0,
		Coverage:          CoverageFull,
		Evidence:          EvidenceVerifiedEquivalence,
		InputCompleteness: InputsToolchainStatic,
		BaselineActionKey: executed.ActionKey,
		Provenance:        "definition-cutoff",
	}
	if !equiv.IsVerifiedFullPass() {
		t.Fatalf("expected verified_equivalence entry with baseline to satisfy fast IsVerifiedFullPass")
	}
	if equiv.IsStrictVerifiedFullPass() {
		t.Fatalf("strict mode must reject verified_equivalence / definition-cutoff cache entries")
	}

	perTestCAS := &ActionResult{
		ActionKey:         "sha256:3333333333333333333333333333333333333333333333333333333333333333",
		Target:            "//demo/a:test",
		Kind:              KindTest,
		ExitCode:          0,
		Coverage:          CoverageFull,
		Evidence:          EvidenceExactCache,
		InputCompleteness: InputsToolchainStatic,
		Provenance:        "per-test-cas",
	}
	if perTestCAS.IsVerifiedFullPass() || perTestCAS.IsStrictVerifiedFullPass() {
		t.Fatalf("per-test-cas without baseline must be rejected by both fast full-cache and strict cache policies")
	}

	perTestCASWithBaseline := *perTestCAS
	perTestCASWithBaseline.Evidence = EvidenceVerifiedEquivalence
	perTestCASWithBaseline.BaselineActionKey = executed.ActionKey
	if perTestCASWithBaseline.IsStrictVerifiedFullPass() {
		t.Fatalf("strict mode must always reject per-test-cas provenance")
	}
}

func TestComputeTestCaseActionKeyFromInputsBindsFullContext(t *testing.T) {
	base := ActionKeyInputs{
		Account:                 "acme",
		Target:                  "//acme/p:test",
		Kind:                    KindTest,
		Platform:                "linux/amd64",
		ToolchainDigest:         "go1.24",
		Command:                 []string{"go", "test", "-json", "./p"},
		Env:                     map[string]string{"CGO_ENABLED": "0"},
		ServiceDigests:          map[string]string{"pg": "16"},
		DepDigests:              map[string]string{"//acme/u:vet": "runtime:r1"},
		ObservedReads:           []FileDigest{{Path: "p/cfg.txt", SHA256: "sha256:aaa", Mode: 0o644}},
		ObservedReaddirs:        []DirDigest{{Dir: "p", EntriesHash: "sha256:d1"}},
		ObservedNegativeLookups: []string{"absent:p/opt.txt"},
	}
	nonCode := []FileDigest{{Path: "p/testdata/val.txt", SHA256: "sha256:v1", Mode: 0o644}}
	k0 := ComputeTestCaseActionKeyFromInputs(base, nonCode, "TestFoo", "sha256:reach1", "pure")

	// Mutating non-code input file content or mode must invalidate key.
	nonCode2 := []FileDigest{{Path: "p/testdata/val.txt", SHA256: "sha256:v2", Mode: 0o644}}
	if k := ComputeTestCaseActionKeyFromInputs(base, nonCode2, "TestFoo", "sha256:reach1", "pure"); k == k0 {
		t.Fatal("non-code input content change did not invalidate test-case key")
	}
	// Mutating command must invalidate key.
	bCmd := base
	bCmd.Command = []string{"go", "test", "-race", "-json", "./p"}
	if k := ComputeTestCaseActionKeyFromInputs(bCmd, nonCode, "TestFoo", "sha256:reach1", "pure"); k == k0 {
		t.Fatal("command change did not invalidate test-case key")
	}
	// Mutating observed reads or service digests must invalidate key.
	bSvc := base
	bSvc.ServiceDigests = map[string]string{"pg": "17"}
	if k := ComputeTestCaseActionKeyFromInputs(bSvc, nonCode, "TestFoo", "sha256:reach1", "pure"); k == k0 {
		t.Fatal("service digest change did not invalidate test-case key")
	}
	bObs := base
	bObs.ObservedReads = []FileDigest{{Path: "p/cfg.txt", SHA256: "sha256:bbb", Mode: 0o644}}
	if k := ComputeTestCaseActionKeyFromInputs(bObs, nonCode, "TestFoo", "sha256:reach1", "pure"); k == k0 {
		t.Fatal("observed read change did not invalidate test-case key")
	}
}
