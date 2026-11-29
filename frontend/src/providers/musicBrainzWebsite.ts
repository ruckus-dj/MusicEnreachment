/** The saved address is the website root, never the JSON API endpoint. */
export function normalizeMusicBrainzBaseURL(
  value?: string | null,
): string | undefined {
  const candidate = value?.trim();
  if (
    !candidate ||
    !/^https?:\/\//i.test(candidate) ||
    /[?#\\]/.test(candidate)
  )
    return undefined;
  try {
    const url = new URL(candidate);
    if (!url.hostname || url.username || url.password) return undefined;
    const path = url.pathname.replace(/\/+$/, "");
    if (/(^|\/)ws\/2(\/|$)/i.test(decodeURIComponent(path))) return undefined;
    return `${url.protocol}//${url.host}${path}`;
  } catch {
    return undefined;
  }
}
