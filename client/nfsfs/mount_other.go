//go:build !darwin && !linux

package nfsfs

import "context"

func suppressAppleDouble() bool { return false }

func osMount(_ context.Context, _ string, _ int, _ string, _ Options) error {
	return ErrUnsupported
}

func osUnmount(_ context.Context, _ string) error {
	return ErrUnsupported
}

func osIsMounted(_ string) bool {
	return false
}
