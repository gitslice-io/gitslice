import { describe, expect, it } from "vitest";

import { daemonName, runnerSpecChips } from "./daemons";

describe("daemonName", () => {
  it("prefers displayName, then name, then id, then fallback", () => {
    expect(daemonName({ id: "d1", name: "runner-1", displayName: "Prod Runner" })).toBe("Prod Runner");
    expect(daemonName({ id: "d1", name: "runner-1" })).toBe("runner-1");
    expect(daemonName({ id: "d1" })).toBe("d1");
    expect(daemonName(undefined, "unknown")).toBe("unknown");
  });
});

describe("runnerSpecChips", () => {
  it("shows concurrency chip even when checkConcurrency is 1", () => {
    const chips = runnerSpecChips({
      os: "linux",
      arch: "amd64",
      checkConcurrency: 1
    });
    expect(chips).toContainEqual({ key: "concurrency", label: "1 parallel" });
  });

  it("shows concurrency chip for >1 and omits when 0, unset, or compact", () => {
    expect(runnerSpecChips({ checkConcurrency: 4 })).toContainEqual({
      key: "concurrency",
      label: "4 parallel"
    });
    expect(runnerSpecChips({ checkConcurrency: 0 })).not.toContainEqual(
      expect.objectContaining({ key: "concurrency" })
    );
    expect(runnerSpecChips({})).not.toContainEqual(
      expect.objectContaining({ key: "concurrency" })
    );
    expect(runnerSpecChips({ checkConcurrency: 1 }, { compact: true })).not.toContainEqual(
      expect.objectContaining({ key: "concurrency" })
    );
  });
});
