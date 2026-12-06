import {
  BulletPoint,
  CommandBlock,
  DocLink,
  DocSectionCard,
  InlineCode,
  NextDocCard,
  PageHeader
} from "./DocParts";

const quickstartSteps = [
  {
    title: "Commit an automations.yaml file",
    description:
      "Add .gitslice/automations.yaml inside the folder you want to guard. Set required: true on any changeset action.bash automation (or under defaults) so it gates submit for changes touching matching paths, regardless of slice.",
    command: undefined,
    label: undefined
  },
  {
    title: "Attach an account runner",
    description:
      "Configure a default runner pool on the account page or via CLI. Every slice under /<account> inherits it automatically (per-slice overrides remain optional).",
    command: "gs account set-runner <account> <daemon-id>",
    label: "set account runner command"
  },
  {
    title: "Test locally, then capture a patchset",
    description:
      "Run gs ci to test pending edits locally without creating a changeset, then create a changeset and watch its checks run.",
    command: `gs ci
gs create --all --message "fix retry backoff"
gs auto runs --changeset <id>
gs auto logs --changeset <id> test --follow`,
    label: "run and inspect checks commands"
  },
  {
    title: "Inspect effective folder policy",
    description:
      "Run gs policy in any folder (or click Policy while browsing a folder in the web UI) to see inherited checks, automations, owners, secrets, and runners together.",
    command: "gs policy /acme/backend",
    label: "inspect folder policy command"
  }
];

export function ChecksDoc() {
  return (
    <div>
      <PageHeader
        description="Define build, test, and lint checks directly in .gitslice/automations.yaml. Applicable checks run automatically on every patchset, report back to the changeset, and gate submit on machines you control."
        section="checks"
        title="CI Checks"
      />

      <DocSectionCard id="how-it-works" title="How it works">
        <ul className="space-y-2.5">
          <BulletPoint label="Unified in .gitslice/automations.yaml:">
            CI checks are standard{" "}
            <DocLink section="automations">.gitslice/automations.yaml</DocLink>{" "}
            <InlineCode>action.bash</InlineCode> automations with{" "}
            <InlineCode>on: [changeset.created, changeset.updated]</InlineCode>,{" "}
            <InlineCode>required: true</InlineCode>, and shared top-level{" "}
            <InlineCode>defaults:</InlineCode> / <InlineCode>services:</InlineCode>. Each matching
            automation automatically projects a patchset check row and runs locally with{" "}
            <InlineCode>gs ci</InlineCode>.
          </BulletPoint>
          <BulletPoint label="Folder-scoped and cascading:">
            For each path a patchset modifies, every <InlineCode>.gitslice/automations.yaml</InlineCode>{" "}
            from that folder up to the account root applies. A check defined in{" "}
            <InlineCode>backend/</InlineCode> runs only when files under{" "}
            <InlineCode>backend/</InlineCode> change, and an optional <InlineCode>paths</InlineCode>{" "}
            filter narrows it further.
          </BulletPoint>
          <BulletPoint label="Per-patchset results & tree-identical reuse:">
            Every new patchset runs its applicable checks and records pass/fail against that exact
            patchset, canceling open runs on superseded patchsets. When a stacked changeset restacks
            onto its newly landed base and produces the exact same cryptographic repository tree,
            passing check runs carry forward automatically without re-running CI.
          </BulletPoint>
          <BulletPoint label="Enforced submit gates & fast-fail diagnostics:">
            Mark any changeset automation <InlineCode>required: true</InlineCode> (evaluated against
            the target ref&apos;s landed tree so draft edits cannot weaken it).{" "}
            <InlineCode>gs submit</InlineCode> streams check transitions, fails fast as soon as any
            required check fails, and prints the failing run ID and log tail inline.
          </BulletPoint>
          <BulletPoint label="One unified automation daemon:">
            Containerized checks (<InlineCode>image</InlineCode> or <InlineCode>build</InlineCode>)
            run in isolated Docker/Podman containers on your account&apos;s automation daemon pool.
            A single{" "}
            <InlineCode>gs agent start --concurrency &lt;n&gt; --account &lt;account&gt;</InlineCode>{" "}
            daemon handles both container CI checks and <InlineCode>runs_on</InlineCode> automation
            jobs.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="first-check" title="Add your first check">
        <ol className="mt-2 space-y-6">
          {quickstartSteps.map((step, index) => (
            <li className="flex gap-3.5 text-[0.9375rem] leading-7" key={step.title}>
              <span className="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-zinc-950 text-xs font-semibold tabular-nums text-white dark:bg-zinc-100 dark:text-zinc-950">
                {index + 1}
              </span>
              <div className="min-w-0 flex-1">
                <h3 className="text-[0.9375rem] font-semibold text-zinc-950 dark:text-zinc-50">
                  {step.title}
                </h3>
                <p className="mt-1 text-slate-600 dark:text-zinc-400">{step.description}</p>
                {step.command ? (
                  <CommandBlock label={step.label} lang="bash">
                    {step.command}
                  </CommandBlock>
                ) : null}
              </div>
            </li>
          ))}
        </ol>
      </DocSectionCard>

      <DocSectionCard id="checks-yaml" title="Defining CI checks in automations.yaml">
        <p>
          Place this file at <InlineCode>&lt;folder&gt;/.gitslice/automations.yaml</InlineCode>. A
          check&apos;s qualified ID is its folder path plus its automation name, such as{" "}
          <InlineCode>backend/test</InlineCode>.
        </p>
        <CommandBlock label="automations.yaml CI checks example" lang="yaml" title=".gitslice/automations.yaml">{`version: 1

# optional defaults inherited by containerized action.bash automations in this file
defaults:
  image: "golang:1.24"     # run in this container on the account's automation daemon
  required: true           # gate submit for changes matching this folder/paths
  timeout: "10m"
  cache: ["/cache/go-build"]
  setup:                   # baked once into a cached image, reused across runs
    - "apt-get update && apt-get install -y protobuf-compiler"

automations:
  test:
    on: [changeset.created, changeset.updated]
    paths: ["**/*.go"]     # optional: only run when matching paths change
    action:
      bash:
        run: "go test ./..."
  lint:
    on: [changeset.created, changeset.updated]
    required: false        # advisory check: overrides defaults.required
    action:
      bash:
        run: "golangci-lint run"
  smoke:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        run: "./scripts/smoke.sh"
        include: ["/go.mod", "/go.sum"]  # extra paths to make available (per-automation only)
        network: true                    # allow outbound network (default: denied)`}</CommandBlock>
        <ul className="space-y-2.5">
          <BulletPoint label={<InlineCode>action.bash.run</InlineCode>}>
            shell command executed via <InlineCode>sh -c</InlineCode> from the folder&apos;s working
            directory (or use <InlineCode>script</InlineCode> for a file under{" "}
            <InlineCode>.gitslice/</InlineCode>). Exit status 0 passes.
          </BulletPoint>
          <BulletPoint label={<InlineCode>required</InlineCode>}>
            set <InlineCode>required: true</InlineCode> on a changeset automation (or under{" "}
            <InlineCode>defaults</InlineCode>) so <InlineCode>gs submit</InlineCode> blocks until it
            passes for any changeset touching matching paths, regardless of authoring slice.
          </BulletPoint>
          <BulletPoint
            label={
              <>
                <InlineCode>image</InlineCode>, <InlineCode>build</InlineCode>,{" "}
                <InlineCode>env</InlineCode>, <InlineCode>network</InlineCode>,{" "}
                <InlineCode>timeout</InlineCode>, <InlineCode>cache</InlineCode>,{" "}
                <InlineCode>memory</InlineCode>, <InlineCode>cpus</InlineCode>
              </>
            }
          >
            optional per <InlineCode>action.bash</InlineCode> or under{" "}
            <InlineCode>defaults</InlineCode>. Outbound container network access is denied by
            default unless <InlineCode>network: true</InlineCode> is set. (Automations that specify
            explicit <InlineCode>runs_on</InlineCode> host targets do not inherit container{" "}
            <InlineCode>defaults</InlineCode>, so host deploy runbooks and containerized CI checks
            coexist cleanly in the same file.)
          </BulletPoint>
          <BulletPoint
            label={
              <>
                <InlineCode>paths</InlineCode>, <InlineCode>working_dir</InlineCode>,{" "}
                <InlineCode>include</InlineCode>, <InlineCode>description</InlineCode>
              </>
            }
          >
            per-automation fields (not valid under <InlineCode>defaults</InlineCode>).{" "}
            <InlineCode>paths</InlineCode> takes globs relative to the folder (or{" "}
            <InlineCode>/</InlineCode>-rooted for account paths) and skips the automation if no
            changed path matches.
          </BulletPoint>
          <BulletPoint label={<InlineCode>setup</InlineCode>}>
            change-independent commands run once to prepare the container image (such as installing
            system packages or toolchains). The result is cached and reused across runs. Keep
            workspace files out of <InlineCode>setup</InlineCode>; use <InlineCode>cache</InlineCode>{" "}
            or <InlineCode>build</InlineCode> for language dependencies like{" "}
            <InlineCode>go mod</InlineCode> or <InlineCode>npm</InlineCode>.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="inspect-rerun" title="Inspect, rerun, and allow checks">
        <p>
          Run applicable checks locally against pending workspace edits with{" "}
          <InlineCode>gs ci</InlineCode> (with setup and run timing), or inspect and control remote
          patchset runs with <InlineCode>gs auto</InlineCode>:
        </p>
        <CommandBlock label="check inspection and rerun commands" lang="bash">{`gs ci                                         # run applicable checks locally against pending edits
gs auto runs --changeset <id>                 # list automation & check runs for a changeset
gs auto logs --changeset <id> <name> --follow # stream live logs until the run finishes
gs auto logs <run-id> --tail 80 --grep FAIL --context 5
gs auto rerun <run-id>                        # rerun one check or automation run
gs auto rerun --failed                        # rerun every failed run on the active changeset
gs auto allow [changeset]                     # allow a contributor patchset to run with secrets
gs auto approve-ci [changeset]                # approve secretless CI & mirroring for one external patchset
gs submit --wait-all                          # wait for all checks (not just required gates) before landing`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="build-image" title="Build the check image from your tree">
        <p>
          Use <InlineCode>build</InlineCode> instead of <InlineCode>image</InlineCode> when the
          container environment itself belongs in source control. They are mutually exclusive. The
          daemon builds the image from the tree and reuses it until the Dockerfile or one of its
          declared inputs changes.
        </p>
        <CommandBlock label="Dockerfile check build example" lang="yaml" title=".gitslice/automations.yaml">{[
          "defaults:",
          "  build:",
          "    dockerfile: ci/Dockerfile",
          '    context: "."',
          "    inputs:",
          "      - go.mod",
          "      - go.sum",
          "      - web/package-lock.json",
          '    timeout: "30m"'
        ].join("\n")}</CommandBlock>
        <p>
          Only the Dockerfile and listed <InlineCode>inputs</InlineCode> are sent to the build
          context. Include dependency manifests such as <InlineCode>go.mod</InlineCode>,{" "}
          <InlineCode>go.sum</InlineCode>, and <InlineCode>package-lock.json</InlineCode> so
          dependencies are pre-installed in the cached image. To bound disk usage, the daemon keeps
          the two newest images per Dockerfile.
        </p>
      </DocSectionCard>

      <DocSectionCard id="services" title="Add services for a check">
        <p>
          Define a top-level <InlineCode>services</InlineCode> map for sidecar containers (such as
          Postgres or Redis), then list service names on any containerized{" "}
          <InlineCode>action.bash</InlineCode> automation (<InlineCode>image</InlineCode> or{" "}
          <InlineCode>build</InlineCode>). Each service accepts <InlineCode>image</InlineCode>,{" "}
          <InlineCode>env</InlineCode>, <InlineCode>ready</InlineCode>,{" "}
          <InlineCode>ready_timeout</InlineCode>, and <InlineCode>memory</InlineCode>.
        </p>
        <CommandBlock label="check services example" lang="yaml" title=".gitslice/automations.yaml">{[
          "services:",
          "  postgres:",
          "    image: postgres:16-alpine",
          "    env: { POSTGRES_HOST_AUTH_METHOD: trust }",
          '    ready: "pg_isready -U postgres -h 127.0.0.1"',
          '    ready_timeout: "60s"',
          '    memory: "1g"',
          "",
          "automations:",
          "  e2e:",
          "    on: [changeset.created, changeset.updated]",
          "    required: true",
          "    action:",
          "      bash:",
          "        build:",
          "          dockerfile: ci/Dockerfile",
          "          inputs: [go.mod, go.sum]",
          "        services: [postgres]",
          "        env:",
          '          GITSLICE_TEST_DATABASE_URL: "postgres://postgres@postgres:5432/postgres?sslmode=disable"',
          '        run: "go test ./tests/..."'
        ].join("\n")}</CommandBlock>
        <p>
          Every run gets fresh service containers on a private Docker network and connects to each
          service by its key name (for example, <InlineCode>postgres</InlineCode>). The network
          stays internal unless the automation sets <InlineCode>network: true</InlineCode>.
        </p>
        <p>
          Containers run as the daemon&apos;s user, and <InlineCode>cache</InlineCode> directories
          live under that daemon&apos;s cache folder so they stay writable and easy to prune.
        </p>
      </DocSectionCard>

      <DocSectionCard id="ci-daemon" title="Run an automation daemon on any machine">
        <p>
          An automation daemon runs CI checks and self-hosted automation jobs on any machine you
          control. It needs only <InlineCode>gs</InlineCode> and, when automations use{" "}
          <InlineCode>image</InlineCode> or <InlineCode>build</InlineCode>, Docker or Podman.
        </p>
        <CommandBlock label="Runner installation commands" lang="bash">{[
          "gs auth login",
          "gs agent doctor --automation",
          "gs agent install --automation --concurrency <n> --account <account> --name my-runner",
          "gs agent expose my-runner <account>/<slice>",
          "",
          "# Designate the runner at the account level (inherited by all slices) or per slice.",
          "gs account set-runner <account> <daemon-id>",
          "gs slice set-runner <account>/<slice> <backup-daemon-id> --add",
          "",
          "# Remove the user service when no longer needed.",
          "gs agent uninstall my-runner"
        ].join("\n")}</CommandBlock>
        <p>
          With backup daemons configured, each run dispatches to the first online daemon in the
          pool, and runs waiting on a disconnected daemon move automatically to the next one. If all
          daemons are offline, runs stay queued and both the Checks panel and{" "}
          <InlineCode>gs submit</InlineCode> report that checks will begin once a daemon reconnects.
        </p>
        <p>
          An idle automation daemon detaches after two minutes and sleeps on a lightweight server
          wake signal (doorbell) that wakes it as soon as work is queued, polling once an hour as a
          safety net (or every 30 seconds on deployments without wake signals). When running
          interactively with <InlineCode>gs agent start</InlineCode>, pass{" "}
          <InlineCode>--detach-after 0</InlineCode> (or set{" "}
          <InlineCode>GITSLICE_AGENT_DETACH_AFTER=0</InlineCode>) to keep a persistent connection.
        </p>
      </DocSectionCard>

      <DocSectionCard id="secrets" title="Pass secrets to checks">
        <p>
          Automations that need tokens or keys declare them in <InlineCode>secrets: [...]</InlineCode>{" "}
          and receive them as environment variables populated from folder-scoped account secrets,
          with log output masking secret values as <InlineCode>***</InlineCode>. Patchsets opened by{" "}
          <InlineCode>contributor</InlineCode>-role members (or any non-admin editing{" "}
          <InlineCode>.gitslice/</InlineCode>) run without secrets by default until approved with{" "}
          <InlineCode>gs auto allow</InlineCode>.
        </p>
        <CommandBlock label="create secret for checks command" lang="bash">
          {'printf %s "$TOKEN" | gs secret create DEPLOY_TOKEN --path /acme/api --path /acme/worker'}
        </CommandBlock>
        <div className="mt-4">
          <NextDocCard
            description="Folder scoping, precedence, role access, masking, and filling local env files."
            section="secrets"
            title="Secrets"
          />
        </div>
      </DocSectionCard>
    </div>
  );
}
