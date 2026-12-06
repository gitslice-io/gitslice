package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestValidateMergedProtobufHazardsAndValidCases(t *testing.T) {
	// Exact non-adjacent duplicate wire tag scenario from comparative eval.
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
	lineMerged, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
	if !clean {
		t.Fatalf("expected non-adjacent proto edits to line-merge cleanly")
	}
	reason, ok := ValidateMerged("proto/acme/v1/profile.proto", []byte(base), []byte(ours), []byte(theirs), lineMerged)
	if ok {
		t.Fatalf("expected ValidateMerged to reject duplicate wire tag 15, got ok=true")
	}
	if !strings.Contains(reason, "15") || !strings.Contains(reason, "Profile") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// Duplicate tag across oneof.
	baseOneof := `syntax = "proto3";
message Event {
  string id = 1;
  string a = 2;
  string b = 3;
  string c = 4;
  oneof payload {
    string text = 5;
  }
}
`
	oursOneof := strings.Replace(baseOneof, "string id = 1;", "string id = 1;\n  string extra = 9;", 1)
	theirsOneof := strings.Replace(baseOneof, "string text = 5;", "string text = 5;\n    bytes raw = 9;", 1)
	mergedOneof, clean := diffutil.Merge3([]byte(baseOneof), []byte(oursOneof), []byte(theirsOneof), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for oneof test")
	}
	if reason, ok := ValidateMerged("event.proto", []byte(baseOneof), []byte(oursOneof), []byte(theirsOneof), mergedOneof); ok {
		t.Fatalf("expected oneof tag collision to fail validation")
	} else if !strings.Contains(reason, "9") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// Reserved range 19000..19999 and reserved tag reuse.
	oursRes := strings.Replace(base, "string id = 1;", "string id = 1;\n  reserved 15;", 1)
	mergedRes, clean := diffutil.Merge3([]byte(base), []byte(oursRes), []byte(theirs), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for reserved tag test")
	}
	if reason, ok := ValidateMerged("profile.proto", []byte(base), []byte(oursRes), []byte(theirs), mergedRes); ok {
		t.Fatalf("expected reserved tag reuse to fail validation")
	} else if !strings.Contains(reason, "reserved") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	oursBadRange := strings.Replace(base, "string id = 1;", "string id = 1;\n  string internal = 19001;", 1)
	theirsGood := strings.Replace(base, "string bio = 8;", "string bio = 8;\n  string handle = 16;", 1)
	mergedRange, clean := diffutil.Merge3([]byte(base), []byte(oursBadRange), []byte(theirsGood), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for 19001 test")
	}
	if reason, ok := ValidateMerged("profile.proto", []byte(base), []byte(oursBadRange), []byte(theirsGood), mergedRange); ok {
		t.Fatalf("expected 19000..19999 tag to fail validation")
	} else if !strings.Contains(reason, "19000..19999") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// Valid non-adjacent proto merge passes.
	mergedGood, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirsGood), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for distinct tags")
	}
	if reason, ok := ValidateMerged("profile.proto", []byte(base), []byte(ours), []byte(theirsGood), mergedGood); !ok {
		t.Fatalf("expected valid proto merge to pass, got %q", reason)
	}

	// Valid enum with allow_alias = true does not false-positive.
	baseEnum := `syntax = "proto3";
enum Status {
  option allow_alias = true;
  STATUS_UNSPECIFIED = 0;
  STATUS_OK = 1;
  STATUS_SUCCESS = 1;
  STATUS_ERR = 2;
  STATUS_FAIL = 3;
  STATUS_TIMEOUT = 4;
}
`
	oursEnum := strings.Replace(baseEnum, "STATUS_OK = 1;", "STATUS_OK = 1;\n  STATUS_PENDING = 5;", 1)
	theirsEnum := strings.Replace(baseEnum, "STATUS_TIMEOUT = 4;", "STATUS_TIMEOUT = 4;\n  STATUS_CANCELED = 6;", 1)
	mergedEnum, clean := diffutil.Merge3([]byte(baseEnum), []byte(oursEnum), []byte(theirsEnum), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for enum test")
	}
	if reason, ok := ValidateMerged("status.proto", []byte(baseEnum), []byte(oursEnum), []byte(theirsEnum), mergedEnum); !ok {
		t.Fatalf("expected allow_alias enum merge to pass, got %q", reason)
	}
}

func TestValidateMergedGoHazardsAndValidConstructs(t *testing.T) {
	// Exact non-adjacent duplicate func Helper() scenario from comparative eval.
	base := `package util

func One() int {
	return 1
}

func Two() int {
	return 2
}

func Three() int {
	return 3
}

func Four() int {
	return 4
}
`
	ours := `package util

func Helper() int {
	return 10
}

func One() int {
	return 1
}

func Two() int {
	return 2
}

func Three() int {
	return 3
}

func Four() int {
	return 4
}
`
	theirs := `package util

func One() int {
	return 1
}

func Two() int {
	return 2
}

func Three() int {
	return 3
}

func Four() int {
	return 4
}

func Helper() int {
	return 20
}
`
	lineMerged, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
	if !clean {
		t.Fatalf("expected non-adjacent Go edits to line-merge cleanly")
	}
	reason, ok := ValidateMerged("pkg/util/helpers.go", []byte(base), []byte(ours), []byte(theirs), lineMerged)
	if ok {
		t.Fatalf("expected ValidateMerged to reject duplicate func Helper()")
	}
	if !strings.Contains(reason, "Helper") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// Duplicate receiver method (value vs pointer receiver on same type).
	baseRecv := `package model

type User struct{ ID string }

func (u User) A() {}
func (u User) B() {}
func (u User) C() {}
func (u User) D() {}
`
	oursRecv := strings.Replace(baseRecv, "func (u User) A() {}", "func (u *User) Name() string { return u.ID }\nfunc (u User) A() {}", 1)
	theirsRecv := baseRecv + "\nfunc (u User) Name() string { return u.ID }\n"
	mergedRecv, clean := diffutil.Merge3([]byte(baseRecv), []byte(oursRecv), []byte(theirsRecv), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("user.go", []byte(baseRecv), []byte(oursRecv), []byte(theirsRecv), mergedRecv); ok {
		t.Fatalf("expected duplicate receiver method to fail")
	} else if !strings.Contains(reason, "User.Name") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// Valid Go constructs MUST NOT false-positive: multiple init() and multiple _ vars.
	oursInit := strings.Replace(base, "func One()", "var _ = 1\n\nfunc init() {}\n\nfunc One()", 1)
	theirsInit := base + "\nvar _ = 2\n\nfunc init() {}\n"
	mergedInit, clean := diffutil.Merge3([]byte(base), []byte(oursInit), []byte(theirsInit), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for init/_ test")
	}
	if reason, ok := ValidateMerged("init.go", []byte(base), []byte(oursInit), []byte(theirsInit), mergedInit); !ok {
		t.Fatalf("multiple init() and _ must NOT false-positive, got %q", reason)
	}
}

func TestValidateMergedTSJSHazardsAndOverloads(t *testing.T) {
	base := `export const A = 1;
export const B = 2;
export const C = 3;
export const D = 4;
`
	oursDup := "export function calc(): number { return 1; }\n" + base
	theirsDup := base + "\nexport function calc(): number { return 2; }\n"
	mergedDup, clean := diffutil.Merge3([]byte(base), []byte(oursDup), []byte(theirsDup), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("calc.ts", []byte(base), []byte(oursDup), []byte(theirsDup), mergedDup); ok {
		t.Fatalf("expected duplicate TS function to fail validation")
	} else if !strings.Contains(reason, "calc") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// Valid TS function overloads and interface declaration merging MUST pass.
	oursOverload := "export function parse(x: number): number;\nexport function parse(x: string): string;\nexport function parse(x: number | string): number | string { return x; }\n" + base
	theirsIface := base + "\nexport interface Opts { a: number }\nexport interface Opts { b: string }\n"
	mergedValid, clean := diffutil.Merge3([]byte(base), []byte(oursOverload), []byte(theirsIface), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("parse.ts", []byte(base), []byte(oursOverload), []byte(theirsIface), mergedValid); !ok {
		t.Fatalf("valid TS overloads & interface merging must NOT false-positive, got %q", reason)
	}
}

func TestValidateMergedPythonHazardsAndValidConstructs(t *testing.T) {
	base := `A = 1
B = 2
C = 3
D = 4
`
	oursDup := "def helper():\n    return 1\n\n" + base
	theirsDup := base + "\ndef helper():\n    return 2\n"
	mergedDup, clean := diffutil.Merge3([]byte(base), []byte(oursDup), []byte(theirsDup), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("mod.py", []byte(base), []byte(oursDup), []byte(theirsDup), mergedDup); ok {
		t.Fatalf("expected duplicate Python def to fail validation")
	} else if !strings.Contains(reason, "helper") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// Valid @overload and @property + @x.setter MUST NOT false-positive.
	baseCls := `from typing import overload


class Box:
    def __init__(self, v: int):
        self._v = v

    def a(self) -> int:
        return 1

    def b(self) -> int:
        return 2
`
	oursProp := strings.Replace(baseCls, "    def a(self) -> int:", `    @property
    def val(self) -> int:
        return self._v

    @val.setter
    def val(self, v: int) -> None:
        self._v = v

    def a(self) -> int:`, 1)
	theirsOver := baseCls + `
    @overload
    def fmt(self, x: int) -> str: ...

    @overload
    def fmt(self, x: str) -> str: ...

    def fmt(self, x):
        return str(x)
`
	mergedValid, clean := diffutil.Merge3([]byte(baseCls), []byte(oursProp), []byte(theirsOver), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("box.py", []byte(baseCls), []byte(oursProp), []byte(theirsOver), mergedValid); !ok {
		t.Fatalf("valid Python @property/@setter and @overload must NOT false-positive, got %q", reason)
	}
}

func TestValidateMergedRustHazardsAndValidConstructs(t *testing.T) {
	base := `pub struct S;

pub fn a() {}

pub fn b() {}

pub fn c() {}

pub fn d() {}
`
	oursDup := "pub fn dup() -> i32 { 1 }\n\n" + base
	theirsDup := base + "\npub fn dup() -> i32 { 2 }\n"
	mergedDup, clean := diffutil.Merge3([]byte(base), []byte(oursDup), []byte(theirsDup), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("lib.rs", []byte(base), []byte(oursDup), []byte(theirsDup), mergedDup); ok {
		t.Fatalf("expected duplicate Rust fn to fail validation")
	} else if !strings.Contains(reason, "dup") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// Valid Rust: inherent impl + trait impl + #[cfg] variants MUST NOT false-positive.
	oursImpl := "#[cfg(unix)]\npub fn os_id() -> u8 { 1 }\n\nimpl S {\n    pub fn first(&self) {}\n}\n\n" + base
	theirsImpl := base + "\n#[cfg(windows)]\npub fn os_id() -> u8 { 2 }\n\nimpl Default for S {\n    fn default() -> Self { S }\n}\n\nimpl S {\n    pub fn second(&self) {}\n}\n"
	mergedValid, clean := diffutil.Merge3([]byte(base), []byte(oursImpl), []byte(theirsImpl), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("lib.rs", []byte(base), []byte(oursImpl), []byte(theirsImpl), mergedValid); !ok {
		t.Fatalf("valid Rust inherent+trait impls and #[cfg] items must NOT false-positive, got %q", reason)
	}
}

func TestValidateMergedJavaCSharpCpp(t *testing.T) {
	// Java: non-adjacent JVM type-erasure clash caught; valid distinct overloads pass.
	baseJava := `package com.acme;
import java.util.List;
public class Proc {
    public void a() {}
    public void b() {}
    public void c() {}
    public void d() {}
}
`
	oursJava := strings.Replace(baseJava, "public void a() {}", "public int run(List<String> x) { return x.size(); }\n    public void a() {}", 1)
	theirsJavaClash := strings.Replace(baseJava, "public void d() {}", "public void d() {}\n    public int run(List<Integer> x) { return x.size(); }", 1)
	mergedClash, clean := diffutil.Merge3([]byte(baseJava), []byte(oursJava), []byte(theirsJavaClash), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("Proc.java", []byte(baseJava), []byte(oursJava), []byte(theirsJavaClash), mergedClash); ok {
		t.Fatalf("expected Java erasure clash to fail validation")
	} else if !strings.Contains(reason, "run") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	theirsJavaValid := strings.Replace(baseJava, "public void d() {}", "public void d() {}\n    public int run(int x) { return x; }", 1)
	mergedValid, clean := diffutil.Merge3([]byte(baseJava), []byte(oursJava), []byte(theirsJavaValid), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("Proc.java", []byte(baseJava), []byte(oursJava), []byte(theirsJavaValid), mergedValid); !ok {
		t.Fatalf("valid Java overload must NOT false-positive, got %q", reason)
	}

	// C#: duplicate method signature caught; valid overload passes.
	baseCS := `namespace Acme;
public class Svc {
    public void A() {}
    public void B() {}
    public void C() {}
    public void D() {}
}
`
	oursCS := strings.Replace(baseCS, "public void A() {}", "public string Fmt(int x) => x.ToString();\n    public void A() {}", 1)
	theirsCSDup := strings.Replace(baseCS, "public void D() {}", "public void D() {}\n    public string Fmt(int y) => \"#\" + y;", 1)
	mergedCSDup, clean := diffutil.Merge3([]byte(baseCS), []byte(oursCS), []byte(theirsCSDup), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if _, ok := ValidateMerged("Svc.cs", []byte(baseCS), []byte(oursCS), []byte(theirsCSDup), mergedCSDup); ok {
		t.Fatalf("expected C# duplicate method signature to fail validation")
	}
}

func TestValidateMergedConfigFormats(t *testing.T) {
	// JSON duplicate key on distant lines.
	baseJSON := `{
  "a": 1,
  "b": 2,
  "c": 3,
  "d": 4
}
`
	oursJSON := strings.Replace(baseJSON, `"a": 1,`, `"timeout": 10,`+"\n  "+`"a": 1,`, 1)
	theirsJSON := strings.Replace(baseJSON, `"d": 4`, `"d": 4,`+"\n  "+`"timeout": 20`, 1)
	mergedJSON, clean := diffutil.Merge3([]byte(baseJSON), []byte(oursJSON), []byte(theirsJSON), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("cfg.json", []byte(baseJSON), []byte(oursJSON), []byte(theirsJSON), mergedJSON); ok {
		t.Fatalf("expected duplicate JSON key to fail validation")
	} else if !strings.Contains(reason, "timeout") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	// YAML duplicate key vs valid multi-document YAML with anchors.
	baseYAML := `a: 1
b: 2
c: 3
d: 4
`
	oursYAML := "timeout: 10\n" + baseYAML
	theirsYAML := baseYAML + "timeout: 20\n"
	mergedYAML, clean := diffutil.Merge3([]byte(baseYAML), []byte(oursYAML), []byte(theirsYAML), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("cfg.yaml", []byte(baseYAML), []byte(oursYAML), []byte(theirsYAML), mergedYAML); ok {
		t.Fatalf("expected duplicate YAML key to fail validation")
	} else if !strings.Contains(reason, "timeout") {
		t.Fatalf("unexpected reason: %q", reason)
	}

	baseMultiYAML := `defaults: &def
  retries: 3
---
kind: ConfigMap
data:
  a: "1"
  b: "2"
  c: "3"
  d: "4"
`
	oursMultiYAML := strings.Replace(baseMultiYAML, `a: "1"`, `x: "1"`+"\n  "+`a: "1"`, 1)
	theirsMultiYAML := baseMultiYAML + "  y: \"2\"\n"
	mergedMultiYAML, clean := diffutil.Merge3([]byte(baseMultiYAML), []byte(oursMultiYAML), []byte(theirsMultiYAML), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("k8s.yaml", []byte(baseMultiYAML), []byte(oursMultiYAML), []byte(theirsMultiYAML), mergedMultiYAML); !ok {
		t.Fatalf("valid multi-doc YAML with anchors must NOT false-positive, got %q", reason)
	}

	// TOML duplicate key on distant lines.
	baseTOML := `[dependencies]
a = "1.0"
b = "1.0"
c = "1.0"
d = "1.0"
`
	oursTOML := strings.Replace(baseTOML, `a = "1.0"`, `serde = "1.0"`+"\n"+`a = "1.0"`, 1)
	theirsTOML := baseTOML + `serde = "2.0"` + "\n"
	mergedTOML, clean := diffutil.Merge3([]byte(baseTOML), []byte(oursTOML), []byte(theirsTOML), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if _, ok := ValidateMerged("Cargo.toml", []byte(baseTOML), []byte(oursTOML), []byte(theirsTOML), mergedTOML); ok {
		t.Fatalf("expected duplicate TOML key to fail validation")
	}

	// go.mod duplicate require on distant lines.
	baseGoMod := `module example.com/app

go 1.24

require (
	example.com/a v1.0.0
	example.com/b v1.0.0
	example.com/c v1.0.0
	example.com/d v1.0.0
)
`
	oursGoMod := strings.Replace(baseGoMod, "example.com/a v1.0.0", "example.com/x v1.0.0\n\texample.com/a v1.0.0", 1)
	theirsGoMod := strings.Replace(baseGoMod, "example.com/d v1.0.0", "example.com/d v1.0.0\n\texample.com/x v2.0.0", 1)
	mergedGoMod, clean := diffutil.Merge3([]byte(baseGoMod), []byte(oursGoMod), []byte(theirsGoMod), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge")
	}
	if reason, ok := ValidateMerged("go.mod", []byte(baseGoMod), []byte(oursGoMod), []byte(theirsGoMod), mergedGoMod); ok {
		t.Fatalf("expected duplicate go.mod require to fail validation")
	} else if !strings.Contains(reason, "example.com/x") {
		t.Fatalf("unexpected reason: %q", reason)
	}
}

func TestValidateMergedConservativeParserSubsetNoFalsePositives(t *testing.T) {
	// (a) Python valid interleaved import after sys.path.insert on one side + distant edit on the other.
	basePy := `import sys


def one() -> int:
    return 1


def two() -> int:
    return 2


def three() -> int:
    return 3
`
	oursPy := `import sys

sys.path.insert(0, "/opt/custom")
import custom_mod


def one() -> int:
    return 1


def two() -> int:
    return 2


def three() -> int:
    return 3
`
	theirsPy := basePy + `

def four() -> int:
    return 4
`
	mergedPy, clean := diffutil.Merge3([]byte(basePy), []byte(oursPy), []byte(theirsPy), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for Python interleaved import test")
	}
	if reason, ok := ValidateMerged("bootstrap.py", []byte(basePy), []byte(oursPy), []byte(theirsPy), mergedPy); !ok {
		t.Fatalf("valid Python interleaved import on one side must NOT false-positive, got %q", reason)
	}

	// (b) HCL valid second provider "aws" { alias = "west" } block on one side + distant edit on other -> ok == true.
	baseHCL := `provider "aws" {
  region = "us-east-1"
}

resource "aws_s3_bucket" "a" {
  bucket = "acme-a"
}

resource "aws_s3_bucket" "b" {
  bucket = "acme-b"
}

resource "aws_s3_bucket" "c" {
  bucket = "acme-c"
}
`
	oursHCL := `provider "aws" {
  region = "us-east-1"
}

provider "aws" {
  alias  = "west"
  region = "us-west-2"
}

resource "aws_s3_bucket" "a" {
  bucket = "acme-a"
}

resource "aws_s3_bucket" "b" {
  bucket = "acme-b"
}

resource "aws_s3_bucket" "c" {
  bucket = "acme-c"
}
`
	theirsHCL := baseHCL + `
resource "aws_s3_bucket" "d" {
  bucket = "acme-d"
}
`
	mergedHCL, clean := diffutil.Merge3([]byte(baseHCL), []byte(oursHCL), []byte(theirsHCL), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for HCL multi-provider test")
	}
	if reason, ok := ValidateMerged("infra/main.tf", []byte(baseHCL), []byte(oursHCL), []byte(theirsHCL), mergedHCL); !ok {
		t.Fatalf("valid HCL aliased provider block on one side must NOT false-positive, got %q", reason)
	}

	// Concurrent duplicate HCL resource on distant lines (both sides valid on their own) MUST still fail.
	oursDupHCL := strings.Replace(baseHCL, `resource "aws_s3_bucket" "a"`, `resource "aws_s3_bucket" "archive" {
  bucket = "acme-archive-us"
}

resource "aws_s3_bucket" "a"`, 1)
	theirsDupHCL := baseHCL + `
resource "aws_s3_bucket" "archive" {
  bucket = "acme-archive-eu"
}
`
	mergedDupHCL, clean := diffutil.Merge3([]byte(baseHCL), []byte(oursDupHCL), []byte(theirsDupHCL), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for distant duplicate HCL resource test")
	}
	if _, ok := ValidateMerged("infra/storage.tf", []byte(baseHCL), []byte(oursDupHCL), []byte(theirsDupHCL), mergedDupHCL); ok {
		t.Fatalf("expected concurrent duplicate HCL resource to fail validation")
	}

	// HCL syntax / unbalanced brace error MUST still fail hard gate.
	oursBrokenHCL := strings.Replace(baseHCL, `region = "us-east-1"`, `region = "us-east-1"
  default_tags {`, 1)
	mergedBrokenHCL, clean := diffutil.Merge3([]byte(baseHCL), []byte(oursBrokenHCL), []byte(theirsHCL), "o", "t")
	if !clean {
		t.Fatalf("expected clean line merge for broken HCL brace test")
	}
	if _, ok := ValidateMerged("infra/broken.tf", []byte(baseHCL), []byte(oursBrokenHCL), []byte(theirsHCL), mergedBrokenHCL); ok {
		t.Fatalf("expected unbalanced HCL braces to fail validation")
	}
}
