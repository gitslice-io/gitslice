# syntax=docker/dockerfile:1

FROM node:22-alpine AS builder
WORKDIR /app

RUN npm install -g pnpm@11.5.0

COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile

COPY . .

# Build with Nitro's portable Node server preset so a single immutable image
# runs in Docker Compose or Kubernetes and reads runtime env vars at startup.
ENV NITRO_PRESET=node-server
RUN pnpm run build

FROM node:22-alpine AS runtime
WORKDIR /app

ENV NODE_ENV=production
ENV NITRO_HOST=0.0.0.0
ENV NITRO_PORT=3000

COPY --from=builder --chown=node:node /app/.output /app/.output

USER node
EXPOSE 3000

HEALTHCHECK --interval=15s --timeout=3s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:3000/healthz >/dev/null || exit 1

CMD ["node", ".output/server/index.mjs"]
