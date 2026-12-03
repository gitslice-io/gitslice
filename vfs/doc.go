// Package vfs provides a reusable Versioned File System built on top of
// gitslice.io/gitslice/core's content-addressed objectstore, immutable Merkle
// treestore, and 3-way merge primitives.
//
// It implements refs, an immutable commit graph, atomic commits with optimistic
// parallel landing (auto-rebasing disjoint paths and 3-way merging concurrent
// edits to the same file), path-scoped virtual views ("slices"), move-aware
// commit history, and line-level blame — all behind a small MetaStore interface
// with zero database or RPC dependencies.
package vfs
