# `gitslice.io/gitslice/vfs`

[![Go Reference](https://pkg.go.dev/badge/gitslice.io/gitslice/vfs.svg)](https://pkg.go.dev/gitslice.io/gitslice/vfs)

Versioned File System engine built on content-addressed storage and immutable Merkle trees, with zero database, gRPC, or network dependencies of its own.

`gitslice-server` implements `vfs.MetaStore` and `vfs.TxStore` on PostgreSQL/MySQL/TiDB (`server/postgres/vfs_store.go`) and runs its tree reads, atomic multi-file/multi-directory commits, 3-way merge (`vfs.MergeFile`), and blame walks (`vfs/blame.Walker`) directly on this module, while external Go applications can embed the exact same engine with `vfs/memory` or any transactional database. Client/CLI modules (`client/`, `cli/`) do not depend on `vfs`.

```bash
go get gitslice.io/gitslice/vfs
```

## Packages

- `vfs` — versioned filesystem (`FS`), standard `io/fs.FS` snapshots (`SnapshotFS`), path-scoped views (`View`), bounded subtree/walk reads (`ReadSubtree`, `WalkTree`), transactional metadata interfaces (`MetaStore`, `TxStore`, `MetaTx`), multi-file/multi-directory commits (`Edit.Mkdir`, `BeforeCommitTx`/`OnCommitTx`), and pluggable 3-way merge (`MergeFile`, `MergeHooks`)
- `vfs/memory` — thread-safe in-memory object store, transactional `MetaStore`/`TxStore`, and blame snapshot store for embedding and tests
- `vfs/blame` — per-line commit attribution across version history, supporting both simple parent-walking (`Engine`) and paged, history-indexed, concurrent-prefetched, move-aware walks (`Walker`)

## License

Apache License 2.0. See [LICENSE](LICENSE).
