import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { pollInto, startPolling } from "./polling";

// The regression these guard is subtle on screen and obvious here: a value
// fetched once and then aged against the wall clock turns into a false
// statement the longer the page stays open. The host list is that value —
// `last_seen_at` feeds the "agent last seen N min ago" warning — so "does
// this run again on the next cycle" has to be a test, not a reading of the
// effect body.
describe("startPolling", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it("runs immediately and then once per cycle", () => {
    const run = vi.fn();

    startPolling(run, 10_000);
    expect(run).toHaveBeenCalledTimes(1);

    vi.advanceTimersByTime(10_000);
    expect(run).toHaveBeenCalledTimes(2);

    vi.advanceTimersByTime(20_000);
    expect(run).toHaveBeenCalledTimes(4);
  });

  it("adds no cadence of its own between cycles", () => {
    const run = vi.fn();

    startPolling(run, 10_000);
    vi.advanceTimersByTime(9_999);

    // ADR-0024 fixes the polling cadence. Nothing may fire early: the
    // interval the caller passed is the only schedule.
    expect(run).toHaveBeenCalledTimes(1);
  });

  it("stops on teardown", () => {
    const run = vi.fn();

    const stop = startPolling(run, 10_000);
    stop();
    vi.advanceTimersByTime(60_000);

    expect(run).toHaveBeenCalledTimes(1);
  });

  it("tells a task already in flight that its result is no longer wanted", async () => {
    let alive: (() => boolean) | null = null;
    const stop = startPolling((isAlive) => { alive = isAlive; }, 10_000);

    expect(alive).not.toBeNull();
    expect(alive!()).toBe(true);

    // A request that resolves after the host or the token changed must not
    // write the previous host's answer into the new host's state.
    stop();
    expect(alive!()).toBe(false);
  });
});

describe("pollInto", () => {
  it("applies a successful fetch while alive", async () => {
    const apply = vi.fn();
    await pollInto(() => Promise.resolve(["a"]), apply, () => true);
    expect(apply).toHaveBeenCalledWith(["a"]);
  });

  it("keeps the previous value when the fetch is rejected", async () => {
    let hosts = ["previous"];
    const apply = (next: string[]) => { hosts = next; };
    await pollInto(() => Promise.resolve(["fresh"]), apply, () => true);
    await pollInto(() => Promise.reject(new Error("boom")), apply, () => true);
    expect(hosts).toEqual(["fresh"]);
  });

  it("leaves the initial empty state alone when the first fetch fails", async () => {
    const apply = vi.fn();
    await expect(pollInto(() => Promise.reject(new Error("boom")), apply, () => true)).resolves.toBeUndefined();
    expect(apply).not.toHaveBeenCalled();
  });

  it("drops a result that arrives after teardown", async () => {
    const apply = vi.fn();
    await pollInto(() => Promise.resolve(["late"]), apply, () => false);
    expect(apply).not.toHaveBeenCalled();
  });
});
