// Pure URL search state helpers for the /search route, shared by both
// TopBarSearch (in components/) and the router schema validator (in routes/).

function text(value: unknown): string | undefined {
  if (typeof value === "string") {
    const trimmed = value.trim();
    return trimmed === "" ? undefined : trimmed;
  }
  return undefined;
}

function typedText(value: unknown): string | undefined {
  if (typeof value === "number" && Number.isFinite(value)) {
    return String(value);
  }
  return typeof value === "string" && value.trim() !== "" ? value : undefined;
}

function flag(value: unknown): true | undefined {
  if (value === true || value === 1) {
    return true;
  }
  if (typeof value === "string") {
    const normalized = value.trim().toLowerCase();
    return normalized !== "" && normalized !== "0" && normalized !== "false" ? true : undefined;
  }
  return undefined;
}

export interface SearchPageSearch {
  // Code search query text (literal or RE2 regex).
  q?: string;
  // Optional slice scope, as account:slice (account/slice also opens).
  slice?: string;
  // Optional account slug scope when slice is unset.
  account?: string;
  // Optional path prefix filter.
  path?: string;
  // Optional file glob filter (e.g. *.go or **/*.tsx).
  glob?: string;
  // Interpret q as a Go RE2 regular expression.
  regex?: true;
  // Match letter case strictly.
  case?: true;
  // Include normally ignored directories (node_modules, vendor, etc.).
  ignored?: true;
}

export function validateSearchPageSearch(search: Record<string, unknown>): SearchPageSearch {
  const q = typedText(search.q);
  const slice = text(search.slice);
  const account = text(search.account);
  const path = text(search.path);
  const glob = text(search.glob);
  return {
    ...(q ? { q } : {}),
    ...(slice ? { slice } : {}),
    ...(account ? { account } : {}),
    ...(path ? { path } : {}),
    ...(glob ? { glob } : {}),
    ...(flag(search.regex) ? { regex: true as const } : {}),
    ...(flag(search.case) ? { case: true as const } : {}),
    ...(flag(search.ignored) ? { ignored: true as const } : {})
  };
}
