import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";

import { useApi } from "../api/useApi";
import { useAppAuth } from "../auth/AppAuthProvider";
import { authStatusQuery } from "../queries/auth";
import { ACTIVE_ACCOUNT_KEY, membershipFor, normalizeMemberships, type Membership } from "../lib/accounts";

// The "account" is the signed-in user's own account, resolved from the session
// (GetAuthStatus) rather than typed in by the user. The first account is their
// personal account, whose home slice covers "/<account>".
//
// The "active account" is the context the viewer works in, as on GitHub: their
// personal account or an organization (or agent) they belong to. Home lists
// its slices and new slices go there. It is remembered in this browser.
interface SelectionState {
  account: string;
  accounts: string[];
  memberships: Membership[];
  activeAccount: string;
  activeMembership: Membership | undefined;
  setActiveAccount(account: string): void;
  error: Error | null;
  isLoading: boolean;
  needsUsername: boolean;
  subjectId: string;
}

export const SelectionContext = createContext<SelectionState | null>(null);

export function SelectionProvider({ children }: { children: ReactNode }) {
  const api = useApi();
  const { isLoaded, isSignedIn, userId } = useAppAuth();
  const isAuthReady = isLoaded && Boolean(isSignedIn);
  const shouldLoadAuthStatus = isAuthReady;
  const { data, error, isError, isLoading } = useQuery({
    ...authStatusQuery(api),
    enabled: shouldLoadAuthStatus
  });

  const accounts = useMemo(
    () => (isAuthReady ? (data?.accounts ?? []) : []),
    [data?.accounts, isAuthReady]
  );
  const account = isAuthReady ? (accounts[0] ?? "") : "";
  const memberships = useMemo(
    () => (isAuthReady ? normalizeMemberships(data?.accounts ?? [], data?.memberships) : []),
    [data, isAuthReady]
  );
  const [chosen, setChosen] = useState("");

  // Read after hydration and reset whenever the signed-in identity changes.
  useEffect(() => {
    if (!isSignedIn) {
      setChosen("");
      return;
    }
    try {
      setChosen(window.localStorage.getItem(ACTIVE_ACCOUNT_KEY) ?? "");
    } catch {
      setChosen("");
    }
  }, [isSignedIn, userId]);

  const setActiveAccount = useCallback((next: string) => {
    setChosen(next);
    try {
      window.localStorage.setItem(ACTIVE_ACCOUNT_KEY, next);
    } catch {
      // Only this tab remembers it then.
    }
  }, []);

  // A remembered account the viewer has since left falls back to their own.
  const activeMembership = isAuthReady
    ? (membershipFor(memberships, chosen) ?? memberships[0])
    : undefined;
  const activeAccount = isAuthReady ? (activeMembership?.account ?? account) : "";
  const needsUsername = isAuthReady && Boolean(data?.needsUsername);
  const subjectId = isAuthReady ? (data?.subjectId ?? "") : "";

  const value = useMemo<SelectionState>(
    () => ({
      account,
      accounts,
      memberships,
      activeAccount,
      activeMembership,
      setActiveAccount,
      error: isAuthReady && isError ? error : null,
      isLoading: !isLoaded || (isAuthReady && isLoading),
      needsUsername: isAuthReady && needsUsername,
      subjectId
    }),
    [
      account,
      accounts.join(" "),
      memberships,
      activeAccount,
      activeMembership,
      setActiveAccount,
      error,
      isAuthReady,
      isLoaded,
      isError,
      isLoading,
      needsUsername,
      subjectId
    ]
  );

  return (
    <SelectionContext.Provider value={value}>
      {children}
    </SelectionContext.Provider>
  );
}

export function useSelection() {
  const value = useContext(SelectionContext);

  if (!value) {
    throw new Error("useSelection must be used inside SelectionProvider");
  }

  return value;
}
