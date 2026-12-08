import assert from "node:assert/strict";
import { describe, it } from "node:test";

import {
  COOLDOWN_MS,
  RELEASE_NOTES_PATH,
  RELEASE_NOTES_SLICE_REF,
  buildReleaseEntry,
  findLatestReleaseTag,
  mergeReleaseNotesJson,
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
      { name: "v0.4.41", commitId: "ccc", createdAt: "2026-12-06T12:00:00Z" },
      { name: "v0.4.42-rc1", commitId: "ddd", createdAt: "2026-12-06T13:00:00Z" },
    ]);
    assert.equal(latest?.name, "v0.4.41");
    assert.equal(nextPatchTag(latest), "v0.4.42");
  });

  it("skips on push when within the 6-hour cooldown window", async () => {
    const now = Date.parse("2026-12-06T22:00:00Z");
    let calls = 0;
    const fetchMock = async (url, init) => {
      calls++;
      if (url.endsWith("/ListTags")) {
        return jsonResponse({
          tags: [{ name: "v0.4.41", commitId: "oldcommit1111", createdAt: "2026-12-06T19:00:00Z" }],
        });
      }
      if (url.endsWith("/mcp")) {
        const req = JSON.parse(String(init?.body));
        assert.equal(req.params.name, "history");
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
    assert.equal(result.latestTag, "v0.4.41");
    assert.equal(calls, 2);
  });

  it("skips when HEAD is already tagged", async () => {
    const fetchMock = async (url, init) => {
      if (url.endsWith("/ListTags")) {
        return jsonResponse({
          tags: [{ name: "v0.4.41", commitId: "samecommit123", createdAt: "2026-12-05T00:00:00Z" }],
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
      { fetch: fetchMock, now: () => Date.parse("2026-12-06T22:00:00Z") }
    );

    assert.deepEqual(result, { action: "skipped", reason: "already_tagged", tag: "v0.4.41" });
  });

  it("cuts next tag and opens release-notes changeset via MCP after cooldown expires", async () => {
    const lastTagMs = Date.parse("2026-12-06T10:00:00Z");
    const now = lastTagMs + COOLDOWN_MS + 60_000;
    const gs = fakeGs();
    let createdTagBody = null;
    let createdChangesetArgs = null;

    const fetchMock = async (url, init) => {
      assert.equal(init?.headers?.Authorization, "Bearer gs-secret:placeholder");
      if (url.endsWith("/ListTags")) {
        return jsonResponse({
          tags: [{ name: "v0.4.41", commitId: "sha256:base1111111111", createdAt: new Date(lastTagMs).toISOString() }],
        });
      }
      if (url.endsWith("/CreateTag")) {
        createdTagBody = JSON.parse(String(init?.body));
        return jsonResponse({ name: "v0.4.42", commitId: "sha256:head2222222222" });
      }
      if (url.endsWith("/mcp")) {
        const req = JSON.parse(String(init?.body));
        if (req.params.name === "history") {
          return mcpSuccess(req.id, {
            commits: [
              { commit: "sha256:head2222222222", message: "cli: add fast status\n\nDetails" },
              { commit: "sha256:mid33333333333", message: "release: publish CLI v0.4.41 notes" },
              { commit: "sha256:mid44444444444", message: "runner: polish auto-upgrade logs" },
              { commit: "sha256:base1111111111", message: "old commit" },
            ],
          });
        }
        if (req.params.name === "read_file") {
          assert.equal(req.params.arguments.slice, RELEASE_NOTES_SLICE_REF);
          assert.equal(req.params.arguments.path, RELEASE_NOTES_PATH);
          return mcpSuccess(req.id, {
            path: RELEASE_NOTES_PATH,
            content: JSON.stringify({
              releases: [{ tag: "v0.4.41", date: "2026-12-06", commit: "base11111111", summary: "Prev", items: [] }],
            }),
          });
        }
        if (req.params.name === "create_changeset") {
          createdChangesetArgs = req.params.arguments;
          return mcpSuccess(req.id, {
            changeset: "abcd123456",
            changeset_id: "cs_abcd123456",
            url: "https://gitslice.io/cs/abcd123456",
            status: "draft",
          });
        }
      }
      throw new Error(`unexpected fetch ${url}`);
    };

    const result = await runAutoRelease(
      { event: "push", commit: { id: "sha256:head2222222222" } },
      gs,
      { fetch: fetchMock, now: () => now }
    );

    assert.deepEqual(result, {
      action: "released",
      tag: "v0.4.42",
      changeset: "abcd123456",
      url: "https://gitslice.io/cs/abcd123456",
    });
    assert.deepEqual(gs.outputs, { tag: "v0.4.42", changeset: "abcd123456" });
    assert.deepEqual(createdTagBody.slice, { account: "gitslice", slice: "cli" });
    assert.equal(createdTagBody.name, "v0.4.42");
    assert.equal(createdTagBody.commitId, "sha256:head2222222222");
    assert.equal(createdChangesetArgs.slice, RELEASE_NOTES_SLICE_REF);
    assert.equal(createdChangesetArgs.slice, "gitslice/web");
    assert.equal(createdChangesetArgs.title, "release: publish CLI v0.4.42 notes");
    assert.equal(createdChangesetArgs.submit, false);
    assert.equal(createdChangesetArgs.edits.length, 1);
    assert.equal(createdChangesetArgs.edits[0].path, "/gitslice/web/src/routes/cliReleases.json");
    assert.ok(createdChangesetArgs.description.includes("https://gitslice.io/slices/gitslice/cli/releases"));

    const updatedJson = JSON.parse(createdChangesetArgs.edits[0].content);
    assert.equal(updatedJson.releases.length, 2);
    assert.deepEqual(updatedJson.releases[0], {
      tag: "v0.4.42",
      date: "2026-12-06",
      commit: "head22222222",
      summary: "Automated CLI release including 2 changes since v0.4.41.",
      items: [
        "cli: add fast status (head22222222)",
        "runner: polish auto-upgrade logs (mid444444444)",
      ],
    });
  });

  it("falls back to legacy gitslice:gitslice tags when gitslice:cli has no tags yet", async () => {
    const listedSlices = [];
    let createdTagBody = null;
    const fetchMock = async (url, init) => {
      if (url.endsWith("/ListTags")) {
        const body = JSON.parse(String(init?.body));
        listedSlices.push(body.slice.slice);
        if (body.slice.slice === "cli") {
          return jsonResponse({ tags: [] });
        }
        return jsonResponse({
          tags: [{ name: "v0.4.46", commitId: "sha256:prev46", createdAt: "2026-12-07T00:00:00Z" }],
        });
      }
      if (url.endsWith("/CreateTag")) {
        createdTagBody = JSON.parse(String(init?.body));
        return jsonResponse({ name: "v0.4.47", commitId: "sha256:head47" });
      }
      if (url.endsWith("/mcp")) {
        const req = JSON.parse(String(init?.body));
        if (req.params.name === "history") {
          assert.equal(req.params.arguments.slice, "gitslice/cli");
          return mcpSuccess(req.id, {
            commits: [
              { commit: "sha256:head47", message: "cli: migrate releases to gitslice:cli" },
              { commit: "sha256:prev46", message: "previous commit" },
            ],
          });
        }
        if (req.params.name === "read_file") {
          return mcpSuccess(req.id, {
            path: RELEASE_NOTES_PATH,
            content: JSON.stringify({ releases: [] }),
          });
        }
        if (req.params.name === "create_changeset") {
          return mcpSuccess(req.id, { changeset: "cs47", url: "https://gitslice.io/cs/cs47" });
        }
      }
      throw new Error(`unexpected fetch ${url}`);
    };

    const result = await runAutoRelease(
      { event: "manual" },
      fakeGs(),
      { fetch: fetchMock, now: () => Date.parse("2026-12-08T10:00:00Z") }
    );

    assert.deepEqual(listedSlices, ["cli", "gitslice"]);
    assert.equal(result.action, "released");
    assert.equal(result.tag, "v0.4.47");
    assert.deepEqual(createdTagBody.slice, { account: "gitslice", slice: "cli" });
    assert.equal(createdTagBody.name, "v0.4.47");
  });

  it("allows manual runs to bypass cooldown and supports dry_run", async () => {
    let calls = 0;
    const fetchMock = async (url, init) => {
      calls++;
      if (url.endsWith("/ListTags")) {
        return jsonResponse({
          tags: [{ name: "v0.4.41", commitId: "old1111", createdAt: "2026-12-06T19:00:00Z" }],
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
      { fetch: fetchMock, now: () => Date.parse("2026-12-06T19:15:00Z") }
    );

    assert.equal(result.action, "dry_run");
    assert.equal(result.tag, "v0.4.42");
    assert.equal(calls, 2);
  });

  it("dedupes mergeReleaseNotesJson when tag is already present", () => {
    const entry = buildReleaseEntry({
      tag: "v0.4.41",
      headCommit: "8be548137c8f",
      commits: [{ commit: "8be548137c8f", message: "test" }],
      previousTag: null,
      nowDate: new Date("2026-12-06T19:00:00Z"),
    });
    const existing = JSON.stringify({ releases: [entry] });
    assert.equal(mergeReleaseNotesJson(existing, entry).alreadyPresent, true);
  });
});
