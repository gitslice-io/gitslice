package codeintel

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	// maxCASShardBytes caps both compressed reads and Zstd decompressed payloads
	// for any single CAS doc blob, symbol bucket, or overlay to prevent OOM/DoS.
	maxCASShardBytes = 64 << 20 // 64 MiB
	maxManifestBytes = 32 << 20 // 32 MiB

	casDocMagic    = "GSCID003"
	casBucketMagic = "GSCIS003"

	maxCASStringTableEntries = 2_000_000
	maxCASContributions      = 500_000
	maxCASSymbolsPerBucket   = 500_000
	maxCASLocationsPerSlice  = 500_000
	maxCASImplTargetsPerSym  = 4096

	casContribFlagDerivedOcc  uint8 = 1 << 0 // Definitions/References/TotalReferences derived from Occurrences
	casContribFlagHasMeta     uint8 = 1 << 1 // DisplayName/Kind/HoverMarkdown/EnclosingSymbol present
	casContribFlagHasTargets  uint8 = 1 << 2 // ImplTargets present
	casContribFlagHasImpls    uint8 = 1 << 3 // Implementations present
	casContribFlagHasExplicit uint8 = 1 << 4 // Explicit Definitions/References/TotalReferences encoded
)

var (
	zstdEncPool sync.Pool
	zstdDecPool sync.Pool
)

func getZstdEncoder() (*zstd.Encoder, error) {
	if v := zstdEncPool.Get(); v != nil {
		return v.(*zstd.Encoder), nil
	}
	// Concurrency(1) keeps klauspost/zstd strictly synchronous with zero
	// background goroutines (respecting Gitslice's Idle-When-Unused invariant).
	return zstd.NewWriter(
		nil,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(1),
		zstd.WithLowerEncoderMem(true),
		zstd.WithWindowSize(256<<10),
		zstd.WithEncoderCRC(false),
	)
}

func getZstdDecoder() (*zstd.Decoder, error) {
	if v := zstdDecPool.Get(); v != nil {
		return v.(*zstd.Decoder), nil
	}
	return zstd.NewReader(
		nil,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxMemory(maxCASShardBytes),
		zstd.WithDecoderLowmem(true),
	)
}

// compressZstd compresses raw using a pooled synchronous Zstd encoder,
// enforcing maxBytes as an upper bound on the uncompressed input size.
func compressZstd(raw []byte, maxBytes int) ([]byte, error) {
	if len(raw) > maxBytes {
		return nil, fmt.Errorf("%w: payload %d bytes exceeds %d limit", ErrPayloadTooLarge, len(raw), maxBytes)
	}
	enc, err := getZstdEncoder()
	if err != nil {
		return nil, err
	}
	defer zstdEncPool.Put(enc)
	return enc.EncodeAll(raw, make([]byte, 0, len(raw)/3+32)), nil
}

// decompressZstd decompresses compressed using a pooled synchronous Zstd
// decoder, enforcing maxBytes on both compressed and decompressed lengths.
func decompressZstd(compressed []byte, maxBytes int) ([]byte, error) {
	if len(compressed) == 0 {
		return nil, fmt.Errorf("%w: empty zstd payload", ErrInvalidSCIP)
	}
	if len(compressed) > maxBytes {
		return nil, fmt.Errorf("%w: compressed payload %d bytes exceeds %d limit", ErrPayloadTooLarge, len(compressed), maxBytes)
	}
	dec, err := getZstdDecoder()
	if err != nil {
		return nil, err
	}
	defer zstdDecPool.Put(dec)
	raw, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: zstd decode failed: %v", ErrInvalidSCIP, err)
	}
	if len(raw) > maxBytes {
		return nil, fmt.Errorf("%w: decompressed payload %d bytes exceeds %d limit", ErrPayloadTooLarge, len(raw), maxBytes)
	}
	return raw, nil
}

// encodeGzipJSON encodes tiny metadata payloads (manifest.json.gz) as gzipped JSON.
func encodeGzipJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeGzipJSON decodes a bounded gzipped JSON stream into out.
func decodeGzipJSON(r io.Reader, maxBytes int64, out any) error {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gr.Close()

	raw, err := io.ReadAll(io.LimitReader(gr, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxBytes {
		return fmt.Errorf("%w: gzip JSON payload exceeds %d bytes", ErrPayloadTooLarge, maxBytes)
	}
	return json.Unmarshal(raw, out)
}

// ComputeDocExportHash returns a deterministic SHA-256 hex digest of all
// non-local exported definitions in doc (sorted by canonical symbol ID),
// covering display name, kind, hover markdown, enclosing symbol, and
// implementation targets. Line numbers and file-local symbols are intentionally
// excluded so body-only edits preserve an identical export hash.
func ComputeDocExportHash(doc *CASDocBlob) string {
	if doc == nil {
		return ""
	}
	exported := make([]CASFileSymbolContribution, 0, len(doc.Contributions))
	for _, c := range doc.Contributions {
		if len(c.Definitions) == 0 || c.Symbol == "" || strings.HasPrefix(c.Symbol, "local:") {
			continue
		}
		exported = append(exported, c)
	}
	sort.Slice(exported, func(i, j int) bool {
		return exported[i].Symbol < exported[j].Symbol
	})

	h := sha256.New()
	_, _ = h.Write([]byte("GSCIEH01\n"))
	var lenBuf [binary.MaxVarintLen64]byte
	writeLP := func(s string) {
		n := binary.PutUvarint(lenBuf[:], uint64(len(s)))
		_, _ = h.Write(lenBuf[:n])
		_, _ = h.Write([]byte(s))
	}
	for _, c := range exported {
		writeLP(c.Symbol)
		writeLP(SCIPDisplayName(c.DisplayName, c.Symbol))
		kind := c.Kind
		if kind == "" {
			kind = SCIPKindName(0, c.Symbol)
		}
		writeLP(kind)
		writeLP(c.HoverMarkdown)
		writeLP(c.EnclosingSymbol)
		targets := append([]string(nil), c.ImplTargets...)
		sort.Strings(targets)
		n := binary.PutUvarint(lenBuf[:], uint64(len(targets)))
		_, _ = h.Write(lenBuf[:n])
		for _, t := range targets {
			writeLP(t)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

type occDerivedSummary struct {
	defs      []SymbolLocation
	refs      []SymbolLocation
	totalRefs int32
}

func deriveLocationsFromOccurrences(docPath string, occs []FileOccurrence, enclosingBySym map[string]string) map[string]*occDerivedSummary {
	out := make(map[string]*occDerivedSummary, 16)
	for _, o := range occs {
		if o.Symbol == "" {
			continue
		}
		s, ok := out[o.Symbol]
		if !ok {
			s = &occDerivedSummary{}
			out[o.Symbol] = s
		}
		loc := SymbolLocation{
			Path:            docPath,
			StartLine:       o.StartLine,
			StartCol:        o.StartCol,
			EndLine:         o.EndLine,
			EndCol:          o.EndCol,
			EnclosingSymbol: enclosingBySym[o.Symbol],
		}
		if o.IsDefinition() {
			if len(s.defs) < MaxStoredDefsPerSymbol {
				s.defs = append(s.defs, loc)
			}
		} else {
			s.totalRefs++
			if len(s.refs) < MaxStoredReferencesPerSymbol {
				s.refs = append(s.refs, loc)
			}
		}
	}
	for _, s := range out {
		sortSymbolLocations(s.defs)
		sortSymbolLocations(s.refs)
	}
	return out
}

func symbolLocationsEqual(a, b []SymbolLocation) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// EncodeCASDocBlob serializes doc into a deterministic string-interned,
// delta-varint binary frame ("GSCID003") compressed with Zstd.
func EncodeCASDocBlob(doc *CASDocBlob) ([]byte, error) {
	if doc == nil {
		return nil, fmt.Errorf("%w: nil CAS doc blob", ErrInvalidSCIP)
	}

	occs := make([]FileOccurrence, len(doc.Occurrences))
	copy(occs, doc.Occurrences)
	sortFileOccurrences(occs)

	contribs := make([]CASFileSymbolContribution, len(doc.Contributions))
	copy(contribs, doc.Contributions)
	sort.Slice(contribs, func(i, j int) bool {
		return contribs[i].Symbol < contribs[j].Symbol
	})

	exportHash := doc.ExportHash
	if exportHash == "" {
		exportHash = ComputeDocExportHash(&CASDocBlob{
			Path:          doc.Path,
			Language:      doc.Language,
			Occurrences:   occs,
			Contributions: contribs,
		})
	}

	enclosingBySym := make(map[string]string, len(contribs))
	for _, c := range contribs {
		if c.EnclosingSymbol != "" {
			enclosingBySym[c.Symbol] = c.EnclosingSymbol
		}
	}
	derived := deriveLocationsFromOccurrences(doc.Path, occs, enclosingBySym)

	st := newCASStringTable(32 + len(contribs)*2)
	var body binWriter
	body.buf = make([]byte, 0, 64+len(occs)*10+len(contribs)*16)
	body.writeUvarint(uint64(st.intern(doc.Path)))
	body.writeUvarint(uint64(st.intern(doc.Language)))

	// Encode ExportHash as 32 raw bytes when it is a 64-char hex SHA-256 digest.
	if len(exportHash) == 64 {
		var rawHash [32]byte
		if n, err := hex.Decode(rawHash[:], []byte(exportHash)); err == nil && n == 32 {
			body.buf = append(body.buf, 1)
			body.writeRaw(rawHash[:])
		} else {
			body.buf = append(body.buf, 0)
			body.writeUvarint(uint64(st.intern(exportHash)))
		}
	} else {
		body.buf = append(body.buf, 0)
		body.writeUvarint(uint64(st.intern(exportHash)))
	}

	body.writeUvarint(uint64(len(occs)))
	var prevStartLine int64
	for _, o := range occs {
		body.writeSvarint(int64(o.StartLine) - prevStartLine)
		prevStartLine = int64(o.StartLine)
		body.writeSvarint(int64(o.StartCol))
		body.writeSvarint(int64(o.EndLine) - int64(o.StartLine))
		body.writeSvarint(int64(o.EndCol))
		body.writeUvarint(uint64(st.intern(o.Symbol)))
		body.writeSvarint(int64(o.SymbolRoles))
		body.writeUvarint(uint64(st.intern(o.OverrideDoc)))
	}

	body.writeUvarint(uint64(len(contribs)))
	for _, c := range contribs {
		var flags uint8
		if c.DisplayName != "" || c.Kind != "" || c.HoverMarkdown != "" || c.EnclosingSymbol != "" {
			flags |= casContribFlagHasMeta
		}
		targets := dedupeSortedStrings(c.ImplTargets)
		if len(targets) > 0 {
			flags |= casContribFlagHasTargets
		}
		if len(c.Implementations) > 0 {
			flags |= casContribFlagHasImpls
		}

		if d := derived[c.Symbol]; d != nil && d.totalRefs == c.TotalReferences &&
			symbolLocationsEqual(d.defs, c.Definitions) &&
			symbolLocationsEqual(d.refs, c.References) {
			flags |= casContribFlagDerivedOcc
		} else if len(c.Definitions) > 0 || len(c.References) > 0 || c.TotalReferences != 0 {
			flags |= casContribFlagHasExplicit
		}

		body.buf = append(body.buf, flags)
		body.writeUvarint(uint64(st.intern(c.Symbol)))
		if flags&casContribFlagHasMeta != 0 {
			body.writeUvarint(uint64(st.intern(c.DisplayName)))
			body.writeUvarint(uint64(st.intern(c.Kind)))
			body.writeUvarint(uint64(st.intern(c.HoverMarkdown)))
			body.writeUvarint(uint64(st.intern(c.EnclosingSymbol)))
		}
		if flags&casContribFlagHasTargets != 0 {
			body.writeUvarint(uint64(len(targets)))
			for _, t := range targets {
				body.writeUvarint(uint64(st.intern(t)))
			}
		}
		if flags&casContribFlagHasImpls != 0 {
			writeCASSymbolLocations(&body, st, c.Implementations)
		}
		if flags&casContribFlagHasExplicit != 0 {
			body.writeSvarint(int64(c.TotalReferences))
			writeCASSymbolLocations(&body, st, c.Definitions)
			writeCASSymbolLocations(&body, st, c.References)
		}
	}

	var frame binWriter
	frame.buf = make([]byte, 0, len(casDocMagic)+st.encodedSize()+len(body.buf)+16)
	frame.writeRaw([]byte(casDocMagic))
	st.encodeTo(&frame)
	frame.writeRaw(body.buf)

	return compressZstd(frame.buf, maxCASShardBytes)
}

// DecodeCASDocBlob decompresses and decodes a Zstd-compressed "GSCID003" doc blob.
func DecodeCASDocBlob(compressed []byte) (*CASDocBlob, error) {
	raw, err := decompressZstd(compressed, maxCASShardBytes)
	if err != nil {
		return nil, err
	}
	r := binReader{data: raw}
	magic, err := r.readBytes(len(casDocMagic))
	if err != nil || string(magic) != casDocMagic {
		return nil, fmt.Errorf("%w: invalid CAS doc magic", ErrInvalidSCIP)
	}

	strTable, err := readCASStringTable(&r)
	if err != nil {
		return nil, err
	}
	pathStr, err := readCASStringRef(&r, strTable)
	if err != nil {
		return nil, err
	}
	langStr, err := readCASStringRef(&r, strTable)
	if err != nil {
		return nil, err
	}
	ehModeBytes, err := r.readBytes(1)
	if err != nil {
		return nil, err
	}
	var exportHash string
	switch ehModeBytes[0] {
	case 1:
		rawHash, err := r.readBytes(32)
		if err != nil {
			return nil, err
		}
		exportHash = hex.EncodeToString(rawHash)
	case 0:
		if exportHash, err = readCASStringRef(&r, strTable); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: invalid CAS export hash encoding %d", ErrInvalidSCIP, ehModeBytes[0])
	}

	occCount, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if occCount > maxCASLocationsPerSlice || occCount > uint64(r.remaining()/7) {
		return nil, fmt.Errorf("%w: invalid occurrence count %d", ErrInvalidSCIP, occCount)
	}
	var occs []FileOccurrence
	if occCount > 0 {
		occs = make([]FileOccurrence, occCount)
		var prevStartLine int64
		for i := uint64(0); i < occCount; i++ {
			dsl, err := r.readSvarint()
			if err != nil {
				return nil, err
			}
			startLine := prevStartLine + dsl
			prevStartLine = startLine
			startCol, err := r.readSvarint()
			if err != nil {
				return nil, err
			}
			del, err := r.readSvarint()
			if err != nil {
				return nil, err
			}
			endCol, err := r.readSvarint()
			if err != nil {
				return nil, err
			}
			sym, err := readCASStringRef(&r, strTable)
			if err != nil {
				return nil, err
			}
			roles, err := r.readSvarint()
			if err != nil {
				return nil, err
			}
			overrideDoc, err := readCASStringRef(&r, strTable)
			if err != nil {
				return nil, err
			}
			occs[i] = FileOccurrence{
				StartLine:   int32(startLine),
				StartCol:    int32(startCol),
				EndLine:     int32(startLine + del),
				EndCol:      int32(endCol),
				Symbol:      sym,
				SymbolRoles: int32(roles),
				OverrideDoc: overrideDoc,
			}
		}
	}

	contribCount, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if contribCount > maxCASContributions || contribCount > uint64(r.remaining()/2) {
		return nil, fmt.Errorf("%w: invalid contribution count %d", ErrInvalidSCIP, contribCount)
	}
	var (
		contribs       []CASFileSymbolContribution
		hasDerived     bool
		enclosingBySym map[string]string
		derivedFlags   []bool
	)
	if contribCount > 0 {
		contribs = make([]CASFileSymbolContribution, contribCount)
		derivedFlags = make([]bool, contribCount)
		for i := uint64(0); i < contribCount; i++ {
			fb, err := r.readBytes(1)
			if err != nil {
				return nil, err
			}
			flags := fb[0]
			sym, err := readCASStringRef(&r, strTable)
			if err != nil {
				return nil, err
			}
			c := CASFileSymbolContribution{Symbol: sym}
			if flags&casContribFlagHasMeta != 0 {
				if c.DisplayName, err = readCASStringRef(&r, strTable); err != nil {
					return nil, err
				}
				if c.Kind, err = readCASStringRef(&r, strTable); err != nil {
					return nil, err
				}
				if c.HoverMarkdown, err = readCASStringRef(&r, strTable); err != nil {
					return nil, err
				}
				if c.EnclosingSymbol, err = readCASStringRef(&r, strTable); err != nil {
					return nil, err
				}
				if c.EnclosingSymbol != "" {
					if enclosingBySym == nil {
						enclosingBySym = make(map[string]string, 8)
					}
					enclosingBySym[sym] = c.EnclosingSymbol
				}
			}
			if flags&casContribFlagHasTargets != 0 {
				tCount, err := r.readUvarint()
				if err != nil {
					return nil, err
				}
				if tCount > maxCASImplTargetsPerSym || tCount > uint64(r.remaining()) {
					return nil, fmt.Errorf("%w: invalid impl target count %d", ErrInvalidSCIP, tCount)
				}
				if tCount > 0 {
					targets := make([]string, tCount)
					for j := uint64(0); j < tCount; j++ {
						if targets[j], err = readCASStringRef(&r, strTable); err != nil {
							return nil, err
						}
					}
					c.ImplTargets = targets
				}
			}
			if flags&casContribFlagHasImpls != 0 {
				if c.Implementations, err = readCASSymbolLocations(&r, strTable); err != nil {
					return nil, err
				}
			}
			if flags&casContribFlagHasExplicit != 0 {
				tr, err := r.readSvarint()
				if err != nil {
					return nil, err
				}
				c.TotalReferences = int32(tr)
				if c.Definitions, err = readCASSymbolLocations(&r, strTable); err != nil {
					return nil, err
				}
				if c.References, err = readCASSymbolLocations(&r, strTable); err != nil {
					return nil, err
				}
			}
			if flags&casContribFlagDerivedOcc != 0 {
				hasDerived = true
				derivedFlags[i] = true
			}
			contribs[i] = c
		}
	}

	if r.remaining() != 0 {
		return nil, fmt.Errorf("%w: trailing %d bytes in CAS doc blob", ErrInvalidSCIP, r.remaining())
	}

	if hasDerived && len(occs) > 0 {
		derived := deriveLocationsFromOccurrences(pathStr, occs, enclosingBySym)
		for i := range contribs {
			if !derivedFlags[i] {
				continue
			}
			if d := derived[contribs[i].Symbol]; d != nil {
				contribs[i].Definitions = d.defs
				contribs[i].References = d.refs
				contribs[i].TotalReferences = d.totalRefs
			}
		}
	}

	return &CASDocBlob{
		Path:          pathStr,
		Language:      langStr,
		ExportHash:    exportHash,
		Occurrences:   occs,
		Contributions: contribs,
	}, nil
}

// EncodeCASSymbolBucket serializes bkt into a deterministic string-interned,
// delta-varint binary frame ("GSCIS003") compressed with Zstd.
func EncodeCASSymbolBucket(bkt *SymbolBucket) ([]byte, error) {
	if bkt == nil {
		return nil, fmt.Errorf("%w: nil symbol bucket", ErrInvalidSCIP)
	}

	symIDs := make([]string, 0, len(bkt.Symbols))
	for symID, rec := range bkt.Symbols {
		if rec != nil {
			symIDs = append(symIDs, symID)
		}
	}
	sort.Strings(symIDs)

	st := newCASStringTable(32 + len(symIDs)*3)
	var body binWriter
	body.buf = make([]byte, 0, 64+len(symIDs)*32)
	body.writeUvarint(uint64(len(symIDs)))

	for _, symID := range symIDs {
		rec := bkt.Symbols[symID]
		sym := rec.Symbol
		if sym == "" {
			sym = symID
		}
		body.writeUvarint(uint64(st.intern(sym)))
		body.writeUvarint(uint64(st.intern(rec.DisplayName)))
		body.writeUvarint(uint64(st.intern(rec.Kind)))
		body.writeUvarint(uint64(st.intern(rec.HoverMarkdown)))
		body.writeUvarint(uint64(st.intern(rec.EnclosingSymbol)))
		body.writeSvarint(int64(rec.TotalReferences))

		writeCASSymbolLocations(&body, st, rec.Definitions)
		writeCASSymbolLocations(&body, st, rec.Implementations)
		writeCASSymbolLocations(&body, st, rec.References)
	}

	var frame binWriter
	frame.buf = make([]byte, 0, len(casBucketMagic)+st.encodedSize()+len(body.buf)+16)
	frame.writeRaw([]byte(casBucketMagic))
	st.encodeTo(&frame)
	frame.writeRaw(body.buf)

	return compressZstd(frame.buf, maxCASShardBytes)
}

// DecodeCASSymbolBucket decompresses and decodes a Zstd-compressed "GSCIS003"
// symbol bucket blob.
func DecodeCASSymbolBucket(compressed []byte) (*SymbolBucket, error) {
	raw, err := decompressZstd(compressed, maxCASShardBytes)
	if err != nil {
		return nil, err
	}
	r := binReader{data: raw}
	magic, err := r.readBytes(len(casBucketMagic))
	if err != nil || string(magic) != casBucketMagic {
		return nil, fmt.Errorf("%w: invalid CAS symbol bucket magic", ErrInvalidSCIP)
	}

	strTable, err := readCASStringTable(&r)
	if err != nil {
		return nil, err
	}

	symCount, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if symCount > maxCASSymbolsPerBucket || symCount > uint64(r.remaining()/9) {
		return nil, fmt.Errorf("%w: invalid symbol bucket count %d", ErrInvalidSCIP, symCount)
	}

	syms := make(map[string]*SymbolRecord, symCount)
	for i := uint64(0); i < symCount; i++ {
		sym, err := readCASStringRef(&r, strTable)
		if err != nil {
			return nil, err
		}
		dn, err := readCASStringRef(&r, strTable)
		if err != nil {
			return nil, err
		}
		kind, err := readCASStringRef(&r, strTable)
		if err != nil {
			return nil, err
		}
		hover, err := readCASStringRef(&r, strTable)
		if err != nil {
			return nil, err
		}
		enc, err := readCASStringRef(&r, strTable)
		if err != nil {
			return nil, err
		}
		totalRefs, err := r.readSvarint()
		if err != nil {
			return nil, err
		}
		defs, err := readCASSymbolLocations(&r, strTable)
		if err != nil {
			return nil, err
		}
		impls, err := readCASSymbolLocations(&r, strTable)
		if err != nil {
			return nil, err
		}
		refs, err := readCASSymbolLocations(&r, strTable)
		if err != nil {
			return nil, err
		}

		syms[sym] = &SymbolRecord{
			Symbol:          sym,
			DisplayName:     dn,
			Kind:            kind,
			HoverMarkdown:   hover,
			EnclosingSymbol: enc,
			Definitions:     defs,
			Implementations: impls,
			References:      refs,
			TotalReferences: int32(totalRefs),
		}
	}

	if r.remaining() != 0 {
		return nil, fmt.Errorf("%w: trailing %d bytes in CAS symbol bucket", ErrInvalidSCIP, r.remaining())
	}

	return &SymbolBucket{Symbols: syms}, nil
}

// --- Binary primitives & string table ---

type casStringTable struct {
	index   map[string]uint32
	entries []string // index 0 is implicit ""
	bytes   int
}

func newCASStringTable(capHint int) *casStringTable {
	return &casStringTable{
		index:   make(map[string]uint32, capHint),
		entries: make([]string, 0, capHint),
	}
}

func (t *casStringTable) intern(s string) uint32 {
	if s == "" {
		return 0
	}
	if id, ok := t.index[s]; ok {
		return id
	}
	id := uint32(len(t.entries) + 1)
	t.entries = append(t.entries, s)
	t.index[s] = id
	t.bytes += len(s) + 2
	return id
}

func (t *casStringTable) encodedSize() int {
	return t.bytes + 8
}

func (t *casStringTable) encodeTo(w *binWriter) {
	w.writeUvarint(uint64(len(t.entries)))
	for _, s := range t.entries {
		w.writeUvarint(uint64(len(s)))
		w.writeRawString(s)
	}
}

func readCASStringTable(r *binReader) ([]string, error) {
	count, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if count > maxCASStringTableEntries || count > uint64(r.remaining()) {
		return nil, fmt.Errorf("%w: invalid CAS string table count %d", ErrInvalidSCIP, count)
	}
	table := make([]string, count+1)
	for i := uint64(1); i <= count; i++ {
		n, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if n > uint64(r.remaining()) {
			return nil, fmt.Errorf("%w: truncated CAS string entry", ErrInvalidSCIP)
		}
		b, err := r.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		table[i] = string(b)
	}
	return table, nil
}

func readCASStringRef(r *binReader, table []string) (string, error) {
	id, err := r.readUvarint()
	if err != nil {
		return "", err
	}
	if id >= uint64(len(table)) {
		return "", fmt.Errorf("%w: string table index %d out of range (%d)", ErrInvalidSCIP, id, len(table))
	}
	return table[id], nil
}

func writeCASSymbolLocations(w *binWriter, st *casStringTable, locs []SymbolLocation) {
	w.writeUvarint(uint64(len(locs)))
	var (
		prevPathID int64
		prevLine   int64
	)
	for _, loc := range locs {
		pathID := int64(st.intern(loc.Path))
		w.writeSvarint(pathID - prevPathID)
		if pathID != prevPathID {
			prevLine = 0
		}
		w.writeSvarint(int64(loc.StartLine) - prevLine)
		prevPathID = pathID
		prevLine = int64(loc.StartLine)
		w.writeSvarint(int64(loc.StartCol))
		w.writeSvarint(int64(loc.EndLine) - int64(loc.StartLine))
		w.writeSvarint(int64(loc.EndCol))
		w.writeUvarint(uint64(st.intern(loc.EnclosingSymbol)))
	}
}

func readCASSymbolLocations(r *binReader, table []string) ([]SymbolLocation, error) {
	count, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, nil
	}
	if count > maxCASLocationsPerSlice || count > uint64(r.remaining()/6) {
		return nil, fmt.Errorf("%w: invalid symbol location count %d", ErrInvalidSCIP, count)
	}
	locs := make([]SymbolLocation, count)
	var (
		prevPathID int64
		prevLine   int64
	)
	for i := uint64(0); i < count; i++ {
		dp, err := r.readSvarint()
		if err != nil {
			return nil, err
		}
		pathID := prevPathID + dp
		if pathID < 0 || pathID >= int64(len(table)) {
			return nil, fmt.Errorf("%w: location path string ID %d out of range", ErrInvalidSCIP, pathID)
		}
		if pathID != prevPathID {
			prevLine = 0
		}
		dl, err := r.readSvarint()
		if err != nil {
			return nil, err
		}
		startLine := prevLine + dl
		prevPathID = pathID
		prevLine = startLine
		startCol, err := r.readSvarint()
		if err != nil {
			return nil, err
		}
		del, err := r.readSvarint()
		if err != nil {
			return nil, err
		}
		endCol, err := r.readSvarint()
		if err != nil {
			return nil, err
		}
		enc, err := readCASStringRef(r, table)
		if err != nil {
			return nil, err
		}
		locs[i] = SymbolLocation{
			Path:            table[pathID],
			StartLine:       int32(startLine),
			StartCol:        int32(startCol),
			EndLine:         int32(startLine + del),
			EndCol:          int32(endCol),
			EnclosingSymbol: enc,
		}
	}
	return locs, nil
}

type binWriter struct {
	buf []byte
}

func (w *binWriter) writeUvarint(v uint64) { w.buf = binary.AppendUvarint(w.buf, v) }
func (w *binWriter) writeSvarint(v int64)  { w.buf = binary.AppendVarint(w.buf, v) }
func (w *binWriter) writeRaw(b []byte)     { w.buf = append(w.buf, b...) }
func (w *binWriter) writeRawString(s string) {
	w.buf = append(w.buf, s...)
}

type binReader struct {
	data []byte
	pos  int
}

func (r *binReader) remaining() int { return len(r.data) - r.pos }

func (r *binReader) readBytes(n int) ([]byte, error) {
	if n < 0 || n > r.remaining() {
		return nil, fmt.Errorf("%w: unexpected EOF reading %d bytes", ErrInvalidSCIP, n)
	}
	out := r.data[r.pos : r.pos+n]
	r.pos += n
	return out, nil
}

func (r *binReader) readUvarint() (uint64, error) {
	v, n := binary.Uvarint(r.data[r.pos:])
	if n <= 0 {
		return 0, fmt.Errorf("%w: invalid uvarint at offset %d", ErrInvalidSCIP, r.pos)
	}
	r.pos += n
	return v, nil
}

func (r *binReader) readSvarint() (int64, error) {
	v, n := binary.Varint(r.data[r.pos:])
	if n <= 0 {
		return 0, fmt.Errorf("%w: invalid svarint at offset %d", ErrInvalidSCIP, r.pos)
	}
	r.pos += n
	return v, nil
}
