---
name: proto-change
description: Regenerate Go gRPC/Connect stubs, server Connect adapters, config reference docs, and web TypeScript descriptors with buf after editing proto/core/v1/*.proto or proto/config/{v1,v2}/*.proto.
---

# Protobuf Change Checklist

Use this skill whenever editing `proto/core/v1/*.proto` or `proto/config/{v1,v2}/*.proto`. Never hand-edit generated `.pb.go`, `.connect.go`, `server/connect_adapters_gen.go`, `web/src/routes/doc/configReferenceData.generated.ts`, `web/src/gen/**`, or `workers/edge-cache/src/gen/**` files.

## 1. Edit Canonical `.proto` Sources

- API RPCs & messages live in `proto/core/v1/*.proto`.
- `.gitslice/*.yaml` config schemas live in `proto/config/v2/*.proto` (v2 folder config, workflows, templates) and `proto/config/v1/*.proto` (slice manifests and shared governance sub-schemas).
- Preserve wire and JSON compatibility (never reuse/renumber field tags or rename fields in ways that break Connect-JSON clients; enforced in CI by `buf breaking` against `WIRE_JSON`).

## 2. Format, Lint, and Regenerate All Stubs & Adapters

Run from `gitslice/src/` (downloads the exact pinned `buf` CLI and Go protoc plugins from `ci/proto/versions.env` into `.tmp/proto-tools` automatically):

```bash
# Format and lint .proto files (also enforced by .gitslice/config.yaml hooks and CI):
make proto-fmt
make proto-lint

# Regenerates Go protobuf/gRPC/Connect stubs, proto/config/v1 Go stubs,
# ../web/src/routes/doc/configReferenceData.generated.ts,
# server/connect_adapters_gen.go, ../web/src/gen/, and ../workers/edge-cache/src/gen/ TypeScript descriptors:
make proto
```

If invoking `buf` directly (using pinned tools in `.tmp/proto-tools` or CI's `/usr/local/bin`):

```bash
PATH="$PWD/.tmp/proto-tools:$PATH" buf lint
PATH="$PWD/.tmp/proto-tools:$PATH" buf format -w
PATH="$PWD/.tmp/proto-tools:$PATH" buf generate
(cd contracts && GOWORK=off go generate ./configvalidate)
(cd server && GOWORK=off go generate .)
PATH="$PWD/.tmp/proto-tools:$PATH" buf generate --template buf.gen.web.yaml --path proto/core/v1
PATH="$PWD/.tmp/proto-tools:$PATH" buf generate --template buf.gen.workers.yaml --path proto/core/v1
```

## 3. Sync Downstream Surfaces

- **Web types:** if new `proto/core/v1` types are used by the web UI (in sibling `//gitslice/web`), export aliases in `web/src/api/types.ts` / `web/src/api/types/*.ts`.
- **Config validation:** if `proto/config/{v1,v2}/*.proto` changed, update `contracts/configvalidate/` (`convert.go`, `validate.go`, `validate_test.go`) and document the config in `web/src/routes/doc/` (`TestSupportedConfigsAreDocumentedInWebDocs`).
- **Design docs:** update the corresponding `docs/design/*.md` (e.g. `docs/design/03_core_api.md`).

## 4. Verify

```bash
make proto-lint
go build ./cmd/...
(cd server && GOWORK=off go test -count=1 . ./service)
(cd contracts && GOWORK=off go test -count=1 ./configvalidate)
(cd ../web && pnpm run build && TZ=UTC pnpm test)
```
