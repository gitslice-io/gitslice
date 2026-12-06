# The image the Gitslice source's Go checks run in (.gitslice/automations.yaml):
# the Go toolchain with every module the build and tests need. A CI daemon
# builds it from this file, go.mod and go.sum, and reuses it until one of them
# changes (design/31_ci_daemon.md). The web app's checks have their own image
# (web/ci/Dockerfile).
FROM golang:1.24.1-bookworm

# Checks run as the CI daemon's user, whoever that is on its machine, so
# everything they write goes to world-writable places: HOME, and /cache, where
# the checks mount their persistent Go build cache.
ENV GOCACHE=/cache/go-build \
    GOTOOLCHAIN=local \
    HOME=/home/ci
RUN mkdir -p /home/ci /cache/go-build && chmod 1777 /home/ci /cache /cache/go-build

# Checks run without network, so every module they import is here.
WORKDIR /deps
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
RUN go mod download all \
 && (cd proto && GOWORK=off go mod download) \
 && (cd core && GOWORK=off go mod download) \
 && (cd vfs && GOWORK=off go mod download) \
 && (cd client && GOWORK=off go mod download) \
 && (cd client/fusefs && GOWORK=off go mod download) \
 && (cd client/nfsfs && GOWORK=off go mod download) \
 && (cd contracts && GOWORK=off go mod download) \
 && (cd server && GOWORK=off go mod download) \
 && (cd cli && GOWORK=off go mod download) \
 && chmod -R a+rX "$(go env GOMODCACHE)"

# Install pinned buf CLI and Go protoc plugins into /usr/local/bin so proto
# lint, format, and Go stub drift checks run offline inside this image.
COPY ci/proto/versions.env ci/proto/install-tools.sh ./ci/proto/
RUN chmod +x ./ci/proto/install-tools.sh \
 && GOCACHE=/tmp/go-build-proto ./ci/proto/install-tools.sh /usr/local/bin \
 && rm -rf /tmp/go-build-proto \
 && chmod -R a+rX "$(go env GOMODCACHE)"

ENV GOWORK=off

WORKDIR /workspace
