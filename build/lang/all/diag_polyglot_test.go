package all

import (
	"testing"
)

func TestPolyglotParsersAndAudit(t *testing.T) {
	// GCC / Clang / Blood / Swift / Zig
	bloodOut := "pkg/auth/token.blood:42:9: error[E0211]: missing effect std.sys.Clock\n"
	diags, _ := DefaultRegistry().Diagnostics().ParseOutput("//acme/auth:check", "pkg/auth", "blood", bloodOut)
	if len(diags) != 1 || diags[0].Code != "E0211" || diags[0].StartLine != 42 || diags[0].StartCol != 9 {
		t.Fatalf("blood parser unexpected: %+v", diags)
	}

	// MSBuild / C#
	csOut := "src/Invoice.cs(18,5): error CS1002: ; expected [/repo/Billing.csproj]\n"
	csDiags, _ := DefaultRegistry().Diagnostics().ParseOutput("//acme/billing:build", "", "csharp", csOut)
	if len(csDiags) != 1 || csDiags[0].Code != "CS1002" || csDiags[0].StartLine != 18 {
		t.Fatalf("msbuild parser unexpected: %+v", csDiags)
	}

	// JVM / kotlinc
	ktOut := "e: file:///src/Main.kt:11:4 Unresolved reference: foo\n"
	ktDiags, _ := DefaultRegistry().Diagnostics().ParseOutput("//acme/app:compile", "", "kotlinc", ktOut)
	if len(ktDiags) != 1 || ktDiags[0].StartLine != 11 || ktDiags[0].Path != "/src/Main.kt" {
		t.Fatalf("kotlinc parser unexpected: %+v", ktDiags)
	}

	// Universal JUnit XML
	junit := `<testsuites><testsuite name="BillingSuite"><testcase classname="InvoiceTest" name="testTax" time="0.02"/><testcase classname="InvoiceTest" name="testTotal" time="0.04"><failure message="expected 100 got 99"/></testcase></testsuite></testsuites>`
	jDiags, jTests := DefaultRegistry().Diagnostics().ParseOutput("//acme/billing:test", "billing", "junit-xml", junit)
	if len(jTests) != 2 || len(jDiags) != 1 || jDiags[0].TestName != "InvoiceTest.testTotal" {
		t.Fatalf("junit parser unexpected: diags=%+v tests=%+v", jDiags, jTests)
	}

	// Universal SARIF 2.1.0
	sarif := `{"runs":[{"results":[{"ruleId":"C26495","level":"error","message":{"text":"Uninitialized variable"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"src/vec.cpp"},"region":{"startLine":27,"startColumn":3}}}]}]}]}`
	sDiags, _ := DefaultRegistry().Diagnostics().ParseOutput("//acme/core:lint", "", "sarif", sarif)
	if len(sDiags) != 1 || sDiags[0].Code != "C26495" || sDiags[0].Path != "src/vec.cpp" || sDiags[0].StartLine != 27 {
		t.Fatalf("sarif parser unexpected: %+v", sDiags)
	}

	// Blood @skip audit detection
	w := DefaultRegistry().Diagnostics().AuditSpecIntegrity("pkg/auth/token_tests.blood", []byte("test \"ok\" { assert true }\n"), []byte("@skip(\"flaky\")\ntest \"ok\" { assert true }\n"))
	if len(w) != 1 || w[0].Kind != "added_skip" {
		t.Fatalf("expected added_skip warning for Blood @skip, got %+v", w)
	}
}
