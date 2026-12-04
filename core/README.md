# `gitslice.io/gitslice/core`

[![Go Reference](https://pkg.go.dev/badge/gitslice.io/gitslice/core.svg)](https://pkg.go.dev/gitslice.io/gitslice/core)

Zero-server content-addressed storage, Merkle tree, path, and diff/merge primitives for [Gitslice](https://gitslice.io).

```bash
go get gitslice.io/gitslice/core
```

## Packages

- `core/objectid` — content-addressed blob/tree IDs and Git blob hash helpers
- `core/objectstore` (+ `cache`, `filesystem`, `packed`, `latency`) — content-addressed object store interface and wrappers
- `core/treestore` — immutable Merkle tree encoding, traversal, diffing, and editing
- `core/paths` — canonical repository path validation and prefix matching
- `core/diffutil` — Myers diff, three-way merge, line statistics, and binary detection

## License

Apache License 2.0. See [LICENSE](LICENSE).
