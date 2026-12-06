# Multi-stage build for the gitslice core server (cmd/gitslice-server).
#
# The binary is a pure-Go, CGO-free static binary running on debian:bookworm-slim
# with git (required by internal/gitcompat) and ca-certificates (needed for TLS
# to Neon, Cloudflare R2, and Clerk).
#
# On Cloud Run the server multiplexes gRPC + Connect + REST on a single port
# via h2c (see server.NewCombinedGRPCGatewayHandler). Bind it to 0.0.0.0 on the
# Cloud Run container port by setting GITSLICE_GRPC_ADDR=0.0.0.0:8080 and
# deploying with HTTP/2 enabled (see cloudbuild.yaml and ops/automation/).

# ----- build stage -----
FROM golang:1.24 AS build
WORKDIR /src

# Cache module downloads first.
COPY go.work go.mod go.sum ./
COPY proto/go.mod proto/go.sum ./proto/
COPY core/go.mod core/go.sum ./core/
COPY vfs/go.mod vfs/go.sum ./vfs/
COPY client/go.mod client/go.sum ./client/
COPY client/fusefs/go.mod client/fusefs/go.sum ./client/fusefs/
COPY client/nfsfs/go.mod client/nfsfs/go.sum ./client/nfsfs/
COPY contracts/go.mod contracts/go.sum ./contracts/
COPY server/go.mod server/go.sum ./server/
COPY cli/go.mod cli/go.sum ./cli/
RUN (cd server && GOWORK=off go mod download) && go mod download

COPY . .

# CGO_ENABLED=0 for a fully static binary; trim symbols to shrink the image.
ENV CGO_ENABLED=0 GOOS=linux
RUN go build -trimpath -ldflags="-s -w" -o /out/gitslice-server ./cmd/gitslice-server

# ----- runtime stage -----
# The git smart-HTTP handler shells out to `git` and `git http-backend` (see
# internal/gitcompat), so the runtime image needs a real git install. Distroless
# ships no git, so use a minimal Debian base with git + ca-certificates (the
# latter is needed for TLS to Neon, R2, and Clerk).
FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends git ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 65532 nonroot \
 && useradd --uid 65532 --gid 65532 --home-dir /home/nonroot --create-home --shell /usr/sbin/nologin nonroot \
 && mkdir -p /var/cache/gitslice/git \
 && chown -R 65532:65532 /var/cache/gitslice
COPY --from=build /out/gitslice-server /usr/local/bin/gitslice-server

USER 65532:65532
ENV HOME=/home/nonroot

# Documented default; cloudbuild.yaml sets the real value. Cloud Run injects
# PORT=8080 by default and routes to the --port we configure (also 8080).
ENV GITSLICE_GRPC_ADDR=0.0.0.0:8080
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/gitslice-server"]
