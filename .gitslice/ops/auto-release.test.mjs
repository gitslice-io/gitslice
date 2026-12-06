import assert from "node:assert/strict";
import { describe, it } from "node:test";

import {
  COOLDOWN_MS,
  RELEASE_NOTES_PATH,
  buildReleaseEntry,
  findLatestReleaseTag,
  mergeReleaseNotesJson,
  nextPatchTag,
  runAutoRelease,
} from "./auto-release.js";
import {
  isEligibleReleaseNotesChangeset,
  runAutoSubmitReleaseNotes,
} from "./auto-submit-release-notes.js";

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
    assert.deepEqual(createdTagBody.slice, { account: "gitslice", slice: "gitslice" });
    assert.equal(createdTagBody.name, "v0.4.42");
    assert.equal(createdTagBody.commitId, "sha256:head2222222222");
    assert.equal(createdChangesetArgs.slice, "gitslice/gitslice");
    assert.equal(createdChangesetArgs.title, "release: publish CLI v0.4.42 notes");
    assert.equal(createdChangesetArgs.submit, false);
    assert.equal(createdChangesetArgs.edits.length, 1);
    assert.equal(createdChangesetArgs.edits[0].path, RELEASE_NOTES_PATH);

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

describe("auto-submit-release-notes worker", () => {
  it("enforces strict single-file, title, draft, and conflict-free invariants", () => {
    assert.deepEqual(
      isEligibleReleaseNotesChangeset({
        status: "draft",
        title: "release: publish CLI v0.4.42 notes",
        changed_paths: [RELEASE_NOTES_PATH],
      }),
      { ok: true, reason: "eligible" }
    );

    assert.deepEqual(
      isEligibleReleaseNotesChangeset({
        status: "submitted",
        title: "release: publish CLI v0.4.42 notes",
        changed_paths: [RELEASE_NOTES_PATH],
      }),
      { ok: false, reason: "status_submitted" }
    );

    assert.deepEqual(
      isEligibleReleaseNotesChangeset({
        status: "draft",
        title: "feat: edit changelog manually",
        changed_paths: [RELEASE_NOTES_PATH],
      }),
      { ok: false, reason: "title_mismatch" }
    );

    assert.deepEqual(
      isEligibleReleaseNotesChangeset({
        status: "draft",
        title: "release: publish CLI v0.4.42 notes",
        changed_paths: [RELEASE_NOTES_PATH, "/gitslice/src/cmd/gs/main.go"],
      }),
      { ok: false, reason: "unexpected_changed_paths" }
    );

    assert.deepEqual(
      isEligibleReleaseNotesChangeset({
        status: "draft",
        title: "release: publish CLI v0.4.42 notes",
        changed_paths: [RELEASE_NOTES_PATH],
        conflicts: [RELEASE_NOTES_PATH],
      }),
      { ok: false, reason: "has_conflicts" }
    );
  });

  it("skips non-passing check runs without calling MCP", async () => {
    let called = false;
    const res = await runAutoSubmitReleaseNotes(
      {
        event: "check_run.completed",
        check_run: { name: "web/build", status: "failed" },
        changeset: { id: "cs_1", title: "release: publish CLI v0.4.42 notes" },
      },
      fakeGs(),
      {
        fetch: async () => {
          called = true;
          throw new Error("should not call fetch");
        },
      }
    );
    assert.deepEqual(res, { action: "skipped", reason: "check_not_passing" });
    assert.equal(called, false);
  });

  it("treats blocked submit_changeset as clean waiting state when another required check is still running", async () => {
    const fetchMock = async (_url, init) => {
      const req = JSON.parse(String(init?.body));
      if (req.params.name === "get_changeset") {
        return mcpSuccess(req.id, {
          changeset: "abcd123456",
          changeset_id: "cs_abcd123456",
          status: "draft",
          title: "release: publish CLI v0.4.42 notes",
          changed_paths: [RELEASE_NOTES_PATH],
        });
      }
      if (req.params.name === "submit_changeset") {
        return mcpSuccess(req.id, {
          status: "blocked",
          blocked_reason: 'required check "github-ci" has no result',
          waiting_for_check: "github-ci",
        });
      }
      throw new Error(`unexpected tool ${req.params.name}`);
    };

    const res = await runAutoSubmitReleaseNotes(
      {
        event: "check_run.completed",
        check_run: { name: "web/build", status: "passed" },
        changeset: { id: "cs_abcd123456", title: "release: publish CLI v0.4.42 notes" },
      },
      fakeGs(),
      { fetch: fetchMock }
    );
    assert.deepEqual(res, {
      action: "waiting",
      reason: 'required check "github-ci" has no result',
      waitingForCheck: "github-ci",
    });
  });

  it("submits eligible release-notes changeset once all checks pass", async () => {
    const gs = fakeGs();
    const fetchMock = async (_url, init) => {
      const req = JSON.parse(String(init?.body));
      if (req.params.name === "get_changeset") {
        return mcpSuccess(req.id, {
          changeset: "abcd123456",
          changeset_id: "cs_abcd123456",
          status: "draft",
          title: "release: publish CLI v0.4.42 notes",
          changed_paths: [RELEASE_NOTES_PATH],
        });
      }
      if (req.params.name === "submit_changeset") {
        assert.deepEqual(req.params.arguments, { changeset: "cs_abcd123456" });
        return mcpSuccess(req.id, {
          status: "submitted",
          commit_id: "deadbeef123456",
        });
      }
      throw new Error(`unexpected tool ${req.params.name}`);
    };

    const res = await runAutoSubmitReleaseNotes(
      {
        event: "check_run.completed",
        check_run: { name: "github-ci", status: "pass" },
        changeset: { id: "cs_abcd123456", title: "release: publish CLI v0.4.42 notes" },
      },
      gs,
      { fetch: fetchMock }
    );
    assert.deepEqual(res, {
      action: "submitted",
      status: "submitted",
      commitId: "deadbeef123456",
    });
    assert.deepEqual(gs.outputs, { submitted: "true", commit: "deadbeef123456" });
  });
});
