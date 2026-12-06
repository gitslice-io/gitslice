export const configExamples: Record<string, string> = {
  agent: `version: 1
harnesses: [claude, codex, agy]
guides:
  - docs/architecture.md
ignore:
  - "**/*.pb.go"
  - "web/dist/**"
verify:
  - name: unit
    run: "go test ./internal/..."
skills:
  - .agents/skills
mcp:
  enabled: true
  endpoint: stdio`,

  automations: `version: 1
defaults:
  image: golang:1.24
  required: true
  timeout: "15m"
  cache: ["/go/pkg/mod"]
  env:
    CGO_ENABLED: "0"

services:
  postgres:
    image: postgres:16
    env:
      POSTGRES_HOST_AUTH_METHOD: trust
    ready: "pg_isready -U postgres -h 127.0.0.1"
    ready_timeout: "45s"

automations:
  unit:
    description: Go unit tests
    on: [changeset.created, changeset.updated]
    paths: ["**/*.go", "**/go.mod", "**/go.sum"]
    action:
      bash:
        run: "go test ./..."

  e2e:
    description: Postgres integration suite
    on: [changeset.created, changeset.updated]
    paths: ["**/*.go", "migrations/**"]
    action:
      bash:
        services: [postgres]
        run: 'DATABASE_URL="postgres://postgres@postgres:5432/postgres?sslmode=disable" go test ./tests/...'

  deploy:
    description: Manual production deploy with confirmation
    on: [manual]
    inputs:
      env:
        type: choice
        required: true
        default: staging
        options: [staging, prod]
    manual:
      roles: [admin, writer]
      require_human: true
      confirm: "Deploy main to this environment?"
    secrets: [DEPLOY_TOKEN]
    network: [api.example.com]
    concurrency_group: prod-deploy
    concurrency: collapse-queued
    timeout: 15m
    action:
      bash:
        runtime: go
        size: standard-1
        checkout: folder
        run: ./scripts/deploy.sh "$INPUT_ENV"`,

  hooks: `version: 1
hooks:
  - name: format-go
    events: [pre-create, pre-modify]
    paths: ["**/*.go"]
    run: 'gofmt -w $GS_CHANGED_FILES'
    timeout: "30s"
    autofix: true

  - name: commit-msg-format
    events: [commit-msg]
    run: 'printf "%s" "$GS_MESSAGE" | grep -qE "^(feat|fix|docs|chore): "'
    timeout: "10s"`,

  merge: `version: 1
rules:
  - paths: ["go.sum", "**/go.sum"]
    merge: union

  - paths: ["**/*.pb.go"]
    merge: newest

  - paths: ["**/pnpm-lock.yaml"]
    merge: recheck
    recheck: ["web-build"]
    recheck_on_base_change: true

  - paths: ["**/package-lock.json"]
    merge: regenerate:regen-lockfile
    command: "npm install --package-lock-only"

  - paths: ["migrations/**"]
    merge: fail

  - paths: ["strict/**"]
    merge: line

  - paths: ["**"]
    merge: ast
    recheck: ["unit"]`,

  owners: `version: 1
require_human_review_for_agents: true
protect_agent_harness: true
owners:
  - paths: ["proto/**", "api/**"]
    owners: ["@acme/api-owners", "alice"]
    require: 2
    require_human: 1

  - paths: ["**"]
    owners: ["@acme/maintainers"]
    require: 1`,

  slice: `# /acme/.gitslice/slices/billing.yaml
version: 1
description: Billing service and shared money library
paths:
  - /acme/services/billing
  - /acme/libs/money
mirror:
  mode: push
  url: https://github.com/acme/billing.git
  branch: main
  token_secret: GITHUB_MIRROR_TOKEN
  mirror_changesets: true
  open_pull_requests: true
  pr_identity: author`
};
