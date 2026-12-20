package storage

import "testing"

func TestNormalizeGitImportSource(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "", want: ""},
		{in: "   ", want: ""},
		{in: "https://github.com/org/repo", want: "https://github.com/org/repo"},
		{in: "https://github.com/org/repo.git", want: "https://github.com/org/repo"},
		{in: "https://github.com/org/repo/", want: "https://github.com/org/repo"},
		{in: "https://github.com/org/repo.git/", want: "https://github.com/org/repo"},
		{in: "HTTPS://GitHub.COM/Org/Repo.GIT///", want: "https://github.com/Org/Repo"},
		{in: "https://github.com:443/org/repo.git", want: "https://github.com/org/repo"},
		{in: "http://Example.COM:80/org/repo.git", want: "http://example.com/org/repo"},
		{in: "https://git.internal:8443/org/repo.git", want: "https://git.internal:8443/org/repo"},
		{in: "ssh://git@GitHub.COM/org/repo.git/", want: "ssh://git@github.com/org/repo"},
		{in: "git@GitHub.COM:org/repo.git/", want: "git@github.com:org/repo"},
		{in: "org/repo.git", want: "org/repo"},
		{in: "/tmp/local-repo/", want: "/tmp/local-repo"},
		{in: "/tmp/local-bare.git/", want: "/tmp/local-bare.git"},
		{in: "./relative/repo.git/", want: "./relative/repo.git"},
		{in: "FILE:///tmp/local-bare.git/", want: "file:///tmp/local-bare.git"},
	}

	for _, tc := range cases {
		if got := NormalizeGitImportSource(tc.in); got != tc.want {
			t.Errorf("NormalizeGitImportSource(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestGitImportSourcesMatch(t *testing.T) {
	if !GitImportSourcesMatch("https://github.com/okou-ai/okou", "HTTPS://GitHub.com/okou-ai/okou.git/") {
		t.Fatal("expected normalized GitHub URLs to match")
	}
	if GitImportSourcesMatch("https://github.com/okou-ai/okou", "https://github.com/okou-ai/other") {
		t.Fatal("expected different repos not to match")
	}
	if GitImportSourcesMatch("", "") {
		t.Fatal("expected empty sources not to match")
	}
}
