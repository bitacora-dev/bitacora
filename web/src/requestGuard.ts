// A response belongs to the effect that initiated it, not to its successor.
export async function settleIfCurrent<T>(
  request: Promise<T>,
  current: () => boolean,
  apply: (value: T) => void,
  fail: (error: unknown) => void,
): Promise<void> {
  try {
    const value = await request;
    if (current()) apply(value);
  } catch (error) {
    if (current()) fail(error);
  }
}
