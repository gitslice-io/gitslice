#!/bin/sh
# Install the exact pinned buf CLI and Go protoc plugins declared in
# ops/proto/versions.env into a target bin directory (default: .tmp/proto-tools).
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
# shellcheck source=ops/proto/versions.env
. "$SCRIPT_DIR/versions.env"

BIN_DIR="${1:-$PWD/.tmp/proto-tools}"
mkdir -p "$BIN_DIR"

STAMP_FILE="$BIN_DIR/.versions-stamp"
WANT_STAMP="buf=${BUF_VERSION} protoc-gen-go=${PROTOC_GEN_GO_VERSION} protoc-gen-go-grpc=${PROTOC_GEN_GO_GRPC_VERSION} protoc-gen-connect-go=${PROTOC_GEN_CONNECT_GO_VERSION}"

if [ -f "$STAMP_FILE" ] \
  && [ "$(cat "$STAMP_FILE")" = "$WANT_STAMP" ] \
  && [ -x "$BIN_DIR/buf" ] \
  && [ -x "$BIN_DIR/protoc-gen-go" ] \
  && [ -x "$BIN_DIR/protoc-gen-go-grpc" ] \
  && [ -x "$BIN_DIR/protoc-gen-connect-go" ]; then
  exit 0
fi

OS="$(uname -s)"
ARCH="$(uname -m)"
case "${OS}-${ARCH}" in
  Linux-x86_64|Linux-amd64)
    ASSET="buf-Linux-x86_64"
    WANT_SHA="$BUF_SHA256_LINUX_X86_64"
    ;;
  Linux-aarch64|Linux-arm64)
    ASSET="buf-Linux-aarch64"
    WANT_SHA="$BUF_SHA256_LINUX_AARCH64"
    ;;
  Darwin-x86_64)
    ASSET="buf-Darwin-x86_64"
    WANT_SHA="$BUF_SHA256_DARWIN_X86_64"
    ;;
  Darwin-arm64|Darwin-aarch64)
    ASSET="buf-Darwin-arm64"
    WANT_SHA="$BUF_SHA256_DARWIN_ARM64"
    ;;
  *)
    printf 'install-tools.sh: unsupported platform %s-%s\n' "$OS" "$ARCH" >&2
    exit 1
    ;;
esac

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    printf 'install-tools.sh: neither sha256sum nor shasum found\n' >&2
    exit 1
  fi
}

TMP_BUF="$(mktemp "$BIN_DIR/.buf.XXXXXX")"
trap 'rm -f "$TMP_BUF"' EXIT

URL="https://github.com/bufbuild/buf/releases/download/${BUF_VERSION}/${ASSET}"
printf '==> downloading %s (%s)\n' "$ASSET" "$BUF_VERSION"
curl -fsSL "$URL" -o "$TMP_BUF"

GOT_SHA="$(sha256_file "$TMP_BUF")"
if [ "$GOT_SHA" != "$WANT_SHA" ]; then
  printf 'install-tools.sh: SHA-256 mismatch for %s\n  got:  %s\n  want: %s\n' "$ASSET" "$GOT_SHA" "$WANT_SHA" >&2
  exit 1
fi

chmod 0755 "$TMP_BUF"
mv "$TMP_BUF" "$BIN_DIR/buf"
trap - EXIT

printf '==> installing pinned Go protoc plugins into %s\n' "$BIN_DIR"
GOBIN="$BIN_DIR" go install "google.golang.org/protobuf/cmd/protoc-gen-go@${PROTOC_GEN_GO_VERSION}"
GOBIN="$BIN_DIR" go install "google.golang.org/grpc/cmd/protoc-gen-go-grpc@${PROTOC_GEN_GO_GRPC_VERSION}"
GOBIN="$BIN_DIR" go install "connectrpc.com/connect/cmd/protoc-gen-connect-go@${PROTOC_GEN_CONNECT_GO_VERSION}"

printf '%s\n' "$WANT_STAMP" > "$STAMP_FILE"
