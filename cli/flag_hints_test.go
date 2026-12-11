package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRootHelpGroupsCommandsByWorkflow(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := Runner{Home: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
	if err := r.Run(context.Background(), []string{"--help"}); err != nil {
		t.Fatalf("--help failed: %v\nstderr:\n%s", err, stderr.String())
	}
	out := stdout.String()
	for _, groupTitle := range []string{
		"Quick File Ops (Home Slice):",
		"Workspaces & History:",
		"Changesets & Stacking:",
		"Accounts, Slices & Automations:",
		"Configuration & Diagnostics:",
	} {
		if !strings.Contains(out, groupTitle) {
			t.Fatalf("root help missing group %q:\n%s", groupTitle, out)
		}
	}
}

func TestUnknownFlagErrorSuggestsClosestFlag(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantHint string
	}{
		{
			name:     "long flag typo on log",
			args:     []string{"log", "--limt", "5"},
			wantHint: "--limit",
		},
		{
			name:     "shorthand fallback on fs ls",
			args:     []string{"fs", "ls", "-r"},
			wantHint: "--recursive",
		},
		{
			name:     "long flag typo on fs upload",
			args:     []string{"fs", "upload", "--exclud", "*.log", "./a", "/nic/a"},
			wantHint: "--exclude",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			r := Runner{Home: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
			err := r.Run(context.Background(), tc.args)
			if err == nil {
				t.Fatalf("expected error for %v, got nil", tc.args)
			}
			if !isUserErrorCode(err, "invalid_flag") {
				t.Fatalf("expected invalid_flag code, got: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantHint) {
				t.Fatalf("expected hint containing %q, got:\n%s", tc.wantHint, err.Error())
			}
		})
	}
}

func TestUnknownCommandHints(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantHints []string
	}{
		{
			name:      "gs update suggests gs modify and gs cs update",
			args:      []string{"update"},
			wantHints: []string{"gs modify", "gs cs update"},
		},
		{
			name:      "gs amend suggests gs modify",
			args:      []string{"amend"},
			wantHints: []string{"gs modify"},
		},
		{
			name:      "gs commit suggests gs create and gs modify",
			args:      []string{"commit"},
			wantHints: []string{"gs create", "gs modify"},
		},
		{
			name:      "gs pull suggests gs sync",
			args:      []string{"pull"},
			wantHints: []string{"gs sync"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			r := Runner{Home: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
			err := r.Run(context.Background(), tc.args)
			if err == nil {
				t.Fatalf("expected error for %v, got nil", tc.args)
			}
			if !isUserErrorCode(err, "unknown_command") {
				t.Fatalf("expected unknown_command code, got: %v", err)
			}
			for _, want := range tc.wantHints {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("expected hint containing %q, got:\n%s", want, err.Error())
				}
			}
		})
	}
}
