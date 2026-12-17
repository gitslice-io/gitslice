package model

import (
	"slices"
	"testing"
)

func TestDepotPathHelpers(t *testing.T) {
	if !IsDepotPath("//acme/app") || !IsDepotPath("  //acme  ") || !IsDepotPath("//") {
		t.Fatal("expected IsDepotPath true for // prefixes")
	}
	if IsDepotPath("/acme/app") || IsDepotPath("acme/app") || IsDepotPath("") {
		t.Fatal("expected IsDepotPath false for non-// inputs")
	}

	formatCases := map[string]string{
		"":              "",
		"/":             "//",
		"//":            "//",
		"/acme":         "//acme",
		"//acme":        "//acme",
		"/acme/app":     "//acme/app",
		"//acme/app/":   "//acme/app",
		"acme/app":      "//acme/app",
		"///acme//app/": "//acme/app",
	}
	for in, want := range formatCases {
		if got := FormatDepotPath(in); got != want {
			t.Errorf("FormatDepotPath(%q) = %q, want %q", in, got, want)
		}
	}

	gotPaths := FormatDepotPaths([]string{"/acme/a", "//acme/b"})
	if !slices.Equal(gotPaths, []string{"//acme/a", "//acme/b"}) {
		t.Fatalf("FormatDepotPaths = %v", gotPaths)
	}
	if FormatDepotPaths(nil) != nil {
		t.Fatal("FormatDepotPaths(nil) should return nil")
	}

	if got := FormatDepotGlob("/acme/app/**"); got != "//acme/app/**" {
		t.Fatalf("FormatDepotGlob = %q, want //acme/app/**", got)
	}
	if got := FormatDepotGlob("//acme/app/*.go"); got != "//acme/app/*.go" {
		t.Fatalf("FormatDepotGlob = %q, want //acme/app/*.go", got)
	}

	for _, tc := range []struct {
		in   string
		want string
	}{
		{"//acme/app/main.go", "/acme/app/main.go"},
		{"/acme/app/main.go", "/acme/app/main.go"},
	} {
		got, err := NormalizeDepotPath(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeDepotPath(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"//acme/app/main.go/", "/acme/app/main.go"},
		{"/acme/app/main.go/", "/acme/app/main.go"},
		{"//acme", "/acme"},
		{"//acme/", "/acme"},
		{"/acme", "/acme"},
	} {
		gotP, err := NormalizeDepotPrefix(tc.in)
		if err != nil || gotP != tc.want {
			t.Errorf("NormalizeDepotPrefix(%q) = (%q, %v), want (%q, nil)", tc.in, gotP, err, tc.want)
		}
	}

	for _, bad := range []string{"", "acme/app", "/", "//", "//acme/../other", "/acme/../other"} {
		if _, err := NormalizeDepotPath(bad); err == nil {
			t.Errorf("NormalizeDepotPath(%q) succeeded, want error", bad)
		}
		if _, err := NormalizeDepotPrefix(bad); err == nil {
			t.Errorf("NormalizeDepotPrefix(%q) succeeded, want error", bad)
		}
	}
}
