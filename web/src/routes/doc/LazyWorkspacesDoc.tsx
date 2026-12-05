import { Link } from "@tanstack/react-router";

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

const workspaceModeRows: Array<[string, string, string]> = [
  [
    "gs init (CoW checkout)",
    "Full local files cloned via copy-on-write from one shared cache (APFS clonefile / Linux XFS & Btrfs FICLONE); no mount daemon needed.",
    "Full builds, reading most of the slice, Windows, or containers without mount support."
  ],
  [
    "gs init --lazy",
    "Mounts the slice immediately; fetches the directory listing up front and file contents on first read (kext-less local NFSv3 on macOS, FUSE 3 on Linux).",
    "Touching a small part of a large repo, parallel coding agents, code review, or quick edits."
  ],
  [
    "gs init --lazy --lazy-tree",
    "Same as --lazy, plus loads subdirectories on demand via ListDirectory instead of downloading the full tree listing up front.",
    "Very large monorepos (100k+ files) or ephemeral sandboxes where startup latency matters most."
  ],
  [
    "Zero checkout (CLI / MCP)",
    "No local workspace at all — query with gs search / gs fs or edit through the hosted/stdio MCP server.",
    "Symbol lookups, config tweaks, and surgical patches that do not require a local build."
  ]
];

export function LazyWorkspacesDoc() {
  return (
    <div>
      <PageHeader
        description="Choose between copy-on-write checkouts and on-demand lazy mounts. With --lazy, file contents arrive on first read, local edits stay on your machine until you create a changeset, and checkpoints let you rewind or fork approaches cheaply."
        section="lazy"
        title="Lazy Workspaces"
      />

      <DocSectionCard id="when-to-use" title="When to use one">
        <p>
          Standard <InlineCode>gs init</InlineCode> already shares one local object cache across
          workspaces using filesystem copy-on-write (cutting disk usage by ~98% with zero FUSE). Use{" "}
          <InlineCode>gs init --lazy</InlineCode> when you do not even want to materialize untouched
          files up front:
        </p>
        <DocTable
          ariaLabel="Workspace modes comparison"
          firstColMono
          head={["Mode", "How it works", "Best for"]}
          rows={workspaceModeRows}
        />
        <p>
          On the 97,390-file Linux kernel tree (<InlineCode>sandbox/linux</InlineCode>), 100
          workspaces take 5.68 GiB with CoW or 6.84 GiB with <InlineCode>--lazy</InlineCode> (versus
          238.93 GiB with <InlineCode>git worktree</InlineCode>), and cold{" "}
          <InlineCode>--lazy</InlineCode> mounts on a 100 GiB tree open in ~203 ms. For deeper
          methodology, read{" "}
          <Link
            className={docTextLinkClass}
            params={{ slug: "cow-shared-storage-workspaces" }}
            to="/blogs/$slug"
          >
            Copy-on-Write Shared-Storage Workspaces
          </Link>{" "}
          and{" "}
          <Link
            className={docTextLinkClass}
            params={{ slug: "what-we-learned-from-abfs" }}
            to="/blogs/$slug"
          >
            What We Learned from Google&apos;s ABFS
          </Link>
          .
        </p>
      </DocSectionCard>

      <DocSectionCard id="start" title="Start">
        <p>
          Want to try a large repo right away? Any signed-in user can mount the public ~97,000-file{" "}
          <Link
            className={docTextLinkClass}
            params={{ account: "sandbox", slice: "linux" }}
            to="/slices/$account/$slice"
          >
            sandbox/linux
          </Link>{" "}
          snapshot with <InlineCode>gs init --lazy sandbox/linux ~/linux-demo</InlineCode> and open
          a draft changeset immediately.
        </p>
        <p>
          Works out of the box on macOS (kext-less local NFSv3 loopback — no macFUSE install or
          reboot required) and on Linux with FUSE 3 (see Requirements below). Inside the mount,
          files sit at their full account-rooted path (for example,{" "}
          <InlineCode>acme/payments/charge.go</InlineCode>). Pass{" "}
          <InlineCode>--read-only</InlineCode> for inspection or review mounts, or{" "}
          <InlineCode>--lazy-tree</InlineCode> to load subdirectories on demand too.
        </p>
        <CommandBlock label="lazy workspace quickstart commands" lang="bash">{`gs init --lazy acme/payments ~/work/payments   # mounts; fetches the listing only
cd ~/work/payments
$EDITOR acme/payments/charge.go                 # fetched on first open
gs status                                       # shows local edits, like any workspace
gs create --all --message "payments: retry declined charges" --submit`}</CommandBlock>
        <p>
          A lazy mount persists as a normal workspace: <InlineCode>gs unmount &lt;dir&gt;</InlineCode>{" "}
          stops serving it while keeping local edits, and{" "}
          <InlineCode>gs mount &lt;dir&gt;</InlineCode> brings it back after an unmount or reboot.{" "}
          <InlineCode>gs mount list</InlineCode> lists every lazy workspace on this machine,{" "}
          <InlineCode>gs workspace delete &lt;dir&gt;</InlineCode> cleanly unmounts and removes one
          (refusing if edits are not yet in a changeset unless <InlineCode>--force</InlineCode> is
          passed), and <InlineCode>gs mount discard &lt;dir&gt; --yes</InlineCode> deletes an
          unmounted workspace with its edits. One background daemon serves all your lazy mounts and
          exits when the last one is unmounted.
        </p>
      </DocSectionCard>

      <DocSectionCard id="fetching" title="How files are fetched">
        <ul className="space-y-2.5">
          <BulletPoint label="Listing and metadata:">
            By default, <InlineCode>ls</InlineCode>, <InlineCode>stat</InlineCode>, and directory
            walks are answered from the cached listing with no network round trip. Pass{" "}
            <InlineCode>--lazy-tree</InlineCode> on very large slices to fetch subdirectory listings
            on demand instead of up front.
          </BulletPoint>
          <BulletPoint label="First read and sibling batching:">
            Opening an uncached file fetches it from the server together with small sibling files in
            the same folder (under 64 KiB, in the same request), since reading one file in a
            directory usually means reading its neighbors too.
          </BulletPoint>
          <BulletPoint label="Sequential readahead:">
            When reads walk the tree in order, as <InlineCode>grep -r</InlineCode>,{" "}
            <InlineCode>rg</InlineCode>, a compiler, or an indexer do (in either direction), the
            mount fetches upcoming files ahead of the reader. A cold <InlineCode>rg</InlineCode>{" "}
            over Ryujinx_Neo dropped from 175 s to 14 s with readahead enabled; scattered reads
            fetch nothing extra. Set <InlineCode>GS_READAHEAD=off</InlineCode> to disable it. For
            instant searches without reading files locally at all, use server-side{" "}
            <InlineCode>gs search</InlineCode>.
          </BulletPoint>
          <BulletPoint label="Bulk prefetch for full builds or offline work:">
            <InlineCode>gs fetch</InlineCode> (or{" "}
            <InlineCode>gs fetch &lt;path&gt;...</InlineCode>) downloads files in parallel batches.
            It is the fastest way to warm a mount before reading everything and makes the workspace
            usable offline.
          </BulletPoint>
          <BulletPoint label="Background patterns:">
            <InlineCode>{"gs init --lazy <slice> <dir> --prefetch 'acme/app/**/*.go'"}</InlineCode>{" "}
            warms matching files in the background immediately and after every{" "}
            <InlineCode>gs sync</InlineCode>.
          </BulletPoint>
          <BulletPoint label="Shared machine cache:">
            Fetched blobs live in your OS cache directory (<InlineCode>~/.cache/gitslice</InlineCode>{" "}
            on Linux, <InlineCode>~/Library/Caches/gitslice</InlineCode> on macOS, or{" "}
            <InlineCode>GS_CLIENT_CACHE_DIR</InlineCode>) and are shared across every workspace
            (both CoW and lazy) on the machine, so a second workspace reads what the first already
            fetched. Once the cache exceeds <InlineCode>GS_CACHE_MAX</InlineCode> (default{" "}
            <InlineCode>10G</InlineCode>; <InlineCode>off</InlineCode> disables pruning),
            least-recently-used blobs are evicted while preserving checkpoints, sync conflicts, and
            anything used in the last six hours. Inspect with <InlineCode>gs cache status</InlineCode>{" "}
            or prune immediately with <InlineCode>gs cache prune</InlineCode>.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="edits" title="Where your edits live">
        <p>
          Writes stay in the workspace&apos;s local overlay on disk. Nothing is uploaded until you
          run <InlineCode>gs create</InlineCode> or <InlineCode>gs modify</InlineCode>, which send
          only the paths you changed. Because <InlineCode>gs status</InlineCode> and{" "}
          <InlineCode>gs diff</InlineCode> read the local overlay rather than scanning the entire
          tree, they stay instant at any slice size.
        </p>
        <ul className="space-y-2.5">
          <BulletPoint label="Discard local edits:">
            <InlineCode>gs restore &lt;path&gt;...</InlineCode> or{" "}
            <InlineCode>gs restore --all</InlineCode> drops local writes so the slice&apos;s base
            content shows again.
          </BulletPoint>
          <BulletPoint label="Move the base without re-downloading:">
            <InlineCode>gs sync</InlineCode> and changeset switching (
            <InlineCode>gs switch</InlineCode>, <InlineCode>gs up</InlineCode>,{" "}
            <InlineCode>gs down</InlineCode>) update the mount&apos;s base snapshot without
            rewriting or fetching untouched files; new content is fetched only when read.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="checkpoints" title="Checkpoints, rewind and fork">
        <p>
          A checkpoint snapshots your local edits on this machine so you can return to them later;
          nothing is uploaded. Humans and agents use checkpoints to try an approach and back out
          cheaply.
        </p>
        <CommandBlock label="checkpoint, rewind, and fork commands" lang="bash">{`gs checkpoint -m "tests pass, before the refactor"
gs checkpoint list           # newest first, numbered
gs rewind 3                  # restore local edits from checkpoint 3
gs rewind                    # restore the newest checkpoint that differs from now
gs fork 3 ~/work/payments-b  # mount checkpoint 3 as a second workspace`}</CommandBlock>
        <ul className="space-y-2.5">
          <BulletPoint label="Automatic safety net:">
            <InlineCode>gs</InlineCode> automatically takes a checkpoint before{" "}
            <InlineCode>gs sync</InlineCode>, <InlineCode>gs switch</InlineCode>,{" "}
            <InlineCode>gs restore</InlineCode>, and <InlineCode>gs rewind</InlineCode> modify your
            files, keeping the last 50 automatic checkpoints. Manual checkpoints taken with{" "}
            <InlineCode>gs checkpoint</InlineCode> are kept until the workspace is deleted.
          </BulletPoint>
          <BulletPoint label="Undoable rewinds:">
            Rewinding automatically checkpoints the state it replaces, so running{" "}
            <InlineCode>gs rewind</InlineCode> again undoes the rewind.
          </BulletPoint>
          <BulletPoint label="Side-by-side forks:">
            <InlineCode>gs fork</InlineCode> mounts a new lazy workspace showing the checkpoint on
            the exact base commit it was taken on, so two approaches can be compared side by side.
            (Checkpoints taken before a <InlineCode>gs sync</InlineCode> moved the base are opened
            with <InlineCode>gs fork</InlineCode> rather than rewound in place.)
          </BulletPoint>
        </ul>
        <p>Checkpoints are currently supported in lazy workspaces only.</p>
      </DocSectionCard>

      <DocSectionCard id="requirements" title="Requirements">
        <ul className="space-y-2.5">
          <BulletPoint label="macOS:">
            Works out of the box using macOS&apos;s built-in kext-less local NFSv3 loopback (no{" "}
            <InlineCode>macFUSE</InlineCode> install, System Settings approval, or reboot required).
            If you explicitly want FUSE instead, install{" "}
            <a
              className={docTextLinkClass}
              href="https://macfuse.github.io"
              rel="noopener noreferrer"
              target="_blank"
            >
              macFUSE
            </a>{" "}
            and pass <InlineCode>--backend fuse</InlineCode> (or set{" "}
            <InlineCode>GS_MOUNT_BACKEND=fuse</InlineCode>).
          </BulletPoint>
          <BulletPoint label="Linux:">
            FUSE 3 (<InlineCode>/dev/fuse</InlineCode> and <InlineCode>fusermount3</InlineCode>,
            typically from the <InlineCode>fuse3</InlineCode> package). No root privileges required.
          </BulletPoint>
          <BulletPoint label="Windows:">
            Lazy mounts are not supported yet; use a standard checkout with{" "}
            <InlineCode>gs init</InlineCode>.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="troubleshooting" title="Troubleshooting">
        <ul className="space-y-2.5">
          <BulletPoint label="gs doctor:">
            Checks CLI version, authentication, server reachability, and mount prerequisites. On
            Linux, <InlineCode>gs mount</InlineCode> also reports missing FUSE 3 prerequisites
            directly.
          </BulletPoint>
          <BulletPoint label="gs mount status [dir]:">
            Shows the workspace&apos;s active mount backend (<InlineCode>nfs</InlineCode> or{" "}
            <InlineCode>fuse</InlineCode>), base commit, how much content has been fetched, and
            recent errors with paths and reasons.
          </BulletPoint>
          <BulletPoint label="Working offline:">
            Cached reads and all local edits keep working without a network connection. Uncached
            reads retry briefly and then fail fast for a cooldown window so builds do not hang on
            every file. Run <InlineCode>gs fetch</InlineCode> before going offline.
          </BulletPoint>
          <BulletPoint label="Stale or dead mount:">
            If the serving process was killed abruptly, run{" "}
            <InlineCode>fusermount3 -u &lt;dir&gt;</InlineCode> (Linux) or{" "}
            <InlineCode>umount &lt;dir&gt;</InlineCode> (macOS) to clear the mount point, then{" "}
            <InlineCode>gs mount &lt;dir&gt;</InlineCode> to reattach the workspace with all local
            edits intact.
          </BulletPoint>
        </ul>
        <p>
          Compare CoW and lazy workspaces against Git in <DocLink section="vs-worktrees">vs. Git</DocLink>.
        </p>
      </DocSectionCard>
    </div>
  );
}
