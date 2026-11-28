// startPolling runs a task immediately and then on a fixed cadence, and hands
// back the teardown an effect needs.
//
// It exists because "refresh this on the existing poll" and "fetch this once
// on mount" look almost identical at the call site and are completely
// different facts on screen: a value read once at page load and then aged
// against the clock drifts into a lie the longer the tab stays open. That is
// exactly how the host bar grew a false "agent last seen 5 min ago" on a
// healthy host. Having one place that means "every cycle" makes the cadence
// visible and testable instead of implied by a `setInterval` buried in an
// effect.
//
// `alive()` is passed to the task rather than checked here: the request that
// is already in flight when the effect tears down must not write its result
// into state that now belongs to another host or another token.
//
// ADR-0024 fixes the polling cadence, so the interval is always passed in by
// the caller from its one existing constant. This helper never picks one.
export function startPolling(
  run: (alive: () => boolean) => void | Promise<unknown>,
  intervalMs: number,
): () => void {
  let cancelled = false;
  const alive = () => !cancelled;

  void run(alive);
  const id = setInterval(() => { void run(alive); }, intervalMs);

  return () => {
    cancelled = true;
    clearInterval(id);
  };
}
