import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";

import type { AccountInvitation, Notification, PendingClaim } from "../api/types";
import { useApi } from "../api/useApi";
import { useAppAuth } from "../auth/AppAuthProvider";
import { cn } from "../lib/cn";
import { formatFullTime, formatRelativeTime } from "../lib/time";
import { accountInvitationsKey, accountMembersKey, accountSlicesKeyPrefix } from "../queries/accounts";
import { authStatusKey, myInvitationsKey, ownedAgentsKey, pendingClaimsKey } from "../queries/auth";
import { notificationsKeyPrefix, notificationsQuery } from "../queries/notifications";
import { slicesKeyPrefix } from "../queries/slices";
import { useSelection } from "../state/selection";
import { getErrorMessage } from "./slices/SlicePageParts";
import { MobileOverlayScrim, POPOVER_SURFACE_CLASS } from "./ui/OverlaySurface";

function notificationKindMeta(kind?: string): { label: string; dotClass: string; badgeClass: string } {
  switch (kind) {
    case "changeset.approved":
      return {
        label: "Approved",
        dotClass: "bg-emerald-500",
        badgeClass:
          "border-emerald-200 bg-emerald-50 text-emerald-800 dark:border-emerald-900/60 dark:bg-emerald-950/40 dark:text-emerald-300"
      };
    case "changeset.ci_approved":
      return {
        label: "CI approved",
        dotClass: "bg-sky-500",
        badgeClass:
          "border-sky-200 bg-sky-50 text-sky-800 dark:border-sky-900/60 dark:bg-sky-950/40 dark:text-sky-300"
      };
    case "changeset.submitted":
      return {
        label: "Submitted",
        dotClass: "bg-indigo-500",
        badgeClass:
          "border-indigo-200 bg-indigo-50 text-indigo-800 dark:border-indigo-900/60 dark:bg-indigo-950/40 dark:text-indigo-300"
      };
    case "changeset.ci_approval_needed":
      return {
        label: "CI review",
        dotClass: "bg-amber-500",
        badgeClass:
          "border-amber-200 bg-amber-50 text-amber-900 dark:border-amber-900/60 dark:bg-amber-950/40 dark:text-amber-200"
      };
    default:
      return {
        label: "Update",
        dotClass: "bg-slate-400 dark:bg-zinc-500",
        badgeClass:
          "border-slate-200 bg-slate-50 text-slate-700 dark:border-zinc-700 dark:bg-zinc-800 dark:text-zinc-300"
      };
  }
}

export { notificationKindMeta };

function safeInternalHref(href?: string): string {
  if (href && href.startsWith("/") && !href.startsWith("//")) {
    return href;
  }
  return "/notifications";
}

const PANEL_WIDTH = 384;
const PANEL_MARGIN = 8;

export interface NotificationPanelPlace {
  left: number;
  maxHeight: number;
  top: number;
  width: number;
}

// Clamps the popover inside the viewport: right-aligned to the bell button on
// desktop, and inset cleanly within 8px gutters on narrow mobile screens so it
// never overflows off the left edge.
export function notificationPanelPlace(
  button: { bottom: number; right: number },
  viewportWidth: number,
  viewportHeight: number
): NotificationPanelPlace {
  const availableWidth = Math.max(0, viewportWidth - 2 * PANEL_MARGIN);
  const width = Math.min(PANEL_WIDTH, availableWidth);
  const maxLeft = Math.max(PANEL_MARGIN, viewportWidth - width - PANEL_MARGIN);
  const left = Math.min(Math.max(PANEL_MARGIN, button.right - width), maxLeft);
  const top = Math.round(button.bottom + 8);
  const maxHeight = Math.max(200, Math.min(512, viewportHeight - top - PANEL_MARGIN));
  return { left: Math.round(left), maxHeight: Math.round(maxHeight), top, width: Math.round(width) };
}

/**
 * Unified top-bar notification center. Combines persisted notifications
 * (approvals, CI approvals, submissions, external CI review requests) with
 * live actionable items (pending agent claims and organization invitations)
 * in a single bell popover with zero background polling timers.
 */
export function NotificationCenter() {
  const api = useApi();
  const queryClient = useQueryClient();
  const { isLoaded, isSignedIn } = useAppAuth();
  const { memberships, setActiveAccount } = useSelection();
  const [open, setOpen] = useState(false);
  const [place, setPlace] = useState<NotificationPanelPlace | null>(null);
  const containerRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const panelRef = useRef<HTMLDivElement>(null);

  const enabled = Boolean(isLoaded && isSignedIn);
  const inboxQuery = useQuery({
    ...notificationsQuery(api, { includeActionItems: true, limit: 25 }),
    enabled
  });

  // Render in a body portal with viewport-clamped coordinates so the TopBar's
  // backdrop-blur stacking context cannot trap it and narrow mobile screens
  // never clip the left side of the popover.
  useLayoutEffect(() => {
    if (!open || !triggerRef.current) {
      setPlace(null);
      return;
    }
    const measure = () => {
      if (!triggerRef.current) return;
      setPlace(
        notificationPanelPlace(
          triggerRef.current.getBoundingClientRect(),
          window.innerWidth,
          window.innerHeight
        )
      );
    };
    measure();
    window.addEventListener("resize", measure);
    return () => window.removeEventListener("resize", measure);
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const isInside = (target: EventTarget | null) =>
      target instanceof Node &&
      Boolean(containerRef.current?.contains(target) || panelRef.current?.contains(target));
    const onPointerDown = (event: MouseEvent) => {
      if (!isInside(event.target)) {
        setOpen(false);
      }
    };
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        setOpen(false);
      }
    };
    const onScroll = (event: Event) => {
      if (!isInside(event.target)) {
        setOpen(false);
      }
    };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    window.addEventListener("scroll", onScroll, true);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("scroll", onScroll, true);
    };
  }, [open]);

  const markReadMutation = useMutation({
    mutationFn: (id: string) => api.markNotificationRead({ id }),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: notificationsKeyPrefix });
    }
  });

  const markAllReadMutation = useMutation({
    mutationFn: () => api.markAllNotificationsRead({}),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: notificationsKeyPrefix });
    }
  });

  const acceptClaimMutation = useMutation({
    mutationFn: (claim: PendingClaim) => {
      const hasRequestedSlice = Boolean(
        claim.requestedSlice?.account && claim.requestedSlice?.slice
      );
      return api.acceptClaim(
        hasRequestedSlice
          ? { agentSubjectId: claim.agentSubjectId ?? "", grantRequestedSlice: true }
          : { agentSubjectId: claim.agentSubjectId ?? "" }
      );
    },
    onSuccess: async () => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: notificationsKeyPrefix }),
        queryClient.invalidateQueries({ queryKey: pendingClaimsKey }),
        queryClient.invalidateQueries({ queryKey: authStatusKey }),
        queryClient.invalidateQueries({ queryKey: ownedAgentsKey }),
        queryClient.invalidateQueries({ queryKey: slicesKeyPrefix }),
        queryClient.invalidateQueries({ queryKey: accountSlicesKeyPrefix })
      ]);
    }
  });

  const respondInvitationMutation = useMutation({
    mutationFn: (input: { account: string; accept: boolean; username?: string; forAgent?: boolean }) =>
      api.respondToInvitation(
        input.username
          ? { account: input.account, accept: input.accept, username: input.username }
          : { account: input.account, accept: input.accept }
      ),
    onSuccess: async (_result, input) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: notificationsKeyPrefix }),
        queryClient.invalidateQueries({ queryKey: myInvitationsKey }),
        queryClient.invalidateQueries({ queryKey: authStatusKey }),
        queryClient.invalidateQueries({ queryKey: accountMembersKey(input.account) }),
        queryClient.invalidateQueries({ queryKey: accountInvitationsKey(input.account) })
      ]);
      if (input.accept && !input.forAgent) {
        setActiveAccount(input.account);
      }
    }
  });

  if (!enabled) {
    return null;
  }

  const notifications = inboxQuery.data?.notifications ?? [];
  const pendingClaims = inboxQuery.data?.pendingClaims ?? [];
  const pendingInvitations = inboxQuery.data?.pendingInvitations ?? [];
  const unreadCount = inboxQuery.data?.unreadCount ?? 0;
  const actionableCount =
    inboxQuery.data?.actionableCount ??
    unreadCount + pendingClaims.length + pendingInvitations.length;
  const personalAccount = memberships.find((m) => m.kind === "personal")?.account ?? "";

  const actionError =
    markReadMutation.error ??
    markAllReadMutation.error ??
    acceptClaimMutation.error ??
    respondInvitationMutation.error;

  const hasActionItems = pendingClaims.length > 0 || pendingInvitations.length > 0;
  const hasAnyItems = hasActionItems || notifications.length > 0;
  const badgeText = actionableCount > 99 ? "99+" : String(actionableCount);
  const triggerLabel =
    actionableCount > 0
      ? `Notifications (${actionableCount} unread or pending)`
      : "Notifications";

  return (
    <div className="relative" ref={containerRef}>
      <button
        aria-expanded={open}
        aria-haspopup="dialog"
        aria-label={triggerLabel}
        className={cn(
          "relative inline-flex min-h-9 min-w-9 items-center justify-center rounded-md px-2 py-1.5 text-slate-600 transition hover:bg-slate-100 hover:text-zinc-950 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-50",
          open && "bg-slate-100 text-zinc-950 dark:bg-zinc-800 dark:text-zinc-50"
        )}
        onClick={() => setOpen((prev) => !prev)}
        ref={triggerRef}
        title={triggerLabel}
        type="button"
      >
        <svg
          aria-hidden="true"
          className="size-4 shrink-0"
          fill="none"
          stroke="currentColor"
          strokeLinecap="round"
          strokeLinejoin="round"
          strokeWidth={1.8}
          viewBox="0 0 24 24"
        >
          <path d="M18 8a6 6 0 0 0-12 0c0 7-3 9-3 9h18s-3-2-3-9" />
          <path d="M13.73 21a2 2 0 0 1-3.46 0" />
        </svg>
        {actionableCount > 0 ? (
          <span
            className="absolute right-0.5 top-0.5 inline-flex min-w-4 items-center justify-center rounded-full bg-sky-600 px-1 text-[10px] font-semibold leading-4 text-white dark:bg-sky-500"
            data-testid="notification-badge"
          >
            {badgeText}
          </span>
        ) : null}
      </button>

      {open && place && typeof document !== "undefined"
        ? createPortal(
            <>
              <MobileOverlayScrim onClose={() => setOpen(false)} />
              <div
                aria-label="Notification center"
                className={cn(
                  "fixed z-[100] flex flex-col overflow-hidden",
                  POPOVER_SURFACE_CLASS
                )}
                ref={panelRef}
                role="dialog"
                style={{
                  left: place.left,
                  maxHeight: place.maxHeight,
                  top: place.top,
                  width: place.width
                }}
              >
                <div className="flex shrink-0 items-center justify-between gap-2 border-b border-slate-200/80 bg-slate-50/90 px-4 py-3 dark:border-zinc-800 dark:bg-zinc-950/60">
                  <div className="flex items-center gap-2">
                    <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
                      Notifications
                    </h2>
                    {actionableCount > 0 ? (
                      <span className="inline-flex min-w-5 items-center justify-center rounded-full bg-sky-100 px-1.5 py-0.5 text-[11px] font-semibold text-sky-800 dark:bg-sky-950/70 dark:text-sky-300">
                        {actionableCount}
                      </span>
                    ) : null}
                  </div>
                  {unreadCount > 0 ? (
                    <button
                      className="text-xs font-medium text-slate-600 transition hover:text-zinc-950 disabled:opacity-50 dark:text-zinc-400 dark:hover:text-zinc-100"
                      disabled={markAllReadMutation.isPending}
                      onClick={() => markAllReadMutation.mutate()}
                      type="button"
                    >
                      Mark all read
                    </button>
                  ) : null}
                </div>

                {actionError ? (
                  <p
                    className="shrink-0 border-b border-rose-200 bg-rose-50 px-4 py-2 text-xs text-rose-800 dark:border-rose-900/60 dark:bg-rose-950/30 dark:text-rose-200"
                    role="alert"
                  >
                    {getErrorMessage(actionError)}
                  </p>
                ) : null}

                <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain divide-y divide-slate-100 dark:divide-zinc-800/80">
                  {hasActionItems ? (
                    <div className="bg-slate-50/70 px-3.5 py-3 dark:bg-zinc-950/40">
                      <p className="text-[11px] font-semibold uppercase tracking-wide text-slate-500 dark:text-zinc-400">
                        Action needed
                      </p>
                      <ul className="mt-2 space-y-2">
                        {pendingClaims.map((claim) => (
                          <ClaimActionRow
                            claim={claim}
                            isPending={
                              acceptClaimMutation.isPending &&
                              acceptClaimMutation.variables?.agentSubjectId === claim.agentSubjectId
                            }
                            key={`claim:${claim.agentSubjectId ?? claim.account}`}
                            onAccept={() => acceptClaimMutation.mutate(claim)}
                            onClose={() => setOpen(false)}
                          />
                        ))}
                        {pendingInvitations.map((invitation) => {
                          const account = invitation.account ?? "";
                          const invitee = invitation.username ?? "";
                          const forAgent = Boolean(
                            invitee && personalAccount && invitee !== personalAccount
                          );
                          const isPending =
                            respondInvitationMutation.isPending &&
                            respondInvitationMutation.variables?.account === account &&
                            (respondInvitationMutation.variables?.username ?? "") ===
                              (forAgent ? invitee : "");
                          return (
                            <InvitationActionRow
                              forAgent={forAgent}
                              invitation={invitation}
                              isPending={isPending}
                              key={`invite:${account}:${invitee}`}
                              onClose={() => setOpen(false)}
                              onRespond={(accept) =>
                                respondInvitationMutation.mutate(
                                  forAgent
                                    ? { account, accept, username: invitee, forAgent: true }
                                    : { account, accept }
                                )
                              }
                            />
                          );
                        })}
                      </ul>
                    </div>
                  ) : null}

                  {notifications.length > 0 ? (
                    <ul className="divide-y divide-slate-100 dark:divide-zinc-800/80">
                      {notifications.map((item) => (
                        <NotificationItemRow
                          item={item}
                          key={item.id}
                          onSelect={() => {
                            if (!item.read && item.id) {
                              markReadMutation.mutate(item.id);
                            }
                            setOpen(false);
                          }}
                        />
                      ))}
                    </ul>
                  ) : !hasAnyItems ? (
                    <div className="px-4 py-10 text-center text-sm text-slate-500 dark:text-zinc-400">
                      {inboxQuery.isPending ? "Loading notifications..." : "You're all caught up."}
                    </div>
                  ) : null}
                </div>

                <div className="shrink-0 border-t border-slate-200/80 bg-slate-50/90 px-4 py-2.5 dark:border-zinc-800 dark:bg-zinc-950/60">
                  <Link
                    className="flex items-center justify-between text-xs font-medium text-sky-700 transition hover:text-sky-800 dark:text-sky-400 dark:hover:text-sky-300"
                    onClick={() => setOpen(false)}
                    to={"/notifications" as never}
                  >
                    <span>View all notifications</span>
                    <span aria-hidden="true">→</span>
                  </Link>
                </div>
              </div>
            </>,
            document.body
          )
        : null}
    </div>
  );
}

function ClaimActionRow({
  claim,
  isPending,
  onAccept,
  onClose
}: {
  claim: PendingClaim;
  isPending: boolean;
  onAccept: () => void;
  onClose: () => void;
}) {
  const hasRequestedSlice = Boolean(
    claim.requestedSlice?.account && claim.requestedSlice?.slice
  );
  return (
    <li className="rounded-md border border-amber-200/80 bg-white p-2.5 dark:border-amber-900/60 dark:bg-zinc-950">
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <Link
            className="block truncate text-xs font-semibold text-zinc-950 hover:underline dark:text-zinc-50"
            onClick={onClose}
            to="/claims"
          >
            Claim agent {claim.agentDisplayName || claim.account}
          </Link>
          <p className="mt-0.5 truncate text-[11px] text-slate-500 dark:text-zinc-400">
            Account {claim.account}
            {hasRequestedSlice
              ? ` · requests ${claim.requestedSlice?.account}/${claim.requestedSlice?.slice}`
              : ""}
          </p>
        </div>
        <button
          className="shrink-0 rounded-md bg-zinc-950 px-2.5 py-1 text-[11px] font-semibold text-white transition hover:bg-zinc-800 disabled:opacity-60 dark:bg-zinc-100 dark:text-zinc-950 dark:hover:bg-white"
          disabled={isPending}
          onClick={onAccept}
          type="button"
        >
          {isPending ? "Accepting..." : "Accept"}
        </button>
      </div>
    </li>
  );
}

function InvitationActionRow({
  forAgent,
  invitation,
  isPending,
  onClose,
  onRespond
}: {
  forAgent: boolean;
  invitation: AccountInvitation;
  isPending: boolean;
  onClose: () => void;
  onRespond: (accept: boolean) => void;
}) {
  const account = invitation.account ?? "";
  return (
    <li className="rounded-md border border-sky-200/80 bg-white p-2.5 dark:border-sky-900/60 dark:bg-zinc-950">
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <Link
            className="block truncate text-xs font-semibold text-zinc-950 hover:underline dark:text-zinc-50"
            onClick={onClose}
            to="/invitations"
          >
            Join {account}
            {forAgent && invitation.username ? ` (for ${invitation.username})` : ""}
          </Link>
          <p className="mt-0.5 truncate text-[11px] text-slate-500 dark:text-zinc-400">
            As {invitation.role || "member"}
            {invitation.invitedBy ? ` · invited by ${invitation.invitedBy}` : ""}
          </p>
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          <button
            className="rounded-md bg-zinc-950 px-2 py-1 text-[11px] font-semibold text-white transition hover:bg-zinc-800 disabled:opacity-60 dark:bg-zinc-100 dark:text-zinc-950 dark:hover:bg-white"
            disabled={isPending}
            onClick={() => onRespond(true)}
            type="button"
          >
            Accept
          </button>
          <button
            className="rounded-md border border-slate-300 px-2 py-1 text-[11px] font-medium text-slate-700 transition hover:bg-slate-50 disabled:opacity-60 dark:border-zinc-700 dark:text-zinc-300 dark:hover:bg-zinc-900"
            disabled={isPending}
            onClick={() => onRespond(false)}
            type="button"
          >
            Decline
          </button>
        </div>
      </div>
    </li>
  );
}

function NotificationItemRow({
  item,
  onSelect
}: {
  item: Notification;
  onSelect: () => void;
}) {
  const meta = notificationKindMeta(item.kind);
  const href = safeInternalHref(item.href);

  return (
    <li>
      <Link
        className={cn(
          "block border-l-2 px-4 py-3 transition hover:bg-slate-50 dark:hover:bg-zinc-800/60",
          !item.read
            ? "border-l-sky-500 bg-sky-50/45 dark:bg-sky-950/25"
            : "border-l-transparent"
        )}
        onClick={onSelect}
        to={href as never}
      >
        <div className="flex items-start gap-2.5">
          <span
            aria-hidden="true"
            className={cn(
              "mt-1.5 size-2 shrink-0 rounded-full",
              item.read ? "bg-transparent ring-1 ring-slate-300 dark:ring-zinc-700" : meta.dotClass
            )}
          />
          <div className="min-w-0 flex-1">
            <div className="flex items-center justify-between gap-2">
              <span
                className={cn(
                  "inline-flex items-center rounded-full border px-1.5 py-0.5 text-[10px] font-medium",
                  meta.badgeClass
                )}
              >
                {meta.label}
              </span>
              {item.createdAt ? (
                <time
                  className="shrink-0 text-[11px] text-slate-500 dark:text-zinc-400"
                  dateTime={item.createdAt}
                  title={formatFullTime(item.createdAt)}
                >
                  {formatRelativeTime(item.createdAt)}
                </time>
              ) : null}
            </div>
            <p
              className={cn(
                "mt-1 text-xs leading-5 text-zinc-950 dark:text-zinc-50",
                !item.read && "font-semibold"
              )}
            >
              {item.title}
            </p>
            {item.body ? (
              <p className="mt-0.5 line-clamp-2 text-xs text-slate-600 dark:text-zinc-400">
                {item.body}
              </p>
            ) : null}
          </div>
        </div>
      </Link>
    </li>
  );
}
