package commitgraph

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
)

const (
	snapshotMagic   = "GSIG"
	snapshotVersion = byte(1)
)

// MarshalSnapshot encodes the IdDag into a compact, checksummed binary format
// suitable for fast persistence and startup hydration.
//
// Format:
//   - 4-byte magic ("GSIG")
//   - 1-byte version (1)
//   - uvarint commitCount
//   - commitCount entries: uvarint(len(hash)) + hash bytes
//   - uvarint segmentCount
//   - segmentCount entries: uvarint(Low), uvarint(High-Low), uvarint(len(Parents)), uvarint(parentID)...
//   - 4-byte big-endian IEEE CRC32 over all preceding bytes
func (g *IdDag) MarshalSnapshot() ([]byte, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	estSize := 5 + 16 + len(g.segments)*16
	for _, h := range g.idToHash {
		estSize += len(h) + 2
	}
	buf := make([]byte, 0, estSize+4)
	buf = append(buf, snapshotMagic...)
	buf = append(buf, snapshotVersion)
	buf = binary.AppendUvarint(buf, uint64(len(g.idToHash)))
	for _, h := range g.idToHash {
		buf = binary.AppendUvarint(buf, uint64(len(h)))
		buf = append(buf, h...)
	}
	buf = binary.AppendUvarint(buf, uint64(len(g.segments)))
	for _, seg := range g.segments {
		buf = binary.AppendUvarint(buf, seg.Low)
		buf = binary.AppendUvarint(buf, seg.High-seg.Low)
		buf = binary.AppendUvarint(buf, uint64(len(seg.Parents)))
		for _, p := range seg.Parents {
			buf = binary.AppendUvarint(buf, p)
		}
	}
	sum := crc32.ChecksumIEEE(buf)
	buf = binary.BigEndian.AppendUint32(buf, sum)
	return buf, nil
}

// UnmarshalSnapshot decodes a binary snapshot produced by MarshalSnapshot,
// validates its checksum and structural invariants, and replaces g's contents
// atomically. On error, g is left untouched.
func (g *IdDag) UnmarshalSnapshot(data []byte) error {
	if len(data) < len(snapshotMagic)+1+4 {
		return fmt.Errorf("%w: snapshot too short", ErrCorruptSnapshot)
	}
	if string(data[:len(snapshotMagic)]) != snapshotMagic {
		return fmt.Errorf("%w: invalid magic header", ErrCorruptSnapshot)
	}
	if data[len(snapshotMagic)] != snapshotVersion {
		return fmt.Errorf("%w: unsupported version %d", ErrCorruptSnapshot, data[len(snapshotMagic)])
	}
	payload := data[:len(data)-4]
	wantCRC := binary.BigEndian.Uint32(data[len(data)-4:])
	if gotCRC := crc32.ChecksumIEEE(payload); gotCRC != wantCRC {
		return fmt.Errorf("%w: checksum mismatch", ErrCorruptSnapshot)
	}

	pos := len(snapshotMagic) + 1
	readUvarint := func() (uint64, error) {
		v, n := binary.Uvarint(payload[pos:])
		if n <= 0 {
			return 0, fmt.Errorf("%w: truncated varint", ErrCorruptSnapshot)
		}
		pos += n
		return v, nil
	}

	commitCount, err := readUvarint()
	if err != nil {
		return err
	}
	if commitCount > uint64(len(payload)-pos) {
		return fmt.Errorf("%w: commit count exceeds payload size", ErrCorruptSnapshot)
	}

	idToHash := make([]string, int(commitCount))
	hashToID := make(map[string]uint64, int(commitCount))
	for i := uint64(0); i < commitCount; i++ {
		hlen, err := readUvarint()
		if err != nil {
			return err
		}
		if hlen == 0 || hlen > uint64(len(payload)-pos) {
			return fmt.Errorf("%w: invalid commit hash length %d", ErrCorruptSnapshot, hlen)
		}
		h := string(payload[pos : pos+int(hlen)])
		pos += int(hlen)
		if _, dup := hashToID[h]; dup {
			return fmt.Errorf("%w: duplicate commit hash %s", ErrCorruptSnapshot, h)
		}
		idToHash[i] = h
		hashToID[h] = i
	}

	segCount, err := readUvarint()
	if err != nil {
		return err
	}
	if segCount > commitCount {
		return fmt.Errorf("%w: segment count %d exceeds commit count %d", ErrCorruptSnapshot, segCount, commitCount)
	}
	segments := make([]Segment, int(segCount))
	for i := uint64(0); i < segCount; i++ {
		low, err := readUvarint()
		if err != nil {
			return err
		}
		span, err := readUvarint()
		if err != nil {
			return err
		}
		high := low + span
		if high < low {
			return fmt.Errorf("%w: segment span overflow", ErrCorruptSnapshot)
		}
		pCount, err := readUvarint()
		if err != nil {
			return err
		}
		if pCount > uint64(len(payload)-pos) {
			return fmt.Errorf("%w: parent count exceeds payload size", ErrCorruptSnapshot)
		}
		var parents []uint64
		if pCount > 0 {
			parents = make([]uint64, int(pCount))
			for j := uint64(0); j < pCount; j++ {
				p, err := readUvarint()
				if err != nil {
					return err
				}
				parents[j] = p
			}
		}
		segments[i] = Segment{Low: low, High: high, Parents: parents}
	}
	if pos != len(payload) {
		return fmt.Errorf("%w: trailing bytes in snapshot", ErrCorruptSnapshot)
	}

	if err := validateSnapshotState(idToHash, segments); err != nil {
		return err
	}

	g.mu.Lock()
	g.idToHash = idToHash
	g.hashToID = hashToID
	g.segments = segments
	g.mu.Unlock()
	return nil
}

type jsonSnapshot struct {
	Version  int       `json:"version"`
	Commits  []string  `json:"commits"`
	Segments []Segment `json:"segments"`
}

// MarshalJSON encodes the IdDag into a JSON snapshot for debugging or portable storage.
func (g *IdDag) MarshalJSON() ([]byte, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	snap := jsonSnapshot{
		Version:  int(snapshotVersion),
		Commits:  append([]string(nil), g.idToHash...),
		Segments: make([]Segment, len(g.segments)),
	}
	for i, seg := range g.segments {
		snap.Segments[i] = Segment{
			Low:     seg.Low,
			High:    seg.High,
			Parents: append([]uint64(nil), seg.Parents...),
		}
	}
	return json.Marshal(snap)
}

// UnmarshalJSON decodes and validates a JSON snapshot, replacing g atomically.
func (g *IdDag) UnmarshalJSON(data []byte) error {
	var snap jsonSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
	}
	if snap.Version != int(snapshotVersion) {
		return fmt.Errorf("%w: unsupported version %d", ErrCorruptSnapshot, snap.Version)
	}
	hashToID := make(map[string]uint64, len(snap.Commits))
	for i, h := range snap.Commits {
		if h == "" {
			return fmt.Errorf("%w: empty commit hash at id %d", ErrCorruptSnapshot, i)
		}
		if _, dup := hashToID[h]; dup {
			return fmt.Errorf("%w: duplicate commit hash %s", ErrCorruptSnapshot, h)
		}
		hashToID[h] = uint64(i)
	}
	if err := validateSnapshotState(snap.Commits, snap.Segments); err != nil {
		return err
	}
	g.mu.Lock()
	g.idToHash = snap.Commits
	g.hashToID = hashToID
	g.segments = snap.Segments
	g.mu.Unlock()
	return nil
}

func validateSnapshotState(idToHash []string, segments []Segment) error {
	if len(idToHash) == 0 {
		if len(segments) != 0 {
			return fmt.Errorf("%w: non-empty segments for empty graph", ErrCorruptSnapshot)
		}
		return nil
	}
	if len(segments) == 0 {
		return fmt.Errorf("%w: missing segments for %d commits", ErrCorruptSnapshot, len(idToHash))
	}
	totalCommits := uint64(len(idToHash))
	var expectedLow uint64
	for i, seg := range segments {
		if seg.Low != expectedLow {
			return fmt.Errorf("%w: segment %d low=%d, want %d", ErrCorruptSnapshot, i, seg.Low, expectedLow)
		}
		if seg.High < seg.Low {
			return fmt.Errorf("%w: segment %d high=%d < low=%d", ErrCorruptSnapshot, i, seg.High, seg.Low)
		}
		if seg.High >= totalCommits {
			return fmt.Errorf("%w: segment %d high=%d >= commit count %d", ErrCorruptSnapshot, i, seg.High, totalCommits)
		}
		for _, p := range seg.Parents {
			if p >= seg.Low {
				return fmt.Errorf("%w: segment %d parent %d >= low %d", ErrCorruptSnapshot, i, p, seg.Low)
			}
		}
		expectedLow = seg.High + 1
	}
	if expectedLow != totalCommits {
		return fmt.Errorf("%w: segments cover %d commits, want %d", ErrCorruptSnapshot, expectedLow, totalCommits)
	}
	return nil
}
