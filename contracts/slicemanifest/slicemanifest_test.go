package slicemanifest

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseManifestPath(t *testing.T) {
	for _, valid := range []string{
		"/acme/.gitslice/slices/billing.yaml",
		"//acme/.gitslice/slices/billing.yaml",
	} {
		acct, slug, ok := ParseManifestPath(valid)
		if !ok || acct != "acme" || slug != "billing" {
			t.Fatalf("ParseManifestPath(%q) = (%q, %q, %v)", valid, acct, slug, ok)
		}
	}
	for _, bad := range []string{
		"/acme/sub/.gitslice/slices/billing.yaml",
		"/acme/.gitslice/slices/nested/billing.yaml",
		"/acme/.gitslice/slices/billing.yml",
		"acme/.gitslice/slices/billing.yaml",
		"/acme/.gitslice/merge.yaml",
		"/.gitslice/slices/billing.yaml",
	} {
		if _, _, ok := ParseManifestPath(bad); ok {
			t.Fatalf("ParseManifestPath(%q) = ok, want false", bad)
		}
	}
	if !IsManifestPath(".gitslice/slices/<slice>.yaml") {
		t.Fatal("IsManifestPath should accept doc placeholder path")
	}
}

func TestParseAndMarshalRoundTrip(t *testing.T) {
	src := `version: 1
description: Billing service and shared libs
paths:
  - /acme/libs/money
  - /acme/services/billing
mirror:
  mode: push
  url: https://github.com/acme/billing.git
  branch: main
  token_secret: GITHUB_MIRROR_TOKEN
  mirror_changesets: true
  open_pull_requests: true
  pr_identity: author
`
	f, err := Parse("acme", "billing", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	wantPaths := []string{"/acme/libs/money", "/acme/services/billing"}
	if !reflect.DeepEqual(f.Paths, wantPaths) {
		t.Fatalf("Paths = %v, want %v", f.Paths, wantPaths)
	}
	if f.Mirror == nil || f.Mirror.URL != "https://github.com/acme/billing.git" || !f.Mirror.OpenPullRequests {
		t.Fatalf("Mirror = %#v", f.Mirror)
	}

	marshaled, err := Marshal(f)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(marshaled), "- //acme/libs/money\n") || !strings.Contains(string(marshaled), "- //acme/services/billing\n") {
		t.Fatalf("Marshal should emit canonical //account/path entries:\n%s", string(marshaled))
	}
	f2, err := Parse("acme", "billing", marshaled)
	if err != nil {
		t.Fatalf("re-Parse: %v", err)
	}
	if !reflect.DeepEqual(f, f2) {
		t.Fatalf("round-trip mismatch:\n got: %#v\nwant: %#v", f2, f)
	}

	depotFile, err := Parse("acme", "app", []byte("version: 1\npaths:\n  - //acme/app\n"))
	if err != nil {
		t.Fatalf("Parse(//acme/app): %v", err)
	}
	legacyFile, err := Parse("acme", "app", []byte("version: 1\npaths:\n  - /acme/app\n"))
	if err != nil {
		t.Fatalf("Parse(/acme/app): %v", err)
	}
	if !reflect.DeepEqual(depotFile.Paths, []string{"/acme/app"}) || !reflect.DeepEqual(depotFile, legacyFile) {
		t.Fatalf("depot vs legacy parse mismatch: depot=%#v legacy=%#v", depotFile, legacyFile)
	}
	marshaledApp, err := Marshal(depotFile)
	if err != nil {
		t.Fatalf("Marshal(app): %v", err)
	}
	if !strings.Contains(string(marshaledApp), "- //acme/app\n") {
		t.Fatalf("Marshal(app) = %q, want - //acme/app", string(marshaledApp))
	}

	for _, homeYAML := range []string{
		"version: 1\npaths:\n  - /acme\n",
		"version: 1\npaths:\n  - //acme\n",
	} {
		homeFile, err := Parse("acme", "home", []byte(homeYAML))
		if err != nil {
			t.Fatalf("Parse home manifest (%q): %v", homeYAML, err)
		}
		if !reflect.DeepEqual(homeFile.Paths, []string{"/acme"}) {
			t.Fatalf("home Paths = %v, want [/acme]", homeFile.Paths)
		}
		marshaledHome, err := Marshal(homeFile)
		if err != nil {
			t.Fatalf("Marshal(home): %v", err)
		}
		if !strings.Contains(string(marshaledHome), "- //acme\n") {
			t.Fatalf("Marshal(home) = %q, want - //acme", string(marshaledHome))
		}
	}
}

func TestParseValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		account string
		slice   string
		yaml    string
		wantErr string
	}{
		{
			name:    "unknown field",
			account: "acme",
			slice:   "app",
			yaml:    "version: 1\nvisibility: public\npaths: [/acme/app]\n",
			wantErr: "not found",
		},
		{
			name:    "path outside account",
			account: "acme",
			slice:   "app",
			yaml:    "version: 1\npaths: [/other/app]\n",
			wantErr: "must stay under //acme",
		},
		{
			name:    "overlapping paths",
			account: "acme",
			slice:   "app",
			yaml:    "version: 1\npaths: [/acme/app, /acme/app/sub]\n",
			wantErr: "overlap",
		},
		{
			name:    "home paths locked",
			account: "acme",
			slice:   "home",
			yaml:    "version: 1\npaths: [/acme/sub]\n",
			wantErr: "home slice paths",
		},
		{
			name:    "custom slice cannot include account root",
			account: "acme",
			slice:   "app",
			yaml:    "version: 1\npaths: [/acme]\n",
			wantErr: "cannot include account root",
		},
		{
			name:    "custom slice cannot include account-root .gitslice",
			account: "acme",
			slice:   "app",
			yaml:    "version: 1\npaths: [/acme/.gitslice/slices]\n",
			wantErr: "account-root .gitslice",
		},
		{
			name:    "embedded credentials in mirror url",
			account: "acme",
			slice:   "app",
			yaml:    "version: 1\npaths: [/acme/app]\nmirror:\n  url: https://user:pass@github.com/acme/app.git\n",
			wantErr: "embed credentials",
		},
		{
			name:    "follow mode requires single root folder",
			account: "acme",
			slice:   "app",
			yaml:    "version: 1\npaths: [/acme/a, /acme/b]\nmirror:\n  mode: follow\n  url: https://github.com/acme/app.git\n",
			wantErr: "single root folder",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.account, tc.slice, []byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Parse() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
