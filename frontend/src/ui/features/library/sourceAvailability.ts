/**
 * Compact source availability summary. The total may be known while the
 * available count is not, for example in an artist summary; either side stays
 * an em dash until the host supplies it.
 */
export function formatSourceAvailability(
  total: number | null | undefined,
  available: number | null | undefined,
): string {
  if (total == null && available == null) return "—";
  return `${available ?? "—"}/${total ?? "—"}`;
}
