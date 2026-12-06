import { Link } from "@tanstack/react-router";

import { actionTypeRows, apiRows, bashRuntimeRows, fieldRows } from "./AutomationsDocData";
import {
  BulletPoint,
  CommandBlock,
  DocLink,
  DocSectionCard,
  DocTable,
  InlineCode,
  PageHeader,
  docTextLinkClass
} from "./DocParts";

export function AutomationsDoc() {
  return (
    <div>
      <PageHeader
        description="Define CI checks, folder workflows, and secure manual runbooks in .gitslice/automations.yaml — running on self-hosted runners, Cloudflare Containers, or Cloudflare Workers."
        section="automations"
        title="Automations & CI"
      />

      <DocSectionCard id="how-automations-work" title="How automations work">
        <ul className="space-y-2.5">
          <BulletPoint label="Committed beside your code:">
            Put <InlineCode>.gitslice/automations.yaml</InlineCode> in any folder. Changes in that
            folder or below it evaluate its automations and those of every ancestor folder,
            regardless of which slice authored the change. Inspect effective automations, checks,
            owners, and secrets with <InlineCode>gs policy</InlineCode> or the folder{" "}
            <span className="font-semibold text-zinc-950 dark:text-zinc-50">Policy</span> drawer in
            the web UI.
          </BulletPoint>
          <BulletPoint label="Secure manual runbooks:">
            Add <InlineCode>manual</InlineCode> to <InlineCode>on</InlineCode> with typed{" "}
            <InlineCode>inputs</InlineCode> and optional <InlineCode>manual.roles</InlineCode>,{" "}
            <InlineCode>manual.require_human</InlineCode>, and{" "}
            <InlineCode>manual.confirm</InlineCode> guards. Admins can expose safe, locked-down
            capabilities (such as <InlineCode>deploy-staging</InlineCode>) to writers or agents
            without ever handing them raw credentials.
          </BulletPoint>
          <BulletPoint label="Trusted landed definitions:">
            Gitslice always loads <InlineCode>.gitslice/automations.yaml</InlineCode> and referenced
            scripts from the head of the target ref (<InlineCode>refs/global/main</InlineCode>),
            never from an unsubmitted changeset. Any edit under <InlineCode>.gitslice/</InlineCode>{" "}
            requires approval from an account owner or admin.
          </BulletPoint>
        </ul>
        <p>Choose from five action types depending on where and how the workflow should run:</p>
        <DocTable
          ariaLabel="Automation action types"
          firstColMono
          head={["Action", "Runs on", "Best for"]}
          rows={actionTypeRows}
        />
      </DocSectionCard>

      <DocSectionCard id="automations-yaml" title="Write an automations.yaml">
        <CommandBlock
          label="automations.yaml example"
          lang="yaml"
          title="services/billing/.gitslice/automations.yaml"
        >{`version: 1
automations:
  deploy-staging:
    description: Deploy the billing service to staging
    on: [manual]
    manual:
      roles: [admin, writer]
      require_human: true
      confirm: "Deploy billing service to staging?"
    inputs:
      version:
        type: string
        required: true
        description: Release tag or commit SHA
        pattern: "^[a-zA-Z0-9._-]+$"
      region:
        type: choice
        options: [us-central1, europe-west1]
        default: us-central1
      dry_run:
        type: boolean
        default: false
    secrets: [CLOUDFLARE_API_TOKEN]
    network: [api.cloudflare.com]        # http-gate: sealed placeholder unwrapped at egress
    concurrency: serial
    timeout: 10m
    action:
      bash:
        runtime: cloud                   # base | node | python | go | cloud
        size: basic                      # lite | basic | standard-1 | standard-2
        checkout: folder                 # none | folder | account
        run: |
          echo "Deploying $INPUT_VERSION to $INPUT_REGION (dry_run=$INPUT_DRY_RUN)"
          curl -fsS -H "Authorization: Bearer $CLOUDFLARE_API_TOKEN" \\
            https://api.cloudflare.com/client/v4/user/tokens/verify

  notify:
    on: [push]
    refs: [main]
    paths: ["**/*.go", "!**/*_test.go"]
    secrets: [DEPLOY_TOKEN, DEPLOY_HMAC]
    action:
      http:
        url: https://deploy.example.com/hooks/billing
        headers:
          Authorization: "Bearer \${{ secrets.DEPLOY_TOKEN }}"
        sign: DEPLOY_HMAC                # X-Gitslice-Signature-256: sha256=<hex>`}</CommandBlock>
        <p>
          For <InlineCode>http</InlineCode> actions with <InlineCode>sign</InlineCode> set, Gitslice
          sends <InlineCode>X-Gitslice-Signature-256</InlineCode> formatted as{" "}
          <InlineCode>sha256=&lt;hex&gt;</InlineCode> (HMAC-SHA256 of the raw request body keyed by
          the named <DocLink section="secrets">secret</DocLink>), along with{" "}
          <InlineCode>X-Gitslice-Event-ID</InlineCode> so receivers can deduplicate retries.
        </p>
        <DocTable
          ariaLabel="automations.yaml fields"
          firstColMono
          head={["Field", "Meaning"]}
          rows={fieldRows}
        />
      </DocSectionCard>

      <DocSectionCard id="bash-containers" title="Bash automations on Cloudflare Containers">
        <p>
          A <InlineCode>bash</InlineCode> action runs inline <InlineCode>run:</InlineCode> commands
          or a <InlineCode>script:</InlineCode> under <InlineCode>.gitslice/</InlineCode> inside a
          fresh, single-run Cloudflare Container destroyed immediately upon exit. Inputs are passed
          strictly as data (<InlineCode>$INPUT_&lt;UPPER_SNAKE&gt;</InlineCode> and{" "}
          <InlineCode>$GITSLICE_EVENT_FILE</InlineCode>), never text-interpolated into shell source.
        </p>
        <DocTable
          ariaLabel="bash container runtimes"
          firstColMono
          head={["Runtime", "Preinstalled tools"]}
          rows={bashRuntimeRows}
        />
        <ul className="mt-4 space-y-2.5">
          <BulletPoint label="Three egress modes:">
            Omit <InlineCode>network</InlineCode> for <strong>offline</strong> execution (no public
            internet). Specify <InlineCode>network: [hosts...]</InlineCode> for{" "}
            <strong>http-gate</strong> (default): Cloudflare disables direct internet and intercepts
            HTTPS through <InlineCode>Gate</InlineCode>, unsealing <InlineCode>$SECRET</InlineCode>{" "}
            placeholders only for allowlisted hosts so raw secrets never enter container RAM. Use{" "}
            <InlineCode>egress: direct</InlineCode> + <InlineCode>reveal: [SECRET]</InlineCode> for
            non-HTTP TCP/gRPC CLIs such as <InlineCode>psql</InlineCode>,{" "}
            <InlineCode>ssh</InlineCode>, <InlineCode>kubectl</InlineCode>,{" "}
            <InlineCode>aws</InlineCode>, or <InlineCode>gcloud</InlineCode>.
          </BulletPoint>
          <BulletPoint label="Secrets as env vars and tmpfs files:">
            Every declared secret is injected as <InlineCode>$NAME</InlineCode> and written to an
            in-memory file at <InlineCode>$GITSLICE_SECRETS_DIR/&lt;NAME&gt;</InlineCode> (
            <InlineCode>/run/secrets/&lt;NAME&gt;</InlineCode>, mode <InlineCode>0400</InlineCode>),
            making multi-line credentials such as GCP service account JSON or SSH private keys clean
            to pass via <InlineCode>--key-file</InlineCode> or <InlineCode>-i</InlineCode>. All log
            output is scrubbed of secret values in both the dispatcher and the server.
          </BulletPoint>
          <BulletPoint label="Helper CLI inside the container:">
            Use <InlineCode>gs-auto check create|update</InlineCode>,{" "}
            <InlineCode>gs-auto state get|set</InlineCode>,{" "}
            <InlineCode>gs-auto set-output &lt;key&gt; &lt;value&gt;</InlineCode>,{" "}
            <InlineCode>gs-auto set-details-url &lt;url&gt;</InlineCode>, and{" "}
            <InlineCode>gs-auto artifact upload|download|list</InlineCode> without exposing the run
            token to shell code.
          </BulletPoint>
        </ul>
        <CommandBlock
          label="direct-egress database migration example"
          lang="yaml"
          title="services/billing/.gitslice/automations.yaml"
        >{`version: 1
automations:
  migrate-staging-db:
    description: Apply SQL migrations to staging Postgres
    on: [manual]
    manual:
      roles: [admin]
      require_human: true
      confirm: "Apply pending SQL migrations to staging?"
    secrets: [STAGING_DATABASE_URL]
    reveal: [STAGING_DATABASE_URL]
    egress: direct
    concurrency: serial
    timeout: 15m
    action:
      bash:
        runtime: cloud
        script: scripts/migrate.sh`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="check-actions" title="CI checks, Dockerfile builds & services">
        <p>
          CI checks are standard <InlineCode>action.bash</InlineCode> automations in{" "}
          <InlineCode>&lt;folder&gt;/.gitslice/automations.yaml</InlineCode> using file-level{" "}
          <InlineCode>defaults:</InlineCode>, <InlineCode>services:</InlineCode>, and{" "}
          <InlineCode>required: true</InlineCode>. Setting <InlineCode>required: true</InlineCode>{" "}
          on a changeset <InlineCode>action.bash</InlineCode> automation projects a patchset check (
          <InlineCode>queued</InlineCode> → <InlineCode>running</InlineCode> →{" "}
          <InlineCode>passed</InlineCode>/<InlineCode>failed</InlineCode>), gates{" "}
          <InlineCode>gs submit</InlineCode> with fast-fail inline log tails, reuses passing results
          automatically when a stacked changeset restacks to the exact same repository tree, and
          runs locally with <InlineCode>gs ci</InlineCode>:
        </p>
        <CommandBlock label="unified CI automation example" lang="yaml" title=".gitslice/automations.yaml">{`version: 1
defaults:
  required: true
  timeout: 20m
  cache: ["/cache/go-build"]
  build:
    dockerfile: ci/Dockerfile
    context: "."
    inputs: [go.mod, go.sum]
services:
  postgres:
    image: postgres:16-alpine
    env: { POSTGRES_HOST_AUTH_METHOD: trust }
    ready: "pg_isready -U postgres -h 127.0.0.1"
automations:
  unit:
    on: [changeset.created, changeset.updated, manual]
    paths: ["**/*.go"]
    action:
      bash:
        run: go test ./...
  e2e:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        services: [postgres]
        run: DATABASE_URL="postgres://postgres@postgres:5432/postgres?sslmode=disable" go test ./tests/...`}</CommandBlock>
        <ul className="space-y-2.5">
          <BulletPoint
            label={
              <>
                Shared <InlineCode>defaults:</InlineCode> vs. per-automation fields:
              </>
            }
          >
            <InlineCode>required</InlineCode>, <InlineCode>image</InlineCode>,{" "}
            <InlineCode>build</InlineCode>, <InlineCode>setup</InlineCode>,{" "}
            <InlineCode>env</InlineCode>, <InlineCode>network</InlineCode>,{" "}
            <InlineCode>timeout</InlineCode>, <InlineCode>cache</InlineCode>,{" "}
            <InlineCode>memory</InlineCode>, and <InlineCode>cpus</InlineCode> can be shared under{" "}
            <InlineCode>defaults:</InlineCode> or overridden per automation (explicit{" "}
            <InlineCode>runs_on</InlineCode> jobs do not inherit container{" "}
            <InlineCode>defaults</InlineCode>). <InlineCode>paths</InlineCode>,{" "}
            <InlineCode>working_dir</InlineCode>, <InlineCode>include</InlineCode>, and{" "}
            <InlineCode>description</InlineCode> are per-automation only (not valid under{" "}
            <InlineCode>defaults</InlineCode>).
          </BulletPoint>
          <BulletPoint label="Dockerfile build caching & sidecar services:">
            Use <InlineCode>build:</InlineCode> (mutually exclusive with{" "}
            <InlineCode>image:</InlineCode>) to build check images from source; only the Dockerfile
            and listed <InlineCode>inputs</InlineCode> are hashed and cached until they change (the
            runner keeps the two newest images per Dockerfile). Top-level{" "}
            <InlineCode>services:</InlineCode> start fresh sidecar containers on a private per-run
            Docker/Podman network reachable by service name, waiting for each{" "}
            <InlineCode>ready</InlineCode> probe before the check begins.
          </BulletPoint>
          <BulletPoint label="Secretless contributor runs & self-hosted runners:">
            Patchsets from <InlineCode>contributor</InlineCode>-role members (or non-admins editing{" "}
            <InlineCode>.gitslice/</InlineCode>) run without secrets until approved with{" "}
            <InlineCode>gs auto allow [changeset]</InlineCode>. Containerized checks run on your
            account or slice&apos;s <DocLink section="runners">self-hosted runners</DocLink> (
            <InlineCode>gs runner install</InlineCode>) with folder secrets from{" "}
            <DocLink section="secrets">Secrets</DocLink>.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="worker-scripts" title="Worker scripts">
        <p>
          A worker automation is a standard JavaScript ES module stored under{" "}
          <InlineCode>.gitslice/</InlineCode>. It may import sibling modules from the same{" "}
          <InlineCode>.gitslice</InlineCode> folder and has standard Web APIs (
          <InlineCode>fetch</InlineCode>, <InlineCode>crypto.subtle</InlineCode>,{" "}
          <InlineCode>URL</InlineCode>), with no external npm packages.
        </p>
        <CommandBlock
          label="automation worker script example"
          lang="javascript"
          title="services/billing/.gitslice/scripts/ci.js"
        >{`export default {
  async onEvent(event, gs) {
    const check = await gs.checks.create({ name: "ci", status: "queued" });
    await fetch("https://api.github.com/repos/acme/ci/actions/workflows/ci.yml/dispatches", {
      method: "POST",
      headers: { Authorization: \`Bearer \${gs.secret("GH_TOKEN")}\` },
      body: JSON.stringify({
        ref: "main",
        inputs: {
          commit: event.changeset.commit_id,
          callback: gs.callbackUrl(),
        },
      }),
    });
    await gs.state.set({ checkId: check.id });
    gs.waitForCallback();
  },

  async onCallback(request, gs) {
    const body = await request.json();
    const { checkId } = await gs.state.get();
    await gs.checks.update(checkId, {
      status: body.passed ? "passed" : "failed",
      summary: body.summary,
    });
    gs.finish();
  },
};`}</CommandBlock>
        <DocTable
          ariaLabel="worker script API"
          firstColMono
          head={["API", "Purpose"]}
          rows={apiRows}
        />
      </DocSectionCard>

      <DocSectionCard id="reusable-templates" title="Reusable automation templates">
        <p>
          Publish a reusable template in any regular folder outside{" "}
          <InlineCode>.gitslice/</InlineCode> as a standalone{" "}
          <InlineCode>&lt;name&gt;.yaml</InlineCode> file (with any relative{" "}
          <InlineCode>bash.script</InlineCode> or <InlineCode>worker</InlineCode> files beside it).
          Because standalone templates cannot attach to events on their own, editing them does not
          require <InlineCode>.gitslice/</InlineCode> admin approval. Callers invoke a template with{" "}
          <InlineCode>action.uses</InlineCode>, pass static or interpolated parameters via{" "}
          <InlineCode>with</InlineCode>, and bind folder secrets by name or slot mapping. Unbound
          template inputs automatically appear on the caller&apos;s manual Run modal and CLI prompt.
        </p>
        <CommandBlock label="template and caller example" lang="yaml" title="deploy-cloudrun.yaml + automations.yaml">{`# /acme/platform/templates/deploy-cloudrun.yaml  (standalone reusable template, outside .gitslice/)
version: 1
description: Deploy a service to Google Cloud Run
inputs:
  service: { type: string, required: true }
  region:  { type: choice, options: [us-central1, europe-west1], default: us-central1 }
  image:   { type: string, required: true }
secrets: [GCP_SA_KEY]
reveal: [GCP_SA_KEY]
egress: direct
action:
  bash:
    runtime: cloud
    run: |
      gcloud auth activate-service-account --key-file="$GITSLICE_SECRETS_DIR/GCP_SA_KEY"
      gcloud run deploy "$INPUT_SERVICE" --region="$INPUT_REGION" --image="$INPUT_IMAGE"
      gs-auto set-output service_url "https://$INPUT_SERVICE.run.app"

# /acme/services/billing/.gitslice/automations.yaml  (caller)
version: 1
automations:
  deploy-prod:
    on: [manual]
    manual: { roles: [admin], require_human: true, confirm: "Deploy billing to prod?" }
    secrets:
      GCP_SA_KEY: BILLING_PROD_GCP_KEY     # template slot -> caller folder secret
    reveal: [BILLING_PROD_GCP_KEY]         # caller explicitly grants reveal + direct egress
    egress: direct
    action:
      uses: /acme/platform/templates/deploy-cloudrun # same-account live; cross-account must pin @v1.0.0 or @sha256:...
      with:
        service: billing-api               # bound here; "region" and "image" stay promptable inputs`}</CommandBlock>
        <ul className="space-y-2.5">
          <BulletPoint label="Pinning rules:">
            Same-account references may omit a version pin to follow the caller&apos;s tree live, or
            pin <InlineCode>@&lt;slice-tag&gt;</InlineCode> /{" "}
            <InlineCode>@sha256:&lt;commit&gt;</InlineCode>. Cross-account references must always
            pin an immutable public slice tag or commit SHA. To publish a versioned template for
            other accounts, expose its folder in a public slice and cut an immutable tag with{" "}
            <InlineCode>gs tag create v1.0.0</InlineCode>, then inspect it with{" "}
            <InlineCode>
              gs auto inspect /&lt;account&gt;/&lt;folder&gt;/&lt;name&gt;@v1.0.0
            </InlineCode>
            .
          </BulletPoint>
          <BulletPoint label="Caller-bounded security ceilings:">
            Secrets always resolve from the caller&apos;s folder (never the template&apos;s). A
            template cannot reveal secrets, use <InlineCode>egress: direct</InlineCode>, or exceed
            the caller&apos;s explicit <InlineCode>timeout</InlineCode> without caller opt-in.
            Cross-account callers must also allowlist every host the template declares in{" "}
            <InlineCode>network</InlineCode>.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="official-templates" title="Official first-party automations">
        <p>
          The public{" "}
          <Link
            className={docTextLinkClass}
            params={{ account: "gitslice", slice: "automations" }}
            to="/slices/$account/$slice"
          >
            gitslice/automations
          </Link>{" "}
          slice publishes ready-to-use standalone integration templates pinned by immutable tags.
          Every template runs exclusively with sealed secrets through HTTP-Gate (no{" "}
          <InlineCode>reveal</InlineCode> or <InlineCode>egress: direct</InlineCode> required).
        </p>
        <DocTable
          ariaLabel="Official first-party automation templates"
          firstColMono
          head={["Template", "Secret, network & outputs"]}
          rows={[
            [
              "/gitslice/automations/slack-notify@v2.0.0",
              "Secret: SLACK_WEBHOOK_PATH · Host: hooks.slack.com · Output: delivered"
            ],
            [
              "/gitslice/automations/github-dispatch@v2.0.0",
              "Secret: GITHUB_TOKEN · Host: api.github.com · Outputs: dispatched_url, mode"
            ],
            [
              "/gitslice/automations/github-actions-ci@v2.0.0",
              "Secret: GITHUB_TOKEN · Host: api.github.com · Outputs: git_sha, repo, ref, outcome, total_checks, failed_checks"
            ],
            [
              "/gitslice/automations/validate-config@v2.0.0",
              "Secret: none · Hosts: gitslice.io, api.gitslice.io · Outputs: gs_version, severity, target"
            ],
            [
              "/gitslice/automations/linear-sync@v2.0.0",
              "Secret: LINEAR_API_KEY · Host: api.linear.app · Outputs: issue_keys, issue_urls, synced_count"
            ],
            [
              "/gitslice/automations/vercel-deploy@v2.0.0",
              "Secret: VERCEL_DEPLOY_HOOK_PATH · Host: api.vercel.com · Outputs: job_id, job_state"
            ],
            [
              "/gitslice/automations/cloudflare-deploy@v2.0.0",
              "Secret: CLOUDFLARE_API_TOKEN · Hosts: api.cloudflare.com, registry.npmjs.org · Outputs: version_id, deployment_url"
            ]
          ]}
        />
        <CommandBlock label="first-party catalog examples" lang="yaml" title=".gitslice/automations.yaml">{`# Inspect any template's full input schema, secrets, hosts, and tags:
#   gs auto inspect /gitslice/automations/slack-notify@v2.0.0

version: 1
automations:
  # 1. Slack notification on push (SLACK_WEBHOOK_PATH = path after https://hooks.slack.com/services/)
  notify-slack:
    on: [push]
    secrets: [SLACK_WEBHOOK_PATH]
    network: [hooks.slack.com]
    action:
      uses: /gitslice/automations/slack-notify@v2.0.0
      with:
        status: success
        include_files: true

  # 2. Trigger a GitHub Actions workflow on tag creation
  trigger-gh-release:
    on: [tag.created]
    secrets: [GITHUB_TOKEN]
    network: [api.github.com]
    action:
      uses: /gitslice/automations/github-dispatch@v2.0.0
      with:
        owner: acme
        repo: app-mirror
        mode: workflow_dispatch
        workflow: release.yml
        ref: main

  # 3. Sync Linear issues (e.g. ENG-123) mentioned in changesets
  linear-on-submit:
    on: [changeset.submitted]
    secrets: [LINEAR_API_KEY]
    network: [api.linear.app]
    action:
      uses: /gitslice/automations/linear-sync@v2.0.0
      with:
        team_prefix: ENG
        target_state: Done

  # 4. Trigger Vercel deploy hook (VERCEL_DEPLOY_HOOK_PATH = path after .../integrations/deploy/)
  deploy-frontend:
    on: [push]
    paths: [web/**]
    secrets: [VERCEL_DEPLOY_HOOK_PATH]
    network: [api.vercel.com]
    action:
      uses: /gitslice/automations/vercel-deploy@v2.0.0
      with:
        project_url: https://app.acme.com

  # 5. Build and deploy a Cloudflare Worker with wrangler in the node container runtime
  deploy-worker:
    on: [push, manual]
    secrets: [CLOUDFLARE_API_TOKEN]
    network: [api.cloudflare.com, registry.npmjs.org]
    action:
      uses: /gitslice/automations/cloudflare-deploy@v2.0.0
      with:
        account_id: "0123456789abcdef0123456789abcdef"
        directory: worker
        build_command: npm run build
        environment: production`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="pipelines" title="Multi-step pipelines">
        <p>
          Chain up to 20 sequential steps with <InlineCode>action.steps</InlineCode>. Each step can
          invoke a reusable template (<InlineCode>uses</InlineCode>) or run inline{" "}
          <InlineCode>bash</InlineCode>, <InlineCode>worker</InlineCode>, or{" "}
          <InlineCode>http</InlineCode> actions. Steps emit
          outputs via <InlineCode>gs-auto set-output</InlineCode> (bash) or{" "}
          <InlineCode>gs.setOutput</InlineCode> (worker) and pass them downstream with{" "}
          <InlineCode>{"${{ steps.<id>.outputs.<key> }}"}</InlineCode>. Control error handling with{" "}
          <InlineCode>if: success</InlineCode> (default), <InlineCode>if: failure</InlineCode>, or{" "}
          <InlineCode>if: always</InlineCode>.
        </p>
        <CommandBlock label="pipeline example" lang="yaml" title="services/billing/.gitslice/automations.yaml">{`version: 1
automations:
  release:
    on: [manual]
    secrets: [GCP_SA_KEY, SLACK_WEBHOOK]
    reveal: [GCP_SA_KEY]
    egress: direct
    action:
      steps:
        - id: build
          bash:
            runtime: go
            checkout: folder
            run: |
              TAG="v$(date +%Y%m%d%H%M)"
              gs-auto set-output image "gcr.io/acme/billing:$TAG"
        - id: deploy
          uses: /acme/platform/templates/deploy-cloudrun
          with:
            service: billing-api
            image: \${{ steps.build.outputs.image }}
        - id: notify
          if: always
          http:
            url: https://hooks.slack.com/services/\${{ secrets.SLACK_WEBHOOK }}`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="inspect-run" title="Inspect, rerun, and allow">
        <CommandBlock label="automation CLI commands" lang="bash">{`gs ci                                                    # run applicable changeset checks locally
gs auto ls [folder]                                      # automations applying at a folder
gs auto validate [file|dir]                              # validate automations.yaml before uploading
gs auto inspect /acme/platform/templates/deploy-cloudrun # inspect a reusable template & tags
gs auto runs --changeset <id> [--event push]             # runs for a changeset (or --automation, --account)
gs auto show <run-id>                                    # run status, template, outputs, and pipeline steps
gs auto logs --changeset <id> [automation] --follow      # stream logs by changeset (follows collapsed runs)
gs auto logs <run-id> --tail 80 --grep FAIL              # filter or stream by explicit run ID
gs auto watch --changeset <id> [--event push] --fail-fast # watch checks or post-merge deploys via push events
gs auto watch --inbox --once --json                      # wait for the next approval/landing notification
gs auto run <id> -i version=v1.4.2 --yes --follow        # invoke a manual automation and follow logs
gs auto rerun <run-id>                                   # rerun a finished automation or check run
gs auto rerun --failed                                   # rerun all failed runs on the active changeset
gs auto allow [changeset]                                # allow folder secrets on a contributor patchset
gs auto approve-ci [changeset]                           # approve secretless CI & mirroring on an external patchset
gs auto cancel <run-id>                                  # stop a queued, running, or waiting run
gs submit --wait-all                                     # wait for all checks (not just required gates) before landing`}</CommandBlock>
        <p>
          By default, an <InlineCode>http</InlineCode> automation ends when its endpoint accepts the
          POST (its run records <InlineCode>delivered</InlineCode> in the log). To follow an outside
          job to completion, set <InlineCode>wait_for_callback: true</InlineCode> on the{" "}
          <InlineCode>http</InlineCode> action (which injects <InlineCode>callback_url</InlineCode>{" "}
          and <InlineCode>X-Gitslice-Callback-URL</InlineCode> and keeps the run{" "}
          <InlineCode>waiting</InlineCode>), or use a <InlineCode>worker</InlineCode> that passes{" "}
          <InlineCode>gs.callbackUrl()</InlineCode> and calls{" "}
          <InlineCode>gs.waitForCallback()</InlineCode>.
        </p>
      </DocSectionCard>

      <DocSectionCard id="try-before-landing" title="Try an automation before it lands">
        <CommandBlock label="trying automations" lang="bash">{`# On the server, as defined in an open changeset (one that lists secrets needs an account admin)
gs auto run <id> --from-changeset <changeset> --follow

# Locally with node, from the workspace's files, with a stand-in gs
gs auto run <id> --local --secret TOKEN=test-value --callback build-done.json`}</CommandBlock>
        <p>
          <InlineCode>--local</InlineCode> runs a worker&apos;s <InlineCode>onEvent</InlineCode>,
          then <InlineCode>onCallback</InlineCode> once per <InlineCode>--callback</InlineCode>{" "}
          file, with the same rules as Gate: https only, hosts in <InlineCode>network</InlineCode>,
          and secrets only where they cannot change a request&apos;s origin. Secrets without a{" "}
          <InlineCode>--secret</InlineCode> value stay placeholders.
        </p>
        <p>
          In the web UI, open the{" "}
          <span className="font-semibold text-zinc-950 dark:text-zinc-50">Policy</span> drawer on
          any folder to inspect effective automations, run manual runbooks through the typed input
          modal, and stream live logs.
        </p>
      </DocSectionCard>
    </div>
  );
}
