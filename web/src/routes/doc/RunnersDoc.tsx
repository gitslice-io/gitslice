import {
  BulletPoint,
  CommandBlock,
  DocLink,
  DocSectionCard,
  InlineCode,
  NextDocCard,
  PageHeader
} from "./DocParts";

export function RunnersDoc() {
  return (
    <div>
      <PageHeader
        description="Run containerized CI checks and targeted runs_on automation jobs on your own Linux or macOS hardware with gs runner — zero per-minute CI markups, outbound-only connections, and idle standby."
        section="runners"
        title="Runners"
      />

      <DocSectionCard id="how-runners-work" title="How runners work">
        <ul className="space-y-2.5">
          <BulletPoint label="One unified process:">
            A single <InlineCode>gs runner start --account &lt;account&gt;</InlineCode> process
            executes both containerized CI checks (<InlineCode>image</InlineCode> /{" "}
            <InlineCode>build</InlineCode> / <InlineCode>services</InlineCode> in{" "}
            <DocLink section="automations">.gitslice/automations.yaml</DocLink>) and self-hosted{" "}
            <InlineCode>runs_on</InlineCode> automation jobs.
          </BulletPoint>
          <BulletPoint label="Docker or Podman isolation:">
            Checks run inside isolated containers as the runner&apos;s user (supporting rootful
            Docker, rootless Docker, and rootless Podman with{" "}
            <InlineCode>--userns=keep-id</InlineCode>). Outbound network access is denied by
            default unless an automation sets <InlineCode>network: true</InlineCode>, and{" "}
            <InlineCode>cache</InlineCode> directories stay under the runner&apos;s local cache
            folder so they are writable and easy to prune.
          </BulletPoint>
          <BulletPoint label="Outbound-only behind NAT:">
            Runners connect out to Gitslice over HTTPS/gRPC — no inbound ports, firewall holes, or
            SSH keys are required on build machines or deploy VMs.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="install-runner" title="Install and start a runner">
        <p>
          Install <InlineCode>gs</InlineCode> (and Docker or Podman for containerized checks) on any
          Linux or macOS machine, verify host prerequisites with{" "}
          <InlineCode>gs runner doctor</InlineCode>, then install it as a persistent background user
          service (systemd on Linux, LaunchAgent on macOS):
        </p>
        <CommandBlock label="Runner installation commands" lang="bash">{`# 1. Authenticate (use a scoped account/runner API key or gs auth login)
gs auth login

# 2. Verify auth, container runtime, free disk, and host toolchains
gs runner doctor

# 3. Install as a background user service (auto-restarts on reboot)
gs runner install --account <account> --name my-runner --concurrency 4

# Optional: pin Docker or Podman explicitly, or preview the unit file first
gs runner install --name my-runner --container-runtime podman --print

# Or test interactively in the foreground
gs runner start --account <account> --name my-runner

# Inspect connected runners, throughput/latency stats, and remove a service when no longer needed
gs runner status
gs runner stats my-runner --window 24h
gs runner uninstall my-runner`}</CommandBlock>
        <p>
          On macOS, <InlineCode>gs runner install</InlineCode> writes a LaunchAgent under{" "}
          <InlineCode>~/Library/LaunchAgents/io.gitslice.runner.&lt;name&gt;.plist</InlineCode>{" "}
          and auto-configures OrbStack/Docker paths; on Linux, it installs{" "}
          <InlineCode>~/.config/systemd/user/gs-runner-&lt;name&gt;.service</InlineCode>.
        </p>
      </DocSectionCard>

      <DocSectionCard id="pools-and-exposure" title="Account pools, failover & exposure">
        <p>
          Assign runners once at the account level so every slice under{" "}
          <InlineCode>/&lt;account&gt;</InlineCode> inherits the pool automatically, or override a
          specific slice with its own runner list. You can add multiple backup runners for automatic
          failover:
        </p>
        <CommandBlock label="Runner pool and exposure commands" lang="bash">{`# List runners registered for your account (or exposed to a specific slice)
gs runner status
gs runner status --slice <account>/<slice>

# Expose a runner you own to another slice before its admins can select it
gs runner expose my-runner <account>/<slice>
gs runner unexpose my-runner <account>/<slice>

# Set an account-wide default runner pool (inherited by all slices)
gs account set-runner <account> <runner-id>
gs account set-runner <account> <backup-runner-id> --add

# Or configure a per-slice pool
gs slice set-runner <account>/<slice> <runner-id>
gs slice set-runner <account>/<slice> <backup-runner-id> --add

# Give a runner a friendly display name shown in the web UI and check runs
gs runner rename <runner-id> "Mac Studio CI"`}</CommandBlock>
        <p>
          With backup runners configured, each run dispatches to the first online runner in the
          pool, and queued runs waiting on a disconnected runner move automatically to the next one.
          If every runner in the pool is offline, runs stay queued and both the Checks panel and{" "}
          <InlineCode>gs submit</InlineCode> report that checks will begin once a runner reconnects.
        </p>
      </DocSectionCard>

      <DocSectionCard id="runs-on-targeting" title="Labels & targeted runs_on jobs">
        <p>
          For deploy pipelines, GPU tests, or OS-specific builds, target specific runners in{" "}
          <InlineCode>.gitslice/automations.yaml</InlineCode> using{" "}
          <InlineCode>action.bash.runs_on</InlineCode>. Targets match account groups (
          <InlineCode>@account/group</InlineCode>), runner/agent IDs (
          <InlineCode>agent_...</InlineCode>), or server-trusted purpose labels:
        </p>
        <CommandBlock label="Runner label and runs_on commands" lang="bash">{`# Assign trusted purpose labels without restarting the runner
gs runner label <runner-id> ci linux prod-vm
gs runner label <runner-id> gpu --add
gs runner label <runner-id> prod-vm --remove
gs runner label <runner-id> --clear`}</CommandBlock>
        <CommandBlock label="runs_on targeting example" lang="yaml" title=".gitslice/automations.yaml">{`version: 1
automations:
  deploy-prod:
    on: [push, manual]
    action:
      bash:
        runs_on: ["@acme/prod-runners", "prod-vm"]
        checkout: none
        run: |
          gs-auto artifact download api-server /opt/acme/api-server
          /opt/acme/bin/activate.sh "$GITSLICE_COMMIT"`}</CommandBlock>
        <p>
          Start your runner with <InlineCode>--account &lt;account&gt;</InlineCode> to poll{" "}
          <InlineCode>runs_on</InlineCode> jobs alongside containerized CI checks in the same
          process. For minimal deploy-only VMs without Docker or Podman, you can run the lightweight
          HTTP-only poller directly via{" "}
          <InlineCode>gs runner poll --account &lt;account&gt;</InlineCode>.
        </p>
      </DocSectionCard>

      <DocSectionCard id="standby-doorbell" title="Idle standby & wake signals">
        <p>
          An idle runner detaches its stream after two minutes and sleeps on a lightweight server
          wake signal (doorbell) that wakes it immediately when work is queued, polling once an hour
          as a safety net (or every 30 seconds on deployments without wake signals). That lets
          scale-to-zero servers sleep with zero idle connections while keeping the runner{" "}
          <InlineCode>online</InlineCode>.
        </p>
        <p>
          When running interactively with <InlineCode>gs runner start</InlineCode>, pass{" "}
          <InlineCode>--detach-after 0</InlineCode> (or set{" "}
          <InlineCode>GITSLICE_RUNNER_DETACH_AFTER=0</InlineCode>) to hold a persistent connection.
          Release builds automatically check for newer <InlineCode>gs</InlineCode> versions every
          hour while idle, verify checksums/signatures, atomically replace the binary, and restart
          cleanly (via <InlineCode>launchd</InlineCode>/<InlineCode>systemd</InlineCode> or
          in-place <InlineCode>exec</InlineCode>). Pass{" "}
          <InlineCode>--no-auto-upgrade</InlineCode> or set{" "}
          <InlineCode>GS_RUNNER_AUTO_UPGRADE=0</InlineCode> (or{" "}
          <InlineCode>GS_DISABLE_SELF_UPDATE=1</InlineCode>) to disable; local{" "}
          <InlineCode>dev</InlineCode> builds skip auto-upgrade by default. Stop a foreground
          runner with <InlineCode>Ctrl-C</InlineCode>, or remove a background service with{" "}
          <InlineCode>gs runner uninstall &lt;name&gt;</InlineCode> (
          <InlineCode>gs runner stop</InlineCode> prints a reminder).
        </p>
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
