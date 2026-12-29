package changeset

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestResolveEffectiveLocalCIPrecedence(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	t.Setenv("GITSLICE_LOCAL_CI", "")

	// Default non-submit: reuse cache only (runLocalCI=false, noLocalCI=false).
	if run, skip, best := (Deps{}).resolveEffectiveLocalCI(workspace.UserConfig{}, false); run || skip || best {
		t.Fatalf("default non-submit = (%v,%v,%v), want (false,false,false)", run, skip, best)
	}
	// Default submit/land: skip local CI unless enabled.
	if run, skip, best := (Deps{SkipLocalCIByDefault: true}).resolveEffectiveLocalCI(workspace.UserConfig{}, false); run || !skip || best {
		t.Fatalf("default submit = (%v,%v,%v), want (false,true,false)", run, skip, best)
	}
	// Config local_ci=true enables best-effort local CI even on --submit / --land.
	if run, skip, best := (Deps{SkipLocalCIByDefault: true}).resolveEffectiveLocalCI(workspace.UserConfig{LocalCI: boolPtr(true)}, true); !run || skip || !best {
		t.Fatalf("config local_ci=true on submit = (%v,%v,%v), want (true,false,true)", run, skip, best)
	}
	// Explicit --no-local-ci overrides config local_ci=true.
	if run, skip, best := (Deps{NoLocalCI: true}).resolveEffectiveLocalCI(workspace.UserConfig{LocalCI: boolPtr(true)}, false); run || !skip || best {
		t.Fatalf("--no-local-ci with config = (%v,%v,%v), want (false,true,false)", run, skip, best)
	}
	// Explicit --local-ci is strict (bestEffort=false).
	if run, skip, best := (Deps{LocalCI: true, SkipLocalCIByDefault: true}).resolveEffectiveLocalCI(workspace.UserConfig{}, true); !run || skip || best {
		t.Fatalf("explicit --local-ci = (%v,%v,%v), want (true,false,false)", run, skip, best)
	}
	// Env GITSLICE_LOCAL_CI=1 enables best-effort local CI.
	t.Setenv("GITSLICE_LOCAL_CI", "1")
	if run, skip, best := (Deps{SkipLocalCIByDefault: true}).resolveEffectiveLocalCI(workspace.UserConfig{}, true); !run || skip || !best {
		t.Fatalf("env GITSLICE_LOCAL_CI=1 = (%v,%v,%v), want (true,false,true)", run, skip, best)
	}
}

func TestResolveLocalAttestationsBestEffortFallback(t *testing.T) {
	t.Setenv("GITSLICE_LOCAL_CI", "")
	boolTrue := true
	var stderr bytes.Buffer
	app := &stubApp{stderr: &stderr}

	var seenRun, seenSkip bool
	deps := Deps{
		SkipLocalCIByDefault: true,
		ResolveLocalAttestations: func(_ context.Context, _ clibase.Options, _ workspace.Config, _ string, _, _ []*corev1.FileEdit, runLocalCI, noLocalCI bool) ([]*corev1.LocalCheckAttestation, error) {
			seenRun, seenSkip = runLocalCI, noLocalCI
			return nil, errors.New("docker daemon unavailable")
		},
	}
	atts, err := deps.resolveLocalAttestations(app, context.Background(), clibase.Options{Format: "text"}, workspace.UserConfig{LocalCI: &boolTrue}, workspace.Config{}, "c1", nil, nil, true)
	if err != nil {
		t.Fatalf("expected best-effort local CI to fail soft, got err=%v", err)
	}
	if atts != nil || !seenRun || seenSkip {
		t.Fatalf("got atts=%v seenRun=%v seenSkip=%v, want nil,true,false", atts, seenRun, seenSkip)
	}
	if !strings.Contains(stderr.String(), "local CI skipped") {
		t.Fatalf("expected warning on stderr, got %q", stderr.String())
	}

	// Explicit --local-ci still surfaces the error.
	deps.LocalCI = true
	if _, err := deps.resolveLocalAttestations(app, context.Background(), clibase.Options{Format: "text"}, workspace.UserConfig{}, workspace.Config{}, "c1", nil, nil, true); err == nil {
		t.Fatal("expected strict error for explicit --local-ci")
	}
}
