import {
  CommandBlock,
  DocSectionCard,
  DocTable,
  InlineCode,
  PageHeader,
  docTextLinkClass
} from "./DocParts";
import { commandGroups, globalFlags } from "./cliReferenceData";

export function CliReferenceDoc() {
  return (
    <div>
      <PageHeader
        description="Install options, global flags, and a complete command lookup for daily gs work. CLI commands accept account/slice and account:slice interchangeably."
        section="cli"
        title="CLI Reference"
      />

      <DocSectionCard id="install" title="Install the gs CLI">
        <p>
          The CLI is a single Go binary named <InlineCode>gs</InlineCode>. Prebuilt binaries need no
          runtime dependencies; building from source requires Go 1.24 or newer.
        </p>

        <h3 className="pt-2 text-[0.9375rem] font-semibold text-zinc-950 dark:text-zinc-50">
          Option A: Prebuilt binary (quickest)
        </h3>
        <CommandBlock label="install script command" lang="bash">{`curl -fsSL https://gitslice.io/install.sh | sh`}</CommandBlock>
        <p>
          Downloads the latest release for Linux, macOS, or Windows POSIX shells such as Git Bash
          (amd64 or arm64), verifies its SHA-256 checksum, and installs to{" "}
          <InlineCode>~/.local/bin</InlineCode> (override with{" "}
          <InlineCode>GS_INSTALL_DIR</InlineCode>; set <InlineCode>GS_FROM_SOURCE=1</InlineCode> to
          build with Go instead). Standalone Windows and other archives are on the{" "}
          <a
            className={docTextLinkClass}
            href="https://gitslice.io/releases/latest"
            rel="noopener noreferrer"
            target="_blank"
          >
            releases page
          </a>
          . If <InlineCode>gs</InlineCode> is not found after installing, add{" "}
          <InlineCode>~/.local/bin</InlineCode> to <InlineCode>PATH</InlineCode>.
        </p>

        <p>
          To inspect and verify the install script before running it: each release ships its own
          checksummed copy matching the public Git mirror at that release tag.
        </p>
        <CommandBlock label="verify install script commands" lang="bash">{`curl -fsSLO https://gitslice.io/releases/latest/download/install.sh
curl -fsSL https://gitslice.io/releases/latest/download/checksums.txt | grep ' install.sh$' | sha256sum -c -
tag=$(curl -fsSI https://gitslice.io/releases/latest | sed -n 's#^[Ll]ocation: .*/tag/##p' | tr -d '\\r')
git clone -q --depth 1 --branch "$tag" https://gitslice.io/git/gitslice/gitslice.git gs-src && cmp gs-src/gitslice/web/public/install.sh install.sh
less install.sh && sh install.sh`}</CommandBlock>

        <h3 className="pt-2 text-[0.9375rem] font-semibold text-zinc-950 dark:text-zinc-50">
          Option B: go install
        </h3>
        <CommandBlock label="go install command" lang="bash">{`go install gitslice.io/gitslice/cmd/gs@latest`}</CommandBlock>
        <p>
          Make sure your Go bin directory is on <InlineCode>PATH</InlineCode>:
        </p>
        <CommandBlock label="Go PATH export command" lang="bash">{`export PATH="$PATH:$(go env GOPATH)/bin"`}</CommandBlock>

        <h3 className="pt-2 text-[0.9375rem] font-semibold text-zinc-950 dark:text-zinc-50">
          Option C: Build from source
        </h3>
        <CommandBlock label="build from source commands" lang="bash">{`git clone https://gitslice.io/git/gitslice/gitslice.git gitslice-src
cd gitslice-src/gitslice
make install   # builds gs (and gitslice-server) into your Go bin`}</CommandBlock>
        <p>
          Gitslice hosts its own source in the public slice{" "}
          <a className={docTextLinkClass} href="https://gitslice.io/slices/gitslice/gitslice">
            gitslice/gitslice
          </a>
          . Clones preserve the account-rooted layout, so the Go module sits under{" "}
          <InlineCode>gitslice/</InlineCode>.
        </p>

        <h3 className="pt-2 text-[0.9375rem] font-semibold text-zinc-950 dark:text-zinc-50">
          Verify and target another server
        </h3>
        <p>
          <InlineCode>gs</InlineCode> defaults to the hosted endpoint (
          <InlineCode>api.gitslice.io:443</InlineCode>), so you can sign in immediately. To point at
          another deployment, pass <InlineCode>--server &lt;host:port&gt;</InlineCode> to{" "}
          <InlineCode>gs auth login</InlineCode>, <InlineCode>gs onboard</InlineCode>,{" "}
          <InlineCode>gs auth join</InlineCode>, or <InlineCode>gs auth use-key</InlineCode> (or
          update an existing login with <InlineCode>gs config set server_addr &lt;host:port&gt;</InlineCode>
          ; <InlineCode>GS_SERVER_ADDR</InlineCode> applies when no saved login config overrides it
          or when paired with <InlineCode>GS_TOKEN</InlineCode>).
        </p>
        <CommandBlock label="verify CLI commands" lang="bash">{`gs version
gs auth login
gs auth status
gs doctor`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="global-flags" title="Global flags">
        <p>
          These persistent flags work across <InlineCode>gs</InlineCode> commands and are especially
          useful in scripts and agent workflows:
        </p>
        <DocTable
          ariaLabel="Global CLI flags"
          firstColMono
          head={["Flag", "Effect"]}
          rows={globalFlags}
        />
      </DocSectionCard>

      {commandGroups.map((group) => (
        <DocSectionCard id={group.id} key={group.id} title={group.title}>
          <dl className="divide-y divide-slate-200/80 dark:divide-zinc-800/80">
            {group.commands.map(([command, description]) => (
              <div className="py-3 first:pt-0 last:pb-0" key={command}>
                <dt>
                  <code className="inline-block max-w-full rounded bg-slate-100 px-2 py-0.5 font-mono text-[0.8125rem] text-zinc-950 [overflow-wrap:anywhere] dark:bg-zinc-800/90 dark:text-zinc-100">
                    {command}
                  </code>
                </dt>
                <dd className="mt-1.5 text-sm leading-6 text-slate-600 dark:text-zinc-400">
                  {description}
                </dd>
              </div>
            ))}
          </dl>
        </DocSectionCard>
      ))}
    </div>
  );
}
