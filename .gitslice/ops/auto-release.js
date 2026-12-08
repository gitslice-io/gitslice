// Cloudflare Worker automation for auto-release-cli (.gitslice/automations.yaml).
//
// On push events touching CLI code paths, enforces a 6-hour cooldown since the
// latest vX.Y.Z tag (bypassed on manual runs), cuts the next patch tag on
// gitslice:cli via SliceService/CreateTag (which triggers src/release to build
// & publish directly to gitslice:cli Releases), and opens a release-notes
// changeset for /gitslice/web/src/routes/cliReleases.json on gitslice/web via
// Gitslice's hosted Streamable HTTP MCP endpoint (/mcp).

export const API_BASE = "https://api.gitslice.io";
export const SLICE_ACCOUNT = "gitslice";
export const SLICE_NAME = "cli";
export const SLICE_REF = `${SLICE_ACCOUNT}/${SLICE_NAME}`;
export const LEGACY_SLICE_NAME = "gitslice";
export const RELEASE_NOTES_SLICE_NAME = "web";
export const RELEASE_NOTES_SLICE_REF = `${SLICE_ACCOUNT}/${RELEASE_NOTES_SLICE_NAME}`;
export const RELEASE_NOTES_PATH = "/gitslice/web/src/routes/cliReleases.json";
export const COOLDOWN_MS = 6 * 60 * 60 * 1000;
export const MAX_RELEASE_ENTRIES = 50;
export const MAX_COMMIT_ITEMS = 25;

const SEMVER_RE = /^v(\d+)\.(\d+)\.(\d+)$/;
const RELEASE_NOTES_TITLE_RE = /^release: publish CLI v\d+\.\d+\.\d+ notes/;

export function parseSemver(name) {
  if (typeof name !== "string") return null;
  const m = SEMVER_RE.exec(name.trim());
  if (!m) return null;
  return {
    name: name.trim(),
    major: Number(m[1]),
    minor: Number(m[2]),
    patch: Number(m[3]),
  };
}

export function compareSemver(a, b) {
  if (a.major !== b.major) return a.major - b.major;
  if (a.minor !== b.minor) return a.minor - b.minor;
  return a.patch - b.patch;
}

export function findLatestReleaseTag(tags) {
  let best = null;
  for (const tag of Array.isArray(tags) ? tags : []) {
    const parsed = parseSemver(tag?.name);
    if (!parsed) continue;
    if (!best || compareSemver(parsed, best.parsed) > 0) {
      best = {
        parsed,
        name: parsed.name,
        commitId: String(tag.commitId ?? tag.commit_id ?? "").trim(),
        createdAt: String(tag.createdAt ?? tag.created_at ?? "").trim(),
      };
    }
  }
  return best;
}

export function nextPatchTag(latest) {
  if (!latest?.parsed) return "v0.1.0";
  return `v${latest.parsed.major}.${latest.parsed.minor}.${latest.parsed.patch + 1}`;
}

export function firstLine(message) {
  return String(message ?? "")
    .split(/\r?\n/, 1)[0]
    .trim();
}

export function shortSha(commitId) {
  return String(commitId ?? "")
    .trim()
    .replace(/^sha256:/, "")
    .slice(0, 12);
}

export function formatDuration(ms) {
  const totalMinutes = Math.max(1, Math.round(ms / 60_000));
  const hours = Math.floor(totalMinutes / 60);
  const minutes = totalMinutes % 60;
  if (hours === 0) return `${minutes}m`;
  if (minutes === 0) return `${hours}h`;
  return `${hours}h ${minutes}m`;
}

export function buildReleaseEntry({ tag, headCommit, commits, previousTag, nowDate }) {
  const items = [];
  const prevCommit = previousTag?.commitId ?? "";
  let started = !headCommit;
  for (const c of Array.isArray(commits) ? commits : []) {
    const sha = String(c?.commit ?? c?.id ?? "").trim();
    if (!started) {
      if (sha === headCommit) {
        started = true;
      } else {
        continue;
      }
    }
    if (prevCommit && sha === prevCommit) {
      break;
    }
    const subject = firstLine(c?.message);
    if (!subject || RELEASE_NOTES_TITLE_RE.test(subject)) {
      continue;
    }
    items.push(`${subject} (${shortSha(sha)})`);
    if (items.length >= MAX_COMMIT_ITEMS) {
      break;
    }
  }
  if (items.length === 0 && Array.isArray(commits) && commits.length > 0) {
    const fallback = commits.find((c) => String(c?.commit ?? c?.id ?? "").trim() === headCommit) ?? commits[0];
    const subject = firstLine(fallback?.message) || `Release ${tag}`;
    const sha = String(fallback?.commit ?? fallback?.id ?? headCommit).trim();
    items.push(`${subject} (${shortSha(sha)})`);
  }

  let summary;
  if (items.length === 1) {
    summary = items[0].replace(/\s+\([0-9a-f]{7,12}\)$/, "");
  } else if (previousTag?.name) {
    summary = `Automated CLI release including ${items.length} changes since ${previousTag.name}.`;
  } else {
    summary = `Automated CLI release including ${items.length} changes.`;
  }

  const date = (nowDate instanceof Date ? nowDate : new Date()).toISOString().slice(0, 10);
  return {
    tag,
    date,
    commit: shortSha(headCommit),
    summary,
    items,
  };
}

export function buildTagMessage(entry) {
  const lines = [entry.summary, ""];
  for (const item of entry.items) {
    lines.push(`- ${item}`);
  }
  const text = lines.join("\n").trim();
  return text.length > 1800 ? text.slice(0, 1797) + "..." : text;
}

export function mergeReleaseNotesJson(existingText, entry) {
  let parsed = { releases: [] };
  if (typeof existingText === "string" && existingText.trim()) {
    const raw = JSON.parse(existingText);
    if (raw && typeof raw === "object" && Array.isArray(raw.releases)) {
      parsed = raw;
    }
  }
  if (parsed.releases.some((r) => r && r.tag === entry.tag)) {
    return { alreadyPresent: true, content: existingText };
  }
  const next = {
    ...parsed,
    releases: [entry, ...parsed.releases].slice(0, MAX_RELEASE_ENTRIES),
  };
  return {
    alreadyPresent: false,
    content: JSON.stringify(next, null, 2) + "\n",
  };
}

async function connectPost(fetchFn, token, path, body) {
  const res = await fetchFn(`${API_BASE}${path}`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${token}`,
    },
    body: JSON.stringify(body),
  });
  const text = await res.text();
  if (!res.ok) {
    throw new Error(`${path} answered ${res.status}: ${text.slice(0, 300)}`);
  }
  return text ? JSON.parse(text) : {};
}

async function mcpCall(fetchFn, token, id, name, args) {
  const res = await fetchFn(`${API_BASE}/mcp`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Accept: "application/json",
      Authorization: `Bearer ${token}`,
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id,
      method: "tools/call",
      params: {
        name,
        arguments: args,
      },
    }),
  });
  const text = await res.text();
  if (!res.ok) {
    throw new Error(`MCP ${name} answered ${res.status}: ${text.slice(0, 300)}`);
  }
  const rpc = JSON.parse(text);
  if (rpc.error) {
    throw new Error(`MCP ${name} RPC error ${rpc.error.code}: ${rpc.error.message}`);
  }
  const result = rpc.result ?? {};
  let payload = result.structuredContent;
  if (payload === undefined) {
    const firstText = result.content?.find((c) => c?.type === "text")?.text;
    payload = firstText ? JSON.parse(firstText) : {};
  }
  if (result.isError) {
    const msg = payload?.error?.message ?? JSON.stringify(payload).slice(0, 300);
    throw new Error(`MCP ${name} failed: ${msg}`);
  }
  return payload;
}

export async function runAutoRelease(event, gs, deps = {}) {
  const fetchFn = deps.fetch ?? globalThis.fetch;
  const nowMs = typeof deps.now === "function" ? deps.now() : Date.now();
  const token = gs.secret("GS_RELEASE_BOT_TOKEN");
  const isManual = event?.event === "manual";
  const dryRun = event?.inputs?.dry_run === true || event?.inputs?.dry_run === "true";

  const tagsResp = await connectPost(fetchFn, token, "/gitslice.core.v1.SliceService/ListTags", {
    slice: { account: SLICE_ACCOUNT, slice: SLICE_NAME },
  });
  let latest = findLatestReleaseTag(tagsResp.tags);
  if (!latest && LEGACY_SLICE_NAME && LEGACY_SLICE_NAME !== SLICE_NAME) {
    const legacyTagsResp = await connectPost(fetchFn, token, "/gitslice.core.v1.SliceService/ListTags", {
      slice: { account: SLICE_ACCOUNT, slice: LEGACY_SLICE_NAME },
    });
    latest = findLatestReleaseTag(legacyTagsResp.tags);
  }

  const history = await mcpCall(fetchFn, token, 1, "history", {
    slice: SLICE_REF,
    limit: 50,
  });
  const commits = Array.isArray(history.commits) ? history.commits : [];
  const headCommit = String(event?.commit?.id ?? commits[0]?.commit ?? "").trim();
  if (!headCommit) {
    throw new Error(`could not determine HEAD commit for ${SLICE_REF}`);
  }

  if (latest && latest.commitId === headCommit) {
    console.log(`HEAD ${shortSha(headCommit)} is already tagged as ${latest.name}; skipping`);
    return { action: "skipped", reason: "already_tagged", tag: latest.name };
  }

  if (!isManual && latest?.createdAt) {
    const lastMs = Date.parse(latest.createdAt);
    if (Number.isFinite(lastMs)) {
      const elapsed = nowMs - lastMs;
      if (elapsed >= 0 && elapsed < COOLDOWN_MS) {
        const remaining = COOLDOWN_MS - elapsed;
        console.log(
          `cooldown active: latest tag ${latest.name} was created ${formatDuration(elapsed)} ago (${formatDuration(remaining)} remaining in 6h cooldown); skipping`
        );
        return { action: "skipped", reason: "cooldown", latestTag: latest.name, remainingMs: remaining };
      }
    }
  }

  const tag = nextPatchTag(latest);
  const entry = buildReleaseEntry({
    tag,
    headCommit,
    commits,
    previousTag: latest,
    nowDate: new Date(nowMs),
  });

  if (dryRun) {
    console.log(`[dry-run] would create tag ${tag} on ${SLICE_REF} at ${shortSha(headCommit)} with ${entry.items.length} release note item(s)`);
    return { action: "dry_run", tag, entry };
  }

  await connectPost(fetchFn, token, "/gitslice.core.v1.SliceService/CreateTag", {
    slice: { account: SLICE_ACCOUNT, slice: SLICE_NAME },
    name: tag,
    commitId: headCommit,
    message: buildTagMessage(entry),
  });
  console.log(`created tag ${tag} on ${SLICE_REF} at ${shortSha(headCommit)} (triggers src/release)`);
  if (typeof gs.setOutput === "function") {
    await gs.setOutput("tag", tag);
  }

  const currentFile = await mcpCall(fetchFn, token, 2, "read_file", {
    slice: RELEASE_NOTES_SLICE_REF,
    path: RELEASE_NOTES_PATH,
  });
  const merged = mergeReleaseNotesJson(currentFile.content ?? "", entry);
  if (merged.alreadyPresent) {
    console.log(`${RELEASE_NOTES_PATH} already contains ${tag}; skipping release-notes changeset`);
    return { action: "tagged", tag, changeset: null };
  }

  const description = [
    `Automated CLI release notes update for \`gs ${tag}\`.`,
    "",
    `- Slice releases: https://gitslice.io/slices/${SLICE_ACCOUNT}/${SLICE_NAME}/releases`,
    `- Release page: https://gitslice.io/releases/tag/${tag}`,
    `- Commit: \`${shortSha(headCommit)}\``,
    "",
    entry.summary,
    "",
    ...entry.items.map((item) => `- ${item}`),
    "",
    "Auto-submitted by `web/auto-submit-release-notes` once required CI checks pass.",
  ].join("\n");

  const cs = await mcpCall(fetchFn, token, 3, "create_changeset", {
    slice: RELEASE_NOTES_SLICE_REF,
    title: `release: publish CLI ${tag} notes`,
    description,
    submit: false,
    edits: [
      {
        op: "write",
        path: RELEASE_NOTES_PATH,
        content: merged.content,
      },
    ],
  });

  const handle = String(cs.changeset ?? cs.changeset_id ?? "");
  console.log(`opened release-notes changeset ${handle}${cs.url ? ` (${cs.url})` : ""}`);
  if (typeof gs.setOutput === "function" && handle) {
    await gs.setOutput("changeset", handle);
  }
  return { action: "released", tag, changeset: handle, url: cs.url ?? null };
}

export default {
  async onEvent(event, gs) {
    await runAutoRelease(event, gs);
  },
};
