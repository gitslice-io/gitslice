import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";

import { useApi } from "../../api/useApi";
import { useAppAuth } from "../../auth/AppAuthProvider";
import { AccountLink } from "../AccountAvatar";
import { useSelection } from "../../state/selection";
import { getErrorMessage } from "./SlicePageParts";
import { accountInvitationsKey, accountMembersKey } from "../../queries/accounts";
import { authStatusKey, myInvitationsKey } from "../../queries/auth";
import { notificationsKeyPrefix } from "../../queries/notifications";

export { myInvitationsKey as MY_INVITATIONS_KEY };

// useMyInvitations is the signed-in user's pending invitations to organizations
// (including invitations addressed to agents they co-own). Failures count as
// none, so it never blocks a page.
export function useMyInvitations() {
  const api = useApi();
  const { isLoaded, isSignedIn } = useAppAuth();
  return useQuery({
    enabled: Boolean(isLoaded && isSignedIn),
    queryKey: myInvitationsKey,
    queryFn: async () => (await api.listMyInvitations({})).invitations ?? [],
    retry: false,
    staleTime: 60_000
  });
}

// PendingInvitations lists invitations to organizations, to accept or decline.
// Accepting your own invitation makes the organization one of your accounts and
// switches to it; accepting for a co-owned agent joins that agent without
// switching your active account.
export function PendingInvitations({ showEmpty = false }: { showEmpty?: boolean } = {}) {
  const api = useApi();
  const queryClient = useQueryClient();
  const { memberships, setActiveAccount } = useSelection();
  const invitationsQuery = useMyInvitations();
  const invitations = invitationsQuery.data ?? [];
  const personalAccount = memberships.find((m) => m.kind === "personal")?.account ?? "";

  const respond = useMutation({
    mutationFn: (input: { account: string; accept: boolean; username?: string; forAgent?: boolean }) =>
      api.respondToInvitation(
        input.username
          ? { account: input.account, accept: input.accept, username: input.username }
          : { account: input.account, accept: input.accept }
      ),
    onSuccess: async (_result, input) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: myInvitationsKey }),
        queryClient.invalidateQueries({ queryKey: notificationsKeyPrefix }),
        queryClient.invalidateQueries({ queryKey: authStatusKey }),
        queryClient.invalidateQueries({ queryKey: accountMembersKey(input.account) }),
        queryClient.invalidateQueries({ queryKey: accountInvitationsKey(input.account) })
      ]);
      if (input.accept && !input.forAgent) {
        setActiveAccount(input.account);
      }
    }
  });

  const joined = respond.isSuccess && respond.variables?.accept ? respond.variables : null;
  if (invitations.length === 0 && !joined) {
    if (!showEmpty) {
      return null;
    }
    return (
      <section
        aria-labelledby="pending-invitations-heading"
        className="rounded-lg border border-dashed border-slate-300 bg-white p-6 text-sm text-slate-600 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-400"
      >
        <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50" id="pending-invitations-heading">
          No pending invitations
        </h2>
        <p className="mt-1">
          Organization invitations sent to you or your co-owned agents will appear here so you can accept or decline them.
        </p>
      </section>
    );
  }

  return (
    <section
      aria-labelledby="pending-invitations-heading"
      className="rounded-lg border border-sky-200 bg-sky-50 p-4 dark:border-sky-900/60 dark:bg-sky-950/30"
    >
      <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50" id="pending-invitations-heading">
        {invitations.length === 1
          ? invitations[0]?.username && personalAccount && invitations[0].username !== personalAccount
            ? `Pending invitation for ${invitations[0].username}`
            : "You are invited to an organization"
          : invitations.length > 1
            ? `${invitations.length} pending organization invitations`
            : "Invitation accepted"}
      </h2>
      {joined ? (
        <p className="mt-2 text-sm text-emerald-800 dark:text-emerald-300" role="status">
          {joined.forAgent && joined.username ? (
            <>
              <AccountLink account={joined.username} /> joined{" "}
              <Link className="font-semibold underline underline-offset-2" params={{ account: joined.account }} to="/accounts/$account">
                {joined.account}
              </Link>
              .
            </>
          ) : (
            <>
              You joined{" "}
              <Link className="font-semibold underline underline-offset-2" params={{ account: joined.account }} to="/accounts/$account">
                {joined.account}
              </Link>{" "}
              and are now working in it.
            </>
          )}
        </p>
      ) : null}
      {respond.isError ? (
        <p className="mt-2 text-sm text-rose-800 dark:text-rose-300" role="alert">
          {getErrorMessage(respond.error)}
        </p>
      ) : null}
      {invitations.length > 0 ? (
        <ul className="mt-3 grid gap-2">
          {invitations.map((invitation) => {
            const account = invitation.account ?? "";
            const invitee = invitation.username ?? "";
            const forAgent = Boolean(invitee && personalAccount && invitee !== personalAccount);
            const busy =
              respond.isPending &&
              respond.variables?.account === account &&
              (respond.variables?.username ?? "") === (forAgent ? invitee : "");
            return (
              <li
                className="flex flex-wrap items-center justify-between gap-3 rounded-md border border-slate-200 bg-white px-3 py-2 dark:border-zinc-800 dark:bg-zinc-900"
                key={`${account}:${invitee}`}
              >
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-2">
                    <Link
                      className="truncate text-sm font-medium text-zinc-950 hover:underline dark:text-zinc-50"
                      params={{ account }}
                      to="/accounts/$account"
                    >
                      {account}
                    </Link>
                    {forAgent ? (
                      <span className="rounded-full border border-sky-200 bg-sky-50 px-2 py-0.5 text-[11px] font-medium text-sky-800 dark:border-sky-900/60 dark:bg-sky-950/40 dark:text-sky-300">
                        for {invitee}
                      </span>
                    ) : null}
                  </div>
                  <p className="truncate text-xs text-slate-500 dark:text-zinc-400">
                    As {invitation.role}
                    {invitation.invitedBy ? (
                      <>
                        {", invited by "}
                        <AccountLink account={invitation.invitedBy} />
                      </>
                    ) : null}
                  </p>
                </div>
                <div className="flex gap-2">
                  <button
                    className="rounded-md bg-zinc-950 px-3 py-1.5 text-xs font-semibold text-white transition hover:bg-zinc-800 disabled:opacity-60 dark:bg-zinc-100 dark:text-zinc-950 dark:hover:bg-white"
                    disabled={busy}
                    onClick={() =>
                      respond.mutate(
                        forAgent
                          ? { account, accept: true, username: invitee, forAgent: true }
                          : { account, accept: true }
                      )
                    }
                    type="button"
                  >
                    Accept
                  </button>
                  <button
                    className="rounded-md border border-slate-300 px-3 py-1.5 text-xs font-medium text-slate-700 transition hover:bg-slate-50 disabled:opacity-60 dark:border-zinc-700 dark:text-zinc-300 dark:hover:bg-zinc-950"
                    disabled={busy}
                    onClick={() =>
                      respond.mutate(
                        forAgent
                          ? { account, accept: false, username: invitee, forAgent: true }
                          : { account, accept: false }
                      )
                    }
                    type="button"
                  >
                    Decline
                  </button>
                </div>
              </li>
            );
          })}
        </ul>
      ) : null}
    </section>
  );
}
