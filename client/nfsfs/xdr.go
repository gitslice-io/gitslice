package nfsfs

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// errGarbageArgs indicates malformed or truncated XDR procedure arguments.
var errGarbageArgs = errors.New("xdr: garbage arguments")

// xdrPadLen returns n rounded up to the next 4-byte XDR boundary.
func xdrPadLen(n int) int {
	return (n + 3) &^ 3
}

type xdrEncoder struct {
	buf []byte
}

func newXDREncoder(capHint int) *xdrEncoder {
	if capHint < 64 {
		capHint = 64
	}
	return &xdrEncoder{buf: make([]byte, 0, capHint)}
}

func (e *xdrEncoder) bytes() []byte {
	return e.buf
}

func (e *xdrEncoder) len() int {
	return len(e.buf)
}

func (e *xdrEncoder) putUint32(v uint32) {
	e.buf = binary.BigEndian.AppendUint32(e.buf, v)
}

func (e *xdrEncoder) putInt32(v int32) {
	e.putUint32(uint32(v))
}

func (e *xdrEncoder) putUint64(v uint64) {
	e.buf = binary.BigEndian.AppendUint64(e.buf, v)
}

func (e *xdrEncoder) putInt64(v int64) {
	e.putUint64(uint64(v))
}

func (e *xdrEncoder) putBool(v bool) {
	if v {
		e.putUint32(1)
	} else {
		e.putUint32(0)
	}
}

var xdrZeroPad = [4]byte{}

func (e *xdrEncoder) putFixedOpaque(b []byte) {
	e.buf = append(e.buf, b...)
	if rem := len(b) & 3; rem != 0 {
		e.buf = append(e.buf, xdrZeroPad[:4-rem]...)
	}
}

func (e *xdrEncoder) putOpaque(b []byte) {
	e.putUint32(uint32(len(b)))
	e.putFixedOpaque(b)
}

func (e *xdrEncoder) putString(s string) {
	e.putUint32(uint32(len(s)))
	e.buf = append(e.buf, s...)
	if rem := len(s) & 3; rem != 0 {
		e.buf = append(e.buf, xdrZeroPad[:4-rem]...)
	}
}

type xdrDecoder struct {
	buf []byte
	off int
}

func newXDRDecoder(b []byte) *xdrDecoder {
	return &xdrDecoder{buf: b}
}

func (d *xdrDecoder) remaining() int {
	return len(d.buf) - d.off
}

func (d *xdrDecoder) getUint32() (uint32, error) {
	if d.remaining() < 4 {
		return 0, fmt.Errorf("%w: short uint32", errGarbageArgs)
	}
	v := binary.BigEndian.Uint32(d.buf[d.off : d.off+4])
	d.off += 4
	return v, nil
}

func (d *xdrDecoder) getInt32() (int32, error) {
	v, err := d.getUint32()
	return int32(v), err
}

func (d *xdrDecoder) getUint64() (uint64, error) {
	if d.remaining() < 8 {
		return 0, fmt.Errorf("%w: short uint64", errGarbageArgs)
	}
	v := binary.BigEndian.Uint64(d.buf[d.off : d.off+8])
	d.off += 8
	return v, nil
}

func (d *xdrDecoder) getInt64() (int64, error) {
	v, err := d.getUint64()
	return int64(v), err
}

func (d *xdrDecoder) getBool() (bool, error) {
	v, err := d.getUint32()
	if err != nil {
		return false, err
	}
	switch v {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("%w: invalid bool %d", errGarbageArgs, v)
	}
}

func (d *xdrDecoder) getFixedOpaque(n int) ([]byte, error) {
	if n < 0 {
		return nil, fmt.Errorf("%w: negative opaque length", errGarbageArgs)
	}
	padded := uint64(n)
	if rem := padded & 3; rem != 0 {
		padded += 4 - rem
	}
	if padded > uint64(d.remaining()) {
		return nil, fmt.Errorf("%w: short fixed opaque (%d > %d)", errGarbageArgs, padded, d.remaining())
	}
	out := make([]byte, n)
	copy(out, d.buf[d.off:d.off+n])
	d.off += int(padded)
	return out, nil
}

func (d *xdrDecoder) getOpaque(maxLen uint32) ([]byte, error) {
	n, err := d.getUint32()
	if err != nil {
		return nil, err
	}
	if n > maxLen {
		return nil, fmt.Errorf("%w: opaque length %d exceeds max %d", errGarbageArgs, n, maxLen)
	}
	padded := uint64(n)
	if rem := padded & 3; rem != 0 {
		padded += 4 - rem
	}
	if padded > uint64(d.remaining()) {
		return nil, fmt.Errorf("%w: short opaque (%d > %d)", errGarbageArgs, padded, d.remaining())
	}
	out := make([]byte, n)
	copy(out, d.buf[d.off:d.off+int(n)])
	d.off += int(padded)
	return out, nil
}

// getOpaqueSlice returns a sub-slice of the underlying buffer without copying.
// Safe for read-only consumption within the lifetime of the decoded RPC buffer.
func (d *xdrDecoder) getOpaqueSlice(maxLen uint32) ([]byte, error) {
	n, err := d.getUint32()
	if err != nil {
		return nil, err
	}
	if n > maxLen {
		return nil, fmt.Errorf("%w: opaque length %d exceeds max %d", errGarbageArgs, n, maxLen)
	}
	padded := uint64(n)
	if rem := padded & 3; rem != 0 {
		padded += 4 - rem
	}
	if padded > uint64(d.remaining()) {
		return nil, fmt.Errorf("%w: short opaque (%d > %d)", errGarbageArgs, padded, d.remaining())
	}
	out := d.buf[d.off : d.off+int(n)]
	d.off += int(padded)
	return out, nil
}

func (d *xdrDecoder) getString(maxLen uint32) (string, error) {
	b, err := d.getOpaqueSlice(maxLen)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
