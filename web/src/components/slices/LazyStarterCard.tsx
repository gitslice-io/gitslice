import { Link } from "@tanstack/react-router";
import { useEffect, useId, useState } from "react";

import { ensureCopyCommandListener } from "../../lib/copyCommand";
import { buttonClassName } from "../ui/Button";

const DISMISS_STORAGE_KEY = "gitslice.dismissedLazyStarter.v1";

const INSTALL_CMD = "curl -fsSL https://gitslice.io/install.sh | sh && gs auth login";
const LAZY_LINUX_CMD = [
  "gs init --lazy sandbox/linux ~/linux-demo",
  "cd ~/linux-demo",
  'echo "// hello from gitslice" >> sandbox/linux/init/main.c',
  'gs create --all -m "try lazy workspace on linux"'
].join("\n");

function readDismissed(): boolean {
  if (typeof window === "undefined") {
    return false;
  }
  try {
    return window.localStorage.getItem(DISMISS_STORAGE_KEY) === "1";
  } catch {
    return false;
  }
}

function writeDismissed(): void {
  if (typeof window === "undefined") {
    return;
  }
  try {
    window.localStorage.setItem(DISMISS_STORAGE_KEY, "1");
  } catch {
    // Ignore private-mode / storage quota failures.
  }
}

function CopyableCodeBlock({ code, label }: { code: string; label: string }) {
  const codeId = useId();

  useEffect(() => {
    ensureCopyCommandListener();
  }, []);

  const commandAttrs = {
    command: "--copy",
    commandfor: codeId
  } as Record<string, string>;

  return (
    <div className="doc-copyable mt-2 min-w-0 max-w-full">
      <span className="doc-copy-wrap inline-flex items-center">
        <button
          aria-label={`Copy ${label}`}
          className="doc-copy-button group inline-flex min-h-6 min-w-6 items-center justify-center rounded border border-slate-200 bg-white/95 px-1.5 py-1 text-slate-600 shadow-sm hover:border-slate-300 hover:text-zinc-950 focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-sky-600 dark:border-zinc-700 dark:bg-zinc-900/95 dark:text-zinc-300 dark:hover:border-zinc-600 dark:hover:text-zinc-50"
          type="button"
          {...commandAttrs}
        >
          <svg
            aria-hidden="true"
            className="h-3.5 w-3.5 group-data-[copied]:hidden"
            fill="none"
            stroke="currentColor"
            strokeLinecap="round"
            strokeLinejoin="round"
            strokeWidth="1.75"
            viewBox="0 0 24 24"
          >
            <rect height="14" rx="2" width="14" x="8" y="8" />
            <path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2" />
          </svg>
          <svg
            aria-hidden="true"
            className="hidden h-3.5 w-3.5 text-emerald-600 group-data-[copied]:block dark:text-emerald-400"
            fill="none"
            stroke="currentColor"
            strokeLinecap="round"
            strokeLinejoin="round"
            strokeWidth="2"
            viewBox="0 0 24 24"
          >
            <polyline points="20 6 9 17 4 12" />
          </svg>
        </button>
        <span
          className="doc-copy-tip absolute right-0 top-full z-10 mt-1 whitespace-nowrap rounded bg-zinc-950 px-2 py-0.5 text-[11px] font-medium text-white shadow dark:bg-zinc-100 dark:text-zinc-950"
          role="status"
        />
      </span>
      <pre
        className="min-w-0 max-w-full flex-1 overflow-x-auto rounded-md border border-slate-200 bg-slate-50 px-3 py-2.5 font-mono text-xs leading-5 text-slate-700 dark:border-zinc-800 dark:bg-zinc-950 dark:text-zinc-300 [@media(hover:hover)]:pr-11"
        tabIndex={0}
      >
        <code className="whitespace-pre" id={codeId}>
          {code}
        </code>
      </pre>
    </div>
  );
}

export function LazyStarterCard() {
  const [dismissed, setDismissed] = useState<boolean>(() => readDismissed());

  if (dismissed) {
    return null;
  }

  const handleDismiss = () => {
    writeDismissed();
    setDismissed(true);
  };

  return (
    <section
      aria-label="Try a lazy workspace on the Linux kernel in 60 seconds"
      className="min-w-0 max-w-full overflow-hidden rounded-lg border border-slate-200 bg-white p-4 shadow-sm shadow-slate-200/50 dark:border-zinc-800 dark:bg-zinc-900 dark:shadow-black/50 sm:p-5"
    >
      <div className="flex items-start justify-between gap-3">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <span className="rounded border border-sky-200 bg-sky-50 px-1.5 py-px text-[11px] font-semibold text-sky-700 dark:border-sky-900/60 dark:bg-sky-950/60 dark:text-sky-300">
              60s quickstart
            </span>
            <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
              Try a lazy workspace on the Linux kernel in 60 seconds
            </h2>
          </div>
          <p className="mt-1.5 max-w-3xl text-sm leading-6 text-slate-600 dark:text-zinc-400">
            Mount ~97,000 Linux kernel files on demand without cloning gigabytes, edit one file, and
            open a draft changeset — any signed-in user can propose changesets on public slices.
          </p>
        </div>
        <button
          className="shrink-0 rounded-md px-2 py-1 text-xs font-medium text-slate-500 transition hover:bg-slate-100 hover:text-zinc-950 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-100"
          onClick={handleDismiss}
          type="button"
        >
          Dismiss
        </button>
      </div>

      <div className="mt-3 flex flex-wrap items-center gap-2">
        <Link
          className={buttonClassName({ size: "sm", variant: "secondary" })}
          params={{ account: "sandbox", slice: "linux" }}
          to="/slices/$account/$slice"
        >
          Browse sandbox/linux
        </Link>
        <Link
          className={buttonClassName({ size: "sm", variant: "secondary" })}
          params={{ account: "sandbox", slice: "linux-mm" }}
          to="/slices/$account/$slice"
        >
          Browse sandbox/linux-mm
        </Link>
      </div>

      <div className="mt-4 grid grid-cols-[minmax(0,1fr)] gap-4 lg:grid-cols-2">
        <div className="min-w-0">
          <p className="text-xs font-semibold text-zinc-950 dark:text-zinc-100">
            1. Install &amp; sign in
          </p>
          <CopyableCodeBlock code={INSTALL_CMD} label="install and sign in command" />
        </div>
        <div className="min-w-0">
          <p className="text-xs font-semibold text-zinc-950 dark:text-zinc-100">
            2. Mount Linux lazily &amp; create a draft changeset
          </p>
          <CopyableCodeBlock code={LAZY_LINUX_CMD} label="Linux lazy workspace commands" />
        </div>
      </div>

      <p className="mt-3 break-words text-xs leading-5 text-slate-500 dark:text-zinc-400">
        <code className="rounded bg-slate-50 px-1 py-0.5 font-mono text-slate-700 dark:bg-zinc-950 dark:text-zinc-300">
          gs init --lazy
        </code>{" "}
        requires FUSE on Linux or macOS. On Windows or without FUSE, try the scoped subsystem slice:{" "}
        <code className="rounded bg-slate-50 px-1 py-0.5 font-mono text-slate-700 dark:bg-zinc-950 dark:text-zinc-300">
          gs init sandbox/linux-mm ~/linux-mm
        </code>
        . Only slice maintainers can submit to main.
      </p>
    </section>
  );
}
