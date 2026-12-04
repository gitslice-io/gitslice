const CHUNK_RELOAD_STORAGE_KEY = "gitslice-chunk-reload-at";
export const CHUNK_RELOAD_COOLDOWN_MS = 15_000;

const CHUNK_ERROR_PATTERNS = [
  "failed to fetch dynamically imported module",
  "importing a module script failed",
  "error loading dynamically imported module",
  "unable to preload css",
  "loading chunk"
];

/**
 * Reports whether an error looks like a stale/missing lazy JS or CSS chunk
 * after a fresh web deploy replaced content-hashed asset filenames.
 */
export function isChunkLoadError(error: unknown): boolean {
  if (!error) return false;
  const name =
    typeof error === "object" && "name" in error && typeof error.name === "string"
      ? error.name
      : "";
  if (name === "ChunkLoadError") return true;

  const message =
    typeof error === "string"
      ? error
      : typeof error === "object" && "message" in error && typeof error.message === "string"
        ? error.message
        : "";
  const lower = message.toLowerCase();
  return CHUNK_ERROR_PATTERNS.some((pattern) => lower.includes(pattern));
}

export interface StaleChunkReloadOptions {
  now?: () => number;
  reload?: () => void;
  storage?: Pick<Storage, "getItem" | "setItem"> | null;
}

/**
 * Triggers a hard page reload to fetch the latest deployment manifest, guarded
 * by a short time-windowed sessionStorage timestamp so open tabs recover across
 * multiple deploys over hours/days without ever entering a reload loop.
 */
export function tryReloadStaleChunk(options: StaleChunkReloadOptions = {}): boolean {
  if (typeof window === "undefined" && !options.reload) {
    return false;
  }
  const now = (options.now ?? Date.now)();
  let storage: Pick<Storage, "getItem" | "setItem"> | null = null;
  if (options.storage !== undefined) {
    storage = options.storage;
  } else {
    try {
      storage = window.sessionStorage;
    } catch {
      storage = null;
    }
  }

  try {
    const raw = storage?.getItem(CHUNK_RELOAD_STORAGE_KEY);
    if (raw) {
      const lastReloadAt = Number(raw);
      if (Number.isFinite(lastReloadAt) && now - lastReloadAt < CHUNK_RELOAD_COOLDOWN_MS) {
        return false;
      }
    }
    storage?.setItem(CHUNK_RELOAD_STORAGE_KEY, String(now));
  } catch {
    // Ignore storage errors (e.g. private browsing restrictions) and still reload once.
  }

  (options.reload ?? (() => window.location.reload()))();
  return true;
}
