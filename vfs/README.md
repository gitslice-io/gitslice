# `gitslice.io/gitslice/vfs`

[![Go Reference](https://pkg.go.dev/badge/gitslice.io/gitslice/vfs.svg)](https://pkg.go.dev/gitslice.io/gitslice/vfs)

Embeddable Versioned File System built on content-addressed storage and immutable Merkle trees with zero database, gRPC, or network dependencies.

```bash
go get gitslice.io/gitslice/vfs
```

## Packages

- `vfs` — versioned filesystem (`FS`), path-scoped views (`View`), commit history, and conflict-checked landing
- `vfs/memory` — thread-safe in-memory object and metadata stores for embedding and tests
- `vfs/blame` — per-line commit attribution across version history

## License

Apache License 2.0. See [LICENSE](LICENSE).
