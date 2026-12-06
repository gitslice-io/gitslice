// Cloudflare Worker automation for auto-submit-release-notes (.gitslice/automations.yaml).
//
// Listens to check_run.completed events on changesets touching
// web/src/routes/cliReleases.json. When a check passes, inspects the changeset
// via Gitslice's hosted MCP endpoint (/mcp), verifies strict safety invariants
// (draft status, exact release-notes title format, exclusively modifying
// /gitslice/src/web/src/routes/cliReleases.json, zero conflicts), and calls
// MCP submit_changeset. If other required checks are still running, treats the
// blocked response as a clean no-op until the final check completes.

export const API_BASE = "https://api.gitslice.io";
export const RELEASE_NOTES_PATH = "/gitslice/src/web/src/routes/cliReleases.json";
export const RELEASE_NOTES_TITLE_RE = /^release: publish CLI v\d+\.\d+\.\d+ notes$/;

const PASSING_STATUSES = new Set(["pass", "passed", "success"]);

export function isEligibleReleaseNotesChangeset(cs) {
  if (!cs || typeof cs !== "object") {
    return { ok: false, reason: "missing_changeset" };
  }
  if (cs.status !== "draft") {
    return { ok: false, reason: `status_${cs.status || "unknown"}` };
  }
  if (!RELEASE_NOTES_TITLE_RE.test(String(cs.title ?? "").trim())) {
    return { ok: false, reason: "title_mismatch" };
  }
  const paths = Array.isArray(cs.changed_paths) ? cs.changed_paths : [];
  if (paths.length !== 1 || paths[0] !== RELEASE_NOTES_PATH) {
    return { ok: false, reason: "unexpected_changed_paths" };
  }
  if (Array.isArray(cs.conflicts) && cs.conflicts.length > 0) {
    return { ok: false, reason: "has_conflicts" };
  }
  return { ok: true, reason: "eligible" };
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

export async function runAutoSubmitReleaseNotes(event, gs, deps = {}) {
  const fetchFn = deps.fetch ?? globalThis.fetch;
  const checkStatus = String(event?.check_run?.status ?? "").trim().toLowerCase();
  if (!PASSING_STATUSES.has(checkStatus)) {
    console.log(`check ${event?.check_run?.name ?? "unknown"} finished with status ${checkStatus || "unknown"}; skipping auto-submit`);
    return { action: "skipped", reason: "check_not_passing" };
  }

  const csRef = String(event?.changeset?.id ?? event?.changeset?.handle ?? "").trim();
  if (!csRef) {
    console.log("event has no changeset reference; skipping");
    return { action: "skipped", reason: "no_changeset" };
  }

  const eventTitle = String(event?.changeset?.title ?? "").trim();
  if (eventTitle && !RELEASE_NOTES_TITLE_RE.test(eventTitle)) {
    console.log(`changeset ${csRef} title "${eventTitle}" is not an automated CLI release-notes changeset; skipping`);
    return { action: "skipped", reason: "title_mismatch" };
  }

  const token = gs.secret("GS_RELEASE_BOT_TOKEN");
  const cs = await mcpCall(fetchFn, token, 1, "get_changeset", { changeset: csRef });
  const check = isEligibleReleaseNotesChangeset(cs);
  if (!check.ok) {
    console.log(`changeset ${cs.changeset ?? csRef} not eligible for auto-submit (${check.reason}); skipping`);
    return { action: "skipped", reason: check.reason };
  }

  const submitRes = await mcpCall(fetchFn, token, 2, "submit_changeset", {
    changeset: cs.changeset_id ?? csRef,
  });

  if (submitRes.status === "blocked") {
    const waiting = submitRes.waiting_for_check ? ` (waiting for ${submitRes.waiting_for_check})` : "";
    console.log(
      `changeset ${cs.changeset ?? csRef} not ready yet: ${submitRes.blocked_reason ?? "blocked"}${waiting}`
    );
    return {
      action: "waiting",
      reason: submitRes.blocked_reason ?? "blocked",
      waitingForCheck: submitRes.waiting_for_check ?? null,
    };
  }

  console.log(
    `auto-submitted release-notes changeset ${cs.changeset ?? csRef} (status=${submitRes.status}${submitRes.commit_id ? `, commit=${String(submitRes.commit_id).replace(/^sha256:/, "").slice(0, 12)}` : ""})`
  );
  if (typeof gs.setOutput === "function") {
    await gs.setOutput("submitted", "true");
    if (submitRes.commit_id) {
      await gs.setOutput("commit", String(submitRes.commit_id));
    }
  }
  return {
    action: "submitted",
    status: submitRes.status,
    commitId: submitRes.commit_id ?? null,
  };
}

export default {
  async onEvent(event, gs) {
    await runAutoSubmitReleaseNotes(event, gs);
  },
};
