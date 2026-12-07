// Package vfs provides Gitslice's Versioned File System engine built on top of
// gitslice.io/gitslice/core's content-addressed objectstore, immutable Merkle
// treestore, and 3-way merge primitives.
//
// It implements refs, an immutable commit graph, standard io/fs.FS revision
// snapshots (SnapshotFS), bounded subtree and tree-walk reads, atomic
// multi-file and multi-directory commits with optimistic parallel landing
// (auto-rebasing disjoint paths and 3-way merging concurrent edits via
// MergeFile and pluggable MergeHooks), path-scoped virtual views ("slices"),
// move-aware commit history, and line-level blame (vfs/blame) — all behind
// MetaStore and optional TxStore/MetaTx interfaces with zero database or RPC
// dependencies.
//
// gitslice-server implements MetaStore and TxStore over SQL (PostgreSQL /
// MySQL / TiDB), while vfs/memory provides a zero-dependency transactional
// in-memory backend for embedding and tests.
package vfs
