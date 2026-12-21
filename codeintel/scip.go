package codeintel

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	// MaxCompressedUploadBytes caps raw request payloads for SCIP uploads.
	MaxCompressedUploadBytes = 128 << 20 // 128 MiB
	// MaxDecompressedSCIPBytes caps decompressed SCIP payloads to prevent gzip bombs.
	MaxDecompressedSCIPBytes = 512 << 20 // 512 MiB
	// MaxSCIPMessageBytes caps any single streamed top-level protobuf message
	// (Metadata, Document, or ExternalSymbol) to keep per-document allocation bounded.
	MaxSCIPMessageBytes = 64 << 20 // 64 MiB
	// MaxDocumentsPerIndex caps documents processed from a single SCIP index.
	MaxDocumentsPerIndex = 200_000
	// MaxOccurrencesPerIndex caps total occurrences processed across an index.
	MaxOccurrencesPerIndex = 10_000_000
	// MaxOccurrencesPerDocument caps occurrences per file.
	MaxOccurrencesPerDocument = 100_000

	maxRetainedStreamBufBytes = 4 << 20 // 4 MiB
)

// SCIP SymbolRole bitflags (from Sourcegraph scip.proto).
const (
	RoleDefinition        int32 = 0x1
	RoleImport            int32 = 0x2
	RoleWriteAccess       int32 = 0x4
	RoleReadAccess        int32 = 0x8
	RoleGenerated         int32 = 0x10
	RoleTest              int32 = 0x20
	RoleForwardDefinition int32 = 0x40
)

var (
	ErrPayloadTooLarge = errors.New("codeintel: SCIP payload exceeds size limit")
	ErrInvalidSCIP     = errors.New("codeintel: invalid SCIP payload")

	errStreamLimitExceeded = errors.New("stream limit exceeded")
)

// SCIPIndex is the decoded in-memory representation of a Sourcegraph SCIP index.
type SCIPIndex struct {
	Metadata        SCIPMetadata
	Documents       []SCIPDocument
	ExternalSymbols []SCIPSymbolInfo
}

// SCIPMetadata holds tool info and encoding metadata from scip.Metadata.
type SCIPMetadata struct {
	Version              int32
	ToolName             string
	ToolVersion          string
	ProjectRoot          string
	TextDocumentEncoding int32
}

// SCIPDocument represents one source file in a SCIP index.
type SCIPDocument struct {
	RelativePath string
	Language     string
	Occurrences  []SCIPOccurrence
	Symbols      []SCIPSymbolInfo
}

// SCIPOccurrence represents a single symbol occurrence in a SCIP document,
// converted to 1-based coordinates (start_line/start_col/end_line inclusive,
// end_col exclusive).
type SCIPOccurrence struct {
	StartLine             int32
	StartCol              int32
	EndLine               int32
	EndCol                int32
	Symbol                string
	SymbolRoles           int32
	OverrideDocumentation []string
	SyntaxKind            int32
}

// SCIPSymbolInfo represents scip.SymbolInformation.
type SCIPSymbolInfo struct {
	Symbol          string
	Documentation   []string
	Relationships   []SCIPRelationship
	Kind            int32
	DisplayName     string
	SignatureText   string
	SignatureLang   string
	EnclosingSymbol string
}

// SCIPRelationship represents scip.Relationship.
type SCIPRelationship struct {
	Symbol           string
	IsReference      bool
	IsImplementation bool
	IsTypeDefinition bool
	IsDefinition     bool
}

// SCIPVisitor receives streamed top-level SCIP entries one message at a time
// without materializing the full decompressed protobuf or all documents in RAM.
type SCIPVisitor struct {
	OnMetadata       func(SCIPMetadata) error
	OnDocument       func(SCIPDocument) error
	OnExternalSymbol func(SCIPSymbolInfo) error
}

// DecompressSCIP auto-detects gzip payloads (magic bytes 0x1f 0x8b) and returns
// bounded raw SCIP protobuf bytes.
func DecompressSCIP(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty payload", ErrInvalidSCIP)
	}
	if len(data) > MaxCompressedUploadBytes && isGzip(data) {
		return nil, fmt.Errorf("%w: compressed payload %d bytes exceeds %d limit", ErrPayloadTooLarge, len(data), MaxCompressedUploadBytes)
	}
	if !isGzip(data) {
		if len(data) > MaxDecompressedSCIPBytes {
			return nil, fmt.Errorf("%w: raw payload %d bytes exceeds %d limit", ErrPayloadTooLarge, len(data), MaxDecompressedSCIPBytes)
		}
		return data, nil
	}
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: gzip header: %v", ErrInvalidSCIP, err)
	}
	defer gr.Close()

	limited := io.LimitReader(gr, MaxDecompressedSCIPBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("%w: gzip decode: %v", ErrInvalidSCIP, err)
	}
	if len(raw) > MaxDecompressedSCIPBytes {
		return nil, fmt.Errorf("%w: decompressed payload exceeds %d bytes", ErrPayloadTooLarge, MaxDecompressedSCIPBytes)
	}
	return raw, nil
}

func isGzip(data []byte) bool {
	return len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b
}

type streamLimitReader struct {
	r        io.Reader
	limit    int64
	read     int64
	exceeded bool
}

func (l *streamLimitReader) Read(p []byte) (int, error) {
	if l.exceeded {
		return 0, errStreamLimitExceeded
	}
	rem := l.limit - l.read
	if rem <= 0 {
		var probe [1]byte
		n, err := l.r.Read(probe[:])
		if n > 0 {
			l.exceeded = true
			return 0, errStreamLimitExceeded
		}
		return 0, err
	}
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := l.r.Read(p)
	l.read += int64(n)
	return n, err
}

var errStopPeek = errors.New("stop scip metadata peek")

// StreamSCIP streams a raw or gzip-compressed SCIP protobuf payload in pure Go
// using protowire, invoking visitor callbacks per top-level field without
// decompressing the entire payload into memory.
func StreamSCIP(data []byte, visitor SCIPVisitor) error {
	return streamSCIPWithLimit(data, MaxDecompressedSCIPBytes, visitor)
}

// PeekSCIPMetadata reads the SCIP metadata header from raw or gzip-compressed
// SCIP bytes and stops as soon as metadata is seen, avoiding decoding documents
// in standard protobuf field order.
func PeekSCIPMetadata(data []byte) (SCIPMetadata, error) {
	var meta SCIPMetadata
	err := StreamSCIP(data, SCIPVisitor{
		OnMetadata: func(m SCIPMetadata) error {
			meta = m
			return errStopPeek
		},
	})
	if err != nil && !errors.Is(err, errStopPeek) {
		return SCIPMetadata{}, err
	}
	return meta, nil
}

func streamSCIPWithLimit(data []byte, maxDecompressed int64, visitor SCIPVisitor) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: empty payload", ErrInvalidSCIP)
	}
	var (
		src io.Reader
		gr  *gzip.Reader
	)
	if isGzip(data) {
		if len(data) > MaxCompressedUploadBytes {
			return fmt.Errorf("%w: compressed payload %d bytes exceeds %d limit", ErrPayloadTooLarge, len(data), MaxCompressedUploadBytes)
		}
		var err error
		gr, err = gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("%w: gzip header: %v", ErrInvalidSCIP, err)
		}
		defer gr.Close()
		src = gr
	} else {
		if int64(len(data)) > maxDecompressed {
			return fmt.Errorf("%w: raw payload %d bytes exceeds %d limit", ErrPayloadTooLarge, len(data), maxDecompressed)
		}
		src = bytes.NewReader(data)
	}

	lr := &streamLimitReader{r: src, limit: maxDecompressed}
	br := bufio.NewReaderSize(lr, 64<<10)
	wrapReadErr := func(context string, err error) error {
		if lr.exceeded || errors.Is(err, errStreamLimitExceeded) {
			return fmt.Errorf("%w: decompressed payload exceeds %d bytes", ErrPayloadTooLarge, maxDecompressed)
		}
		return fmt.Errorf("%w: %s: %v", ErrInvalidSCIP, context, err)
	}

	var msgBuf []byte
	readLengthDelimited := func(fieldName string) ([]byte, error) {
		ln, err := binary.ReadUvarint(br)
		if err != nil {
			return nil, wrapReadErr(fieldName+" length", err)
		}
		if ln > MaxSCIPMessageBytes {
			return nil, fmt.Errorf("%w: %s size %d exceeds %d limit", ErrPayloadTooLarge, fieldName, ln, MaxSCIPMessageBytes)
		}
		size := int(ln)
		if cap(msgBuf) < size {
			msgBuf = make([]byte, size)
		} else {
			msgBuf = msgBuf[:size]
		}
		if _, err := io.ReadFull(br, msgBuf); err != nil {
			return nil, wrapReadErr(fieldName+" bytes", err)
		}
		return msgBuf, nil
	}
	maybeTrimBuf := func() {
		if cap(msgBuf) > maxRetainedStreamBufBytes {
			msgBuf = nil
		}
	}

	for {
		tag, err := binary.ReadUvarint(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				if lr.exceeded {
					return fmt.Errorf("%w: decompressed payload exceeds %d bytes", ErrPayloadTooLarge, maxDecompressed)
				}
				return nil
			}
			return wrapReadErr("index tag", err)
		}
		num := protowire.Number(tag >> 3)
		typ := protowire.Type(tag & 7)
		if num <= 0 {
			return fmt.Errorf("%w: invalid index field number %d", ErrInvalidSCIP, num)
		}

		switch num {
		case 1: // metadata
			if typ != protowire.BytesType {
				return fmt.Errorf("%w: metadata wire type %d", ErrInvalidSCIP, typ)
			}
			v, err := readLengthDelimited("metadata")
			if err != nil {
				return err
			}
			meta, err := decodeSCIPMetadata(v)
			maybeTrimBuf()
			if err != nil {
				return err
			}
			if visitor.OnMetadata != nil {
				if err := visitor.OnMetadata(meta); err != nil {
					return err
				}
			}
		case 2: // repeated Document documents
			if typ != protowire.BytesType {
				return fmt.Errorf("%w: document wire type %d", ErrInvalidSCIP, typ)
			}
			v, err := readLengthDelimited("document")
			if err != nil {
				return err
			}
			doc, err := decodeSCIPDocument(v)
			maybeTrimBuf()
			if err != nil {
				return err
			}
			if visitor.OnDocument != nil {
				if err := visitor.OnDocument(doc); err != nil {
					return err
				}
			}
		case 3: // repeated SymbolInformation external_symbols
			if typ != protowire.BytesType {
				return fmt.Errorf("%w: external_symbols wire type %d", ErrInvalidSCIP, typ)
			}
			v, err := readLengthDelimited("external_symbols")
			if err != nil {
				return err
			}
			sym, err := decodeSCIPSymbolInfo(v)
			maybeTrimBuf()
			if err != nil {
				return err
			}
			if visitor.OnExternalSymbol != nil {
				if err := visitor.OnExternalSymbol(sym); err != nil {
					return err
				}
			}
		default:
			if err := skipStreamField(br, typ); err != nil {
				return wrapReadErr(fmt.Sprintf("skip index field %d", num), err)
			}
		}
	}
}

func skipStreamField(br *bufio.Reader, typ protowire.Type) error {
	switch typ {
	case protowire.VarintType:
		_, err := binary.ReadUvarint(br)
		return err
	case protowire.Fixed32Type:
		_, err := io.CopyN(io.Discard, br, 4)
		return err
	case protowire.Fixed64Type:
		_, err := io.CopyN(io.Discard, br, 8)
		return err
	case protowire.BytesType:
		ln, err := binary.ReadUvarint(br)
		if err != nil {
			return err
		}
		if ln > MaxDecompressedSCIPBytes {
			return errStreamLimitExceeded
		}
		_, err = io.CopyN(io.Discard, br, int64(ln))
		return err
	default:
		return fmt.Errorf("unsupported wire type %d", typ)
	}
}

// ParseSCIP decodes a raw or gzip-compressed SCIP protobuf payload in pure Go
// using protowire with zero external dependencies.
func ParseSCIP(data []byte) (*SCIPIndex, error) {
	idx := &SCIPIndex{}
	totalOccurrences := 0
	err := StreamSCIP(data, SCIPVisitor{
		OnMetadata: func(meta SCIPMetadata) error {
			idx.Metadata = meta
			return nil
		},
		OnDocument: func(doc SCIPDocument) error {
			if len(idx.Documents) >= MaxDocumentsPerIndex {
				return fmt.Errorf("%w: document count exceeds %d", ErrPayloadTooLarge, MaxDocumentsPerIndex)
			}
			totalOccurrences += len(doc.Occurrences)
			if totalOccurrences > MaxOccurrencesPerIndex {
				return fmt.Errorf("%w: occurrence count exceeds %d", ErrPayloadTooLarge, MaxOccurrencesPerIndex)
			}
			idx.Documents = append(idx.Documents, doc)
			return nil
		},
		OnExternalSymbol: func(sym SCIPSymbolInfo) error {
			idx.ExternalSymbols = append(idx.ExternalSymbols, sym)
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	return idx, nil
}

func decodeSCIPMetadata(b []byte) (SCIPMetadata, error) {
	var meta SCIPMetadata
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return meta, fmt.Errorf("%w: metadata tag: %v", ErrInvalidSCIP, protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 1: // version
			if typ != protowire.VarintType {
				return meta, fmt.Errorf("%w: metadata.version wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return meta, fmt.Errorf("%w: metadata.version: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			meta.Version = int32(v)
		case 2: // tool_info
			if typ != protowire.BytesType {
				return meta, fmt.Errorf("%w: metadata.tool_info wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return meta, fmt.Errorf("%w: metadata.tool_info: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			name, ver, err := decodeSCIPToolInfo(v)
			if err != nil {
				return meta, err
			}
			meta.ToolName = name
			meta.ToolVersion = ver
		case 3: // project_root
			if typ != protowire.BytesType {
				return meta, fmt.Errorf("%w: metadata.project_root wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return meta, fmt.Errorf("%w: metadata.project_root: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			meta.ProjectRoot = v
		case 4: // text_document_encoding
			if typ != protowire.VarintType {
				return meta, fmt.Errorf("%w: metadata.encoding wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return meta, fmt.Errorf("%w: metadata.encoding: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			meta.TextDocumentEncoding = int32(v)
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return meta, fmt.Errorf("%w: skip metadata field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
		}
	}
	return meta, nil
}

func decodeSCIPToolInfo(b []byte) (name, version string, err error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return "", "", fmt.Errorf("%w: tool_info tag: %v", ErrInvalidSCIP, protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 1:
			if typ != protowire.BytesType {
				return "", "", fmt.Errorf("%w: tool_info.name wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return "", "", fmt.Errorf("%w: tool_info.name: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			name = v
		case 2:
			if typ != protowire.BytesType {
				return "", "", fmt.Errorf("%w: tool_info.version wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return "", "", fmt.Errorf("%w: tool_info.version: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			version = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return "", "", fmt.Errorf("%w: skip tool_info field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
		}
	}
	return name, version, nil
}

func decodeSCIPDocument(b []byte) (SCIPDocument, error) {
	var doc SCIPDocument
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return doc, fmt.Errorf("%w: document tag: %v", ErrInvalidSCIP, protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 1: // relative_path
			if typ != protowire.BytesType {
				return doc, fmt.Errorf("%w: document.relative_path wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return doc, fmt.Errorf("%w: document.relative_path: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			doc.RelativePath = v
		case 2: // repeated Occurrence occurrences
			if typ != protowire.BytesType {
				return doc, fmt.Errorf("%w: document.occurrences wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return doc, fmt.Errorf("%w: document.occurrences: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			if len(doc.Occurrences) >= MaxOccurrencesPerDocument {
				continue
			}
			occ, ok, err := decodeSCIPOccurrence(v)
			if err != nil {
				return doc, err
			}
			if ok {
				doc.Occurrences = append(doc.Occurrences, occ)
			}
		case 3: // repeated SymbolInformation symbols
			if typ != protowire.BytesType {
				return doc, fmt.Errorf("%w: document.symbols wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return doc, fmt.Errorf("%w: document.symbols: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			sym, err := decodeSCIPSymbolInfo(v)
			if err != nil {
				return doc, err
			}
			doc.Symbols = append(doc.Symbols, sym)
		case 4: // language
			if typ != protowire.BytesType {
				return doc, fmt.Errorf("%w: document.language wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return doc, fmt.Errorf("%w: document.language: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			doc.Language = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return doc, fmt.Errorf("%w: skip document field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
		}
	}
	return doc, nil
}

func decodeSCIPOccurrence(b []byte) (SCIPOccurrence, bool, error) {
	var (
		occ           SCIPOccurrence
		ranges        [4]int32
		rLen          int
		typedRanges   [4]int32
		hasTypedRange bool
	)
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return occ, false, fmt.Errorf("%w: occurrence tag: %v", ErrInvalidSCIP, protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 1: // repeated int32 range (deprecated, packed or unpacked)
			if typ == protowire.BytesType {
				v, m := protowire.ConsumeBytes(b)
				if m < 0 {
					return occ, false, fmt.Errorf("%w: occurrence.range packed: %v", ErrInvalidSCIP, protowire.ParseError(m))
				}
				b = b[m:]
				for len(v) > 0 {
					rv, k := protowire.ConsumeVarint(v)
					if k < 0 {
						return occ, false, fmt.Errorf("%w: occurrence.range packed elem: %v", ErrInvalidSCIP, protowire.ParseError(k))
					}
					v = v[k:]
					if rLen < 4 {
						ranges[rLen] = int32(rv)
					}
					rLen++
				}
			} else if typ == protowire.VarintType {
				rv, m := protowire.ConsumeVarint(b)
				if m < 0 {
					return occ, false, fmt.Errorf("%w: occurrence.range varint: %v", ErrInvalidSCIP, protowire.ParseError(m))
				}
				b = b[m:]
				if rLen < 4 {
					ranges[rLen] = int32(rv)
				}
				rLen++
			} else {
				return occ, false, fmt.Errorf("%w: occurrence.range wire type %d", ErrInvalidSCIP, typ)
			}
		case 2: // symbol
			if typ != protowire.BytesType {
				return occ, false, fmt.Errorf("%w: occurrence.symbol wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return occ, false, fmt.Errorf("%w: occurrence.symbol: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			occ.Symbol = v
		case 3: // symbol_roles
			if typ != protowire.VarintType {
				return occ, false, fmt.Errorf("%w: occurrence.symbol_roles wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return occ, false, fmt.Errorf("%w: occurrence.symbol_roles: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			occ.SymbolRoles = int32(v)
		case 4: // override_documentation
			if typ != protowire.BytesType {
				return occ, false, fmt.Errorf("%w: occurrence.override_documentation wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return occ, false, fmt.Errorf("%w: occurrence.override_documentation: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			occ.OverrideDocumentation = append(occ.OverrideDocumentation, v)
		case 5: // syntax_kind
			if typ != protowire.VarintType {
				return occ, false, fmt.Errorf("%w: occurrence.syntax_kind wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return occ, false, fmt.Errorf("%w: occurrence.syntax_kind: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			occ.SyntaxKind = int32(v)
		case 8: // SingleLineRange single_line_range (oneof typed_range)
			if typ != protowire.BytesType {
				return occ, false, fmt.Errorf("%w: occurrence.single_line_range wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return occ, false, fmt.Errorf("%w: occurrence.single_line_range: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			sl, sc, ec, err := decodeSCIPSingleLineRange(v)
			if err != nil {
				return occ, false, err
			}
			typedRanges = [4]int32{sl, sc, sl, ec}
			hasTypedRange = true
		case 9: // MultiLineRange multi_line_range (oneof typed_range)
			if typ != protowire.BytesType {
				return occ, false, fmt.Errorf("%w: occurrence.multi_line_range wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return occ, false, fmt.Errorf("%w: occurrence.multi_line_range: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			sl, sc, el, ec, err := decodeSCIPMultiLineRange(v)
			if err != nil {
				return occ, false, err
			}
			typedRanges = [4]int32{sl, sc, el, ec}
			hasTypedRange = true
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return occ, false, fmt.Errorf("%w: skip occurrence field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
		}
	}

	// Skip syntax-only occurrences with no symbol or invalid range.
	if strings.TrimSpace(occ.Symbol) == "" {
		return occ, false, nil
	}
	// Per scip.proto, typed_range (single_line_range / multi_line_range) takes
	// precedence over the deprecated repeated int32 range field.
	if hasTypedRange {
		sl, sc, el, ec := typedRanges[0], typedRanges[1], typedRanges[2], typedRanges[3]
		if sl < 0 || sc < 0 || el < sl || ec < 0 || (el == sl && ec < sc) {
			return occ, false, nil
		}
		occ.StartLine = sl + 1
		occ.StartCol = sc + 1
		occ.EndLine = el + 1
		occ.EndCol = ec + 1
		return occ, true, nil
	}
	switch rLen {
	case 3:
		// [startLine, startChar, endChar] (0-based) -> 1-based
		if ranges[0] < 0 || ranges[1] < 0 || ranges[2] < ranges[1] {
			return occ, false, nil
		}
		occ.StartLine = ranges[0] + 1
		occ.StartCol = ranges[1] + 1
		occ.EndLine = ranges[0] + 1
		occ.EndCol = ranges[2] + 1
	case 4:
		// [startLine, startChar, endLine, endChar] (0-based) -> 1-based
		if ranges[0] < 0 || ranges[1] < 0 || ranges[2] < ranges[0] || ranges[3] < 0 || (ranges[2] == ranges[0] && ranges[3] < ranges[1]) {
			return occ, false, nil
		}
		occ.StartLine = ranges[0] + 1
		occ.StartCol = ranges[1] + 1
		occ.EndLine = ranges[2] + 1
		occ.EndCol = ranges[3] + 1
	default:
		return occ, false, nil
	}
	return occ, true, nil
}

func decodeSCIPSingleLineRange(b []byte) (line, startChar, endChar int32, err error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0, 0, 0, fmt.Errorf("%w: single_line_range tag: %v", ErrInvalidSCIP, protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 1, 2, 3:
			if typ != protowire.VarintType {
				return 0, 0, 0, fmt.Errorf("%w: single_line_range field %d wire type %d", ErrInvalidSCIP, num, typ)
			}
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return 0, 0, 0, fmt.Errorf("%w: single_line_range field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
			switch num {
			case 1:
				line = int32(v)
			case 2:
				startChar = int32(v)
			case 3:
				endChar = int32(v)
			}
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return 0, 0, 0, fmt.Errorf("%w: skip single_line_range field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
		}
	}
	return line, startChar, endChar, nil
}

func decodeSCIPMultiLineRange(b []byte) (startLine, startChar, endLine, endChar int32, err error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0, 0, 0, 0, fmt.Errorf("%w: multi_line_range tag: %v", ErrInvalidSCIP, protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 1, 2, 3, 4:
			if typ != protowire.VarintType {
				return 0, 0, 0, 0, fmt.Errorf("%w: multi_line_range field %d wire type %d", ErrInvalidSCIP, num, typ)
			}
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return 0, 0, 0, 0, fmt.Errorf("%w: multi_line_range field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
			switch num {
			case 1:
				startLine = int32(v)
			case 2:
				startChar = int32(v)
			case 3:
				endLine = int32(v)
			case 4:
				endChar = int32(v)
			}
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return 0, 0, 0, 0, fmt.Errorf("%w: skip multi_line_range field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
		}
	}
	return startLine, startChar, endLine, endChar, nil
}

func decodeSCIPSymbolInfo(b []byte) (SCIPSymbolInfo, error) {
	var sym SCIPSymbolInfo
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return sym, fmt.Errorf("%w: symbol_info tag: %v", ErrInvalidSCIP, protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 1: // symbol
			if typ != protowire.BytesType {
				return sym, fmt.Errorf("%w: symbol_info.symbol wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return sym, fmt.Errorf("%w: symbol_info.symbol: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			sym.Symbol = v
		case 3: // repeated string documentation
			if typ != protowire.BytesType {
				return sym, fmt.Errorf("%w: symbol_info.documentation wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return sym, fmt.Errorf("%w: symbol_info.documentation: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			sym.Documentation = append(sym.Documentation, v)
		case 4: // repeated Relationship relationships
			if typ != protowire.BytesType {
				return sym, fmt.Errorf("%w: symbol_info.relationships wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return sym, fmt.Errorf("%w: symbol_info.relationships: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			rel, err := decodeSCIPRelationship(v)
			if err != nil {
				return sym, err
			}
			if rel.Symbol != "" {
				sym.Relationships = append(sym.Relationships, rel)
			}
		case 5: // kind
			if typ != protowire.VarintType {
				return sym, fmt.Errorf("%w: symbol_info.kind wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return sym, fmt.Errorf("%w: symbol_info.kind: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			sym.Kind = int32(v)
		case 6: // display_name
			if typ != protowire.BytesType {
				return sym, fmt.Errorf("%w: symbol_info.display_name wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return sym, fmt.Errorf("%w: symbol_info.display_name: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			sym.DisplayName = v
		case 7: // signature_documentation (Document message: field 4=language, field 5=text)
			if typ != protowire.BytesType {
				return sym, fmt.Errorf("%w: symbol_info.signature_documentation wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return sym, fmt.Errorf("%w: symbol_info.signature_documentation: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			sigLang, sigText, err := decodeSCIPSignatureDoc(v)
			if err != nil {
				return sym, err
			}
			sym.SignatureLang = sigLang
			sym.SignatureText = sigText
		case 8: // enclosing_symbol
			if typ != protowire.BytesType {
				return sym, fmt.Errorf("%w: symbol_info.enclosing_symbol wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return sym, fmt.Errorf("%w: symbol_info.enclosing_symbol: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			sym.EnclosingSymbol = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return sym, fmt.Errorf("%w: skip symbol_info field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
		}
	}
	return sym, nil
}

func decodeSCIPSignatureDoc(b []byte) (lang, text string, err error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return "", "", fmt.Errorf("%w: signature_doc tag: %v", ErrInvalidSCIP, protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 4:
			if typ != protowire.BytesType {
				return "", "", fmt.Errorf("%w: signature_doc.language wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return "", "", fmt.Errorf("%w: signature_doc.language: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			lang = v
		case 5:
			if typ != protowire.BytesType {
				return "", "", fmt.Errorf("%w: signature_doc.text wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return "", "", fmt.Errorf("%w: signature_doc.text: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			text = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return "", "", fmt.Errorf("%w: skip signature_doc field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
		}
	}
	return lang, text, nil
}

func decodeSCIPRelationship(b []byte) (SCIPRelationship, error) {
	var rel SCIPRelationship
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return rel, fmt.Errorf("%w: relationship tag: %v", ErrInvalidSCIP, protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 1:
			if typ != protowire.BytesType {
				return rel, fmt.Errorf("%w: relationship.symbol wire type %d", ErrInvalidSCIP, typ)
			}
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return rel, fmt.Errorf("%w: relationship.symbol: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			rel.Symbol = v
		case 2:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return rel, fmt.Errorf("%w: relationship.is_reference: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			rel.IsReference = v != 0
		case 3:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return rel, fmt.Errorf("%w: relationship.is_implementation: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			rel.IsImplementation = v != 0
		case 4:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return rel, fmt.Errorf("%w: relationship.is_type_definition: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			rel.IsTypeDefinition = v != 0
		case 5:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return rel, fmt.Errorf("%w: relationship.is_definition: %v", ErrInvalidSCIP, protowire.ParseError(m))
			}
			b = b[m:]
			rel.IsDefinition = v != 0
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return rel, fmt.Errorf("%w: skip relationship field %d: %v", ErrInvalidSCIP, num, protowire.ParseError(m))
			}
			b = b[m:]
		}
	}
	return rel, nil
}

// SCIPKindName converts a SCIP SymbolInformation.Kind enum value into a
// lowercase display kind, falling back to symbol descriptor inference.
func SCIPKindName(kind int32, symbol string) string {
	switch kind {
	case 3:
		return "associated_type"
	case 7:
		return "class"
	case 8:
		return "const"
	case 9:
		return "constructor"
	case 11:
		return "enum"
	case 12:
		return "enum_member"
	case 15:
		return "field"
	case 17:
		return "function"
	case 18:
		return "getter"
	case 21:
		return "interface"
	case 25:
		return "macro"
	case 26:
		return "method"
	case 29:
		return "module"
	case 30:
		return "namespace"
	case 34:
		return "operator"
	case 35:
		return "package"
	case 37:
		return "parameter"
	case 41:
		return "property"
	case 42:
		return "protocol"
	case 45:
		return "setter"
	case 47:
		return "subscript"
	case 49:
		return "struct"
	case 53:
		return "trait"
	case 54:
		return "type"
	case 55:
		return "type_alias"
	case 58:
		return "type_parameter"
	case 59:
		return "union"
	case 61:
		return "variable"
	case 68:
		return "protocol_method"
	case 80:
		return "static_method"
	case 81:
		return "static_property"
	case 82:
		return "static_variable"
	case 84:
		return "extension"
	case 86:
		return "concept"
	}
	// Infer from SCIP descriptor suffix when Kind == Unspecified (0).
	s := strings.TrimSpace(symbol)
	if strings.HasPrefix(s, "local ") || strings.HasPrefix(s, "local:") {
		return "variable"
	}
	switch {
	case strings.HasSuffix(s, ")."):
		if strings.Contains(s, "#") {
			return "method"
		}
		return "function"
	case strings.HasSuffix(s, "#"):
		return "type"
	case strings.HasSuffix(s, "."):
		return "field"
	case strings.HasSuffix(s, "/"):
		return "package"
	case strings.HasSuffix(s, ")"):
		return "parameter"
	case strings.HasSuffix(s, "]"):
		return "type_parameter"
	default:
		return "symbol"
	}
}

// SCIPDisplayName extracts a concise human-readable symbol name from a SCIP
// symbol string when SymbolInformation.display_name is unset.
func SCIPDisplayName(displayName, symbol string) string {
	if dn := strings.TrimSpace(displayName); dn != "" {
		return dn
	}
	s := strings.TrimSpace(symbol)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "local:") {
		if idx := strings.LastIndex(s, ":"); idx >= 0 && idx+1 < len(s) {
			return s[idx+1:]
		}
	}
	// Global SCIP symbols are space-separated: "<scheme> <manager> <pkg> <version> <descriptors>".
	parts := strings.Split(s, " ")
	desc := parts[len(parts)-1]
	desc = strings.TrimRight(desc, ".#/():[]!")
	for _, sep := range []string{"#", "/", "."} {
		if idx := strings.LastIndex(desc, sep); idx >= 0 && idx+1 < len(desc) {
			desc = desc[idx+1:]
		}
	}
	desc = strings.Trim(desc, "`")
	if idx := strings.Index(desc, "("); idx > 0 {
		desc = desc[:idx]
	}
	return strings.TrimSpace(desc)
}

// FormatSCIPHoverMarkdown builds clean markdown hover text from a symbol's
// signature documentation and documentation paragraphs.
func FormatSCIPHoverMarkdown(info SCIPSymbolInfo, docLang string) string {
	var parts []string
	if sig := strings.TrimSpace(info.SignatureText); sig != "" {
		lang := strings.TrimSpace(info.SignatureLang)
		if lang == "" {
			lang = strings.TrimSpace(docLang)
		}
		parts = append(parts, "```"+strings.ToLower(lang)+"\n"+sig+"\n```")
	}
	for _, d := range info.Documentation {
		d = strings.TrimSpace(d)
		if d != "" {
			parts = append(parts, d)
		}
	}
	return strings.Join(parts, "\n\n")
}

// EncodeSCIPIndex serializes a SCIPIndex into standard SCIP protobuf wire bytes.
// Used by unit and integration tests to generate authentic SCIP payloads without
// shelling out to external indexers.
func EncodeSCIPIndex(idx *SCIPIndex) []byte {
	var b []byte
	if idx == nil {
		return b
	}
	// Metadata (field 1)
	if idx.Metadata.ToolName != "" || idx.Metadata.ToolVersion != "" || idx.Metadata.ProjectRoot != "" || idx.Metadata.Version != 0 {
		var meta []byte
		if idx.Metadata.Version != 0 {
			meta = protowire.AppendTag(meta, 1, protowire.VarintType)
			meta = protowire.AppendVarint(meta, uint64(idx.Metadata.Version))
		}
		if idx.Metadata.ToolName != "" || idx.Metadata.ToolVersion != "" {
			var tool []byte
			if idx.Metadata.ToolName != "" {
				tool = protowire.AppendTag(tool, 1, protowire.BytesType)
				tool = protowire.AppendString(tool, idx.Metadata.ToolName)
			}
			if idx.Metadata.ToolVersion != "" {
				tool = protowire.AppendTag(tool, 2, protowire.BytesType)
				tool = protowire.AppendString(tool, idx.Metadata.ToolVersion)
			}
			meta = protowire.AppendTag(meta, 2, protowire.BytesType)
			meta = protowire.AppendBytes(meta, tool)
		}
		if idx.Metadata.ProjectRoot != "" {
			meta = protowire.AppendTag(meta, 3, protowire.BytesType)
			meta = protowire.AppendString(meta, idx.Metadata.ProjectRoot)
		}
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendBytes(b, meta)
	}
	for _, doc := range idx.Documents {
		var db []byte
		if doc.RelativePath != "" {
			db = protowire.AppendTag(db, 1, protowire.BytesType)
			db = protowire.AppendString(db, doc.RelativePath)
		}
		if doc.Language != "" {
			db = protowire.AppendTag(db, 4, protowire.BytesType)
			db = protowire.AppendString(db, doc.Language)
		}
		for _, occ := range doc.Occurrences {
			var ob []byte
			var packed []byte
			if occ.StartLine == occ.EndLine {
				packed = protowire.AppendVarint(packed, uint64(occ.StartLine-1))
				packed = protowire.AppendVarint(packed, uint64(occ.StartCol-1))
				packed = protowire.AppendVarint(packed, uint64(occ.EndCol-1))
			} else {
				packed = protowire.AppendVarint(packed, uint64(occ.StartLine-1))
				packed = protowire.AppendVarint(packed, uint64(occ.StartCol-1))
				packed = protowire.AppendVarint(packed, uint64(occ.EndLine-1))
				packed = protowire.AppendVarint(packed, uint64(occ.EndCol-1))
			}
			ob = protowire.AppendTag(ob, 1, protowire.BytesType)
			ob = protowire.AppendBytes(ob, packed)
			if occ.Symbol != "" {
				ob = protowire.AppendTag(ob, 2, protowire.BytesType)
				ob = protowire.AppendString(ob, occ.Symbol)
			}
			if occ.SymbolRoles != 0 {
				ob = protowire.AppendTag(ob, 3, protowire.VarintType)
				ob = protowire.AppendVarint(ob, uint64(occ.SymbolRoles))
			}
			for _, od := range occ.OverrideDocumentation {
				ob = protowire.AppendTag(ob, 4, protowire.BytesType)
				ob = protowire.AppendString(ob, od)
			}
			db = protowire.AppendTag(db, 2, protowire.BytesType)
			db = protowire.AppendBytes(db, ob)
		}
		for _, sym := range doc.Symbols {
			db = protowire.AppendTag(db, 3, protowire.BytesType)
			db = protowire.AppendBytes(db, encodeSCIPSymbolInfo(sym))
		}
		b = protowire.AppendTag(b, 2, protowire.BytesType)
		b = protowire.AppendBytes(b, db)
	}
	for _, sym := range idx.ExternalSymbols {
		b = protowire.AppendTag(b, 3, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeSCIPSymbolInfo(sym))
	}
	return b
}

func encodeSCIPSymbolInfo(sym SCIPSymbolInfo) []byte {
	var sb []byte
	if sym.Symbol != "" {
		sb = protowire.AppendTag(sb, 1, protowire.BytesType)
		sb = protowire.AppendString(sb, sym.Symbol)
	}
	for _, d := range sym.Documentation {
		sb = protowire.AppendTag(sb, 3, protowire.BytesType)
		sb = protowire.AppendString(sb, d)
	}
	for _, rel := range sym.Relationships {
		var rb []byte
		rb = protowire.AppendTag(rb, 1, protowire.BytesType)
		rb = protowire.AppendString(rb, rel.Symbol)
		if rel.IsReference {
			rb = protowire.AppendTag(rb, 2, protowire.VarintType)
			rb = protowire.AppendVarint(rb, 1)
		}
		if rel.IsImplementation {
			rb = protowire.AppendTag(rb, 3, protowire.VarintType)
			rb = protowire.AppendVarint(rb, 1)
		}
		if rel.IsTypeDefinition {
			rb = protowire.AppendTag(rb, 4, protowire.VarintType)
			rb = protowire.AppendVarint(rb, 1)
		}
		if rel.IsDefinition {
			rb = protowire.AppendTag(rb, 5, protowire.VarintType)
			rb = protowire.AppendVarint(rb, 1)
		}
		sb = protowire.AppendTag(sb, 4, protowire.BytesType)
		sb = protowire.AppendBytes(sb, rb)
	}
	if sym.Kind != 0 {
		sb = protowire.AppendTag(sb, 5, protowire.VarintType)
		sb = protowire.AppendVarint(sb, uint64(sym.Kind))
	}
	if sym.DisplayName != "" {
		sb = protowire.AppendTag(sb, 6, protowire.BytesType)
		sb = protowire.AppendString(sb, sym.DisplayName)
	}
	if sym.SignatureText != "" || sym.SignatureLang != "" {
		var sig []byte
		if sym.SignatureLang != "" {
			sig = protowire.AppendTag(sig, 4, protowire.BytesType)
			sig = protowire.AppendString(sig, sym.SignatureLang)
		}
		if sym.SignatureText != "" {
			sig = protowire.AppendTag(sig, 5, protowire.BytesType)
			sig = protowire.AppendString(sig, sym.SignatureText)
		}
		sb = protowire.AppendTag(sb, 7, protowire.BytesType)
		sb = protowire.AppendBytes(sb, sig)
	}
	if sym.EnclosingSymbol != "" {
		sb = protowire.AppendTag(sb, 8, protowire.BytesType)
		sb = protowire.AppendString(sb, sym.EnclosingSymbol)
	}
	return sb
}
