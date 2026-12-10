export async function saveVisibilityOptimistically(
  current: Record<string, boolean>, unit: string, value: boolean | null,
  apply: (next: Record<string, boolean>) => void, save: () => Promise<void>,
): Promise<void> {
  const next = { ...current };
  if (value === null) delete next[unit]; else next[unit] = value;
  apply(next);
  try { await save(); } catch (error) { apply(current); throw error; }
}
