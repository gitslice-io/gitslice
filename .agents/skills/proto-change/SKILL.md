---
name: proto-change
description: Regenerate Go gRPC/Connect stubs, server Connect adapters, and web TypeScript descriptors after editing proto/core/v1/*.proto or proto/config/v1/*.proto.
---

# Protobuf Change Checklist

Use this skill whenever editing `proto/core/v1/*.proto` or `proto/config/v1/*.proto`. Never hand-edit generated `.pb.go` or `web/src/gen/**` files.

## 1. Edit Canonical `.proto` Sources

- API RPCs & messages live in `proto/core/v1/*.proto`.
- `.gitslice/*.yaml` config schemas live in `proto/config/v1/*.proto`.
- Preserve wire compatibility (never reuse or renumber field tags).

## 2. Regenerate All Stubs & Adapters

Run from `gitslice/`:

```bash
# Regenerates Go protobuf/gRPC/Connect stubs, proto/config/v1 Go stubs,
# web/src/routes/doc/configReferenceData.generated.ts, and web/src/gen/ TypeScript descriptors.
make proto

# Regenerates server/connect_adapters_gen.go
go generate ./server
```

If invoking `protoc` directly (equivalent to `make proto`):

```bash
protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative --go-grpc_opt=require_unimplemented_servers=false proto/core/v1/*.proto
protoc --go_out=. --go_opt=paths=source_relative proto/config/v1/*.proto
protoc --connect-go_out=. --connect-go_opt=paths=source_relative proto/core/v1/*.proto
mkdir -p web/src/gen
protoc --plugin=protoc-gen-es="$PWD/web/node_modules/.bin/protoc-gen-es" --es_out=web/src/gen --es_opt=target=ts proto/core/v1/*.proto
```

## 3. Sync Downstream Surfaces

- **Web types:** if new `proto/core/v1` types are used by the web UI, export aliases in `web/src/api/types.ts` / `web/src/api/types/*.ts`.
- **Config validation:** if `proto/config/v1/*.proto` changed, update `internal/configvalidate/` (`convert.go`, `validate.go`, `validate_test.go`) and document the config in `web/src/routes/doc/` (`TestSupportedConfigsAreDocumentedInWebDocs`).
- **Design docs:** update the corresponding `design/*.md` (e.g. `design/03_core_api.md`).

## 4. Verify

```bash
go build ./cmd/...
go test -count=1 ./server ./service ./internal/configvalidate
(cd web && pnpm run build && TZ=UTC pnpm test)
```
