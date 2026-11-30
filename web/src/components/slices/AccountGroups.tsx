import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState, type FormEvent } from "react";

import type { AccountGroup } from "../../api/types";
import { useApi } from "../../api/useApi";
import { canAdmin, type Membership } from "../../lib/accounts";
import { accountGroupsKey } from "../../queries/accounts";
import { AccountAvatar, AccountLink } from "../AccountAvatar";
import { ConfirmDialog } from "../ConfirmDialog";
import { Button } from "../ui/Button";
import { CopyButton } from "../ui/CopyButton";
import { Input } from "../ui/Input";
import { SliceLoadingBlock, SliceNotice, getErrorMessage } from "./SlicePageParts";

function normalizeGroupName(account: string, raw: string): string {
  const trimmed = raw.trim().replace(/^@/, "");
  const prefix = `${account.toLowerCase()}/`;
  if (trimmed.toLowerCase().startsWith(prefix)) {
    return trimmed.slice(prefix.length).trim();
  }
  return trimmed;
}

function memberCountLabel(count: number): string {
  return count === 1 ? "1 member" : `${count} members`;
}

function GroupCard({
  account,
  busy,
  group,
  manage,
  onAddMember,
  onDelete,
  onRemoveMember
}: {
  account: string;
  busy: boolean;
  group: AccountGroup;
  manage: boolean;
  onAddMember(name: string, username: string, onDone: () => void): void;
  onDelete(group: AccountGroup): void;
  onRemoveMember(name: string, username: string): void;
}) {
  const [username, setUsername] = useState("");
  const name = group.name ?? "";
  const handle = group.handle || `@${account}/${name}`;
  const members = group.members ?? [];
  const count = group.memberCount ?? members.length;

  function submitAdd(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const cleaned = username.trim().replace(/^@/, "");
    if (!cleaned || !name) {
      return;
    }
    onAddMember(name, cleaned, () => setUsername(""));
  }

  return (
    <li className="overflow-hidden rounded-lg border border-slate-200 bg-white dark:border-zinc-800 dark:bg-zinc-900">
      <div className="flex flex-wrap items-start justify-between gap-3 border-b border-slate-200 px-4 py-3 dark:border-zinc-800">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <span className="truncate font-mono text-sm font-semibold text-zinc-950 dark:text-zinc-50">
              {handle}
            </span>
            <CopyButton ariaLabel={`Copy ${handle}`} value={handle} />
            <span className="rounded bg-slate-100 px-1.5 py-0.5 text-xs font-medium text-slate-600 dark:bg-zinc-800 dark:text-zinc-300">
              {memberCountLabel(count)}
            </span>
          </div>
          {group.description ? (
            <p className="mt-1 text-sm text-slate-600 dark:text-zinc-400">{group.description}</p>
          ) : null}
        </div>
        {manage ? (
          <Button
            aria-label={`Delete ${handle}`}
            disabled={busy}
            onClick={() => onDelete(group)}
            variant="danger"
          >
            Delete
          </Button>
        ) : null}
      </div>

      {members.length === 0 ? (
        <p className="px-4 py-3 text-sm text-slate-500 dark:text-zinc-400">
          No members in this group yet.
        </p>
      ) : (
        <ul className="divide-y divide-slate-200 dark:divide-zinc-800">
          {members.map((member) => {
            const memberName = member.username || member.subjectId || "unknown";
            return (
              <li
                className="flex flex-wrap items-center gap-3 px-4 py-2.5"
                key={member.subjectId || memberName}
              >
                <AccountAvatar account={memberName} kind="personal" />
                <span className="min-w-0 flex-1 truncate text-sm font-medium text-zinc-950 dark:text-zinc-50">
                  <AccountLink account={memberName} />
                  {member.displayName ? (
                    <span className="ml-2 font-normal text-slate-500 dark:text-zinc-400">
                      {member.displayName}
                    </span>
                  ) : null}
                  {member.kind === "agent" ? (
                    <span className="ml-2 rounded bg-sky-50 px-1.5 py-0.5 text-xs font-normal text-sky-800 dark:bg-sky-950/40 dark:text-sky-200">
                      agent
                    </span>
                  ) : null}
                </span>
                {manage && member.username ? (
                  <Button
                    aria-label={`Remove ${member.username} from ${handle}`}
                    disabled={busy}
                    onClick={() => onRemoveMember(name, member.username ?? "")}
                    variant="danger"
                  >
                    Remove
                  </Button>
                ) : null}
              </li>
            );
          })}
        </ul>
      )}

      {manage ? (
        <form
          className="flex flex-wrap items-end gap-2 border-t border-slate-200 bg-slate-50/70 px-4 py-3 dark:border-zinc-800 dark:bg-zinc-950/40"
          onSubmit={submitAdd}
        >
          <label className="grid gap-1 text-xs font-medium text-slate-600 dark:text-zinc-400">
            Add member by username
            <Input
              aria-label={`Add member to ${handle}`}
              className="w-60"
              disabled={busy}
              monospace
              onChange={(event) => setUsername(event.target.value)}
              placeholder="username or agent-name"
              spellCheck={false}
              value={username}
            />
          </label>
          <Button
            className="h-9"
            disabled={busy || username.trim() === ""}
            size="md"
            type="submit"
            variant="secondary"
          >
            Add member
          </Button>
        </form>
      ) : null}
    </li>
  );
}

// An account's named groups (@account/name), used for slice sharing, owners.yaml
// approvals, and automations.yaml runs_on runner targeting. Account members can
// view groups; owners and admins create/delete groups and manage membership.
export function AccountGroups({
  account,
  className = "mt-10",
  membership
}: {
  account: string;
  className?: string;
  membership: Membership;
}) {
  const api = useApi();
  const queryClient = useQueryClient();
  const manage = canAdmin(membership);
  const [groupName, setGroupName] = useState("");
  const [description, setDescription] = useState("");
  const [error, setError] = useState("");
  const [pendingDelete, setPendingDelete] = useState<AccountGroup | null>(null);

  useEffect(() => {
    setGroupName("");
    setDescription("");
    setError("");
    setPendingDelete(null);
  }, [account]);

  const groupsQuery = useQuery({
    queryKey: accountGroupsKey(account),
    queryFn: () => api.listGroups({ account })
  });

  const refresh = async () => {
    await queryClient.invalidateQueries({ queryKey: accountGroupsKey(account) });
  };

  const createGroup = useMutation({
    mutationFn: (input: { name: string; description: string }) =>
      api.createGroup({ account, ...input }),
    onError: (err) => setError(getErrorMessage(err)),
    onMutate: () => setError(""),
    onSuccess: refresh
  });

  const deleteGroup = useMutation({
    mutationFn: (name: string) => api.deleteGroup({ account, name }),
    onError: (err) => setError(getErrorMessage(err)),
    onMutate: () => setError(""),
    onSuccess: async () => {
      setPendingDelete(null);
      await refresh();
    }
  });

  const addMember = useMutation({
    mutationFn: (input: { name: string; username: string }) =>
      api.addGroupMember({ account, ...input }),
    onError: (err) => setError(getErrorMessage(err)),
    onMutate: () => setError(""),
    onSuccess: refresh
  });

  const removeMember = useMutation({
    mutationFn: (input: { name: string; username: string }) =>
      api.removeGroupMember({ account, ...input }),
    onError: (err) => setError(getErrorMessage(err)),
    onMutate: () => setError(""),
    onSuccess: refresh
  });

  function submitCreate(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const cleaned = normalizeGroupName(account, groupName);
    if (!cleaned) {
      return;
    }
    createGroup.mutate(
      { name: cleaned, description: description.trim() },
      {
        onSuccess: () => {
          setGroupName("");
          setDescription("");
        }
      }
    );
  }

  const groups = groupsQuery.data?.groups ?? [];
  const busy =
    createGroup.isPending ||
    deleteGroup.isPending ||
    addMember.isPending ||
    removeMember.isPending;

  return (
    <section aria-label="Groups" className={className || undefined}>
      <h2 className="mb-2 text-sm font-semibold text-zinc-950 dark:text-zinc-50">Groups</h2>
      <p className="mb-4 text-sm leading-6 text-slate-600 dark:text-zinc-400">
        {manage ? (
          <>
            Reusable <span className="font-mono">@{account}/&lt;name&gt;</span> groups of users and
            agents for slice sharing, <span className="font-mono">owners.yaml</span> approvals, and{" "}
            <span className="font-mono">runs_on</span> automation runners.
          </>
        ) : (
          <>
            Named <span className="font-mono">@{account}/&lt;name&gt;</span> groups for slice
            sharing, approvals, and automation runners. Owners and admins manage groups.
          </>
        )}
      </p>

      {error ? (
        <div className="mb-4">
          <SliceNotice title="Could not update groups" tone="error">
            {error}
          </SliceNotice>
        </div>
      ) : null}

      {manage ? (
        <form
          className="mb-6 flex flex-wrap items-end gap-3 rounded-lg border border-slate-200 bg-white p-4 dark:border-zinc-800 dark:bg-zinc-900"
          onSubmit={submitCreate}
        >
          <label className="grid gap-1 text-xs font-medium text-slate-600 dark:text-zinc-400">
            Group name
            <div className="flex items-center">
              <span className="inline-flex h-9 items-center rounded-l-md border border-r-0 border-slate-300 bg-slate-50 px-2.5 font-mono text-xs text-slate-500 dark:border-zinc-700 dark:bg-zinc-950 dark:text-zinc-400">
                @{account}/
              </span>
              <Input
                className="w-52 rounded-l-none"
                disabled={busy}
                monospace
                onChange={(event) => setGroupName(event.target.value)}
                placeholder="prod-vm-runners"
                spellCheck={false}
                value={groupName}
              />
            </div>
          </label>
          <label className="grid min-w-[14rem] flex-1 gap-1 text-xs font-medium text-slate-600 dark:text-zinc-400">
            Description (optional)
            <Input
              disabled={busy}
              onChange={(event) => setDescription(event.target.value)}
              placeholder="Production deployment runners"
              value={description}
            />
          </label>
          <Button
            className="h-9"
            disabled={busy || normalizeGroupName(account, groupName) === ""}
            size="md"
            type="submit"
            variant="primary"
          >
            Create group
          </Button>
        </form>
      ) : null}

      {groupsQuery.isPending ? (
        <SliceLoadingBlock />
      ) : groupsQuery.isError ? (
        <SliceNotice title="Could not load groups" tone="error">
          {getErrorMessage(groupsQuery.error)}
        </SliceNotice>
      ) : groups.length === 0 ? (
        <SliceNotice title="No groups yet">
          {manage
            ? `Create a group above (for example @${account}/prod-vm-runners) to group people and agents.`
            : `${account} does not have any groups yet.`}
        </SliceNotice>
      ) : (
        <ul className="grid gap-4">
          {groups.map((group) => (
            <GroupCard
              account={account}
              busy={busy}
              group={group}
              key={group.id || group.name}
              manage={manage}
              onAddMember={(name, username, onDone) =>
                addMember.mutate({ name, username }, { onSuccess: onDone })
              }
              onDelete={(target) => setPendingDelete(target)}
              onRemoveMember={(name, username) => removeMember.mutate({ name, username })}
            />
          ))}
        </ul>
      )}

      <ConfirmDialog
        busy={deleteGroup.isPending}
        confirmLabel="Delete group"
        message={
          pendingDelete ? (
            <>
              Delete{" "}
              <span className="font-mono font-medium text-zinc-950 dark:text-zinc-50">
                {pendingDelete.handle || `@${account}/${pendingDelete.name ?? ""}`}
              </span>
              ? Any slice permissions, <span className="font-mono">owners.yaml</span> rules, or{" "}
              <span className="font-mono">runs_on</span> targets referencing this group will stop
              matching its members.
            </>
          ) : null
        }
        onCancel={() => setPendingDelete(null)}
        onConfirm={() => {
          if (pendingDelete?.name) {
            deleteGroup.mutate(pendingDelete.name);
          }
        }}
        open={pendingDelete !== null}
        title="Delete group"
        tone="danger"
      />
    </section>
  );
}
