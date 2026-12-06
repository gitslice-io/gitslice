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
COPY go.mod go.sum ./
COPY core/go.mod core/go.sum ./core/
COPY vfs/go.mod vfs/go.sum ./vfs/
COPY client/go.mod client/go.sum ./client/
COPY client/fusefs/go.mod client/fusefs/go.sum ./client/fusefs/
COPY client/nfsfs/go.mod client/nfsfs/go.sum ./client/nfsfs/
RUN for m in proto contracts server cli; do \
      if [ ! -f "$m/go.mod" ]; then mkdir -p "$m" && printf 'module gitslice.io/gitslice/%s\n\ngo 1.24\n' "$m" > "$m/go.mod"; fi; \
    done \
 && go mod download \
 && (cd core && go mod download) \
 && (cd vfs && go mod download) \
 && (cd client && go mod download) \
 && (cd client/fusefs && go mod download) \
 && (cd client/nfsfs && go mod download) \
 && chmod -R a+rX "$(go env GOMODCACHE)"

# Install pinned buf CLI and Go protoc plugins into /usr/local/bin so proto
# lint, format, and Go stub drift checks run offline inside this image.
COPY ops/proto/versions.env ops/proto/install-tools.sh ./ops/proto/
RUN chmod +x ./ops/proto/install-tools.sh \
 && GOCACHE=/tmp/go-build-proto ./ops/proto/install-tools.sh /usr/local/bin \
 && rm -rf /tmp/go-build-proto \
 && chmod -R a+rX "$(go env GOMODCACHE)"

ENV GOWORK=off

WORKDIR /workspace
