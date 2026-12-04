//go:build !darwin && !linux

package nfsfs

func osFlushClientCache(_ string, _ []string) {}
