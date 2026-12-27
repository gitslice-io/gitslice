package automationspec

import (
	"context"
	"testing"
)

func TestRefMatchesCanonicalAccountRefs(t *testing.T) {
	cases := []struct {
		name string
		refs []string
		ref  string
		want bool
	}{
		{name: "main matches global main", refs: []string{"main"}, ref: "refs/global/main", want: true},
		{name: "main matches heads main", refs: []string{"main"}, ref: "refs/heads/main", want: true},
		{name: "main matches canonical account main", refs: []string{"main"}, ref: "refs/accounts/gitslice/main", want: true},
		{name: "main matches hyphenated account main", refs: []string{"main"}, ref: "refs/accounts/acme-org-1/main", want: true},
		{name: "main rejects empty account slug", refs: []string{"main"}, ref: "refs/accounts//main", want: false},
		{name: "main rejects nested path under accounts", refs: []string{"main"}, ref: "refs/accounts/acme/sub/main", want: false},
		{name: "main rejects uppercase account slug", refs: []string{"main"}, ref: "refs/accounts/Acme/main", want: false},
		{name: "main rejects underscore account slug", refs: []string{"main"}, ref: "refs/accounts/acme_org/main", want: false},
		{name: "main rejects leading hyphen slug", refs: []string{"main"}, ref: "refs/accounts/-acme/main", want: false},
		{name: "main rejects trailing hyphen slug", refs: []string{"main"}, ref: "refs/accounts/acme-/main", want: false},
		{name: "main rejects non-account prefix ending in /main", refs: []string{"main"}, ref: "refs/other/acme/main", want: false},
		{name: "main rejects account non-main branch", refs: []string{"main"}, ref: "refs/accounts/acme/release", want: false},
		{name: "non-main short ref does not match account main", refs: []string{"release"}, ref: "refs/accounts/acme/main", want: false},
		{name: "explicit account ref matches exact account", refs: []string{"refs/accounts/gitslice/main"}, ref: "refs/accounts/gitslice/main", want: true},
		{name: "explicit account ref rejects other account", refs: []string{"refs/accounts/gitslice/main"}, ref: "refs/accounts/other/main", want: false},
		{name: "explicit global ref rejects account main", refs: []string{"refs/global/main"}, ref: "refs/accounts/gitslice/main", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RefMatches(tc.refs, tc.ref); got != tc.want {
				t.Fatalf("RefMatches(%v, %q) = %v, want %v", tc.refs, tc.ref, got, tc.want)
			}
		})
	}
}

type staticTreeReader map[string]string

func (m staticTreeReader) ReadFile(_ context.Context, _, logicalPath string) ([]byte, error) {
	v, ok := m[logicalPath]
	if !ok {
		return nil, ErrNotFound
	}
	return []byte(v), nil
}

func TestResolveChangesetBashSkipsDisabledAndMatchesAccountRef(t *testing.T) {
	tree := staticTreeReader{
		"/acme/.gitslice/config.yaml": `
version: 1
automations:
  active-ci:
    on: [changeset.created, changeset.updated]
    refs: [main]
    action:
      bash:
        run: echo active
  disabled-ci:
    enabled: false
    on: [changeset.created, changeset.updated]
    refs: [main]
    action:
      bash:
        run: echo disabled
`,
	}
	matches, err := ResolveChangesetBash(context.Background(), tree, "tree_1", "acme", "refs/accounts/acme/main", []string{"/acme/main.go"})
	if err != nil {
		t.Fatalf("ResolveChangesetBash: %v", err)
	}
	if len(matches) != 1 || matches[0].ID != "active-ci" {
		t.Fatalf("matches = %+v, want only [active-ci]", matches)
	}
}
