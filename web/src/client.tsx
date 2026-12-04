import { StartClient } from "@tanstack/react-start/client";
import { StrictMode, startTransition } from "react";
import { hydrateRoot } from "react-dom/client";

import { tryReloadStaleChunk } from "./lib/chunkRecovery";

// After a deploy, Vite's content-hashed chunk names change, so a tab that
// loaded the old index can 404 when it lazily imports a chunk ("Failed to fetch
// dynamically imported module"). Reload once per cooldown window to pick up
// the new build, preventing the error from flashing an error boundary.
window.addEventListener("vite:preloadError", (event) => {
  if (tryReloadStaleChunk()) {
    event.preventDefault();
  }
});

startTransition(() => {
  hydrateRoot(
    document,
    <StrictMode>
      <StartClient />
    </StrictMode>
  );
});
