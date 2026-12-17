package storage

import (
	"errors"
	"testing"
	"time"
)

func TestNormalizeAPIKeyWritePaths(t *testing.T) {
	got, err := NormalizeAPIKeyWritePaths([]string{
		" /org/app/src/ ",
		"/org/app//src/**",
		"/org/app/docs/*.md",
		"/org/app/main.go",
	})
	if err != nil {
		t.Fatalf("NormalizeAPIKeyWritePaths: %v", err)
	}
	want := []string{"/org/app/src/**", "/org/app/docs/*.md", "/org/app/main.go"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	gotDepot, err := NormalizeAPIKeyWritePaths([]string{
		" //acme/app/src/ ",
		"//acme/app/src/**",
		"//acme/app/docs/*.md",
		"//acme/app/main.go",
	})
	if err != nil {
		t.Fatalf("NormalizeAPIKeyWritePaths(depot): %v", err)
	}
	wantDepot := []string{"/acme/app/src/**", "/acme/app/docs/*.md", "/acme/app/main.go"}
	if len(gotDepot) != len(wantDepot) {
		t.Fatalf("gotDepot %v, want %v", gotDepot, wantDepot)
	}
	for i := range wantDepot {
		if gotDepot[i] != wantDepot[i] {
			t.Fatalf("gotDepot[%d] = %q, want %q", i, gotDepot[i], wantDepot[i])
		}
	}

	invalid := []string{
		"",
		"   ",
		"/",
		"//",
		"org/app/src/**",
		"/org/app/../secret/**",
		"//acme/app/../secret/**",
		"/org/app/./src/**",
		`/org/app\src/**`,
		"!/org/app/secret/**",
		"/org/app/[unclosed",
		"/org/app/\x00bad",
	}
	for _, pat := range invalid {
		if _, err := NormalizeAPIKeyWritePath(pat); !errors.Is(err, ErrInvalid) {
			t.Errorf("NormalizeAPIKeyWritePath(%q) err = %v, want ErrInvalid", pat, err)
		}
	}
}

func TestMatchesAPIKeyWritePaths(t *testing.T) {
	if !MatchesAPIKeyWritePaths(nil, "/org/app/anything.go") {
		t.Fatal("empty write paths should be unrestricted")
	}
	globs := []string{"/org/app/src/**", "/org/app/README.md", "/org/app/pkg/*.go"}
	allowed := []string{
		"/org/app/src/main.go",
		"/org/app/src/nested/deep/file.go",
		"/org/app/README.md",
		"/org/app/pkg/util.go",
	}
	for _, p := range allowed {
		if !MatchesAPIKeyWritePaths(globs, p) {
			t.Errorf("MatchesAPIKeyWritePaths(%v, %q) = false, want true", globs, p)
		}
	}
	denied := []string{
		"/org/app/other/main.go",
		"/org/app/README.md.bak",
		"/org/app/README.md/sub",
		"/org/app/pkg/sub/util.go",
		"/org/app/pkg/util.txt",
		"/org/other/src/main.go",
		"",
		"/",
		"/org/app/../other/file.go",
	}
	for _, p := range denied {
		if MatchesAPIKeyWritePaths(globs, p) {
			t.Errorf("MatchesAPIKeyWritePaths(%v, %q) = true, want false", globs, p)
		}
	}
}

func TestWritePathGlobSubsetOfAny(t *testing.T) {
	tests := []struct {
		name   string
		child  string
		parent []string
		want   bool
	}{
		{"exact match", "/org/app/src/**", []string{"/org/app/src/**"}, true},
		{"subdir doublestar", "/org/app/src/auth/**", []string{"/org/app/src/**"}, true},
		{"single star under doublestar", "/org/app/src/*.go", []string{"/org/app/src/**"}, true},
		{"literal file under doublestar", "/org/app/src/a/b.go", []string{"/org/app/src/**"}, true},
		{"literal file under single star", "/org/app/src/main.go", []string{"/org/app/src/*.go"}, true},
		{"prefix wildcard narrowing", "/org/app/src/auth_*.go", []string{"/org/app/src/*.go"}, true},
		{"brace narrowing", "/org/app/src/{a,b}.go", []string{"/org/app/src/*.go"}, true},
		{"nested doublestar ext narrowing", "/org/app/src/**/*.go", []string{"/org/app/**/*.go"}, true},
		{"single level under doublestar ext", "/org/app/src/*.go", []string{"/org/app/**/*.go"}, true},
		{"multi-parent match second", "/org/app/docs/a.md", []string{"/org/app/src/**", "/org/app/docs/**"}, true},

		// Widening attempts must be rejected fail-closed.
		{"widen to parent dir", "/org/app/**", []string{"/org/app/src/**"}, false},
		{"sibling dir", "/org/app/other/**", []string{"/org/app/src/**"}, false},
		{"drop ext restriction", "/org/app/src/**", []string{"/org/app/**/*.go"}, false},
		{"widen single star ext", "/org/app/src/*", []string{"/org/app/src/*.go"}, false},
		{"widen single star to doublestar", "/org/app/src/**", []string{"/org/app/src/*.go"}, false},
		{"brace with disallowed branch", "/org/app/src/{a.go,b.txt}", []string{"/org/app/src/*.go"}, false},
		{"widen literal to glob", "/org/app/src/*.go", []string{"/org/app/src/main.go"}, false},
		{"middle segment mismatch", "/org/app/**", []string{"/org/app/**/foo/**"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := WritePathGlobSubsetOfAny(tc.child, tc.parent); got != tc.want {
				t.Fatalf("WritePathGlobSubsetOfAny(%q, %v) = %v, want %v", tc.child, tc.parent, got, tc.want)
			}
		})
	}
}

func TestAttenuateAPIKeyInputLeaseBounds(t *testing.T) {
	now := time.Now().UTC()
	parent := APIKey{
		ID:                 "key_parent",
		SubjectID:          "user_1",
		WritePathGlobs:     []string{"/org/app/src/**"},
		MaxChangesets:      5,
		ChangesetsUsed:     2,
		DelegatorSubjectID: "user_owner",
	}

	// Omitted child limits inherit parent write_paths and remaining quota (3).
	inherited, err := AttenuateAPIKeyInput(parent, CreateAPIKeyInput{ActorID: "user_1"}, now)
	if err != nil {
		t.Fatalf("inherited AttenuateAPIKeyInput: %v", err)
	}
	if len(inherited.WritePathGlobs) != 1 || inherited.WritePathGlobs[0] != "/org/app/src/**" {
		t.Fatalf("inherited WritePathGlobs = %v", inherited.WritePathGlobs)
	}
	if inherited.MaxChangesets != 3 {
		t.Fatalf("inherited MaxChangesets = %d, want 3", inherited.MaxChangesets)
	}
	if inherited.DelegatorSubjectID != "user_owner" {
		t.Fatalf("inherited DelegatorSubjectID = %q, want user_owner", inherited.DelegatorSubjectID)
	}

	// Narrowing child limits succeeds.
	narrowed, err := AttenuateAPIKeyInput(parent, CreateAPIKeyInput{
		ActorID:        "user_1",
		WritePathGlobs: []string{"/org/app/src/auth/*.go"},
		MaxChangesets:  2,
	}, now)
	if err != nil {
		t.Fatalf("narrowed AttenuateAPIKeyInput: %v", err)
	}
	if narrowed.MaxChangesets != 2 || len(narrowed.WritePathGlobs) != 1 || narrowed.WritePathGlobs[0] != "/org/app/src/auth/*.go" {
		t.Fatalf("narrowed = %+v", narrowed)
	}

	// Widening write_paths fails.
	if _, err := AttenuateAPIKeyInput(parent, CreateAPIKeyInput{
		ActorID:        "user_1",
		WritePathGlobs: []string{"/org/app/**"},
	}, now); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("widening write_paths err = %v, want ErrUnauthorized", err)
	}

	// Exceeding remaining quota fails.
	if _, err := AttenuateAPIKeyInput(parent, CreateAPIKeyInput{
		ActorID:       "user_1",
		MaxChangesets: 4,
	}, now); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("exceeding remaining quota err = %v, want ErrUnauthorized", err)
	}

	// Exhausted parent quota blocks minting any child key.
	exhausted := parent
	exhausted.ChangesetsUsed = 5
	if _, err := AttenuateAPIKeyInput(exhausted, CreateAPIKeyInput{ActorID: "user_1"}, now); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("exhausted parent err = %v, want ErrUnauthorized", err)
	}
}
