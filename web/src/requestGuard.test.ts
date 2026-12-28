import { expect, it, vi } from "vitest";
import { settleIfCurrent } from "./requestGuard";

it("ignores a stale response after its effect has been cancelled", async () => {
  let resolve!: (value: string) => void;
  const request = new Promise<string>((done) => { resolve = done; });
  let cancelled = false;
  const apply = vi.fn();
  const fail = vi.fn();
  const pending = settleIfCurrent(request, () => !cancelled, apply, fail);
  cancelled = true;
  resolve("old host data");
  await pending;
  expect(apply).not.toHaveBeenCalled();
  expect(fail).not.toHaveBeenCalled();
});
