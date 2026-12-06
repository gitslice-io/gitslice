import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState } from "react";

import { useApi } from "../api/useApi";
import { useAppAuth } from "../auth/AppAuthProvider";
import { notificationKindMeta } from "../components/NotificationCenter";
import { PageHeader } from "../components/PageHeader";
import { PendingClaims } from "../components/slices/PendingClaims";
import { PendingInvitations } from "../components/slices/PendingInvitations";
import { getErrorMessage } from "../components/slices/SlicePageParts";
import { Button } from "../components/ui/Button";
import { cn } from "../lib/cn";
import { formatFullTime, formatRelativeTime } from "../lib/time";
import { notificationsKeyPrefix, notificationsQuery } from "../queries/notifications";

function safeHref(href?: string): string {
  if (href && href.startsWith("/") && !href.startsWith("//")) {
    return href;
  }
  return "/notifications";
}

export function NotificationsPage() {
  const api = useApi();
  const queryClient = useQueryClient();
  const { isLoaded, isSignedIn } = useAppAuth();
  const [unreadOnly, setUnreadOnly] = useState(false);

  const query = useQuery({
    ...notificationsQuery(api, { unreadOnly, includeActionItems: false, limit: 100 }),
    enabled: Boolean(isLoaded && isSignedIn)
  });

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

  const notifications = query.data?.notifications ?? [];
  const unreadCount = query.data?.unreadCount ?? 0;
  const mutationError = markReadMutation.error ?? markAllReadMutation.error;

  return (
    <section className="mx-auto w-full max-w-[100rem]">
      <PageHeader
        primaryAction={
          <div className="flex flex-wrap items-center gap-2">
            <div
              className="inline-flex rounded-md border border-slate-200 bg-white p-0.5 text-xs dark:border-zinc-800 dark:bg-zinc-900"
              role="group"
              aria-label="Filter notifications"
            >
              <button
                aria-pressed={!unreadOnly}
                className={cn(
                  "rounded px-2.5 py-1 font-medium transition",
                  !unreadOnly
                    ? "bg-zinc-950 text-white dark:bg-zinc-100 dark:text-zinc-950"
                    : "text-slate-600 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-100"
                )}
                onClick={() => setUnreadOnly(false)}
                type="button"
              >
                All
              </button>
              <button
                aria-pressed={unreadOnly}
                className={cn(
                  "rounded px-2.5 py-1 font-medium transition",
                  unreadOnly
                    ? "bg-zinc-950 text-white dark:bg-zinc-100 dark:text-zinc-950"
                    : "text-slate-600 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-100"
                )}
                onClick={() => setUnreadOnly(true)}
                type="button"
              >
                Unread{unreadCount > 0 ? ` (${unreadCount})` : ""}
              </button>
            </div>
            {unreadCount > 0 ? (
              <Button
                disabled={markAllReadMutation.isPending}
                onClick={() => markAllReadMutation.mutate()}
                variant="secondary"
              >
                {markAllReadMutation.isPending ? "Marking..." : "Mark all read"}
              </Button>
            ) : null}
          </div>
        }
        title={
          <h1 className="truncate text-base font-semibold tracking-normal text-zinc-950 dark:text-zinc-50 sm:text-lg">
            Notifications
          </h1>
        }
      />

      <div className="mt-2 grid gap-6">
        <PendingClaims />
        <PendingInvitations />

        {mutationError ? (
          <div
            className="rounded-md border border-rose-200 bg-rose-50 px-4 py-3 text-sm text-rose-900 dark:border-rose-900/60 dark:bg-rose-950/30 dark:text-rose-200"
            role="alert"
          >
            {getErrorMessage(mutationError)}
          </div>
        ) : null}

        {query.isError ? (
          <div
            className="rounded-md border border-rose-200 bg-rose-50 px-4 py-3 text-sm text-rose-900 dark:border-rose-900/60 dark:bg-rose-950/30 dark:text-rose-200"
            role="alert"
          >
            Could not load notifications: {getErrorMessage(query.error)}
          </div>
        ) : notifications.length === 0 ? (
          <div className="rounded-lg border border-dashed border-slate-300 bg-white p-6 text-sm text-slate-600 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-400">
            {query.isPending
              ? "Loading notifications..."
              : unreadOnly
                ? "No unread notifications."
                : "No notifications yet. Changeset approvals, CI approvals, submissions, and external CI review requests will appear here."}
          </div>
        ) : (
          <ul className="overflow-hidden rounded-lg border border-slate-200 bg-white divide-y divide-slate-100 dark:border-zinc-800 dark:bg-zinc-900 dark:divide-zinc-800">
            {notifications.map((item) => {
              const meta = notificationKindMeta(item.kind);
              const href = safeHref(item.href);
              return (
                <li
                  className={cn(
                    "flex flex-wrap items-start justify-between gap-3 px-4 py-3 transition",
                    !item.read && "bg-sky-50/40 dark:bg-sky-950/15"
                  )}
                  key={item.id}
                >
                  <div className="flex min-w-0 flex-1 items-start gap-3">
                    <span
                      aria-hidden="true"
                      className={cn(
                        "mt-2 size-2 shrink-0 rounded-full",
                        item.read
                          ? "bg-transparent ring-1 ring-slate-300 dark:ring-zinc-700"
                          : meta.dotClass
                      )}
                    />
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span
                          className={cn(
                            "inline-flex items-center rounded-full border px-2 py-0.5 text-[11px] font-medium",
                            meta.badgeClass
                          )}
                        >
                          {meta.label}
                        </span>
                        {item.createdAt ? (
                          <time
                            className="text-xs text-slate-500 dark:text-zinc-400"
                            dateTime={item.createdAt}
                            title={formatFullTime(item.createdAt)}
                          >
                            {formatRelativeTime(item.createdAt)}
                          </time>
                        ) : null}
                      </div>
                      <Link
                        className={cn(
                          "mt-1 block text-sm text-zinc-950 hover:underline dark:text-zinc-50",
                          !item.read && "font-semibold"
                        )}
                        onClick={() => {
                          if (!item.read && item.id) {
                            markReadMutation.mutate(item.id);
                          }
                        }}
                        to={href as never}
                      >
                        {item.title}
                      </Link>
                      {item.body ? (
                        <p className="mt-0.5 text-sm text-slate-600 dark:text-zinc-400">
                          {item.body}
                        </p>
                      ) : null}
                    </div>
                  </div>
                  {!item.read && item.id ? (
                    <button
                      className="shrink-0 rounded-md border border-slate-200 px-2.5 py-1 text-xs font-medium text-slate-600 transition hover:bg-slate-50 hover:text-zinc-950 disabled:opacity-50 dark:border-zinc-700 dark:text-zinc-300 dark:hover:bg-zinc-800"
                      disabled={
                        markReadMutation.isPending && markReadMutation.variables === item.id
                      }
                      onClick={() => markReadMutation.mutate(item.id!)}
                      type="button"
                    >
                      Mark read
                    </button>
                  ) : null}
                </li>
              );
            })}
          </ul>
        )}
      </div>
    </section>
  );
}
