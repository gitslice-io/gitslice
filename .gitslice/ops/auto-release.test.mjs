import assert from "node:assert/strict";
import { describe, it } from "node:test";

import {
  COOLDOWN_MS,
  buildReleaseEntry,
  buildTagMessage,
  findLatestReleaseTag,
  nextPatchTag,
  runAutoRelease,
} from "./auto-release.js";

function jsonResponse(body, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

function mcpSuccess(id, structuredContent) {
  return jsonResponse({
    jsonrpc: "2.0",
    id,
    result: {
      isError: false,
      structuredContent,
      content: [{ type: "text", text: JSON.stringify(structuredContent) }],
    },
  });
}

function fakeGs() {
  const outputs = {};
  return {
    outputs,
    secret(name) {
      if (name !== "GS_RELEASE_BOT_TOKEN") {
        throw new Error(`unexpected secret ${name}`);
      }
      return "gs-secret:placeholder";
    },
    async setOutput(key, value) {
      outputs[key] = value;
    },
  };
}

describe("auto-release-cli worker", () => {
  it("picks highest plain semver tag and bumps patch version", () => {
    const latest = findLatestReleaseTag([
      { name: "core/v0.1.0", commitId: "aaa", createdAt: "2026-12-04T00:00:00Z" },
      { name: "v0.4.9", commitId: "bbb", createdAt: "2026-12-05T00:00:00Z" },
      { name: "v0.4.47", commitId: "ccc", createdAt: "2026-12-08T06:48:46Z" },
      { name: "v0.4.48-rc1", commitId: "ddd", createdAt: "2026-12-08T07:00:00Z" },
    ]);
    assert.equal(latest?.name, "v0.4.47");
    assert.equal(nextPatchTag(latest), "v0.4.48");
  });

  it("skips on push when within the 6-hour cooldown window", async () => {
    const now = Date.parse("2026-12-08T10:00:00Z");
    let calls = 0;
    const fetchMock = async (url, init) => {
      calls++;
      if (url.endsWith("/ListTags")) {
        return jsonResponse({
          tags: [{ name: "v0.4.47", commitId: "oldcommit1111", createdAt: "2026-12-08T07:00:00Z" }],
        });
      }
      if (url.endsWith("/mcp")) {
        const req = JSON.parse(String(init?.body));
        assert.equal(req.params.name, "history");
        assert.equal(req.params.arguments.slice, "gitslice/cli");
        return mcpSuccess(req.id, {
          commits: [
            { commit: "newcommit2222", message: "cli: add cool feature" },
            { commit: "oldcommit1111", message: "previous commit" },
          ],
        });
      }
      throw new Error(`unexpected fetch ${url}`);
    };

    const result = await runAutoRelease(
      { event: "push", commit: { id: "newcommit2222" } },
      fakeGs(),
      { fetch: fetchMock, now: () => now }
    );

    assert.equal(result.action, "skipped");
    assert.equal(result.reason, "cooldown");
    assert.equal(result.latestTag, "v0.4.47");
    assert.equal(calls, 2);
  });

  it("skips when HEAD is already tagged", async () => {
    const fetchMock = async (url, init) => {
      if (url.endsWith("/ListTags")) {
        return jsonResponse({
          tags: [{ name: "v0.4.47", commitId: "samecommit123", createdAt: "2026-12-07T00:00:00Z" }],
        });
      }
      if (url.endsWith("/mcp")) {
        const req = JSON.parse(String(init?.body));
        return mcpSuccess(req.id, { commits: [{ commit: "samecommit123", message: "tagged" }] });
      }
      throw new Error(`unexpected fetch ${url}`);
    };

    const result = await runAutoRelease(
      { event: "push", commit: { id: "samecommit123" } },
      fakeGs(),
      { fetch: fetchMock, now: () => Date.parse("2026-12-08T10:00:00Z") }
    );

    assert.deepEqual(result, { action: "skipped", reason: "already_tagged", tag: "v0.4.47" });
  });

  it("cuts next tag on gitslice:cli after cooldown expires without opening web changesets", async () => {
    const lastTagMs = Date.parse("2026-12-08T06:00:00Z");
    const now = lastTagMs + COOLDOWN_MS + 60_000;
    const gs = fakeGs();
    let createdTagBody = null;

    const fetchMock = async (url, init) => {
      assert.equal(init?.headers?.Authorization, "Bearer gs-secret:placeholder");
      if (url.endsWith("/ListTags")) {
        const body = JSON.parse(String(init?.body));
        assert.deepEqual(body.slice, { account: "gitslice", slice: "cli" });
        return jsonResponse({
          tags: [{ name: "v0.4.47", commitId: "sha256:base1111111111", createdAt: new Date(lastTagMs).toISOString() }],
        });
      }
      if (url.endsWith("/CreateTag")) {
        createdTagBody = JSON.parse(String(init?.body));
        return jsonResponse({ name: "v0.4.48", commitId: "sha256:head2222222222" });
      }
      if (url.endsWith("/mcp")) {
        const req = JSON.parse(String(init?.body));
        assert.equal(req.params.name, "history");
        assert.equal(req.params.arguments.slice, "gitslice/cli");
        return mcpSuccess(req.id, {
          commits: [
            { commit: "sha256:head2222222222", message: "cli: add fast status\n\nDetails" },
            { commit: "sha256:mid44444444444", message: "runner: polish auto-upgrade logs" },
            { commit: "sha256:base1111111111", message: "old commit" },
          ],
        });
      }
      throw new Error(`unexpected fetch ${url}`);
    };

    const result = await runAutoRelease(
      { event: "push", commit: { id: "sha256:head2222222222" } },
      gs,
      { fetch: fetchMock, now: () => now }
    );

    assert.deepEqual(result, { action: "released", tag: "v0.4.48" });
    assert.deepEqual(gs.outputs, { tag: "v0.4.48" });
    assert.deepEqual(createdTagBody.slice, { account: "gitslice", slice: "cli" });
    assert.equal(createdTagBody.name, "v0.4.48");
    assert.equal(createdTagBody.commitId, "sha256:head2222222222");
    assert.ok(createdTagBody.message.includes("Automated CLI release including 2 changes since v0.4.47."));
    assert.ok(createdTagBody.message.includes("- cli: add fast status (head22222222)"));
    assert.ok(createdTagBody.message.includes("- runner: polish auto-upgrade logs (mid444444444)"));
  });

  it("allows manual runs to bypass cooldown and supports dry_run", async () => {
    let calls = 0;
    const fetchMock = async (url, init) => {
      calls++;
      if (url.endsWith("/ListTags")) {
        return jsonResponse({
          tags: [{ name: "v0.4.47", commitId: "old1111", createdAt: "2026-12-08T09:00:00Z" }],
        });
      }
      if (url.endsWith("/mcp")) {
        const req = JSON.parse(String(init?.body));
        return mcpSuccess(req.id, {
          commits: [{ commit: "new2222", message: "cli: hotfix" }],
        });
      }
      throw new Error(`unexpected fetch ${url}`);
    };

    const result = await runAutoRelease(
      { event: "manual", inputs: { dry_run: true } },
      fakeGs(),
      { fetch: fetchMock, now: () => Date.parse("2026-12-08T09:15:00Z") }
    );

    assert.equal(result.action, "dry_run");
    assert.equal(result.tag, "v0.4.48");
    assert.equal(calls, 2);
  });

  it("formats buildTagMessage cleanly", () => {
    const entry = buildReleaseEntry({
      tag: "v0.4.48",
      headCommit: "8be548137c8f",
      commits: [{ commit: "8be548137c8f", message: "cli: fix bug" }],
      previousTag: { name: "v0.4.47", commitId: "prev" },
      nowDate: new Date("2026-12-08T10:00:00Z"),
    });
    assert.equal(buildTagMessage(entry), "cli: fix bug\n\n- cli: fix bug (8be548137c8f)");
  });
});
