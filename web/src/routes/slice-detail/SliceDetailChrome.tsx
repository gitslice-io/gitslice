import { useState } from "react";
import { Link } from "@tanstack/react-router";

import { AnalyticsEvents, AnalyticsProps } from "../../analytics/events";
import { capture } from "../../analytics/posthog";
import { MobileDetailsToggle } from "../../components/MobileDetails";
import { Button, buttonClassName } from "../../components/ui/Button";
import { shortHash } from "../../lib/objectId";
import { CheckoutMenu } from "./CheckoutMenu";

export function SliceHeaderActions({
  sliceLabel,
  sliceRouteParams,
  canConfigure,
  commitId,
  gitUrl,
  onOpenFinder,
  onOpenTags
}: {
  sliceLabel: string;
  sliceRouteParams: { account: string; slice: string } | null | undefined;
  canConfigure: boolean;
  commitId: string;
  gitUrl: string;
  onOpenFinder: () => void;
  onOpenTags?: () => void;
}) {
  return (
    <>
      <Link
        className={buttonClassName({ className: "border-slate-300 py-1.5 font-semibold dark:border-zinc-700" })}
        search={{ slice: sliceLabel }}
        to="/changesets"
      >
        Changesets
      </Link>
      {onOpenTags ? (
        <Button
          className="border-slate-300 py-1.5 font-semibold dark:border-zinc-700"
          onClick={onOpenTags}
          size="sm"
          title="The slice's release tags"
          variant="secondary"
        >
          Tags
        </Button>
      ) : null}
      {canConfigure && sliceRouteParams ? (
        <Link
          className={buttonClassName({ className: "border-slate-300 py-1.5 font-semibold dark:border-zinc-700" })}
          params={sliceRouteParams}
          to="/slices/$account/$slice/settings"
        >
          Settings
        </Link>
      ) : null}
      {commitId ? (
        <Button
          className="border-slate-300 py-1.5 font-semibold dark:border-zinc-700"
          onClick={onOpenFinder}
          size="sm"
          title="Go to a file by name (t)"
          variant="secondary"
        >
          Find file
        </Button>
      ) : null}
      <CheckoutMenu gitUrl={gitUrl} sliceRef={sliceLabel} />
    </>
  );
}

const INSTALL_CLI_COMMAND = "curl -fsSL https://gitslice.io/install.sh | sh";

// Compact quickstart strip shown to signed-out visitors landing on a public
// slice root so they can copy the CLI install command or jump straight to docs.
export function SignedOutQuickstartBanner({ sliceLabel }: { sliceLabel: string }) {
  const [copied, setCopied] = useState(false);

  async function copyInstallCommand() {
    try {
      await navigator.clipboard.writeText(INSTALL_CLI_COMMAND);
      capture(AnalyticsEvents.installCmdCopied, {
        [AnalyticsProps.source]: "slice_quickstart_banner",
        [AnalyticsProps.sliceId]: sliceLabel
      });
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1800);
    } catch {
      // Ignore clipboard failures in restricted environments.
    }
  }

  return (
    <div
      aria-label="Gitslice quickstart"
      className="mb-3 flex flex-col gap-2.5 rounded-lg border border-slate-200 bg-slate-50/90 px-3.5 py-2.5 text-sm text-slate-700 dark:border-zinc-800 dark:bg-zinc-900/80 dark:text-zinc-300 sm:flex-row sm:flex-wrap sm:items-center sm:justify-between"
      role="region"
    >
      <div className="flex min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1">
        <span className="font-semibold text-zinc-950 dark:text-zinc-50">
          Try <span className="font-mono text-xs sm:text-sm">{sliceLabel}</span> locally
        </span>
        <span className="hidden text-slate-400 dark:text-zinc-600 sm:inline" aria-hidden="true">
          ·
        </span>
        <span className="text-xs text-slate-600 dark:text-zinc-400">
          Shared-storage CoW &amp; lazy workspaces for teams and coding agents
        </span>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <div className="flex min-w-0 max-w-full items-center gap-1.5 rounded-md border border-slate-200 bg-white px-2.5 py-1 font-mono text-xs text-zinc-900 dark:border-zinc-700 dark:bg-zinc-950 dark:text-zinc-100">
          <code className="truncate">{INSTALL_CLI_COMMAND}</code>
          <button
            aria-label="Copy install command"
            className="shrink-0 rounded px-1.5 py-0.5 text-[11px] font-semibold text-slate-600 transition hover:bg-slate-100 hover:text-zinc-950 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-50"
            onClick={() => void copyInstallCommand()}
            type="button"
          >
            {copied ? "Copied" : "Copy"}
          </button>
        </div>
        <Link
          className={buttonClassName({
            className: "border-slate-300 py-1 text-xs font-semibold dark:border-zinc-700"
          })}
          onClick={() =>
            capture(AnalyticsEvents.docCtaClicked, {
              [AnalyticsProps.source]: "slice_quickstart_banner",
              [AnalyticsProps.target]: "/doc",
              [AnalyticsProps.sliceId]: sliceLabel
            })
          }
          to="/doc"
        >
          Read Docs
        </Link>
        <Link
          className="text-xs font-semibold text-slate-700 underline decoration-slate-300 underline-offset-4 hover:text-zinc-950 hover:decoration-zinc-500 dark:text-zinc-300 dark:decoration-zinc-700 dark:hover:text-zinc-50"
          onClick={() =>
            capture(AnalyticsEvents.docCtaClicked, {
              [AnalyticsProps.source]: "slice_quickstart_banner",
              [AnalyticsProps.target]: "/doc/vs-worktrees",
              [AnalyticsProps.sliceId]: sliceLabel
            })
          }
          params={{ section: "vs-worktrees" }}
          to="/doc/$section"
        >
          vs. Git
        </Link>
      </div>
    </div>
  );
}

// PinnedCommitBanner says the slice is shown at an older commit (a tag's),
// read-only, and links back to the latest.
export function PinnedCommitBanner({
  commitId,
  tagNames,
  sliceRouteParams,
  selectedPath
}: {
  commitId: string;
  tagNames: string[];
  sliceRouteParams: { account: string; slice: string } | null | undefined;
  selectedPath: string;
}) {
  return (
    <div
      className="mb-3 flex flex-wrap items-center justify-between gap-2 rounded-md border border-amber-200 dark:border-amber-900/60 bg-amber-50 dark:bg-amber-950/30 px-3 py-2 text-sm text-amber-900 dark:text-amber-200"
      role="status"
    >
      <span className="min-w-0">
        Browsing{" "}
        {tagNames.length > 0 ? (
          <>
            tag <span className="font-mono font-semibold">{tagNames.join(", ")}</span> at{" "}
          </>
        ) : (
          "commit "
        )}
        <span className="font-mono" title={commitId}>
          {shortHash(commitId)}
        </span>
        . Files are read-only here.
      </span>
      {sliceRouteParams ? (
        <Link
          className="shrink-0 font-semibold underline decoration-amber-400 underline-offset-4 hover:decoration-amber-700"
          params={sliceRouteParams}
          search={selectedPath ? { path: selectedPath } : {}}
          to="/slices/$account/$slice"
        >
          Back to latest
        </Link>
      ) : null}
    </div>
  );
}

export function MobileFileBar({ name, onBack }: { name: string; onBack(): void }) {
  return (
    <div className="sticky top-0 z-30 mb-3 flex items-center gap-2 border-b border-slate-200 dark:border-zinc-800 bg-slate-50/95 dark:bg-zinc-950/95 py-2 backdrop-blur lg:hidden">
      <Button
        aria-label="Back to files"
        className="shrink-0 border-slate-300 font-semibold text-sm dark:border-zinc-700"
        onClick={onBack}
        size="sm"
        variant="secondary"
      >
        ← Files
      </Button>
      <span
        className="min-w-0 flex-1 truncate font-mono text-sm font-semibold text-zinc-950 dark:text-zinc-50"
        title={name}
      >
        {name}
      </span>
      <MobileDetailsToggle />
    </div>
  );
}

export function CreatingChangesetOverlay() {
  return (
    <div
      aria-busy="true"
      aria-live="polite"
      className="fixed inset-0 z-50 flex items-center justify-center bg-slate-900/30 dark:bg-black/50 backdrop-blur-sm"
      role="status"
    >
      <div className="flex items-center gap-3 rounded-lg border border-slate-200 dark:border-zinc-800 bg-white dark:bg-zinc-900 px-5 py-4 shadow-xl">
        <span
          aria-hidden="true"
          className="h-5 w-5 animate-spin rounded-full border-2 border-slate-300 dark:border-zinc-700 border-t-zinc-900 dark:border-t-zinc-100"
        />
        <span className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
          Creating changeset…
        </span>
      </div>
    </div>
  );
}

export function ChangesetErrorToast({
  message,
  onDismiss
}: {
  message: string;
  onDismiss: () => void;
}) {
  return (
    <div
      className="fixed inset-x-0 bottom-4 z-50 mx-auto w-[min(28rem,calc(100%-2rem))] rounded-md border border-rose-200 dark:border-rose-900/60 bg-rose-50 dark:bg-rose-950/40 px-4 py-3 text-sm text-rose-900 dark:text-rose-200 shadow-lg"
      role="alert"
    >
      <div className="flex items-start justify-between gap-3">
        <span className="min-w-0 break-words">{message}</span>
        <button
          className="shrink-0 font-semibold underline decoration-rose-300 underline-offset-4 hover:decoration-rose-700"
          onClick={onDismiss}
          type="button"
        >
          Dismiss
        </button>
      </div>
    </div>
  );
}
