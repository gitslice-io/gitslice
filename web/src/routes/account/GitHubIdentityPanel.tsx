import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type FormEvent } from "react";

import { useApi } from "../../api/useApi";
import { SliceNotice, SlicePanel, getErrorMessage } from "../../components/slices/SlicePageParts";
import { Button } from "../../components/ui/Button";
import { InfoPopover } from "../../components/ui/InfoPopover";
import { Input } from "../../components/ui/Input";

const labelClass = "grid gap-1 text-xs font-medium text-slate-600 dark:text-zinc-400";

export function GitHubIdentityPanel() {
  const api = useApi();
  const queryClient = useQueryClient();
  const [host, setHost] = useState("github.com");
  const [token, setToken] = useState("");
  const [message, setMessage] = useState("");
  const [error, setError] = useState("");

  const trimmedHost = host.trim() || "github.com";
  const queryKey = ["github-identity", trimmedHost] as const;

  const identityQuery = useQuery({
    queryKey,
    queryFn: () => api.getGitHubIdentity({ host: trimmedHost }),
    enabled: typeof api.getGitHubIdentity === "function"
  });

  const save = useMutation({
    mutationFn: () =>
      api.setGitHubIdentity({
        host: trimmedHost,
        token: token.trim()
      }),
    onSuccess: async (saved) => {
      setToken("");
      setError("");
      setMessage(`Linked GitHub (${saved.host || trimmedHost}) as @${saved.githubLogin}.`);
      queryClient.setQueryData(queryKey, saved);
      await queryClient.invalidateQueries({ queryKey });
    },
    onError: (err) => {
      setMessage("");
      setError(getErrorMessage(err));
    }
  });

  const disconnect = useMutation({
    mutationFn: () => api.deleteGitHubIdentity({ host: trimmedHost }),
    onSuccess: async () => {
      setError("");
      setMessage(`Disconnected GitHub identity for ${trimmedHost}.`);
      queryClient.setQueryData(queryKey, { host: trimmedHost, connected: false });
      await queryClient.invalidateQueries({ queryKey });
    },
    onError: (err) => {
      setMessage("");
      setError(getErrorMessage(err));
    }
  });

  const identity = identityQuery.data;
  const busy = save.isPending || disconnect.isPending;

  const onSubmit = (event: FormEvent) => {
    event.preventDefault();
    if (!token.trim()) return;
    save.mutate();
  };

  return (
    <div className="mt-8">
      <SlicePanel>
        <div className="flex items-center gap-1.5">
          <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">GitHub PR identity</h2>
          <InfoPopover docSection="mirrors" label="About GitHub PR identity">
            Stores a personal fine-grained GitHub token (encrypted at rest) so mirrored slices with{" "}
            <code className="font-mono text-[11px]">--open-prs</code> push draft branches and open PRs
            under your handle.
          </InfoPopover>
        </div>
        <p className="mt-1 max-w-2xl text-sm leading-6 text-slate-600 dark:text-zinc-400">
          Open draft PRs on mirrored slices under your GitHub handle (or run{" "}
          <code className="font-mono text-xs">gs auth github --from-gh</code>).
        </p>

        {identity?.connected ? (
          <div className="mt-4 flex flex-wrap items-center justify-between gap-3 rounded-md border border-emerald-200 bg-emerald-50/60 px-3 py-2.5 text-sm dark:border-emerald-900/60 dark:bg-emerald-950/30">
            <div className="text-zinc-800 dark:text-zinc-200">
              <span className="font-medium">Connected on {identity.host || trimmedHost}</span> as{" "}
              <code className="font-mono text-xs">@{identity.githubLogin}</code>
              {identity.githubEmail ? (
                <span className="ml-1.5 text-xs text-slate-500 dark:text-zinc-400">
                  &lt;{identity.githubEmail}&gt;
                </span>
              ) : null}
            </div>
            <Button disabled={busy} onClick={() => disconnect.mutate()} size="sm" variant="danger">
              {disconnect.isPending ? "Disconnecting..." : "Disconnect"}
            </Button>
          </div>
        ) : (
          <p className="mt-3 text-xs text-slate-500 dark:text-zinc-400">
            Not connected for <code className="font-mono">{trimmedHost}</code>.
          </p>
        )}

        <form className="mt-4 grid gap-3 sm:grid-cols-[12rem_1fr_auto] sm:items-end" onSubmit={onSubmit}>
          <label className={labelClass}>
            GitHub host
            <Input
              autoComplete="off"
              disabled={busy}
              monospace
              onChange={(event) => setHost(event.target.value)}
              placeholder="github.com"
              spellCheck={false}
              value={host}
            />
          </label>
          <label className={labelClass}>
            {identity?.connected ? "Replace personal access token" : "Personal access token (Contents + Pull requests: Read & write)"}
            <Input
              autoComplete="off"
              disabled={busy}
              monospace
              onChange={(event) => setToken(event.target.value)}
              placeholder="github_pat_..."
              spellCheck={false}
              type="password"
              value={token}
            />
          </label>
          <Button disabled={busy || !token.trim()} size="md" type="submit" variant="primary">
            {save.isPending ? "Verifying..." : identity?.connected ? "Update token" : "Connect GitHub"}
          </Button>
        </form>

        {error ? (
          <div className="mt-3">
            <SliceNotice title="Could not update GitHub identity" tone="error">
              {error}
            </SliceNotice>
          </div>
        ) : message ? (
          <p className="mt-3 text-sm text-emerald-700 dark:text-emerald-300">{message}</p>
        ) : null}
      </SlicePanel>
    </div>
  );
}
