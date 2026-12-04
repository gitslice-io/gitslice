# The image the web app's checks run in (web/.gitslice/checks.yaml): Node and
# pnpm with the app's dependencies installed in /deps/node_modules. A CI daemon
# builds it from this file and the package files, and reuses it until one of
# them changes (design/31_ci_daemon.md).
FROM node:22-bookworm

# Install pnpm globally rather than via corepack so checks running as a non-root
# CI user with HOME=/home/ci never try to download pnpm at runtime.
RUN npm install -g pnpm@11.5.0 && rm -rf /root/.npm

# Checks run as the CI daemon's user; give it a HOME it can write.
ENV HOME=/home/ci
ENV pnpm_config_verify_deps_before_run=false
RUN mkdir -p /home/ci && chmod 1777 /home/ci

WORKDIR /deps
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile --store-dir /tmp/pnpm-store && rm -rf /tmp/pnpm-store
# tsc -b and vite keep their caches inside node_modules; let the check's user
# write them. Each run writes to its own container layer.
RUN cd node_modules && mkdir -p .tmp .vite && chmod 1777 . .tmp .vite

WORKDIR /workspace
