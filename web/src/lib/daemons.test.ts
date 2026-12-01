import { describe, expect, it } from "vitest";

import { daemonName } from "./daemons";

describe("daemonName", () => {
  it("prefers displayName, then name, then id, then fallback", () => {
    expect(daemonName({ id: "d1", name: "runner-1", displayName: "Prod Runner" })).toBe("Prod Runner");
    expect(daemonName({ id: "d1", name: "runner-1" })).toBe("runner-1");
    expect(daemonName({ id: "d1" })).toBe("d1");
    expect(daemonName(undefined, "unknown")).toBe("unknown");
  });
});
