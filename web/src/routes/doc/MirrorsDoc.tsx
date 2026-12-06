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

const githubAdoptionModes: Array<[string, string, string, string]> = [
  [
    "1. Read-only follower (--mode follow)",
    "GitHub",
    "Existing Git / GitHub workflow unchanged",
    "Zero-risk start for read-heavy agents, code search, and instant lazy workspaces"
  ],
  [
    "2. Land through GitHub PRs (--mode follow --open-prs)",
    "GitHub",
    "Author in Gitslice → auto-opened GitHub PR (own handle) → GitHub merge queue",
    "Keeping GitHub CODEOWNERS, Actions, and review rules while scaling workspaces & agents"
  ],
  [
    "3. Native landing + GitHub mirror (--mode push)",
    "Gitslice",
    "gs create --submit → fast-forward push to GitHub within seconds",
    "High-throughput agent swarms, stacked changesets, and GitHub backup / release Actions"
  ],
  [
    "4. Multi-slice hybrid (per-slice setting)",
    "Per slice",
    "Mix Mode 2 and Mode 3 across slices; promote follow → push anytime",
    "Gradual org-wide rollout with zero flag-day switch or re-import"
  ]
];

export function MirrorsDoc() {
  return (
    <div>
      <PageHeader
        description="Push a slice to GitHub on every landing and tag, or run in follower mode so GitHub stays the source of truth while Gitslice continuously ingests main for lazy workspaces and draft PR branches."
        section="mirrors"
        title="Git Mirrors"
      />

      <DocSectionCard id="adoption-modes" title="Four GitHub adoption modes">
        <p>
          Mirrors are configured per slice, so teams can adopt Gitslice alongside GitHub
          incrementally without a flag-day migration and promote any follower slice to push mode
          later with zero re-import:
        </p>
        <DocTable
          ariaLabel="Four ways teams use Gitslice alongside GitHub"
          head={["Mode", "Source of truth", "How changes land", "Best for"]}
          rows={githubAdoptionModes}
        />
      </DocSectionCard>

      <DocSectionCard id="setup" title="Set up a mirror">
        <p>
          A mirror is configured on the slice itself, and only the owning account&apos;s owners and
          admins can view or change it. Store a push token as a slice{" "}
          <DocLink section="secrets">secret</DocLink>, then point the mirror at the remote
          repository:
        </p>
        <CommandBlock label="set up Git mirror commands" lang="bash">{`# read the token from stdin so it stays out of shell history
gs slice secret set acme/app GITHUB_MIRROR_TOKEN < token.txt

gs slice mirror set acme/app --url https://github.com/acme/app.git \\
  --token-secret GITHUB_MIRROR_TOKEN

gs slice mirror acme/app          # last push, pending work, last error
gs slice mirror push acme/app     # trigger a push now
gs slice mirror rm acme/app       # stop mirroring`}</CommandBlock>
        <p>
          Mirror configuration is stored in the slice&apos;s account-root manifest at{" "}
          <InlineCode>/&lt;account&gt;/.gitslice/slices/&lt;slice&gt;.yaml</InlineCode> (managed
          through <InlineCode>&lt;account&gt;:home</InlineCode>, or updated automatically by{" "}
          <InlineCode>gs slice mirror set</InlineCode> / <InlineCode>rm</InlineCode>). In the web
          app, open the slice&apos;s{" "}
          <span className="font-semibold text-zinc-950 dark:text-zinc-50">Settings</span> →{" "}
          <span className="font-semibold text-zinc-950 dark:text-zinc-50">Configuration</span> to
          jump directly to the slice manifest, inspect live sync status, or click{" "}
          <span className="font-semibold text-zinc-950 dark:text-zinc-50">Push now</span> (or{" "}
          <span className="font-semibold text-zinc-950 dark:text-zinc-50">Sync now</span> in
          follower mode). The first sync starts immediately once the change lands.
        </p>
        <ul className="space-y-2.5">
          <BulletPoint label="Branch:">
            Defaults to <InlineCode>main</InlineCode>; override with{" "}
            <InlineCode>--branch</InlineCode>.
          </BulletPoint>
          <BulletPoint label="Username:">
            Sent alongside the token. Defaults to <InlineCode>x-access-token</InlineCode> (what
            GitHub expects); pass <InlineCode>--username</InlineCode> for GitLab or other Git hosts.
          </BulletPoint>
          <BulletPoint label="One mirror per slice:">
            Running <InlineCode>gs slice mirror set</InlineCode> again updates the existing mirror
            configuration.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="github-token" title="Create a GitHub token">
        <ol className="list-decimal space-y-2 pl-5">
          <li>
            Open GitHub&apos;s{" "}
            <a
              className={docTextLinkClass}
              href="https://github.com/settings/personal-access-tokens/new"
              rel="noopener noreferrer"
              target="_blank"
            >
              new fine-grained token
            </a>{" "}
            page (Settings → Developer settings → Personal access tokens → Fine-grained tokens).
          </li>
          <li>Set the resource owner to the account or organization that owns the repository.</li>
          <li>
            Under Repository access, choose{" "}
            <span className="font-semibold text-zinc-950 dark:text-zinc-50">
              Only select repositories
            </span>{" "}
            and pick the target repository.
          </li>
          <li>
            Under Repository permissions, set{" "}
            <span className="font-semibold text-zinc-950 dark:text-zinc-50">Contents</span> to Read
            and write. If you enable <InlineCode>--open-prs</InlineCode> (Land through GitHub), also
            set{" "}
            <span className="font-semibold text-zinc-950 dark:text-zinc-50">Pull requests</span> to
            Read and write. Leave all other permissions at No access.
          </li>
          <li>
            Generate the token and store it with <InlineCode>gs slice secret set</InlineCode>. The
            mirror configuration records only the secret&apos;s name, never its value.
          </li>
        </ol>
        <p>
          Pushes authenticated with a fine-grained personal access token trigger GitHub Actions
          normally, so release and CI workflows listening on branch pushes or new tags keep working.
        </p>
      </DocSectionCard>

      <DocSectionCard id="what-is-pushed" title="What is pushed">
        <ul className="space-y-2.5">
          <BulletPoint label="Main branch history:">
            One Git commit per landed Gitslice commit on the slice&apos;s default target, preserving
            author, timestamps, and commit message. Each commit includes a{" "}
            <InlineCode>Gitslice-Commit</InlineCode> trailer so the mirror knows exactly where the
            remote stands.
          </BulletPoint>
          <BulletPoint label="Repository root layout:">
            A slice with a single root folder (such as <InlineCode>/acme/app</InlineCode>) is pushed
            with that folder as the Git repository root. A slice spanning multiple root folders is
            pushed with full paths preserved.
          </BulletPoint>
          <BulletPoint label="Tags:">
            New slice tags (<InlineCode>gs tag create</InlineCode>) are pushed once. A tag already
            present on the remote is never overwritten or moved.
          </BulletPoint>
          <BulletPoint label="Existing repositories:">
            An empty remote receives the full slice history. A remote that is already a mirror of
            the slice resumes cleanly from its last mirrored commit.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="when-it-pushes" title="When it pushes">
        <ul className="space-y-2.5">
          <BulletPoint label="Automatic push:">
            Runs after every landing that touches a path in the slice and after every new tag,
            typically completing within seconds.
          </BulletPoint>
          <BulletPoint label="Retries:">
            A failed push stays pending and is retried after 1 minute, 5 minutes, 30 minutes, 2
            hours and 6 hours, then every 12 hours. Nothing is lost while waiting; the next
            successful push brings the remote completely up to date.
          </BulletPoint>
          <BulletPoint label="Status:">
            <InlineCode>gs slice mirror</InlineCode> and the Settings panel report the last pushed
            commit, whether a push is pending, and the most recent error.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="follower-mode" title="Follower mode (GitHub as source of truth)">
        <p>
          To try Gitslice alongside an existing GitHub pull request workflow and merge queue without
          switching your source of truth, set <InlineCode>--mode follow</InlineCode> on a
          single-folder slice:
        </p>
        <CommandBlock label="set up follower mode commands" lang="bash">{`gs slice secret set acme/app GITHUB_TOKEN < token.txt
gs slice secret set acme/app GITHUB_WEBHOOK_SECRET < webhook.txt

gs slice mirror set acme/app \\
  --mode follow \\
  --url https://github.com/acme/app.git \\
  --token-secret GITHUB_TOKEN \\
  --webhook-secret GITHUB_WEBHOOK_SECRET \\
  --poll-interval 30 \\
  --open-prs

gs slice mirror sync acme/app     # pull immediately`}</CommandBlock>
        <ul className="space-y-2.5">
          <BulletPoint label="Instant webhook + polling fallback:">
            Point a GitHub webhook (subscribed to <InlineCode>push</InlineCode> and{" "}
            <InlineCode>pull_request</InlineCode> events) at{" "}
            <InlineCode>https://gitslice.io/git/webhooks/github/&lt;account&gt;/&lt;slice&gt;</InlineCode>{" "}
            using the secret stored in <InlineCode>--webhook-secret</InlineCode>. Gitslice verifies{" "}
            <InlineCode>X-Hub-Signature-256</InlineCode>, queues a sync whenever the followed branch
            moves or a mirrored PR merges, and ignores pushes to other branches. Periodic polling
            (default 60s, configurable via <InlineCode>--poll-interval</InlineCode>) checks the
            remote tip and recovers any missed webhook with zero fetch traffic when unchanged.
          </BulletPoint>
          <BulletPoint label="Direct submits to main are blocked:">
            While following, direct <InlineCode>gs submit</InlineCode> (and stack submits) onto the
            slice&apos;s paths are rejected so Gitslice never diverges from GitHub{" "}
            <InlineCode>main</InlineCode>. When <InlineCode>--open-prs</InlineCode> is enabled, the
            rejection links directly to the open GitHub pull request.
          </BulletPoint>
          <BulletPoint label="Land through GitHub PRs (--open-prs):">
            Enabling <InlineCode>--open-prs</InlineCode> (which implies{" "}
            <InlineCode>--mirror-changesets</InlineCode>) pushes each draft changeset to{" "}
            <InlineCode>refs/heads/gitslice/cs-&lt;id&gt;</InlineCode> and automatically opens and
            updates a GitHub pull request with its title, description, and link back to Gitslice.
            Your existing required checks and GitHub merge queue land the PR as usual; once merged
            and ingested, Gitslice automatically marks the changeset{" "}
            <InlineCode>submitted</InlineCode> and deletes the draft branch. Abandoning a changeset
            automatically closes the PR. The linked PR badge appears in{" "}
            <InlineCode>gs cs show</InlineCode>, <InlineCode>gs slice mirror</InlineCode>, and the
            web UI.
          </BulletPoint>
          <BulletPoint label="Git LFS & submodules (automatic in follower mode):">
            Follower mode automatically detects Git LFS v1 pointer files, resolves real binaries via
            the Git LFS Batch API (up to 256 MiB per object, reusing already-stored SHA-256 blobs),
            and materializes pinned <InlineCode>.gitmodules</InlineCode> submodule trees (up to 4
            levels deep) so builds reading through lazy workspaces work out of the box with no local{" "}
            <InlineCode>git-lfs</InlineCode> or <InlineCode>git submodule update</InlineCode>. When{" "}
            <InlineCode>--mirror-changesets</InlineCode> pushes draft PR branches back to GitHub,
            untouched LFS pointers and <InlineCode>160000</InlineCode> submodule gitlinks are
            preserved verbatim so PR diffs stay clean. For native Gitslice slices (without GitHub as
            source of truth), commit binaries and vendored code directly as normal files; see{" "}
            <DocLink section="git-users">For Git Users</DocLink>.
          </BulletPoint>
          <BulletPoint label="Force-push recovery and promotion:">
            If the remote branch is force-pushed, Gitslice reconciles via a snapshot diff
            automatically. When you are ready to make Gitslice the source of truth, run{" "}
            <InlineCode>gs slice mirror set ... --mode push</InlineCode>; Gitslice preserves the
            synced commit state and resumes pushing without re-importing.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="pr-identity" title="Per-user GitHub PR identity">
        <p>
          When <InlineCode>--open-prs</InlineCode> is enabled, developers can link their own
          encrypted, host-bound GitHub token so PRs open under their personal GitHub account instead
          of the shared slice mirror bot:
        </p>
        <CommandBlock label="link personal GitHub identity and configure PR identity" lang="bash">{`# Each user links their own GitHub token once (or via Account Settings in the web UI)
gs auth github --from-gh

# Slice owner configures PR identity policy (author is the default)
gs slice mirror set acme/app --mode follow \\
  --url https://github.com/acme/app.git \\
  --token-secret GITHUB_TOKEN --open-prs \\
  --pr-identity author --require-user-identity`}</CommandBlock>
        <ul className="space-y-2.5">
          <BulletPoint label="author (default):">
            Humans push draft branches and open PRs using their own linked GitHub token and verified
            email. Claimed agents open PRs with the slice mirror bot token (adding a{" "}
            <InlineCode>Co-authored-by:</InlineCode> trailer) and automatically request their human
            controller as a reviewer so the human can approve the PR on GitHub.
          </BulletPoint>
          <BulletPoint label="controller:">
            Claimed agents also open PRs using their claiming human controller&apos;s linked GitHub
            token.
          </BulletPoint>
          <BulletPoint label="mirror:">
            Always push draft branches and open PRs under the shared slice mirror token.
          </BulletPoint>
          <BulletPoint label="--require-user-identity:">
            Refuses silent fallback to the shared mirror token when a human author has not linked a
            GitHub identity for the mirror&apos;s host.
          </BulletPoint>
        </ul>
        <p>
          Need local pre-create or commit-message hooks without <InlineCode>.git/hooks</InlineCode>?
          Configure <InlineCode>.gitslice/hooks.yaml</InlineCode> — see{" "}
          <DocLink section="git-users">For Git Users</DocLink> or the{" "}
          <DocLink section="config">Config Reference</DocLink>.
        </p>
      </DocSectionCard>

      <DocSectionCard id="no-force-push" title="It never force-pushes">
        <p>
          The mirror only fast-forwards the remote branch. If someone commits directly to the remote
          or its tree diverges from the slice, the push stops with an explicit error and never
          overwrites remote commits. To recover, decide whether to bring those remote commits into
          Gitslice as a changeset, reset the remote branch to the last mirrored commit, and run{" "}
          <InlineCode>gs slice mirror push</InlineCode>.
        </p>
        <p>
          To prevent accidental writes on the mirror, protect the branch on the host. On GitHub, a
          ruleset blocking force pushes and branch deletion still allows the mirror&apos;s
          fast-forward pushes through.
        </p>
      </DocSectionCard>

      <DocSectionCard id="token-rotation" title="When the token expires">
        <p>
          Expired or revoked tokens produce an authentication error in the mirror status. Generate a
          new token and overwrite the same secret name; the next retry or{" "}
          <InlineCode>gs slice mirror push</InlineCode> picks it up automatically:
        </p>
        <CommandBlock label="rotate mirror token commands" lang="bash">{`gs slice secret set acme/app GITHUB_MIRROR_TOKEN < new-token.txt
gs slice mirror push acme/app`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="security" title="Security">
        <ul className="space-y-2.5">
          <BulletPoint label="Public HTTPS targets only:">
            Only <InlineCode>https://</InlineCode> URLs resolving to public internet addresses are
            accepted. The server validates the target IP before dialing and pins Git to the checked
            address to block DNS rebinding, and HTTP redirects are refused.
          </BulletPoint>
          <BulletPoint label="Credential hygiene:">
            The push token is passed to Git as an HTTP header via environment variables, never on
            the command line, and scrubbed from any stored or displayed error message.
          </BulletPoint>
          <BulletPoint label="Account-root manifest with human-admin gate:">
            Mirror URLs, modes, and token secret names live in{" "}
            <InlineCode>/&lt;account&gt;/.gitslice/slices/&lt;slice&gt;.yaml</InlineCode> (outside
            every custom slice&apos;s folders). Any changeset adding or modifying{" "}
            <InlineCode>mirror.url</InlineCode>, <InlineCode>mirror.mode</InlineCode>,{" "}
            <InlineCode>mirror.token_secret</InlineCode>, or{" "}
            <InlineCode>mirror.webhook_secret</InlineCode> requires at least one human account owner
            or admin as author or approver, so neither contributors nor agents can redirect mirrors.
          </BulletPoint>
          <BulletPoint label="Visibility check:">
            A mirror exports the exact tree a reader of the slice can clone. Confirm the destination
            repository&apos;s visibility before mirroring a private slice.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="limitations" title="Current limitations">
        <ul className="list-disc space-y-2 pl-5">
          <li>One mirror per slice, tracking the slice&apos;s default target branch only.</li>
          <li>SSH remotes and GitHub App installations are not supported yet.</li>
          <li>
            Each mirror runs in one direction at a time (<InlineCode>push</InlineCode> or{" "}
            <InlineCode>follow</InlineCode>), though <InlineCode>--mirror-changesets</InlineCode>{" "}
            can push draft PR branches in follower mode.
          </li>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="example" title="Example: Gitslice itself">
        <p>
          The public <InlineCode>gitslice/gitslice</InlineCode> slice mirrors itself this way to{" "}
          <a
            className={docTextLinkClass}
            href="https://github.com/gitslice-io/gitslice"
            rel="noopener noreferrer"
            target="_blank"
          >
            github.com/gitslice-io/gitslice
          </a>
          . Every landing arrives on GitHub within seconds, and pushing a{" "}
          <InlineCode>v*</InlineCode> tag triggers the GitHub release workflow automatically.
        </p>
      </DocSectionCard>
    </div>
  );
}
