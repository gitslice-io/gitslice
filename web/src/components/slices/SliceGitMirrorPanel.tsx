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
import { Input } from "../ui/Input";
import { Select } from "../ui/Select";
import { SliceLoadingBlock, SliceNotice, SlicePanel, getErrorMessage } from "./SlicePageParts";

const labelClass = "grid gap-1 text-xs font-medium text-slate-600 dark:text-zinc-400";

type Draft = {
  url: string;
  branch: string;
  username: string;
  tokenSecret: string;
  mirrorChangesets: boolean;
  changesetRefPrefix: string;
};

function draftOf(mirror: SliceGitMirror | null): Draft {
  return {
    url: mirror?.url ?? "",
    branch: mirror?.branch ?? "",
    username: mirror?.username ?? "",
    tokenSecret: mirror?.tokenSecret ?? "",
    mirrorChangesets: Boolean(mirror?.mirrorChangesets),
    changesetRefPrefix: mirror?.changesetRefPrefix ?? ""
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
    mirror?.mirrorChangesets,
    mirror?.changesetRefPrefix
  ]);

  const refresh = () => queryClient.invalidateQueries({ queryKey });
  const onError = (err: unknown) => {
    setMessage("");
    setError(getErrorMessage(err));
  };
  const save = useMutation({
    mutationFn: () =>
      api.setSliceGitMirror({
        slice,
        url: draft.url.trim(),
        branch: draft.branch.trim(),
        username: draft.username.trim(),
        tokenSecret: draft.tokenSecret,
        mirrorChangesets: draft.mirrorChangesets,
        changesetRefPrefix: draft.mirrorChangesets ? draft.changesetRefPrefix.trim() : ""
      }),
    onSuccess: async (saved) => {
      setError("");
      setMessage("Saved. The first push starts in a moment.");
      queryClient.setQueryData(queryKey, saved);
      await refresh();
    },
    onError
  });
  const push = useMutation({
    mutationFn: () => api.pushSliceGitMirror({ slice }),
    onSuccess: async (saved) => {
      setError("");
      setMessage("Push queued.");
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
  const changed = JSON.stringify(draft) !== JSON.stringify(draftOf(mirror));

  const submit = (event: FormEvent) => {
    event.preventDefault();
    save.mutate();
  };

  return (
    <SlicePanel>
      <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">Mirror to Git</h2>
      <p className="mt-1 max-w-2xl text-sm leading-6 text-slate-600 dark:text-zinc-400">
        Keep a copy of this slice in a Git repository elsewhere, such as GitHub. Every landing and
        tag is pushed within moments, fast-forward only. For GitHub, add a fine-grained token with
        Contents read and write on that one repository as a secret above, then choose it here.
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
            <label className={labelClass}>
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
            <div className="grid gap-3 sm:grid-cols-3">
              <label className={labelClass}>
                Token secret
                <Select
                  disabled={busy}
                  onChange={(event) => setDraft({ ...draft, tokenSecret: event.target.value })}
                  value={draft.tokenSecret}
                >
                  <option value="">None (public push)</option>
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
            <div className="grid gap-3 rounded-md border border-slate-200 px-3 py-2.5 dark:border-zinc-800">
              <label className="flex items-start gap-2.5 text-sm text-zinc-800 dark:text-zinc-200">
                <input
                  checked={draft.mirrorChangesets}
                  className="mt-1 size-4 rounded border-slate-300 accent-zinc-900 dark:border-zinc-700 dark:accent-zinc-100"
                  disabled={busy}
                  onChange={(event) => setDraft({ ...draft, mirrorChangesets: event.target.checked })}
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
              ) : null}
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Button disabled={busy || !draft.url.trim() || (mirror !== null && !changed)} size="md" type="submit" variant="primary">
                {save.isPending ? "Saving..." : mirror ? "Save changes" : "Start mirroring"}
              </Button>
              {mirror ? (
                <>
                  <Button disabled={busy} onClick={() => push.mutate()}>
                    {push.isPending ? "Queuing..." : "Push now"}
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
  return (
    <div className="mt-4 grid gap-1 rounded-md border border-slate-200 px-3 py-2 text-sm dark:border-zinc-800">
      <p className="text-zinc-800 dark:text-zinc-200">
        <span
          className={cn(
            "mr-2 inline-block size-2 rounded-full align-middle",
            failing ? "bg-rose-500" : mirror.pending ? "bg-amber-500" : "bg-emerald-500"
          )}
        />
        <span className="font-medium">{failing ? "Push failing" : mirror.pending ? "Push pending" : "Up to date"}</span>
        {mirror.lastPushedCommit ? (
          <>
            {" · last pushed "}
            <code className="font-mono text-xs">{mirror.lastPushedCommit.slice(0, 12)}</code>{" "}
            <Timestamp relative value={mirror.lastPushedAt} />
          </>
        ) : null}
      </p>
      {mirror.root ? (
        <p className="text-xs text-slate-500 dark:text-zinc-400">
          <code className="font-mono">{mirror.root}</code> becomes the repository root.
        </p>
      ) : null}
      {mirror.mirrorChangesets ? (
        <p className="text-xs text-slate-500 dark:text-zinc-400">
          Draft changesets mirror to{" "}
          <code className="font-mono">refs/heads/{mirror.changesetRefPrefix || "gitslice/cs-"}&lt;id&gt;</code>.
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
