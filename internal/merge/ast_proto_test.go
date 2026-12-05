package merge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergeProtoImportsServiceMessagesAndEnums(t *testing.T) {
	base := `syntax = "proto3";

package acme.v1;

import "google/protobuf/timestamp.proto";

option go_package = "acme.io/api/v1;apiv1";

enum Status {
  STATUS_UNSPECIFIED = 0;
  STATUS_ACTIVE = 1;
}

message User {
  string id = 1;
  map<string, string> labels = 2;
  reserved 99, 100 to 105;
  reserved "legacy_token";

  oneof contact {
    string email = 10;
  }

  message Profile {
    string bio = 1;
  }
}

service UserService {
  rpc GetUser(GetUserRequest) returns (User);
}
`

	ours := `syntax = "proto3";

package acme.v1;

import "acme/common/meta.proto";
import "google/protobuf/timestamp.proto";

option go_package = "acme.io/api/v1;apiv1";

enum Status {
  STATUS_UNSPECIFIED = 0;
  STATUS_ACTIVE = 1;
  STATUS_SUSPENDED = 2;
}

message User {
  string id = 1;
  map<string, string> labels = 2;
  string display_name = 3;
  reserved 99, 100 to 105;
  reserved "legacy_token";

  oneof contact {
    string email = 10;
    string phone = 11;
  }

  message Profile {
    string bio = 1;
    string avatar_url = 2;
  }
}

service UserService {
  rpc GetUser(GetUserRequest) returns (User);
  rpc CreateUser(CreateUserRequest) returns (User) {
    option (google.api.http) = {
      post: "/v1/users"
      body: "*"
    };
  }
}

message CreateUserRequest {
  string email = 1;
}
`

	theirs := `syntax = "proto3";

package acme.v1;

import "google/protobuf/field_mask.proto";
import "google/protobuf/timestamp.proto";

option go_package = "acme.io/api/v1;apiv1";

enum Status {
  STATUS_UNSPECIFIED = 0;
  STATUS_ACTIVE = 1;
  STATUS_ARCHIVED = 3;
}

message User {
  string id = 1;
  map<string, string> labels = 2;
  bool verified = 4;
  reserved 99, 100 to 105;
  reserved "legacy_token";

  oneof contact {
    string email = 10;
    string handle = 12;
  }

  message Profile {
    string bio = 1;
    string website = 3;
  }
}

service UserService {
  rpc GetUser(GetUserRequest) returns (User);
  rpc DeleteUser(DeleteUserRequest) returns (DeleteUserResponse);
}

message DeleteUserRequest {
  string id = 1;
}
`

	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line-level conflict on concurrent proto additions")
	}

	got, ok := TryAutoMerge("proto/acme/v1/user.proto", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected proto structural merge to succeed")
	}
	s := string(got)

	for _, want := range []string{
		`import "acme/common/meta.proto";`,
		`import "google/protobuf/field_mask.proto";`,
		`import "google/protobuf/timestamp.proto";`,
		`STATUS_SUSPENDED = 2;`,
		`STATUS_ARCHIVED = 3;`,
		`string display_name = 3;`,
		`bool verified = 4;`,
		`string phone = 11;`,
		`string handle = 12;`,
		`string avatar_url = 2;`,
		`string website = 3;`,
		`rpc CreateUser(CreateUserRequest) returns (User)`,
		`rpc DeleteUser(DeleteUserRequest) returns (DeleteUserResponse);`,
		`message CreateUserRequest`,
		`message DeleteUserRequest`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("merged proto missing %q:\n%s", want, s)
		}
	}

	// Verify imports are sorted canonically.
	idxA := strings.Index(s, `import "acme/common/meta.proto";`)
	idxF := strings.Index(s, `import "google/protobuf/field_mask.proto";`)
	idxT := strings.Index(s, `import "google/protobuf/timestamp.proto";`)
	if !(idxA < idxF && idxF < idxT) {
		t.Fatalf("imports not sorted:\n%s", s)
	}

	// Verify idempotence: merging merged output with ours or theirs yields valid identical parse.
	idem, ok := TryAutoMerge("proto/acme/v1/user.proto", []byte(ours), got, got)
	if !ok {
		t.Fatal("expected idempotent re-merge to succeed")
	}
	if _, ok := parseProto(idem); !ok {
		t.Fatalf("idempotent output failed to parse:\n%s", string(idem))
	}
}

func TestTryAutoMergeProtoEditionsAndImportRemoval(t *testing.T) {
	base := `edition = "2023";

package acme.v2;

import "a.proto";
import "b.proto";

message Event {
  string id = 1;
}
`
	ours := `edition = "2023";

package acme.v2;

import "b.proto";
import "c.proto";

message Event {
  string id = 1;
  int64 ts = 2;
}
`
	theirs := `edition = "2023";

package acme.v2;

import "a.proto";
import "b.proto";
import "d.proto";

message Event {
  string id = 1;
  string source = 3;
}
`
	got, ok := TryAutoMerge("event.proto", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected edition proto merge to succeed")
	}
	s := string(got)
	if strings.Contains(s, `"a.proto"`) {
		t.Fatalf("removed import a.proto should stay deleted:\n%s", s)
	}
	for _, want := range []string{`edition = "2023";`, `"b.proto"`, `"c.proto"`, `"d.proto"`, `int64 ts = 2;`, `string source = 3;`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
}

func TestTryAutoMergeProtoFailSafeSemanticCollisions(t *testing.T) {
	t.Run("same field tag number added by both sides fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n}\n"
		ours := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string b = 2;\n}\n"
		theirs := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  int32 c = 2;\n}\n"
		if got, ok := TryAutoMerge("m.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on duplicate field tag 2, got:\n%s", string(got))
		}
	})

	t.Run("field tag collides with oneof field tag fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  oneof kind {\n    string x = 2;\n  }\n}\n"
		ours := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string b = 3;\n  oneof kind {\n    string x = 2;\n  }\n}\n"
		theirs := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  oneof kind {\n    string x = 2;\n    int32 y = 3;\n  }\n}\n"
		if got, ok := TryAutoMerge("m.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on message/oneof field tag collision, got:\n%s", string(got))
		}
	})

	t.Run("same field name added with different tags fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n}\n"
		ours := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string dup = 2;\n}\n"
		theirs := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string dup = 3;\n}\n"
		if got, ok := TryAutoMerge("m.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on duplicate field name, got:\n%s", string(got))
		}
	})

	t.Run("same enum tag number added by both sides fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nenum E {\n  E_UNSPECIFIED = 0;\n}\n"
		ours := "syntax = \"proto3\";\nenum E {\n  E_UNSPECIFIED = 0;\n  E_FOO = 1;\n}\n"
		theirs := "syntax = \"proto3\";\nenum E {\n  E_UNSPECIFIED = 0;\n  E_BAR = 1;\n}\n"
		if got, ok := TryAutoMerge("e.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on duplicate enum tag 1, got:\n%s", string(got))
		}
	})

	t.Run("enum tag collision fails safe even when allow_alias is true", func(t *testing.T) {
		base := "syntax = \"proto3\";\nenum E {\n  option allow_alias = true;\n  E_UNSPECIFIED = 0;\n}\n"
		ours := "syntax = \"proto3\";\nenum E {\n  option allow_alias = true;\n  E_UNSPECIFIED = 0;\n  E_FOO = 1;\n}\n"
		theirs := "syntax = \"proto3\";\nenum E {\n  option allow_alias = true;\n  E_UNSPECIFIED = 0;\n  E_BAR = 1;\n}\n"
		if got, ok := TryAutoMerge("e.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on concurrent enum tag collision with allow_alias, got:\n%s", string(got))
		}
	})

	t.Run("reusing reserved field tag added by other side fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string old = 2;\n}\n"
		ours := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  reserved 2;\n}\n"
		theirs := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string old = 2;\n  string b = 3;\n}\n"
		// Ours deleted old and reserved 2, theirs kept old=2 -> reserved 2 clashes or delete vs keep
		// Better test: ours adds reserved 5, theirs adds field with tag 5!
		base2 := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n}\n"
		ours2 := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  reserved 5 to 10;\n}\n"
		theirs2 := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string b = 7;\n}\n"
		_ = base
		_ = ours
		_ = theirs
		if got, ok := TryAutoMerge("m.proto", []byte(base2), []byte(ours2), []byte(theirs2)); ok {
			t.Fatalf("expected fail-safe when field tag falls in reserved range, got:\n%s", string(got))
		}
	})

	t.Run("reusing reserved field name added by other side fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n}\n"
		ours := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  reserved \"secret\";\n}\n"
		theirs := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string secret = 2;\n}\n"
		if got, ok := TryAutoMerge("m.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe when field name is reserved, got:\n%s", string(got))
		}
	})

	t.Run("reusing reserved enum tag or name fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nenum E {\n  E_UNSPECIFIED = 0;\n}\n"
		ours := "syntax = \"proto3\";\nenum E {\n  E_UNSPECIFIED = 0;\n  reserved 4;\n}\n"
		theirs := "syntax = \"proto3\";\nenum E {\n  E_UNSPECIFIED = 0;\n  E_FOUR = 4;\n}\n"
		if got, ok := TryAutoMerge("e.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe when enum value reuses reserved tag, got:\n%s", string(got))
		}
	})

	t.Run("same rpc name modified differently fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nservice S {\n  rpc Foo(A) returns (B);\n}\n"
		ours := "syntax = \"proto3\";\nservice S {\n  rpc Foo(A) returns (C);\n}\n"
		theirs := "syntax = \"proto3\";\nservice S {\n  rpc Foo(A) returns (D);\n}\n"
		if got, ok := TryAutoMerge("s.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on conflicting rpc edit, got:\n%s", string(got))
		}
	})

	t.Run("top-level message and enum with same name fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nmessage Base {\n  string id = 1;\n}\n"
		ours := "syntax = \"proto3\";\nmessage Base {\n  string id = 1;\n}\nmessage Conflict {\n  string x = 1;\n}\n"
		theirs := "syntax = \"proto3\";\nmessage Base {\n  string id = 1;\n}\nenum Conflict {\n  CONFLICT_UNSPECIFIED = 0;\n}\n"
		if got, ok := TryAutoMerge("c.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on message/enum top-level symbol collision, got:\n%s", string(got))
		}
	})

	t.Run("implementation reserved tag 19000..19999 fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n}\n"
		ours := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string bad = 19001;\n}\n"
		theirs := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string ok_field = 2;\n}\n"
		if got, ok := TryAutoMerge("m.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on reserved proto tag 19001, got:\n%s", string(got))
		}
	})

	t.Run("floating comment inside modified message fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nmessage M {\n  // floating section note\n\n  string a = 1;\n}\n"
		ours := "syntax = \"proto3\";\nmessage M {\n  // floating section note\n\n  string a = 1;\n  string b = 2;\n}\n"
		theirs := "syntax = \"proto3\";\nmessage M {\n  // floating section note\n\n  string a = 1;\n  string c = 3;\n}\n"
		if got, ok := TryAutoMerge("m.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on floating comment in modified message, got:\n%s", string(got))
		}
	})

	t.Run("overlapping reserved ranges added by both sides fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n}\n"
		ours := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  reserved 5 to 8;\n}\n"
		theirs := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  reserved 7 to 10;\n}\n"
		if got, ok := TryAutoMerge("m.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on overlapping reserved ranges, got:\n%s", string(got))
		}
	})

	t.Run("invalid proto syntax fails safe", func(t *testing.T) {
		base := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n}\n"
		ours := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n"
		theirs := "syntax = \"proto3\";\nmessage M {\n  string a = 1;\n  string b = 2;\n}\n"
		if _, ok := TryAutoMerge("bad.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on unclosed proto message")
		}
	})
}

func TestParseRealRepoProtoFiles(t *testing.T) {
	var all []string
	for _, pat := range []string{"../../proto/core/v1/*.proto", "../../proto/config/v1/*.proto"} {
		matches, err := filepath.Glob(pat)
		if err != nil {
			t.Fatalf("glob %s: %v", pat, err)
		}
		all = append(all, matches...)
	}
	if len(all) == 0 {
		t.Skip("no repo proto files found")
	}
	for _, p := range all {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if _, ok := parseProto(data); !ok {
			t.Errorf("failed to parse real repo proto file %s", p)
		}
	}
}

func TestTryAutoMergeProtoRejectsNonAdjacentDuplicateTag(t *testing.T) {
	base := `syntax = "proto3";

package acme.v1;

message Profile {
  string id = 1;
  string email = 2;
  string name = 3;
  string org = 4;
  string role = 5;
  string timezone = 6;
  string locale = 7;
  string bio = 8;
}
`
	ours := `syntax = "proto3";

package acme.v1;

message Profile {
  string id = 1;
  string nickname = 15;
  string email = 2;
  string name = 3;
  string org = 4;
  string role = 5;
  string timezone = 6;
  string locale = 7;
  string bio = 8;
}
`
	theirs := `syntax = "proto3";

package acme.v1;

message Profile {
  string id = 1;
  string email = 2;
  string name = 3;
  string org = 4;
  string role = 5;
  string timezone = 6;
  string locale = 7;
  string bio = 8;
  string handle = 15;
}
`
	if got, ok := TryAutoMerge("proto/acme/v1/profile.proto", []byte(base), []byte(ours), []byte(theirs)); ok {
		t.Fatalf("expected TryAutoMerge to reject non-adjacent duplicate protobuf tag 15, got:\n%s", string(got))
	}
}
