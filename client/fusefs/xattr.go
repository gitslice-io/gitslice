//go:build linux || darwin

package fusefs

import (
	"context"
	"strings"
	"syscall"

	"gitslice.io/gitslice/client/lazyfs"
)

const (
	// XAttrContentHash exposes lazyfs.Attr.ContentHash directly from metadata
	// without opening or fetching untouched base files.
	XAttrContentHash = "user.gitslice.hash"
	// XAttrSHA256 exposes the raw hex SHA-256 digest when ContentHash carries
	// a "sha256:<hex>" value or a 64-character hex SHA-256 string.
	XAttrSHA256 = "user.sha256"
)

// extractSHA256 returns the hex SHA-256 digest if contentHash is either
// "sha256:<hex>" or a 64-character hex string.
func extractSHA256(contentHash string) (string, bool) {
	if strings.HasPrefix(contentHash, "sha256:") {
		hexPart := strings.TrimPrefix(contentHash, "sha256:")
		if len(hexPart) > 0 {
			return hexPart, true
		}
		return "", false
	}
	if len(contentHash) == 64 && isHexString(contentHash) {
		return contentHash, true
	}
	return "", false
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// Getxattr exposes content-hash metadata directly from lazyfs.Attr.ContentHash
// without opening or fetching base file contents.
func (n *node) Getxattr(ctx context.Context, attrName string, dest []byte) (uint32, syscall.Errno) {
	n.touch()
	if n.m == nil || n.m.layer == nil {
		return 0, errnoNoAttr
	}
	if !n.IsRoot() && n.Path(nil) == "" {
		return 0, syscall.ENOENT
	}
	p := n.fullPath()
	done := n.m.beginRequest(ctx, "getxattr", p)
	defer done()

	attr, err := n.m.layer.Stat(p)
	if err != nil {
		return 0, errno(err)
	}
	if attr.Kind == lazyfs.KindDir || attr.ContentHash == "" {
		return 0, errnoNoAttr
	}

	var val string
	switch attrName {
	case XAttrContentHash:
		val = attr.ContentHash
	case XAttrSHA256:
		hexHash, ok := extractSHA256(attr.ContentHash)
		if !ok {
			return 0, errnoNoAttr
		}
		val = hexHash
	default:
		return 0, errnoNoAttr
	}

	sz := uint32(len(val))
	if len(dest) == 0 {
		return sz, 0
	}
	if len(dest) < len(val) {
		return sz, syscall.ERANGE
	}
	copy(dest, val)
	return sz, 0
}

// Listxattr lists available content-hash extended attributes for the node as a
// NUL-delimited byte slice without fetching base file contents.
func (n *node) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	n.touch()
	if n.m == nil || n.m.layer == nil {
		return 0, 0
	}
	if !n.IsRoot() && n.Path(nil) == "" {
		return 0, syscall.ENOENT
	}
	p := n.fullPath()
	done := n.m.beginRequest(ctx, "listxattr", p)
	defer done()

	attr, err := n.m.layer.Stat(p)
	if err != nil {
		return 0, errno(err)
	}
	if attr.Kind == lazyfs.KindDir || attr.ContentHash == "" {
		return 0, 0
	}

	buf := make([]byte, 0, len(XAttrContentHash)+1+len(XAttrSHA256)+1)
	buf = append(buf, XAttrContentHash...)
	buf = append(buf, 0)
	if _, ok := extractSHA256(attr.ContentHash); ok {
		buf = append(buf, XAttrSHA256...)
		buf = append(buf, 0)
	}

	sz := uint32(len(buf))
	if len(dest) == 0 {
		return sz, 0
	}
	if len(dest) < len(buf) {
		return sz, syscall.ERANGE
	}
	copy(dest, buf)
	return sz, 0
}

// Setxattr rejects writes to extended attributes; content-hash xattrs are
// read-only metadata views.
func (n *node) Setxattr(ctx context.Context, attr string, data []byte, flags uint32) syscall.Errno {
	return syscall.ENOTSUP
}

// Removexattr rejects removal of extended attributes.
func (n *node) Removexattr(ctx context.Context, attr string) syscall.Errno {
	return syscall.ENOTSUP
}
