# `gitslice.io/gitslice/client`

[![Go Reference](https://pkg.go.dev/badge/gitslice.io/gitslice/client.svg)](https://pkg.go.dev/gitslice.io/gitslice/client)

Transport-agnostic client building blocks for [Gitslice](https://gitslice.io) workspaces: local object caching, concurrent blob fetching, two-layer lazy workspaces, and materialized workspace syncing.

```bash
go get gitslice.io/gitslice/client
```

## Packages

- `client` — transport-agnostic `Remote` contract
- `client/cache` — shared content-addressed local blob cache with pruning
- `client/fetcher` — concurrent on-demand blob fetcher
- `client/lazyfs` — two-layer copy-on-write lazy workspace state machine
- `client/workspace` — materialized local workspace manager

For OS filesystem mounts, see [`gitslice.io/gitslice/client/fusefs`](https://pkg.go.dev/gitslice.io/gitslice/client/fusefs) and [`gitslice.io/gitslice/client/nfsfs`](https://pkg.go.dev/gitslice.io/gitslice/client/nfsfs).

## License

Apache License 2.0. See [LICENSE](LICENSE).
