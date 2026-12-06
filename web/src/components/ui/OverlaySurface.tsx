// Shared elevation surface classes and mobile scrim for floating popovers and
// dropdown menus so overlays feel consistently layered across every page.

export const POPOVER_SURFACE_CLASS =
  "surface-popover surface-popover-enter rounded-xl bg-white dark:bg-zinc-900";

export function MobileOverlayScrim({ onClose }: { onClose: () => void }) {
  return (
    <div
      aria-hidden="true"
      className="surface-scrim-enter fixed inset-0 z-[95] bg-slate-950/25 backdrop-blur-[2px] dark:bg-black/55 sm:hidden"
      data-testid="mobile-overlay-scrim"
      onClick={onClose}
    />
  );
}
