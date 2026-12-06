package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergeHCLTerraformBlocksLocalsAndHeredocs(t *testing.T) {
	base := `# Infrastructure stack

locals {
  env = "prod"
  policy = <<-EOF
    {
      "Version": "2012-10-17"
    }
  EOF
}

resource "aws_s3_bucket" "logs" {
  bucket = "${local.env}-logs"
}
`
	ours := `# Infrastructure stack

locals {
  env = "prod"
  region = "us-west-2"
  policy = <<-EOF
    {
      "Version": "2012-10-17"
    }
  EOF
}

resource "aws_s3_bucket" "logs" {
  bucket = "${local.env}-logs"
}

variable "retention_days" {
  type    = number
  default = 30
}

/* Output bucket name */
output "logs_bucket" {
  value = aws_s3_bucket.logs.bucket
}
`
	theirs := `# Infrastructure stack

locals {
  env = "prod"
  owner = "platform" // owning team
  policy = <<-EOF
    {
      "Version": "2012-10-17"
    }
  EOF
}

resource "aws_s3_bucket" "logs" {
  bucket = "${local.env}-logs"
  tags = {
    Name = "logs-${local.env}"
  }
}

resource "aws_s3_bucket" "assets" {
  bucket = "${local.env}-assets"
}
`

	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line-level conflict in main.tf")
	}

	got, ok := TryAutoMerge("infra/main.tf", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Terraform HCL structural merge to succeed")
	}
	s := string(got)

	for _, want := range []string{
		`# Infrastructure stack`,
		`env = "prod"`,
		`region = "us-west-2"`,
		`owner = "platform" // owning team`,
		`policy = <<-EOF`,
		`"Version": "2012-10-17"`,
		`Name = "logs-${local.env}"`,
		`resource "aws_s3_bucket" "assets"`,
		`variable "retention_days"`,
		`/* Output bucket name */`,
		`output "logs_bucket"`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("merged HCL missing %q:\n%s", want, s)
		}
	}

	// Verify idempotence.
	idem, ok := TryAutoMerge("infra/main.tf", []byte(ours), got, got)
	if !ok || string(idem) != s {
		t.Fatalf("expected idempotent HCL merge:\ngot:\n%s\nwant:\n%s", string(idem), s)
	}
}

func TestTryAutoMergeHCLTfvarsAndNestedInterpolation(t *testing.T) {
	base := `env = "prod"
region = "us-east-1"
tags = {
  team = "core"
}
`
	ours := `env = "prod"
region = "us-east-1"
instance_type = "t3.large"
label = "app-${upper("prod")}-$${literal}"
merged_tags = merge(
  { env = "prod" },
  { tier = "web" }
)
tags = {
  team = "core"
}
`
	theirs := `env = "prod"
region = "us-west-2"
enable_metrics = true
tags = {
  team = "core"
}
`
	got, ok := TryAutoMerge("envs/prod.tfvars", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected .tfvars attribute merge to succeed")
	}
	s := string(got)
	for _, want := range []string{
		`region = "us-west-2"`,
		`instance_type = "t3.large"`,
		`label = "app-${upper("prod")}-$${literal}"`,
		`merged_tags = merge(`,
		`enable_metrics = true`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
}

func TestTryAutoMergeHCLFailSafeCases(t *testing.T) {
	t.Run("same resource block edited differently fails safe", func(t *testing.T) {
		base := "resource \"aws_s3_bucket\" \"logs\" {\n  bucket = \"logs\"\n}\n"
		ours := "resource \"aws_s3_bucket\" \"logs\" {\n  bucket = \"logs-a\"\n}\n"
		theirs := "resource \"aws_s3_bucket\" \"logs\" {\n  bucket = \"logs-b\"\n}\n"
		if got, ok := TryAutoMerge("main.tf", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on overlapping resource edit, got:\n%s", string(got))
		}
	})

	t.Run("same local attribute edited differently fails safe", func(t *testing.T) {
		base := "locals {\n  env = \"dev\"\n}\n"
		ours := "locals {\n  env = \"staging\"\n}\n"
		theirs := "locals {\n  env = \"prod\"\n}\n"
		if got, ok := TryAutoMerge("locals.tf", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on conflicting local attribute, got:\n%s", string(got))
		}
	})

	t.Run("duplicate block labels fail safe", func(t *testing.T) {
		base := "provider \"aws\" {\n  region = \"us-east-1\"\n}\n"
		ours := "provider \"aws\" {\n  region = \"us-east-1\"\n}\n\nprovider \"aws\" {\n  alias  = \"west\"\n  region = \"us-west-2\"\n}\n"
		theirs := "provider \"aws\" {\n  region = \"us-east-1\"\n}\n\nvariable \"x\" {}\n"
		if got, ok := TryAutoMerge("providers.tf", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on duplicate provider block label, got:\n%s", string(got))
		}
	})

	t.Run("duplicate attribute in tfvars fails safe", func(t *testing.T) {
		base := "a = 1\n"
		ours := "a = 1\nb = 2\nb = 3\n"
		theirs := "a = 1\nc = 4\n"
		if _, ok := TryAutoMerge("prod.tfvars", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on duplicate attribute")
		}
	})

	t.Run("floating comment inside modified locals fails safe", func(t *testing.T) {
		base := "locals {\n  # floating note\n\n  a = 1\n}\n"
		ours := "locals {\n  # floating note\n\n  a = 1\n  b = 2\n}\n"
		theirs := "locals {\n  # floating note\n\n  a = 1\n  c = 3\n}\n"
		if got, ok := TryAutoMerge("locals.hcl", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on floating comment in locals, got:\n%s", string(got))
		}
	})

	t.Run("invalid HCL syntax fails safe", func(t *testing.T) {
		base := "variable \"a\" {}\n"
		theirs := "variable \"a\" {}\nvariable \"b\" {}\n"
		// Unterminated heredoc
		if _, ok := TryAutoMerge("bad.tf", []byte(base), []byte("locals {\n  s = <<EOF\nhello\n"), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on unterminated heredoc")
		}
		// Unbalanced braces
		if _, ok := TryAutoMerge("bad.tf", []byte(base), []byte("resource \"a\" \"b\" {\n  x = [1, 2)\n}\n"), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on mismatched brackets")
		}
		// Unterminated block comment
		if _, ok := TryAutoMerge("bad.hcl", []byte(base), []byte("/* unclosed\n"), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on unterminated block comment")
		}
	})
}
