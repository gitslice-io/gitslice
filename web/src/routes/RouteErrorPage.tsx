import { Link, type ErrorComponentProps } from "@tanstack/react-router";
import { useEffect } from "react";

import { isChunkLoadError, tryReloadStaleChunk } from "../lib/chunkRecovery";

export function RouteErrorPage({ error, reset }: ErrorComponentProps) {
  const staleChunk = isChunkLoadError(error);

  useEffect(() => {
    if (staleChunk) {
      tryReloadStaleChunk();
    }
  }, [staleChunk]);

  return (
    <section className="mx-auto w-full max-w-xl px-4 py-12 text-center sm:py-16">
      <p className="text-sm font-semibold text-slate-500 dark:text-zinc-400">
        {staleChunk ? "Update available" : "Error"}
      </p>
      <h1 className="mt-2 text-2xl font-semibold text-zinc-950 dark:text-zinc-50">
        {staleChunk ? "A newer version of Gitslice is live" : "Something went wrong"}
      </h1>
      <p className="mt-3 text-sm leading-6 text-slate-600 dark:text-zinc-400">
        {staleChunk
          ? "This tab was open across a deploy and tried to load an older page bundle. Reload to pick up the latest version."
          : "An unexpected error occurred while rendering this page. Reloading usually resolves it."}
      </p>
      <div className="mt-6 flex flex-wrap items-center justify-center gap-2">
        <button
          className="inline-flex min-h-9 cursor-pointer items-center rounded-md bg-zinc-950 px-3 py-1.5 text-sm font-semibold text-white transition hover:bg-zinc-800 dark:bg-zinc-100 dark:text-zinc-950 dark:hover:bg-white"
          onClick={() => window.location.reload()}
          type="button"
        >
          Reload page
        </button>
        {!staleChunk ? (
          <button
            className="inline-flex min-h-9 cursor-pointer items-center rounded-md border border-slate-300 bg-white px-3 py-1.5 text-sm font-medium text-slate-700 transition hover:bg-slate-50 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-300 dark:hover:bg-zinc-950"
            onClick={() => reset()}
            type="button"
          >
            Try again
          </button>
        ) : null}
        <Link
          className="inline-flex min-h-9 items-center rounded-md border border-slate-300 bg-white px-3 py-1.5 text-sm font-medium text-slate-700 transition hover:bg-slate-50 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-300 dark:hover:bg-zinc-950"
          reloadDocument
          to="/"
        >
          Go to Gitslice
        </Link>
      </div>
    </section>
  );
}
