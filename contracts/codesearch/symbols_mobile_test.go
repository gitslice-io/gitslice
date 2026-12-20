package codesearch

import "testing"

func TestExtractKotlinSymbolsAndImports(t *testing.T) {
	src := []byte(`package com.okou.assistant

import com.okou.core.SessionId
import com.okou.core.RetryPolicy as Policy
import com.okou.ui.*

typealias FailureMap = Map<String, FailureKind>

const val MAX_RETRIES = 3

sealed interface AssistantFailure {
    val id: String

    data class Run(override val id: String, val kind: FailureKind) : AssistantFailure

    data class Output(override val id: String) : AssistantFailure

    companion object {
        @JvmStatic
        fun unknown(id: String): AssistantFailure = Output(id)
    }
}

enum class FailureKind {
    Unknown,
    Timeout,
}

enum class RecoveryFramework {
    Codex,
    Claude,
    Antigravity,
}

object FailureFormatter {
    fun format(fw: RecoveryFramework): String = fw.name
}

@Composable
fun FailureBanner(framework: RecoveryFramework) {}

fun RecoveryFramework.displayLabel(): String = name
`)

	if !SupportsSymbols("android/AssistantFailure.kt") {
		t.Fatal("SupportsSymbols(.kt) = false, want true")
	}
	if !SupportsSymbols("build.gradle.kts") {
		t.Fatal("SupportsSymbols(.kts) = false, want true")
	}

	analysis := AnalyzeFileWithLimits("android/AssistantFailure.kt", src, DefaultAnalysisLimits())

	type wantSym struct {
		kind     string
		receiver string
	}
	want := map[string]wantSym{
		"FailureMap":        {kind: KindType},
		"MAX_RETRIES":       {kind: KindConst},
		"AssistantFailure":  {kind: KindInterface},
		"Run":               {kind: KindClass, receiver: "AssistantFailure"},
		"Output":            {kind: KindClass, receiver: "AssistantFailure"},
		"unknown":           {kind: KindMethod, receiver: "AssistantFailure"},
		"FailureKind":       {kind: KindType},
		"RecoveryFramework": {kind: KindType},
		"FailureFormatter":  {kind: KindClass},
		"format":            {kind: KindMethod, receiver: "FailureFormatter"},
		"FailureBanner":     {kind: KindFunction},
		"displayLabel":      {kind: KindMethod, receiver: "RecoveryFramework"},
	}

	got := map[string]Symbol{}
	for _, s := range analysis.Symbols {
		got[s.Name] = s
	}
	for name, exp := range want {
		s, ok := got[name]
		if !ok {
			t.Fatalf("missing Kotlin symbol %q; got %+v", name, analysis.Symbols)
		}
		if s.Kind != exp.kind || s.Receiver != exp.receiver {
			t.Fatalf("Kotlin symbol %q = {kind:%q recv:%q}, want {kind:%q recv:%q}", name, s.Kind, s.Receiver, exp.kind, exp.receiver)
		}
	}

	impNames := map[string]bool{}
	for _, imp := range analysis.Imports {
		impNames[imp.Name] = true
	}
	for _, wantImp := range []string{"SessionId", "RetryPolicy", "Policy", "ui"} {
		if !impNames[wantImp] {
			t.Fatalf("missing Kotlin import %q; got %+v", wantImp, analysis.Imports)
		}
	}

	foundRef := false
	for _, ref := range analysis.References {
		if ref.Name == "RecoveryFramework" && ref.Kind == RefKindReference {
			foundRef = true
			break
		}
	}
	if !foundRef {
		t.Fatalf("expected reference to RecoveryFramework in %+v", analysis.References)
	}
}

func TestExtractSwiftSymbolsAndImports(t *testing.T) {
	src := []byte(`import Foundation
@testable import OkouCore

public typealias SessionToken = String

public protocol SessionRunner {
    func start() async throws
}

public enum RecoveryFramework: String {
    case codex
    case claude
}

@MainActor
public final class SessionController: SessionRunner {
    static let defaultTimeout = 30

    public func start() async throws {}
}

public extension RecoveryFramework {
    func label() -> String { rawValue }
}
`)

	if !SupportsSymbols("ios/SessionController.swift") {
		t.Fatal("SupportsSymbols(.swift) = false, want true")
	}

	analysis := AnalyzeFileWithLimits("ios/SessionController.swift", src, DefaultAnalysisLimits())

	got := map[string]Symbol{}
	for _, s := range analysis.Symbols {
		got[s.Name] = s
	}
	for name, wantKind := range map[string]string{
		"SessionToken":      KindType,
		"SessionRunner":     KindInterface,
		"RecoveryFramework": KindType,
		"SessionController": KindClass,
		"defaultTimeout":    KindConst,
		"start":             KindMethod,
		"label":             KindMethod,
	} {
		s, ok := got[name]
		if !ok {
			t.Fatalf("missing Swift symbol %q; got %+v", name, analysis.Symbols)
		}
		if s.Kind != wantKind {
			t.Fatalf("Swift symbol %q kind = %q, want %q", name, s.Kind, wantKind)
		}
	}
	if got["label"].Receiver != "RecoveryFramework" {
		t.Fatalf("Swift extension method label receiver = %q, want RecoveryFramework", got["label"].Receiver)
	}
	if len(analysis.Imports) < 2 {
		t.Fatalf("expected >= 2 Swift imports, got %+v", analysis.Imports)
	}
}
