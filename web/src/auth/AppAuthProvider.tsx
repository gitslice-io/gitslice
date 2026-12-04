import { useAuth as useClerkAuth } from "@clerk/tanstack-react-start";
import { useQueryClient } from "@tanstack/react-query";
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode
} from "react";

import { ACTIVE_ACCOUNT_KEY } from "../lib/accounts";
import {
  AGENT_AUTH_HEADER,
  isAgentSessionExpired,
  type AgentAuthResponseBody,
  type AgentSessionPublic
} from "../lib/agentSession";
import {
  OIDC_AUTH_HEADER,
  isOidcSessionExpired,
  type OidcSessionPublic,
  type OidcTokenResponseBody
} from "../lib/oidcSession";
import { getPublicRuntimeConfig, type WebAuthProvider } from "../lib/runtimeConfig";

export type AuthKind = "clerk" | "oidc" | "agent" | null;

export interface AppAuthState {
  agentAccount: string | null;
  agentExpiresAt: string | null;
  agentKeyId: string | null;
  authKind: AuthKind;
  authProvider?: WebAuthProvider;
  getToken: () => Promise<string | null>;
  isLoaded: boolean;
  isSignedIn: boolean;
  oidcEmail?: string | null;
  oidcName?: string | null;
  signInWithAgentKey: (apiKey: string) => Promise<AgentSessionPublic>;
  signOut: () => Promise<void>;
  userId: string | null;
}

export const AppAuthContext = createContext<AppAuthState | null>(null);

interface AppAuthProviderProps {
  children: ReactNode;
  initialAgentSession?: AgentSessionPublic | null;
  initialOidcSession?: OidcSessionPublic | null;
}

interface HumanAdapter {
  authKind: "clerk" | "oidc" | null;
  authProvider: WebAuthProvider;
  getToken: () => Promise<string | null>;
  isLoaded: boolean;
  isSignedIn: boolean;
  oidcEmail: string | null;
  oidcName: string | null;
  signOut: () => Promise<void>;
  userId: string | null;
}

async function parseErrorMessage(response: Response, fallback: string): Promise<string> {
  try {
    const body = (await response.json()) as { error?: unknown };
    if (typeof body.error === "string" && body.error.trim()) {
      return body.error;
    }
  } catch {
    // Ignore parse errors and fall back to status text.
  }
  return fallback;
}

export function AppAuthProvider(props: AppAuthProviderProps) {
  const provider = getPublicRuntimeConfig().authProvider;
  if (provider === "oidc") {
    return <OidcAppAuthProvider {...props} />;
  }
  return <ClerkAppAuthProvider {...props} />;
}

function ClerkAppAuthProvider({ children, initialAgentSession = null }: AppAuthProviderProps) {
  const clerk = useClerkAuth();
  const signedIn = Boolean(clerk.isLoaded && clerk.isSignedIn);
  const human = useMemo<HumanAdapter>(
    () => ({
      authKind: signedIn ? "clerk" : null,
      authProvider: "clerk",
      isLoaded: Boolean(clerk.isLoaded),
      isSignedIn: signedIn,
      userId: signedIn ? (clerk.userId ?? null) : null,
      oidcEmail: null,
      oidcName: null,
      getToken: async () => (signedIn ? ((await clerk.getToken()) ?? null) : null),
      signOut: async () => {
        if (signedIn && typeof clerk.signOut === "function") {
          await clerk.signOut();
        }
      }
    }),
    [clerk, signedIn]
  );

  return (
    <UnifiedAuthProvider human={human} initialAgentSession={initialAgentSession}>
      {children}
    </UnifiedAuthProvider>
  );
}

function OidcAppAuthProvider({
  children,
  initialAgentSession = null,
  initialOidcSession
}: AppAuthProviderProps) {
  const [oidcSession, setOidcSession] = useState<OidcSessionPublic | null>(() =>
    initialOidcSession && !isOidcSessionExpired(initialOidcSession.expiresAt)
      ? initialOidcSession
      : null
  );
  // Treat an explicit SSR result (session or null) identically on server and
  // client so initial hydration matches SSR HTML without a React #418 mismatch
  // or a redundant signed-out 401 probe to /auth/oidc/token.
  const [isLoaded, setIsLoaded] = useState<boolean>(
    () => initialOidcSession !== undefined || typeof window === "undefined"
  );
  const tokenRef = useRef<string | null>(null);
  const pendingRef = useRef<Promise<string | null> | null>(null);

  const fetchOidcToken = useCallback(async (): Promise<string | null> => {
    if (tokenRef.current && oidcSession && !isOidcSessionExpired(oidcSession.expiresAt)) {
      return tokenRef.current;
    }
    if (pendingRef.current) {
      return pendingRef.current;
    }
    let req: Promise<string | null> | null = null;
    req = (async () => {
      try {
        const response = await fetch("/auth/oidc/token", {
          method: "POST",
          credentials: "same-origin",
          headers: {
            [OIDC_AUTH_HEADER]: "1"
          }
        });
        if (!response.ok) {
          if (response.status === 401) {
            tokenRef.current = null;
            setOidcSession(null);
          }
          return null;
        }
        const body = (await response.json()) as OidcTokenResponseBody;
        tokenRef.current = body.token;
        if (body.session) {
          setOidcSession(body.session);
        }
        return body.token;
      } catch {
        return null;
      } finally {
        if (pendingRef.current === req) {
          pendingRef.current = null;
        }
        setIsLoaded(true);
      }
    })();
    pendingRef.current = req;
    return req;
  }, [oidcSession]);

  useEffect(() => {
    if (typeof window === "undefined" || isLoaded) {
      return;
    }
    void fetchOidcToken();
  }, [fetchOidcToken, isLoaded]);

  const signOutOidc = useCallback(async (): Promise<void> => {
    tokenRef.current = null;
    pendingRef.current = null;
    setOidcSession(null);
    try {
      await fetch("/auth/oidc/logout", {
        method: "POST",
        credentials: "same-origin",
        headers: {
          [OIDC_AUTH_HEADER]: "1"
        }
      });
    } catch {
      // Local state is already cleared.
    }
  }, []);

  const signedIn = Boolean(oidcSession && !isOidcSessionExpired(oidcSession.expiresAt));
  const human = useMemo<HumanAdapter>(
    () => ({
      authKind: signedIn ? "oidc" : null,
      authProvider: "oidc",
      isLoaded,
      isSignedIn: signedIn,
      userId: signedIn && oidcSession ? oidcSession.subjectId : null,
      oidcEmail: signedIn && oidcSession ? (oidcSession.email ?? null) : null,
      oidcName: signedIn && oidcSession ? (oidcSession.name ?? null) : null,
      getToken: fetchOidcToken,
      signOut: signOutOidc
    }),
    [fetchOidcToken, isLoaded, oidcSession, signOutOidc, signedIn]
  );

  return (
    <UnifiedAuthProvider human={human} initialAgentSession={initialAgentSession}>
      {children}
    </UnifiedAuthProvider>
  );
}

function UnifiedAuthProvider({
  children,
  human,
  initialAgentSession
}: {
  children: ReactNode;
  human: HumanAdapter;
  initialAgentSession: AgentSessionPublic | null;
}) {
  const queryClient = useQueryClient();
  const [agentSession, setAgentSession] = useState<AgentSessionPublic | null>(() =>
    initialAgentSession && !isAgentSessionExpired(initialAgentSession.expiresAt)
      ? initialAgentSession
      : null
  );
  // Kept strictly in memory for the lifetime of this tab; the HttpOnly
  // `gs_agent_session` cookie restores it across reloads via POST /auth/agent/token.
  const agentTokenRef = useRef<string | null>(null);
  const pendingTokenFetchRef = useRef<Promise<string | null> | null>(null);
  const sessionGenRef = useRef(0);
  const tokenAbortRef = useRef<AbortController | null>(null);
  const prevIdentityRef = useRef<{ authKind: AuthKind; userId: string | null } | null>(null);

  const fetchAgentToken = useCallback(async (): Promise<string | null> => {
    if (!agentSession) {
      return null;
    }
    if (isAgentSessionExpired(agentSession.expiresAt)) {
      agentTokenRef.current = null;
      setAgentSession(null);
      return null;
    }
    if (agentTokenRef.current) {
      return agentTokenRef.current;
    }
    if (pendingTokenFetchRef.current) {
      return pendingTokenFetchRef.current;
    }
    const gen = sessionGenRef.current;
    const controller = new AbortController();
    tokenAbortRef.current = controller;
    let request: Promise<string | null> | null = null;
    request = (async () => {
      try {
        const response = await fetch("/auth/agent/token", {
          method: "POST",
          credentials: "same-origin",
          signal: controller.signal,
          headers: {
            [AGENT_AUTH_HEADER]: "1"
          }
        });
        if (sessionGenRef.current !== gen || controller.signal.aborted) {
          return null;
        }
        if (!response.ok) {
          if (response.status === 401) {
            agentTokenRef.current = null;
            setAgentSession(null);
          }
          return null;
        }
        const body = (await response.json()) as AgentAuthResponseBody;
        if (sessionGenRef.current !== gen || controller.signal.aborted) {
          return null;
        }
        agentTokenRef.current = body.token;
        if (body.session) {
          setAgentSession(body.session);
        }
        return body.token;
      } catch {
        return null;
      } finally {
        if (pendingTokenFetchRef.current === request) {
          pendingTokenFetchRef.current = null;
        }
        if (tokenAbortRef.current === controller) {
          tokenAbortRef.current = null;
        }
      }
    })();
    pendingTokenFetchRef.current = request;
    return request;
  }, [agentSession]);

  const signInWithAgentKey = useCallback(
    async (apiKey: string): Promise<AgentSessionPublic> => {
      const response = await fetch("/auth/agent/login", {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Content-Type": "application/json",
          [AGENT_AUTH_HEADER]: "1"
        },
        body: JSON.stringify({ apiKey })
      });
      if (!response.ok) {
        throw new Error(await parseErrorMessage(response, "Could not sign in with that API key."));
      }
      const body = (await response.json()) as AgentAuthResponseBody;
      sessionGenRef.current += 1;
      tokenAbortRef.current?.abort();
      tokenAbortRef.current = null;
      pendingTokenFetchRef.current = null;
      agentTokenRef.current = body.token;
      setAgentSession(body.session);
      queryClient.clear();
      return body.session;
    },
    [queryClient]
  );

  const signOutAgent = useCallback(async (): Promise<void> => {
    sessionGenRef.current += 1;
    tokenAbortRef.current?.abort();
    tokenAbortRef.current = null;
    agentTokenRef.current = null;
    pendingTokenFetchRef.current = null;
    await queryClient.cancelQueries();
    setAgentSession(null);
    queryClient.clear();
    if (typeof window !== "undefined") {
      try {
        window.localStorage.removeItem(ACTIVE_ACCOUNT_KEY);
      } catch {
        // Ignore storage errors.
      }
    }
    try {
      await fetch("/auth/agent/logout", {
        method: "POST",
        credentials: "same-origin",
        headers: {
          [AGENT_AUTH_HEADER]: "1"
        }
      });
    } catch {
      // Local state is already cleared even if the network request fails.
    }
  }, [queryClient]);

  const humanSignedIn = Boolean(human.isLoaded && human.isSignedIn);
  const agentActive = !humanSignedIn && Boolean(agentSession);

  useEffect(() => {
    if (humanSignedIn && agentSession) {
      sessionGenRef.current += 1;
      tokenAbortRef.current?.abort();
      tokenAbortRef.current = null;
      agentTokenRef.current = null;
      pendingTokenFetchRef.current = null;
      setAgentSession(null);
    }
  }, [humanSignedIn, agentSession]);

  const activeAuthKind: AuthKind = humanSignedIn
    ? human.authKind
    : agentActive
      ? "agent"
      : null;
  const activeUserId = humanSignedIn
    ? human.userId
    : agentActive && agentSession
      ? agentSession.subjectId
      : null;

  useEffect(() => {
    if (!human.isLoaded && !agentActive) {
      return;
    }
    const prev = prevIdentityRef.current;
    prevIdentityRef.current = { authKind: activeAuthKind, userId: activeUserId };
    if (!prev) {
      return;
    }
    if (prev.authKind !== activeAuthKind || prev.userId !== activeUserId) {
      if (typeof window !== "undefined") {
        try {
          window.localStorage.removeItem(ACTIVE_ACCOUNT_KEY);
        } catch {
          // Ignore storage errors.
        }
      }
      if (prev.authKind !== null) {
        void queryClient.cancelQueries();
        queryClient.clear();
        if (activeAuthKind !== null) {
          void queryClient.refetchQueries({ type: "active" });
        }
      }
    }
  }, [activeAuthKind, activeUserId, agentActive, human.isLoaded, queryClient]);

  const getToken = useCallback(async (): Promise<string | null> => {
    if (humanSignedIn) {
      return human.getToken();
    }
    if (agentActive) {
      return fetchAgentToken();
    }
    return null;
  }, [agentActive, fetchAgentToken, human, humanSignedIn]);

  const signOut = useCallback(async (): Promise<void> => {
    if (humanSignedIn) {
      await queryClient.cancelQueries();
      await human.signOut();
      queryClient.clear();
      if (typeof window !== "undefined") {
        window.localStorage.removeItem(ACTIVE_ACCOUNT_KEY);
      }
      return;
    }
    if (agentActive) {
      await signOutAgent();
    }
  }, [agentActive, human, humanSignedIn, queryClient, signOutAgent]);

  const value = useMemo<AppAuthState>(() => {
    if (humanSignedIn) {
      return {
        isLoaded: true,
        isSignedIn: true,
        authKind: human.authKind,
        authProvider: human.authProvider,
        userId: human.userId,
        oidcEmail: human.oidcEmail,
        oidcName: human.oidcName,
        agentAccount: null,
        agentExpiresAt: null,
        agentKeyId: null,
        getToken,
        signInWithAgentKey,
        signOut
      };
    }
    if (agentActive && agentSession) {
      return {
        isLoaded: true,
        isSignedIn: true,
        authKind: "agent",
        authProvider: human.authProvider,
        userId: agentSession.subjectId,
        oidcEmail: null,
        oidcName: null,
        agentAccount: agentSession.account || null,
        agentExpiresAt: agentSession.expiresAt ?? null,
        agentKeyId: agentSession.keyId ?? null,
        getToken,
        signInWithAgentKey,
        signOut
      };
    }
    return {
      isLoaded: human.isLoaded,
      isSignedIn: false,
      authKind: null,
      authProvider: human.authProvider,
      userId: null,
      oidcEmail: null,
      oidcName: null,
      agentAccount: null,
      agentExpiresAt: null,
      agentKeyId: null,
      getToken,
      signInWithAgentKey,
      signOut
    };
  }, [agentActive, agentSession, getToken, human, humanSignedIn, signInWithAgentKey, signOut]);

  return <AppAuthContext.Provider value={value}>{children}</AppAuthContext.Provider>;
}

// useAppAuth returns the unified session state across human (Clerk or OIDC)
// and agent API-key web sessions. When rendered outside AppAuthProvider (for
// example in isolated component unit tests that only mock Clerk), it falls back
// cleanly to Clerk's useAuth().
export function useAppAuth(): AppAuthState {
  const ctx = useContext(AppAuthContext);
  if (ctx) {
    return ctx;
  }
  const clerk = useClerkAuth();
  const isSignedIn = Boolean(clerk.isSignedIn);
  return {
    isLoaded: Boolean(clerk.isLoaded),
    isSignedIn,
    authKind: isSignedIn ? "clerk" : null,
    authProvider: "clerk",
    userId: clerk.userId ?? null,
    oidcEmail: null,
    oidcName: null,
    agentAccount: null,
    agentExpiresAt: null,
    agentKeyId: null,
    getToken: async () =>
      isSignedIn && typeof clerk.getToken === "function" ? ((await clerk.getToken()) ?? null) : null,
    signInWithAgentKey: async () => {
      throw new Error("AppAuthProvider is required to sign in as an agent.");
    },
    signOut: async () => {
      if (typeof clerk.signOut === "function") {
        await clerk.signOut();
      }
    }
  };
}
