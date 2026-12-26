# Contracts Agent Guide (`contracts/`)

Scoped layering rules and verification commands for `gitslice.io/gitslice/contracts`.

- **Module boundaries (`contracts/boundary_test.go` + CI `dependency-boundaries`):** never import `server`, `cli`, `client`, `vfs`, `codeintel`, Cobra, grpc-gateway, DB/cloud SDKs (`database/sql`, `pgx`, `aws-sdk-go-v2`), or production `os/exec`.
- **Stdlib-only leaves:** keep these 8 leaf packages 100% stdlib-only: `checks`, `clientversion`, `codesearch`, `intents`, `keylock`, `rpclimits`, `secretmask`, and `usernames`.
- **Intra-module layering:** keep `contracts/merge` free of `proto/` and sibling `contracts/*` imports, and keep protocol leaves (`mcpserver`, `edgeclient`) unimported by sibling `contracts` packages.
- **YAML strict decoding:** never re-implement alias-bomb protection or strict YAML decoding — delegate to `gitslicecfg.DecodeNodeStrict` and `gitslicecfg.CloneNodeWithoutAliases` (`TestYAMLStrictDecodeSingleSourceOfTruth`).

## Scoped Test Command

Run from `gitslice/src/`:

```bash
(cd contracts && GOWORK=off go test -count=1 ./...)
```
