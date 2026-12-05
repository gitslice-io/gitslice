import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState, type FormEvent } from "react";

import type { SliceGitMirror, SliceRef } from "../../api/types";
import { useApi } from "../../api/useApi";
import { cn } from "../../lib/cn";
import { sliceSecretsQuery } from "../../queries/secrets";
import {
  sliceGitMirrorKey,
  sliceGitMirrorQuery
} from "../../queries/slices";
import { ConfirmDialog } from "../ConfirmDialog";
import { Timestamp } from "../Timestamp";
import { Button } from "../ui/Button";
import { InfoPopover } from "../ui/InfoPopover";
import { Input } from "../ui/Input";
import { Select } from "../ui/Select";
import { SliceLoadingBlock, SliceNotice, SlicePanel, getErrorMessage } from "./SlicePageParts";

const labelClass = "grid gap-1 text-xs font-medium text-slate-600 dark:text-zinc-400";

type Draft = {
  url: string;
  branch: string;
  username: string;
  tokenSecret: string;
  mode: "push" | "follow";
  webhookSecret: string;
  pollIntervalSeconds: string;
  mirrorChangesets: boolean;
  changesetRefPrefix: string;
  openPullRequests: boolean;
  prIdentity: "author" | "controller" | "mirror";
  requireUserIdentity: boolean;
};

function normalizePRIdentity(value?: string): "author" | "controller" | "mirror" {
  if (value === "controller" || value === "mirror") {
    return value;
  }
  return "author";
}

function draftOf(mirror: SliceGitMirror | null): Draft {
  return {
    url: mirror?.url ?? "",
    branch: mirror?.branch ?? "",
    username: mirror?.username ?? "",
    tokenSecret: mirror?.tokenSecret ?? "",
    mode: mirror?.mode === "follow" ? "follow" : "push",
    webhookSecret: mirror?.webhookSecret ?? "",
    pollIntervalSeconds: mirror?.pollIntervalSeconds ? String(mirror.pollIntervalSeconds) : "",
    mirrorChangesets: Boolean(mirror?.mirrorChangesets || mirror?.openPullRequests),
    changesetRefPrefix: mirror?.changesetRefPrefix ?? "",
    openPullRequests: Boolean(mirror?.openPullRequests),
    prIdentity: normalizePRIdentity(mirror?.prIdentity),
    requireUserIdentity: Boolean(mirror?.requireUserIdentity)
  };
}

export const sliceGitMirrorQueryKey = sliceGitMirrorKey;

/**
 * The slice's Git mirror (design/35_git_mirrors.md): the server pushes every
 * landing and tag to a repository elsewhere, such as GitHub. The token is one
 * of the slice's secrets, chosen by name.
 */
export function SliceGitMirrorPanel({ slice }: { slice: SliceRef }) {
  const api = useApi();
  const queryClient = useQueryClient();
  const queryKey = sliceGitMirrorKey(slice);
  const [draft, setDraft] = useState<Draft>(draftOf(null));
  const [removing, setRemoving] = useState(false);
  const [message, setMessage] = useState("");
  const [error, setError] = useState("");

  const mirrorQuery = useQuery({
    ...sliceGitMirrorQuery(api, slice),
    // Follow a push while one is waiting.
    refetchInterval: (query) => (query.state.data?.pending ? 3000 : false)
  });
  const secretsQuery = useQuery(sliceSecretsQuery(api, slice));
  const mirror = mirrorQuery.data ?? null;
  useEffect(() => {
    setDraft(draftOf(mirror));
    // Reset the form when the saved setting changes, not on every poll.
  }, [
    mirror?.url,
    mirror?.branch,
    mirror?.username,
    mirror?.tokenSecret,
    mirror?.mode,
    mirror?.webhookSecret,
    mirror?.pollIntervalSeconds,
    mirror?.mirrorChangesets,
    mirror?.changesetRefPrefix,
    mirror?.openPullRequests,
    mirror?.prIdentity,
    mirror?.requireUserIdentity
  ]);

  const refresh = () => queryClient.invalidateQueries({ queryKey });
  const onError = (err: unknown) => {
    setMessage("");
    setError(getErrorMessage(err));
  };
  const save = useMutation({
    mutationFn: () => {
      const parsedPoll = draft.pollIntervalSeconds.trim() ? Number.parseInt(draft.pollIntervalSeconds.trim(), 10) : 0;
      const openPRs = draft.mirrorChangesets && draft.openPullRequests;
      return api.setSliceGitMirror({
        slice,
        url: draft.url.trim(),
        branch: draft.branch.trim(),
        username: draft.username.trim(),
        tokenSecret: draft.tokenSecret,
        mode: draft.mode,
        webhookSecret: draft.mode === "follow" ? draft.webhookSecret : "",
        pollIntervalSeconds: draft.mode === "follow" && Number.isFinite(parsedPoll) && parsedPoll > 0 ? parsedPoll : 0,
        mirrorChangesets: draft.mirrorChangesets || openPRs,
        changesetRefPrefix: draft.mirrorChangesets ? draft.changesetRefPrefix.trim() : "",
        openPullRequests: openPRs,
        prIdentity: openPRs ? draft.prIdentity : "author",
        requireUserIdentity: openPRs && draft.prIdentity !== "mirror" ? draft.requireUserIdentity : false
      });
    },
    onSuccess: async (saved) => {
      setError("");
      setMessage(
        saved.mode === "follow"
          ? "Saved. Follower sync starts in a moment."
          : "Saved. The first push starts in a moment."
      );
      queryClient.setQueryData(queryKey, saved);
      await refresh();
    },
    onError
  });
  const push = useMutation({
    mutationFn: () => api.pushSliceGitMirror({ slice }),
    onSuccess: async (saved) => {
      setError("");
      setMessage(saved.mode === "follow" ? "Sync queued." : "Push queued.");
      queryClient.setQueryData(queryKey, saved);
      await refresh();
    },
    onError
  });
  const remove = useMutation({
    mutationFn: () => api.deleteSliceGitMirror({ slice }),
    onSuccess: async () => {
      setRemoving(false);
      setError("");
      setMessage("Mirroring stopped. The remote keeps what it has.");
      queryClient.setQueryData(queryKey, null);
      await refresh();
    },
    onError: (err) => {
      setRemoving(false);
      onError(err);
    }
  });
  const busy = save.isPending || push.isPending || remove.isPending;
  const secretNames = Array.from(new Set((secretsQuery.data ?? []).map((s) => s.name ?? "").filter(Boolean))).sort();
  if (draft.tokenSecret && !secretNames.includes(draft.tokenSecret)) {
    secretNames.unshift(draft.tokenSecret);
  }
  if (draft.webhookSecret && !secretNames.includes(draft.webhookSecret)) {
    secretNames.unshift(draft.webhookSecret);
  }
  const isFollow = draft.mode === "follow";
  const changed = JSON.stringify(draft) !== JSON.stringify(draftOf(mirror));

  const submit = (event: FormEvent) => {
    event.preventDefault();
    save.mutate();
  };

  return (
    <SlicePanel>
      <div className="flex items-center gap-1.5">
        <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">Git mirror &amp; follower sync</h2>
        <InfoPopover docSection="mirrors" label="About Git mirrors">
          In push mode, Gitslice is the source of truth. In follow mode, GitHub stays the source of
          truth, direct submits to <code className="font-mono text-[11px]">main</code> are disabled,
          and changesets can open draft GitHub PRs.
        </InfoPopover>
      </div>
      <p className="mt-1 max-w-2xl text-sm leading-6 text-slate-600 dark:text-zinc-400">
        Push landings from this slice to GitHub, or follow a GitHub branch continuously.
      </p>

      {mirrorQuery.isLoading ? (
        <div className="mt-4">
          <SliceLoadingBlock />
        </div>
      ) : mirrorQuery.isError ? (
        <div className="mt-4">
          <SliceNotice title="Could not load the mirror" tone="error">
            {getErrorMessage(mirrorQuery.error)}
          </SliceNotice>
        </div>
      ) : (
        <>
          {mirror ? <MirrorStatus mirror={mirror} /> : null}
          <form className="mt-4 grid gap-3" onSubmit={submit}>
            <div className="grid gap-3 sm:grid-cols-3">
              <label className={labelClass}>
                Sync direction
                <Select
                  disabled={busy}
                  onChange={(event) =>
                    setDraft({ ...draft, mode: event.target.value === "follow" ? "follow" : "push" })
                  }
                  value={draft.mode}
                >
                  <option value="push">Push (Gitslice → Git)</option>
                  <option value="follow">Follow (Git → Gitslice)</option>
                </Select>
              </label>
              <label className={cn(labelClass, "sm:col-span-2")}>
                Repository URL
                <Input
                  autoComplete="off"
                  disabled={busy}
                  monospace
                  onChange={(event) => setDraft({ ...draft, url: event.target.value })}
                  placeholder="https://github.com/owner/repo.git"
                  required
                  spellCheck={false}
                  type="url"
                  value={draft.url}
                />
              </label>
            </div>
            <div className="grid gap-3 sm:grid-cols-3">
              <label className={labelClass}>
                Token secret
                <Select
                  disabled={busy}
                  onChange={(event) => setDraft({ ...draft, tokenSecret: event.target.value })}
                  value={draft.tokenSecret}
                >
                  <option value="">{isFollow ? "None (public repo)" : "None (public push)"}</option>
                  {secretNames.map((name) => (
                    <option key={name} value={name}>
                      {name}
                    </option>
                  ))}
                </Select>
              </label>
              <label className={labelClass}>
                Branch
                <Input
                  autoComplete="off"
                  disabled={busy}
                  monospace
                  onChange={(event) => setDraft({ ...draft, branch: event.target.value })}
                  placeholder="main"
                  spellCheck={false}
                  value={draft.branch}
                />
              </label>
              <label className={labelClass}>
                User name
                <Input
                  autoComplete="off"
                  disabled={busy}
                  monospace
                  onChange={(event) => setDraft({ ...draft, username: event.target.value })}
                  placeholder="x-access-token"
                  spellCheck={false}
                  value={draft.username}
                />
              </label>
            </div>
            {isFollow ? (
              <div className="grid gap-3 rounded-md border border-slate-200 px-3 py-2.5 sm:grid-cols-2 dark:border-zinc-800">
                <label className={labelClass}>
                  GitHub webhook secret (optional)
                  <Select
                    disabled={busy}
                    onChange={(event) => setDraft({ ...draft, webhookSecret: event.target.value })}
                    value={draft.webhookSecret}
                  >
                    <option value="">None (polling only)</option>
                    {secretNames.map((name) => (
                      <option key={name} value={name}>
                        {name}
                      </option>
                    ))}
                  </Select>
                </label>
                <label className={labelClass}>
                  Poll interval (seconds)
                  <Input
                    autoComplete="off"
                    disabled={busy}
                    min={10}
                    max={86400}
                    monospace
                    onChange={(event) => setDraft({ ...draft, pollIntervalSeconds: event.target.value })}
                    placeholder="60"
                    type="number"
                    value={draft.pollIntervalSeconds}
                  />
                </label>
                <p className="text-xs text-slate-500 sm:col-span-2 dark:text-zinc-400">
                  Direct <code className="font-mono">gs submit</code> to <code className="font-mono">main</code> is
                  blocked while following. Configure a GitHub webhook for <code className="font-mono">push</code> (and{" "}
                  <code className="font-mono">pull_request</code> when auto-opening PRs) pointing to{" "}
                  <code className="font-mono">
                    {mirror?.webhookPath || `/git/webhooks/github/${slice.account}/${slice.slice}`}
                  </code>{" "}
                  for instant ingestion and automatic changeset completion on merge.
                </p>
              </div>
            ) : null}
            <div className="grid gap-3 rounded-md border border-slate-200 px-3 py-2.5 dark:border-zinc-800">
              <label className="flex items-start gap-2.5 text-sm text-zinc-800 dark:text-zinc-200">
                <input
                  checked={draft.mirrorChangesets}
                  className="mt-1 size-4 rounded border-slate-300 accent-zinc-900 dark:border-zinc-700 dark:accent-zinc-100"
                  disabled={busy}
                  onChange={(event) =>
                    setDraft({
                      ...draft,
                      mirrorChangesets: event.target.checked,
                      openPullRequests: event.target.checked ? draft.openPullRequests : false
                    })
                  }
                  type="checkbox"
                />
                <span>
                  <span className="font-medium">Mirror draft changesets</span>
                  <span className="mt-0.5 block text-xs text-slate-500 dark:text-zinc-400">
                    Push each draft changeset to{" "}
                    <code className="font-mono">
                      refs/heads/{draft.changesetRefPrefix.trim() || "gitslice/cs-"}&lt;id&gt;
                    </code>{" "}
                    (deleted on submit or abandon) and emit{" "}
                    <code className="font-mono">changeset.mirrored</code> for external CI such as
                    GitHub Actions.
                  </span>
                </span>
              </label>
              {draft.mirrorChangesets ? (
                <>
                  <label className="flex items-start gap-2.5 pl-6 text-sm text-zinc-800 dark:text-zinc-200">
                    <input
                      checked={draft.openPullRequests}
                      className="mt-1 size-4 rounded border-slate-300 accent-zinc-900 dark:border-zinc-700 dark:accent-zinc-100"
                      disabled={busy}
                      onChange={(event) => setDraft({ ...draft, openPullRequests: event.target.checked })}
                      type="checkbox"
                    />
                    <span>
                      <span className="font-medium">Auto-open GitHub Pull Requests (Land through GitHub)</span>
                      <span className="mt-0.5 block text-xs text-slate-500 dark:text-zinc-400">
                        Automatically open and update a GitHub PR for each draft changeset, close it on abandon,
                        and mark the Gitslice changeset submitted once the PR merges into{" "}
                        <code className="font-mono">{draft.branch.trim() || "main"}</code>. Requires a token with{" "}
                        <span className="font-medium">Pull requests: Read and write</span>.
                      </span>
                    </span>
                  </label>
                  {draft.openPullRequests ? (
                    <div className="grid gap-3 pl-6">
                      <label className={labelClass}>
                        PR author identity
                        <Select
                          disabled={busy}
                          onChange={(event) => {
                            const next = normalizePRIdentity(event.target.value);
                            setDraft({
                              ...draft,
                              prIdentity: next,
                              requireUserIdentity: next === "mirror" ? false : draft.requireUserIdentity
                            });
                          }}
                          value={draft.prIdentity}
                        >
                          <option value="author">Author (recommended: humans use own GitHub token; agents use mirror token &amp; request controller review)</option>
                          <option value="controller">Controller (claimed agents also open PRs with their controller&apos;s GitHub token)</option>
                          <option value="mirror">Mirror token (always open PRs with the shared slice token)</option>
                        </Select>
                      </label>
                      {draft.prIdentity !== "mirror" ? (
                        <label className="flex items-start gap-2.5 text-sm text-zinc-800 dark:text-zinc-200">
                          <input
                            checked={draft.requireUserIdentity}
                            className="mt-1 size-4 rounded border-slate-300 accent-zinc-900 dark:border-zinc-700 dark:accent-zinc-100"
                            disabled={busy}
                            onChange={(event) => setDraft({ ...draft, requireUserIdentity: event.target.checked })}
                            type="checkbox"
                          />
                          <span>
                            <span className="font-medium">Require linked GitHub identity</span>
                            <span className="mt-0.5 block text-xs text-slate-500 dark:text-zinc-400">
                              Refuse to fall back to the shared slice mirror token when a human author has not linked GitHub via{" "}
                              <code className="font-mono">gs auth github</code> or Account Settings.
                            </span>
                          </span>
                        </label>
                      ) : null}
                    </div>
                  ) : null}
                  <label className={labelClass}>
                    Changeset branch prefix
                    <Input
                      autoComplete="off"
                      disabled={busy}
                      monospace
                      onChange={(event) => setDraft({ ...draft, changesetRefPrefix: event.target.value })}
                      placeholder="gitslice/cs-"
                      spellCheck={false}
                      value={draft.changesetRefPrefix}
                    />
                  </label>
                </>
              ) : null}
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Button disabled={busy || !draft.url.trim() || (mirror !== null && !changed)} size="md" type="submit" variant="primary">
                {save.isPending ? "Saving..." : mirror ? "Save changes" : isFollow ? "Start following" : "Start mirroring"}
              </Button>
              {mirror ? (
                <>
                  <Button disabled={busy} onClick={() => push.mutate()}>
                    {push.isPending ? "Queuing..." : mirror.mode === "follow" ? "Sync now" : "Push now"}
                  </Button>
                  <Button disabled={busy} onClick={() => setRemoving(true)} variant="danger">
                    Stop mirroring
                  </Button>
                </>
              ) : null}
            </div>
          </form>
        </>
      )}

      {error ? (
        <div className="mt-3">
          <SliceNotice title="Could not change the mirror" tone="error">
            {error}
          </SliceNotice>
        </div>
      ) : message ? (
        <p className="mt-3 text-sm text-emerald-700 dark:text-emerald-300">{message}</p>
      ) : null}

      <ConfirmDialog
        busy={remove.isPending}
        confirmLabel="Stop mirroring"
        message={<>The server stops pushing to {mirror?.url}. The repository keeps what it has.</>}
        onCancel={() => setRemoving(false)}
        onConfirm={() => remove.mutate()}
        open={removing}
        title="Stop mirroring?"
        tone="danger"
      />
    </SlicePanel>
  );
}

function MirrorStatus({ mirror }: { mirror: SliceGitMirror }) {
  const failing = Boolean(mirror.lastError);
  const isFollow = mirror.mode === "follow";
  return (
    <div className="mt-4 grid gap-1 rounded-md border border-slate-200 px-3 py-2 text-sm dark:border-zinc-800">
      <p className="text-zinc-800 dark:text-zinc-200">
        <span
          className={cn(
            "mr-2 inline-block size-2 rounded-full align-middle",
            failing ? "bg-rose-500" : mirror.pending ? "bg-amber-500" : "bg-emerald-500"
          )}
        />
        <span className="font-medium">
          {failing
            ? isFollow
              ? "Sync failing"
              : "Push failing"
            : mirror.pending
              ? isFollow
                ? "Sync pending"
                : "Push pending"
              : "Up to date"}
        </span>
        {isFollow ? <span className="ml-1.5 text-xs text-slate-500 dark:text-zinc-400">(following Git)</span> : null}
        {mirror.lastPushedCommit ? (
          <>
            {isFollow ? " · last synced " : " · last pushed "}
            <code className="font-mono text-xs">{mirror.lastPushedCommit.slice(0, 12)}</code>{" "}
            <Timestamp relative value={mirror.lastPushedAt} />
          </>
        ) : null}
      </p>
      {mirror.root ? (
        <p className="text-xs text-slate-500 dark:text-zinc-400">
          {isFollow ? (
            <>
              Remote repository root syncs into <code className="font-mono">{mirror.root}</code>.
            </>
          ) : (
            <>
              <code className="font-mono">{mirror.root}</code> becomes the repository root.
            </>
          )}
        </p>
      ) : null}
      {isFollow && mirror.webhookPath ? (
        <p className="text-xs text-slate-500 dark:text-zinc-400">
          Webhook endpoint: <code className="font-mono">{mirror.webhookPath}</code>
          {mirror.webhookSecret ? ` (secret ${mirror.webhookSecret})` : " (polling only)"} · poll every{" "}
          {mirror.pollIntervalSeconds || 60}s.
        </p>
      ) : null}
      {mirror.mirrorChangesets ? (
        <p className="text-xs text-slate-500 dark:text-zinc-400">
          Draft changesets mirror to{" "}
          <code className="font-mono">refs/heads/{mirror.changesetRefPrefix || "gitslice/cs-"}&lt;id&gt;</code>
          {mirror.openPullRequests ? " and automatically open GitHub Pull Requests." : "."}
        </p>
      ) : null}
      {failing ? (
        <p className="whitespace-pre-wrap break-words font-mono text-xs text-rose-700 dark:text-rose-300">
          {mirror.lastError}
          {mirror.nextAttemptAt ? (
            <span className="font-sans">
              {" "}
              (next try <Timestamp relative value={mirror.nextAttemptAt} />)
            </span>
          ) : null}
        </p>
      ) : null}
      {mirror.changesetMirrors && mirror.changesetMirrors.length > 0 ? (
        <div className="mt-2 grid gap-1.5 border-t border-slate-200 pt-2 dark:border-zinc-800">
          <p className="text-xs font-medium text-slate-600 dark:text-zinc-400">
            Recent draft changeset mirrors
          </p>
          <ul className="grid gap-1 text-xs">
            {mirror.changesetMirrors.map((task) => {
              const taskFailing = Boolean(task.lastError);
              const shortId = (task.changesetId ?? "").replace(/^cs_/, "").slice(0, 10);
              return (
                <li className="grid gap-0.5" key={`${task.changesetId}-${task.ref}`}>
                  <div className="flex flex-wrap items-center gap-1.5 text-zinc-700 dark:text-zinc-300">
                    <span
                      className={cn(
                        "inline-block size-1.5 rounded-full",
                        taskFailing ? "bg-rose-500" : task.pending ? "bg-amber-500" : "bg-emerald-500"
                      )}
                    />
                    <a
                      className="font-mono underline-offset-2 hover:underline"
                      href={`/cs/${shortId}`}
                    >
                      {shortId || task.changesetId}
                    </a>
                    {task.ref ? (
                      <code className="font-mono text-slate-500 dark:text-zinc-400">{task.ref}</code>
                    ) : null}
                    <span className="text-slate-500 dark:text-zinc-400">
                      {taskFailing
                        ? `${task.action || "push"} failing`
                        : task.pending
                          ? `${task.action || "push"} pending`
                          : task.action === "delete"
                            ? "deleted"
                            : "mirrored"}
                    </span>
                    {task.lastGitSha ? (
                      <code className="font-mono text-slate-500 dark:text-zinc-400">
                        {task.lastGitSha.slice(0, 12)}
                      </code>
                    ) : null}
                    {task.prNumber ? (
                      task.prUrl ? (
                        <a
                          className="font-mono text-sky-700 underline-offset-2 hover:underline dark:text-sky-400"
                          href={task.prUrl}
                          rel="noopener noreferrer"
                          target="_blank"
                        >
                          PR #{task.prNumber} ({task.prState || "open"})
                        </a>
                      ) : (
                        <span className="font-mono text-slate-500 dark:text-zinc-400">
                          PR #{task.prNumber} ({task.prState || "open"})
                        </span>
                      )
                    ) : null}
                  </div>
                  {taskFailing ? (
                    <p className="whitespace-pre-wrap break-words pl-3 font-mono text-[11px] text-rose-700 dark:text-rose-300">
                      {task.lastError}
                      {task.nextAttemptAt ? (
                        <span className="font-sans">
                          {" "}
                          (next try <Timestamp relative value={task.nextAttemptAt} />)
                        </span>
                      ) : null}
                    </p>
                  ) : null}
                </li>
              );
            })}
          </ul>
        </div>
      ) : null}
    </div>
  );
}
