import { describe, expect, it } from "vitest";
import { saveVisibilityOptimistically } from "./systemdVisibility";

describe("visibility changes", () => {
  it("updates immediately and restores the previous value on failure", async () => {
    const changes: Record<string, boolean>[] = [];
    await expect(saveVisibilityOptimistically({"a.timer": false}, "a.timer", true, next => changes.push(next), async () => { throw new Error("offline"); })).rejects.toThrow("offline");
    expect(changes).toEqual([{ "a.timer": true }, { "a.timer": false }]);
  });
  it("removes an override when reset succeeds", async () => {
    const changes: Record<string, boolean>[] = [];
    await saveVisibilityOptimistically({"a.timer": false}, "a.timer", null, next => changes.push(next), async () => {});
    expect(changes).toEqual([{}]);
  });
});
