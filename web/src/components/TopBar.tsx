import { Link, useRouterState } from "@tanstack/react-router";
import { UserButton } from "@clerk/tanstack-react-start";
import { useEffect, useState } from "react";

import { useAppAuth } from "../auth/AppAuthProvider";
import { cn } from "../lib/cn";
import { clerkUiInDocument, reloadForClerkUi } from "../lib/clerkUi";
import { conversationsEnabled } from "../lib/features";
import { useHomeTarget } from "../state/homeTarget";
import { useSelection } from "../state/selection";
import { AccountSwitcher } from "./AccountSwitcher";
import { AgentAccountMenu } from "./AgentAccountMenu";
import { ClaimsNotice } from "./ClaimsNotice";
import { InvitationsNotice } from "./InvitationsNotice";
import { BrandMark } from "./BrandMark";
import { ThemeToggle } from "./ThemeToggle";

const allNavItems = [
  { label: "Home", to: "/", section: "slices" },
  { label: "Conversations", to: "/conversations", section: "conversations" },
  { label: "Docs", to: "/doc", section: "doc" },
  { label: "Blog", to: "/blogs", section: "blog" }
] as const;

// Conversations are not offered for now (lib/features).
const navItems = allNavItems.filter((item) => item.section !== "conversations" || conversationsEnabled);

type NavSection = (typeof allNavItems)[number]["section"];

function NavIcon({ section }: { section: NavSection }) {
  const common = {
    "aria-hidden": true,
    className: "size-4 shrink-0",
    fill: "none",
    stroke: "currentColor",
    strokeLinecap: "round" as const,
    strokeLinejoin: "round" as const,
    strokeWidth: 1.8,
    viewBox: "0 0 24 24"
  };

  if (section === "conversations") {
    return (
      <svg {...common}>
        <path d="M21 11.5a8.38 8.38 0 0 1-8.5 8.5 8.5 8.5 0 0 1-3.8-.9L3 21l1.9-5.7A8.38 8.38 0 0 1 4 11.5 8.5 8.5 0 0 1 12.5 3 8.38 8.38 0 0 1 21 11.5z" />
      </svg>
    );
  }

  if (section === "doc") {
    return (
      <svg {...common}>
        <path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8z" />
        <path d="M14 3v5h5" />
        <path d="M9 13h6" />
        <path d="M9 17h6" />
      </svg>
    );
  }

  if (section === "blog") {
    return (
      <svg {...common}>
        <path d="M4 5.5A2.5 2.5 0 0 1 6.5 3H12v18H6.5A2.5 2.5 0 0 1 4 18.5z" />
        <path d="M20 5.5A2.5 2.5 0 0 0 17.5 3H12v18h5.5a2.5 2.5 0 0 0 2.5-2.5z" />
      </svg>
    );
  }

  // Home
  return (
    <svg {...common}>
      <path d="M3 10.5 12 3l9 7.5" />
      <path d="M5 9.5V20a1 1 0 0 0 1 1h3v-6h6v6h3a1 1 0 0 0 1-1V9.5" />
    </svg>
  );
}

export function TopBar() {
  const { account } = useSelection();
  const home = useHomeTarget();
  const { authKind, isLoaded, isSignedIn } = useAppAuth();
  // A document served to a visitor with no Clerk session has no Clerk UI
  // (lib/clerkUi). If a Clerk session then appears in it (signed in from
  // another tab), the account button cannot draw: load the page again, signed
  // in. Agent sessions use AgentAccountMenu and never need Clerk's UI script.
  const [hasClerkUi] = useState(clerkUiInDocument);
  const needsClerkUi = authKind === "clerk" && !hasClerkUi;
  useEffect(() => {
    if (isLoaded && needsClerkUi) {
      reloadForClerkUi();
    }
  }, [isLoaded, needsClerkUi]);
  const pathname = useRouterState({
    select: (state) => state.location.pathname
  });
  const isSlicesActive = pathname === "/" || pathname === "/slices";
  const isDocActive = pathname.startsWith("/doc");
  const isBlogActive = pathname.startsWith("/blogs");
  const isConversationsActive = pathname.startsWith("/conversations");

  const isActive = (section: string) =>
    (section === "slices" && isSlicesActive) ||
    (section === "doc" && isDocActive) ||
    (section === "blog" && isBlogActive) ||
    (section === "conversations" && isConversationsActive);

  return (
    <header className="relative z-[35] border-b border-slate-200 bg-white/95 px-2.5 backdrop-blur transition-colors duration-200 dark:border-zinc-800 dark:bg-zinc-950/90 sm:px-4 md:px-6">
      <div className="mx-auto flex min-h-14 w-full max-w-[100rem] flex-nowrap items-center justify-between gap-2 py-1.5 sm:min-h-16 sm:gap-3 sm:py-0">
        <div className="flex min-w-0 shrink-0 items-center gap-3 sm:gap-5">
          <Link
            className="-my-2 flex shrink-0 items-center gap-1.5 py-2 text-sm font-semibold tracking-normal text-zinc-950 dark:text-zinc-50 sm:gap-2"
            params={home.params as never}
            to={home.to as never}
          >
            <BrandMark className="size-6 shrink-0" />
            <span>Gitslice</span>
          </Link>
        </div>
        <div className="flex min-w-0 items-center gap-1.5 sm:gap-3">
          <nav aria-label="Primary" className="flex items-center gap-0.5 sm:gap-1">
            {navItems
              // The blog is for visitors; signed-in people work in the app.
              .filter((item) => !(isSignedIn && item.section === "blog"))
              .map((item) => (
              <Link
                aria-current={isActive(item.section) ? "page" : undefined}
                className={cn(
                  "inline-flex min-h-9 min-w-9 items-center justify-center gap-1.5 rounded-md px-2 py-1.5 text-sm font-medium text-slate-600 transition hover:bg-slate-100 hover:text-zinc-950 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-50 sm:gap-2 sm:px-3 sm:py-2",
                  isActive(item.section) &&
                    "bg-zinc-950 text-white hover:bg-zinc-950 hover:text-white dark:bg-zinc-100 dark:text-zinc-950 dark:hover:bg-white dark:hover:text-zinc-950"
                )}
                key={item.label}
                params={(item.to === "/" ? home.params : undefined) as never}
                to={(item.to === "/" ? home.to : item.to) as never}
              >
                <NavIcon section={item.section} />
                {/* Icons alone on a phone, but the page you are on says its
                    name: the others are labeled for screen readers. */}
                <span className={isActive(item.section) ? undefined : "sr-only sm:not-sr-only"}>
                  {item.label}
                </span>
              </Link>
            ))}
          </nav>
          <InvitationsNotice />
          <ClaimsNotice />
          <ThemeToggle />
          {account ? <AccountSwitcher /> : null}
          {!isLoaded || needsClerkUi ? (
            <div
              aria-hidden
              className="size-8 shrink-0 animate-pulse rounded-full bg-slate-200 dark:bg-zinc-700"
            />
          ) : authKind === "agent" ? (
            <AgentAccountMenu />
          ) : isSignedIn ? (
            // Pin the avatar to the same 2rem box as the loading placeholder so
            // swapping from placeholder → UserButton (and Clerk's own internal
            // mount) causes no layout shift. Clerk's default trigger size is
            // larger than our placeholder, which is the residual jump.
            <div className="flex size-8 shrink-0 items-center justify-center">
              <UserButton
                appearance={{
                  elements: {
                    rootBox: "size-8",
                    userButtonBox: "size-8",
                    userButtonTrigger: "size-8 rounded-full p-0",
                    userButtonAvatarBox: "size-8"
                  }
                }}
              />
            </div>
          ) : (
            <Link
              className="shrink-0 whitespace-nowrap rounded-md border border-slate-300 bg-white px-2.5 py-1.5 text-xs font-semibold text-slate-700 transition hover:bg-slate-50 active:scale-[0.98] dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-300 dark:hover:bg-zinc-800 sm:px-3 sm:py-2 sm:text-sm"
              reloadDocument
              to="/login"
            >
              Sign in
            </Link>
          )}
        </div>
      </div>
    </header>
  );
}
