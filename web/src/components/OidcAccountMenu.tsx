import { Link, useNavigate } from "@tanstack/react-router";
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";

import { useAppAuth } from "../auth/AppAuthProvider";
import { cn } from "../lib/cn";
import { useSelection } from "../state/selection";
import { MobileOverlayScrim, POPOVER_SURFACE_CLASS } from "./ui/OverlaySurface";

interface MenuPosition {
  right: number;
  top: number;
}

// Top-bar account control for self-hosted OIDC human sessions (replaces Clerk's
// UserButton when PUBLIC_AUTH_PROVIDER=oidc).
export function OidcAccountMenu() {
  const { oidcEmail, oidcName, signOut, userId } = useAppAuth();
  const { account } = useSelection();
  const navigate = useNavigate();
  const [open, setOpen] = useState(false);
  const [signingOut, setSigningOut] = useState(false);
  const [pos, setPos] = useState<MenuPosition | null>(null);
  const containerRef = useRef<HTMLDivElement | null>(null);
  const triggerRef = useRef<HTMLButtonElement | null>(null);
  const menuRef = useRef<HTMLDivElement | null>(null);

  const label = oidcName || account || oidcEmail || userId || "User";
  const initial = (label.replace(/^@/, "").trim()[0] || "U").toUpperCase();

  useLayoutEffect(() => {
    if (!open || !triggerRef.current) {
      setPos(null);
      return;
    }
    const measure = () => {
      if (!triggerRef.current) {
        return;
      }
      const rect = triggerRef.current.getBoundingClientRect();
      setPos({
        top: rect.bottom + 8,
        right: Math.max(8, window.innerWidth - rect.right)
      });
    };
    measure();
    window.addEventListener("resize", measure);
    return () => window.removeEventListener("resize", measure);
  }, [open]);

  useEffect(() => {
    if (!open) {
      return;
    }
    const inside = (target: EventTarget | null) =>
      target instanceof Node &&
      (containerRef.current?.contains(target) || menuRef.current?.contains(target));
    const handlePointerDown = (event: PointerEvent) => {
      if (!inside(event.target)) {
        setOpen(false);
      }
    };
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        setOpen(false);
      }
    };
    document.addEventListener("pointerdown", handlePointerDown);
    document.addEventListener("keydown", handleKeyDown);
    return () => {
      document.removeEventListener("pointerdown", handlePointerDown);
      document.removeEventListener("keydown", handleKeyDown);
    };
  }, [open]);

  async function handleSignOut() {
    setSigningOut(true);
    try {
      await signOut();
      setOpen(false);
      void navigate({ reloadDocument: true, replace: true, to: "/login" });
    } finally {
      setSigningOut(false);
    }
  }

  const menu =
    open && pos ? (
      <>
        <MobileOverlayScrim onClose={() => setOpen(false)} />
        <div
          className={cn(
            "fixed z-[100] w-64 max-w-[calc(100vw-1rem)] p-3 text-sm",
            POPOVER_SURFACE_CLASS
          )}
          ref={menuRef}
          role="menu"
          style={{ right: pos.right, top: pos.top }}
        >
          <div className="border-b border-slate-100 pb-2.5 dark:border-zinc-800">
            <p className="truncate font-semibold text-zinc-950 dark:text-zinc-50">{label}</p>
            {oidcEmail && oidcEmail !== label ? (
              <p className="mt-0.5 truncate text-xs text-slate-500 dark:text-zinc-400">
                {oidcEmail}
              </p>
            ) : null}
            {account ? (
              <p className="mt-0.5 truncate font-mono text-xs text-slate-500 dark:text-zinc-400">
                @{account}
              </p>
            ) : null}
          </div>
          <div className="mt-2 flex flex-col gap-1">
            {account ? (
              <Link
                className="rounded-md px-2.5 py-1.5 text-left text-sm font-medium text-slate-700 transition hover:bg-slate-100 dark:text-zinc-300 dark:hover:bg-zinc-800"
                onClick={() => setOpen(false)}
                params={{ account }}
                role="menuitem"
                to="/accounts/$account"
              >
                Account settings
              </Link>
            ) : null}
            <button
              className="rounded-md px-2.5 py-1.5 text-left text-sm font-medium text-rose-700 transition hover:bg-rose-50 disabled:opacity-50 dark:text-rose-300 dark:hover:bg-rose-950/40"
              disabled={signingOut}
              onClick={() => void handleSignOut()}
              role="menuitem"
              type="button"
            >
              {signingOut ? "Signing out..." : "Sign out"}
            </button>
          </div>
        </div>
      </>
    ) : null;

  return (
    <div className="relative shrink-0" ref={containerRef}>
      <button
        aria-expanded={open}
        aria-haspopup="menu"
        aria-label={`Account menu: ${label}`}
        className="inline-flex size-8 shrink-0 items-center justify-center rounded-full border border-slate-300 bg-zinc-900 text-xs font-semibold text-white transition hover:bg-zinc-800 dark:border-zinc-700 dark:bg-zinc-100 dark:text-zinc-950 dark:hover:bg-white"
        onClick={() => setOpen((current) => !current)}
        ref={triggerRef}
        title={label}
        type="button"
      >
        {initial}
      </button>
      {menu && typeof document !== "undefined" ? createPortal(menu, document.body) : null}
    </div>
  );
}
