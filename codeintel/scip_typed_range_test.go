package codeintel

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func encodeSingleLineRange(line, startChar, endChar int32) []byte {
	var b []byte
	if line != 0 {
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(line))
	}
	if startChar != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(startChar))
	}
	if endChar != 0 {
		b = protowire.AppendTag(b, 3, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(endChar))
	}
	return b
}

func encodeMultiLineRange(startLine, startChar, endLine, endChar int32) []byte {
	var b []byte
	if startLine != 0 {
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(startLine))
	}
	if startChar != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(startChar))
	}
	if endLine != 0 {
		b = protowire.AppendTag(b, 3, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(endLine))
	}
	if endChar != 0 {
		b = protowire.AppendTag(b, 4, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(endChar))
	}
	return b
}

func TestParseSCIPTypedRanges(t *testing.T) {
	// Occurrence 1: SingleLineRange on line 0 (line field omitted in proto3).
	var occSingleZero []byte
	occSingleZero = protowire.AppendTag(occSingleZero, 2, protowire.BytesType)
	occSingleZero = protowire.AppendString(occSingleZero, "scip-java maven . . ai/okou/android/chat/")
	occSingleZero = protowire.AppendTag(occSingleZero, 8, protowire.BytesType)
	occSingleZero = protowire.AppendBytes(occSingleZero, encodeSingleLineRange(0, 8, 28))

	// Occurrence 2: SingleLineRange definition of RecoveryFramework on 0-based line 35 (1-based line 36).
	var occDef []byte
	occDef = protowire.AppendTag(occDef, 2, protowire.BytesType)
	occDef = protowire.AppendString(occDef, "scip-java maven . . ai/okou/android/chat/RecoveryFramework#")
	occDef = protowire.AppendTag(occDef, 3, protowire.VarintType)
	occDef = protowire.AppendVarint(occDef, uint64(RoleDefinition))
	occDef = protowire.AppendTag(occDef, 8, protowire.BytesType)
	occDef = protowire.AppendBytes(occDef, encodeSingleLineRange(35, 11, 28))

	// Occurrence 2b: Synthetic enum values() method emitted on the exact same
	// span by scip-java; FindOccurrenceAt must still prefer the primary enum type.
	var occSynth []byte
	occSynth = protowire.AppendTag(occSynth, 2, protowire.BytesType)
	occSynth = protowire.AppendString(occSynth, "scip-java maven . . ai/okou/android/chat/RecoveryFramework#values().")
	occSynth = protowire.AppendTag(occSynth, 3, protowire.VarintType)
	occSynth = protowire.AppendVarint(occSynth, uint64(RoleDefinition))
	occSynth = protowire.AppendTag(occSynth, 8, protowire.BytesType)
	occSynth = protowire.AppendBytes(occSynth, encodeSingleLineRange(35, 11, 28))

	// Occurrence 3: MultiLineRange reference with deprecated range also set (typed_range must take precedence).
	var occMulti []byte
	occMulti = protowire.AppendTag(occMulti, 1, protowire.VarintType)
	occMulti = protowire.AppendVarint(occMulti, 1)
	occMulti = protowire.AppendTag(occMulti, 1, protowire.VarintType)
	occMulti = protowire.AppendVarint(occMulti, 2)
	occMulti = protowire.AppendTag(occMulti, 1, protowire.VarintType)
	occMulti = protowire.AppendVarint(occMulti, 5)
	occMulti = protowire.AppendTag(occMulti, 2, protowire.BytesType)
	occMulti = protowire.AppendString(occMulti, "scip-java maven . . ai/okou/android/chat/RecoveryFramework#")
	occMulti = protowire.AppendTag(occMulti, 9, protowire.BytesType)
	occMulti = protowire.AppendBytes(occMulti, encodeMultiLineRange(50, 19, 51, 4))

	// Build Document with typed-range occurrences + SymbolInformation.
	var symDoc []byte
	symDoc = protowire.AppendTag(symDoc, 4, protowire.BytesType)
	symDoc = protowire.AppendString(symDoc, "kotlin")
	symDoc = protowire.AppendTag(symDoc, 5, protowire.BytesType)
	symDoc = protowire.AppendString(symDoc, "public final enum class RecoveryFramework : Enum<RecoveryFramework>")

	var symInfo []byte
	symInfo = protowire.AppendTag(symInfo, 1, protowire.BytesType)
	symInfo = protowire.AppendString(symInfo, "scip-java maven . . ai/okou/android/chat/RecoveryFramework#")
	symInfo = protowire.AppendTag(symInfo, 5, protowire.VarintType)
	symInfo = protowire.AppendVarint(symInfo, 7) // Enum
	symInfo = protowire.AppendTag(symInfo, 6, protowire.BytesType)
	symInfo = protowire.AppendString(symInfo, "RecoveryFramework")
	symInfo = protowire.AppendTag(symInfo, 7, protowire.BytesType)
	symInfo = protowire.AppendBytes(symInfo, symDoc)

	var docBytes []byte
	docBytes = protowire.AppendTag(docBytes, 1, protowire.BytesType)
	docBytes = protowire.AppendString(docBytes, "app/src/main/kotlin/ai/okou/android/chat/AssistantFailure.kt")
	docBytes = protowire.AppendTag(docBytes, 2, protowire.BytesType)
	docBytes = protowire.AppendBytes(docBytes, occSingleZero)
	docBytes = protowire.AppendTag(docBytes, 2, protowire.BytesType)
	docBytes = protowire.AppendBytes(docBytes, occDef)
	docBytes = protowire.AppendTag(docBytes, 2, protowire.BytesType)
	docBytes = protowire.AppendBytes(docBytes, occSynth)
	docBytes = protowire.AppendTag(docBytes, 2, protowire.BytesType)
	docBytes = protowire.AppendBytes(docBytes, occMulti)
	docBytes = protowire.AppendTag(docBytes, 3, protowire.BytesType)
	docBytes = protowire.AppendBytes(docBytes, symInfo)
	docBytes = protowire.AppendTag(docBytes, 4, protowire.BytesType)
	docBytes = protowire.AppendString(docBytes, "kotlin")

	var toolInfo []byte
	toolInfo = protowire.AppendTag(toolInfo, 1, protowire.BytesType)
	toolInfo = protowire.AppendString(toolInfo, "scip-java")
	toolInfo = protowire.AppendTag(toolInfo, 2, protowire.BytesType)
	toolInfo = protowire.AppendString(toolInfo, "0.14.3")
	var metaBytes []byte
	metaBytes = protowire.AppendTag(metaBytes, 2, protowire.BytesType)
	metaBytes = protowire.AppendBytes(metaBytes, toolInfo)

	var raw []byte
	raw = protowire.AppendTag(raw, 1, protowire.BytesType)
	raw = protowire.AppendBytes(raw, metaBytes)
	raw = protowire.AppendTag(raw, 2, protowire.BytesType)
	raw = protowire.AppendBytes(raw, docBytes)

	idx, err := ParseSCIP(raw)
	if err != nil {
		t.Fatalf("ParseSCIP: %v", err)
	}
	if len(idx.Documents) != 1 {
		t.Fatalf("got %d docs, want 1", len(idx.Documents))
	}
	occs := idx.Documents[0].Occurrences
	if len(occs) != 4 {
		t.Fatalf("got %d occurrences, want 4: %+v", len(occs), occs)
	}
	if occs[0].StartLine != 1 || occs[0].StartCol != 9 || occs[0].EndLine != 1 || occs[0].EndCol != 29 {
		t.Fatalf("occ[0] = %+v, want 1:9-1:29", occs[0])
	}
	if occs[1].StartLine != 36 || occs[1].StartCol != 12 || occs[1].EndLine != 36 || occs[1].EndCol != 29 {
		t.Fatalf("occ[1] = %+v, want 36:12-36:29", occs[1])
	}
	if occs[3].StartLine != 51 || occs[3].StartCol != 20 || occs[3].EndLine != 52 || occs[3].EndCol != 5 {
		t.Fatalf("occ[3] = %+v, want 51:20-52:5 (typed_range precedence)", occs[3])
	}

	// End-to-end compile & resolve via ShardStore.
	ctx := context.Background()
	objects := newMemObjectStore()
	shards := NewShardStore(objects)
	rootKey := RootObjectKey("sl_okou", "ci_kt")
	res, err := shards.CompileAndStoreSCIP(ctx, rootKey, raw, CompileOptions{
		PathPrefix: "android",
	})
	if err != nil {
		t.Fatalf("CompileAndStoreSCIP: %v", err)
	}
	if res.DocumentCount != 1 || res.OccurrenceCount != 4 || res.IndexerName != "scip-java" {
		t.Fatalf("CompileResult = %+v", res)
	}

	filePath := "/android/app/src/main/kotlin/ai/okou/android/chat/AssistantFailure.kt"
	fs, err := shards.GetFileShard(ctx, rootKey, filePath)
	if err != nil || fs == nil {
		t.Fatalf("GetFileShard = (%+v, %v)", fs, err)
	}
	hit, ok := FindOccurrenceAt(fs, 36, 12)
	if !ok {
		t.Fatalf("expected occurrence at 36:12 in %+v", fs.Occurrences)
	}
	if hit.Symbol != "scip-java maven . . ai/okou/android/chat/RecoveryFramework#" {
		t.Fatalf("hit.Symbol = %q", hit.Symbol)
	}
	symRec, err := shards.GetSymbol(ctx, rootKey, hit.Symbol)
	if err != nil || symRec == nil {
		t.Fatalf("GetSymbol = (%+v, %v)", symRec, err)
	}
	if symRec.DisplayName != "RecoveryFramework" {
		t.Fatalf("DisplayName = %q, want RecoveryFramework", symRec.DisplayName)
	}
	if !strings.Contains(symRec.HoverMarkdown, "public final enum class RecoveryFramework") {
		t.Fatalf("HoverMarkdown = %q, want enum signature", symRec.HoverMarkdown)
	}
	if len(symRec.Definitions) != 1 || symRec.Definitions[0].StartLine != 36 {
		t.Fatalf("Definitions = %+v, want 1 at line 36", symRec.Definitions)
	}
	if len(symRec.References) != 1 || symRec.References[0].StartLine != 51 {
		t.Fatalf("References = %+v, want 1 at line 51", symRec.References)
	}
}
