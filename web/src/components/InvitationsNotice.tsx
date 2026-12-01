import { Link } from "@tanstack/react-router";

import { useAppAuth } from "../auth/AppAuthProvider";
import { useMyInvitations } from "./slices/PendingInvitations";

/**
 * Tells a signed-in user or agent, on every page, that there are pending
 * organization invitations waiting for them or one of their co-owned agents.
 * Shares the invitations page's query so accepting/declining clears it.
 */
export function InvitationsNotice() {
  const { isLoaded, isSignedIn } = useAppAuth();
  const invitationsQuery = useMyInvitations();
  const count = invitationsQuery.data?.length ?? 0;
  if (!isLoaded || !isSignedIn || count === 0) {
    return null;
  }
  const label = count === 1 ? "1 invitation" : `${count} invitations`;
  return (
    <Link
      aria-label={`${label}: review`}
      className="inline-flex items-center gap-1.5 rounded-full border border-sky-300 bg-sky-50 px-2.5 py-1 text-xs font-semibold text-sky-900 transition hover:border-sky-400 hover:bg-sky-100 dark:border-sky-900/70 dark:bg-sky-950/40 dark:text-sky-200 dark:hover:bg-sky-950/70"
      title="Pending organization invitations for you or your agents"
      to="/invitations"
    >
      <span aria-hidden className="size-1.5 rounded-full bg-sky-500" />
      <span className="sm:hidden">{count}</span>
      <span className="hidden sm:inline">{label}</span>
    </Link>
  );
}
