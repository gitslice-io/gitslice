import { queryOptions } from "@tanstack/react-query";

import type { ListNotificationsResponse } from "../api/types";
import type { ApiClient } from "../api/useApi";

export const notificationsKeyPrefix = ["notifications"] as const;

export const notificationsKey = (
  unreadOnly = false,
  includeActionItems = true,
  limit = 25
) => ["notifications", { unreadOnly, includeActionItems, limit }] as const;

const EMPTY_NOTIFICATIONS: ListNotificationsResponse = {
  notifications: [],
  unreadCount: 0,
  pendingClaims: [],
  pendingInvitations: [],
  actionableCount: 0
};

// Unified inbox query shared by the top-bar NotificationCenter and the full
// /notifications page. Never uses fixed-interval polling; refreshes on mount,
// window focus, and explicit invalidation after mutations.
export function notificationsQuery(
  api: Partial<Pick<ApiClient, "listNotifications">>,
  options: {
    unreadOnly?: boolean;
    includeActionItems?: boolean;
    limit?: number;
  } = {}
) {
  const unreadOnly = options.unreadOnly ?? false;
  const includeActionItems = options.includeActionItems ?? true;
  const limit = options.limit ?? 25;

  return queryOptions({
    queryKey: notificationsKey(unreadOnly, includeActionItems, limit),
    queryFn: async (): Promise<ListNotificationsResponse> => {
      if (typeof api.listNotifications !== "function") {
        return EMPTY_NOTIFICATIONS;
      }
      return api.listNotifications({
        unreadOnly,
        includeActionItems,
        limit
      });
    },
    retry: false,
    staleTime: 60_000
  });
}
