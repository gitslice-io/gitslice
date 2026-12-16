package checkexec

import (
	"bytes"
	"fmt"
	"strings"
)

const (
	// logHeadBytes is how much of a check's output is kept from the start; the
	// rest of MaxLogBytes holds the most recent output.
	logHeadBytes = 32 * 1024

	// logFailureExcerptBytes caps how much failure context is preserved from
	// lines that would otherwise be dropped from the middle of a truncated log.
	logFailureExcerptBytes = 64 * 1024

	// failureContextAfterLines is how many lines following a failure marker
	// (such as `--- FAIL:` or `panic:`) are captured with it.
	failureContextAfterLines = 8

	// maxScannedLineBytes bounds buffered bytes for a single newline-free line
	// while scanning for failure excerpts.
	maxScannedLineBytes = 4 * 1024
)

type failureExcerptLine struct {
	offset int64 // byte offset past head where this line started
	text   string
}

type cappedBuffer struct {
	head        bytes.Buffer
	tail        []byte // ring holding the latest output once head is full
	next        int    // ring write position
	tailWritten int64  // bytes ever written past head

	// Line scanner for preserving failure lines that fall out of the ring.
	partial       []byte
	partialOffset int64
	partialClip   bool
	keepFollowing int
	excerpts      []failureExcerptLine
	excerptBytes  int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := logHeadBytes - b.head.Len(); room > 0 {
		take := min(room, len(p))
		_, _ = b.head.Write(p[:take])
		p = p[take:]
	}
	if len(p) == 0 {
		return n, nil
	}
	if b.tail == nil {
		b.tail = make([]byte, MaxLogBytes-logHeadBytes)
	}
	startOffset := b.tailWritten
	b.scanFailureLines(p, startOffset)
	b.tailWritten += int64(len(p))
	if len(p) > len(b.tail) {
		p = p[len(p)-len(b.tail):]
	}
	for len(p) > 0 {
		c := copy(b.tail[b.next:], p)
		b.next = (b.next + c) % len(b.tail)
		p = p[c:]
	}
	return n, nil
}

func (b *cappedBuffer) scanFailureLines(p []byte, baseOffset int64) {
	if b.excerptBytes >= logFailureExcerptBytes {
		return
	}
	offset := baseOffset
	for len(p) > 0 {
		nl := bytes.IndexByte(p, '\n')
		if nl < 0 {
			if len(b.partial) == 0 && !b.partialClip {
				b.partialOffset = offset
			}
			b.appendPartial(p)
			return
		}
		seg := p[:nl+1]
		if len(b.partial) == 0 && !b.partialClip {
			b.recordScannedLine(offset, seg)
		} else {
			b.appendPartial(seg)
			b.recordScannedLine(b.partialOffset, b.partial)
			b.partial = b.partial[:0]
			b.partialClip = false
		}
		offset += int64(len(seg))
		p = p[nl+1:]
	}
}

func (b *cappedBuffer) appendPartial(p []byte) {
	if len(b.partial) >= maxScannedLineBytes {
		b.partialClip = true
		return
	}
	room := maxScannedLineBytes - len(b.partial)
	if len(p) > room {
		b.partial = append(b.partial, p[:room]...)
		b.partialClip = true
		return
	}
	b.partial = append(b.partial, p...)
}

func (b *cappedBuffer) recordScannedLine(offset int64, line []byte) {
	if b.excerptBytes >= logFailureExcerptBytes {
		return
	}
	text := string(line)
	if isFailureExcerptLine(text) {
		b.keepFollowing = failureContextAfterLines + 1
	}
	if b.keepFollowing <= 0 {
		return
	}
	b.keepFollowing--
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if b.excerptBytes+len(text) > logFailureExcerptBytes {
		b.excerptBytes = logFailureExcerptBytes
		return
	}
	b.excerpts = append(b.excerpts, failureExcerptLine{offset: offset, text: text})
	b.excerptBytes += len(text)
}

func isFailureExcerptLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	for _, prefix := range []string{
		"--- FAIL:",
		"FAIL\t",
		"FAIL:",
		"FAIL ",
		"panic:",
		"fatal error:",
		"AssertionError",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	for _, substr := range []string{
		"--- FAIL:",
		"FAILED",
		"error[E",
		"error: ",
		"error TS",
		"ERR_",
	} {
		if strings.Contains(trimmed, substr) {
			return true
		}
	}
	return false
}

func (b *cappedBuffer) String() string {
	if b.tailWritten == 0 {
		return b.head.String()
	}
	var out strings.Builder
	out.WriteString(b.head.String())
	size := int64(len(b.tail))
	if b.tailWritten <= size {
		out.Write(b.tail[:b.tailWritten])
		return out.String()
	}
	omittedEnd := b.tailWritten - size
	fmt.Fprintf(&out, "\n[check log truncated: %d bytes omitted]\n", omittedEnd)
	var omittedFailures []failureExcerptLine
	for _, ex := range b.excerpts {
		if ex.offset < omittedEnd {
			omittedFailures = append(omittedFailures, ex)
		}
	}
	if len(omittedFailures) > 0 {
		out.WriteString("[captured failure lines from omitted log]\n")
		for _, ex := range omittedFailures {
			out.WriteString(ex.text)
		}
		out.WriteString("[end captured failure lines]\n")
	}
	out.Write(b.tail[b.next:])
	out.Write(b.tail[:b.next])
	return out.String()
}
