import { SignIn } from "@clerk/tanstack-react-start";
import { Navigate } from "@tanstack/react-router";
import { useEffect, useState } from "react";

import { useAppAuth } from "../auth/AppAuthProvider";
import { CLI_LOGIN_SEARCH_STORAGE_KEY } from "../auth/cliLogin";
import { clearReturnTo, peekReturnTo } from "../auth/returnTo";
import { AgentSignInForm } from "../components/AgentSignInForm";
import { AuthFrame } from "../components/AuthFrame";
import { clerkUiInDocument, reloadForClerkUi } from "../lib/clerkUi";
import { cn } from "../lib/cn";

type LoginMode = "human" | "agent";

function initialLoginMode(): LoginMode {
  if (typeof window === "undefined") {
    return "human";
  }
  const mode = new URLSearchParams(window.location.search).get("mode");
  return mode === "agent" ? "agent" : "human";
}

export function LoginPage() {
  const { authKind, authProvider, isLoaded, isSignedIn } = useAppAuth();
  const [mode, setMode] = useState<LoginMode>(initialLoginMode);
  // Read once: the page the user was on before being sent to sign in.
  const [returnTo] = useState(peekReturnTo);
  const oidcError =
    typeof window === "undefined"
      ? null
      : new URLSearchParams(window.location.search).get("error");
  const pendingCliLoginSearch =
    typeof window === "undefined"
      ? null
      : sessionStorage.getItem(CLI_LOGIN_SEARCH_STORAGE_KEY);
  const isHumanAuth = authKind === "clerk" || authKind === "oidc";

  useEffect(() => {
    if (!isLoaded || !isSignedIn || !isHumanAuth || !pendingCliLoginSearch) {
      return;
    }

    sessionStorage.removeItem(CLI_LOGIN_SEARCH_STORAGE_KEY);
    window.location.replace(`/cli-login${pendingCliLoginSearch}`);
  }, [isHumanAuth, isLoaded, isSignedIn, pendingCliLoginSearch]);

  useEffect(() => {
    if (!isLoaded || !isSignedIn || (isHumanAuth && pendingCliLoginSearch) || !returnTo) {
      return;
    }
    clearReturnTo();
    window.location.replace(returnTo);
  }, [isHumanAuth, isLoaded, isSignedIn, pendingCliLoginSearch, returnTo]);

  // Reached from a page that did not load Clerk's UI: load this one from the
  // server, which includes it (lib/clerkUi). OIDC and agent sign-in never need it.
  const [needsUi] = useState(() => authProvider === "clerk" && !clerkUiInDocument());
  useEffect(() => {
    if (authProvider === "clerk" && mode === "human" && needsUi) {
      reloadForClerkUi();
    }
  }, [authProvider, mode, needsUi]);

  if (mode === "human" && (!isLoaded || needsUi)) {
    return (
      <AuthFrame reserve="sign-in" title="Sign in">
        <p className="text-sm text-slate-600 dark:text-zinc-400">Loading session...</p>
      </AuthFrame>
    );
  }

  if (isSignedIn && isHumanAuth && pendingCliLoginSearch) {
    return (
      <AuthFrame title="Authorizing CLI">
        <p className="text-sm text-slate-600">Returning to CLI login...</p>
      </AuthFrame>
    );
  }

  if (isSignedIn && returnTo) {
    return (
      <AuthFrame title="Signed in">
        <p className="text-sm text-slate-600">Returning to your page...</p>
      </AuthFrame>
    );
  }

  if (isSignedIn) {
    return <Navigate replace to="/" />;
  }

  return (
    <AuthFrame
      reserve={mode === "human" ? "sign-in" : undefined}
      title="Sign in"
      titleIsHeading={mode === "agent"}
    >
      <div
        aria-label="Sign-in method"
        className="mb-4 grid grid-cols-2 rounded-md border border-slate-200 bg-slate-100 p-1 text-xs font-semibold dark:border-zinc-800 dark:bg-zinc-950"
        role="tablist"
      >
        <button
          aria-selected={mode === "human"}
          className={cn(
            "rounded px-3 py-1.5 transition",
            mode === "human"
              ? "bg-white text-zinc-950 shadow-sm dark:bg-zinc-800 dark:text-zinc-50"
              : "text-slate-600 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-100"
          )}
          onClick={() => setMode("human")}
          role="tab"
          type="button"
        >
          Human
        </button>
        <button
          aria-selected={mode === "agent"}
          className={cn(
            "rounded px-3 py-1.5 transition",
            mode === "agent"
              ? "bg-white text-zinc-950 shadow-sm dark:bg-zinc-800 dark:text-zinc-50"
              : "text-slate-600 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-100"
          )}
          onClick={() => setMode("agent")}
          role="tab"
          type="button"
        >
          Agent API key
        </button>
      </div>

      {mode === "agent" ? (
        <AgentSignInForm
          onSignedIn={() => {
            if (returnTo) {
              clearReturnTo();
              window.location.replace(returnTo);
            }
          }}
        />
      ) : authProvider === "oidc" ? (
        <div className="space-y-4">
          {oidcError ? (
            <div
              className="rounded-md border border-rose-200 bg-rose-50 px-3 py-2 text-sm text-rose-800 dark:border-rose-900/60 dark:bg-rose-950/40 dark:text-rose-200"
              role="alert"
            >
              {oidcError}
            </div>
          ) : null}
          <p className="text-sm text-slate-600 dark:text-zinc-400">
            Sign in with your organization&apos;s OpenID Connect identity provider.
          </p>
          <a
            className="inline-flex w-full items-center justify-center rounded-md bg-zinc-950 px-4 py-2.5 text-sm font-semibold text-white transition hover:bg-zinc-800 active:scale-[0.98] dark:bg-zinc-100 dark:text-zinc-950 dark:hover:bg-white"
            href={`/auth/oidc/login${
              pendingCliLoginSearch
                ? `?return_to=${encodeURIComponent(`/cli-login${pendingCliLoginSearch}`)}`
                : returnTo
                  ? `?return_to=${encodeURIComponent(returnTo)}`
                  : ""
            }`}
          >
            Sign in with SSO
          </a>
        </div>
      ) : (
        <SignIn
          appearance={{
            elements: {
              // Clerk's card is a fixed 25rem wide by default, which gets
              // clipped by AuthFrame's overflow-hidden card on narrow phones.
              rootBox: { width: "100%" },
              cardBox: { width: "100%" }
            }
          }}
          path="/login"
          routing="path"
          signUpUrl="/signup"
        />
      )}
    </AuthFrame>
  );
}
