# Protobuf Agent Guide (`proto/`)

Scoped rules for `gitslice.io/gitslice/proto` (`proto/core/v1` API and `proto/config/{v1,v2}` `.gitslice/*.yaml` schemas).

- **Pure leaf & wire compatibility:** `proto/` must have zero internal Gitslice imports and preserve `WIRE_JSON` backwards compatibility (enforced by `buf breaking` in CI).
- **Never hand-edit generated stubs:** do not edit `*.pb.go` or `*.connect.go` by hand. Follow [../.agents/skills/proto-change/SKILL.md](../.agents/skills/proto-change/SKILL.md) and run from `gitslice/src/`:
  ```bash
  make proto-fmt && make proto-lint && make proto
  (cd server && GOWORK=off go generate .)
  ```
- **Cross-slice regeneration caveat:** `make proto` only regenerates `../web/src/gen`, `../web/src/routes/doc/configReferenceData.generated.ts`, and `../workers/edge-cache/src/gen` when sibling `../web` and `../workers` directories exist (e.g. inside `gitslice/home`).
