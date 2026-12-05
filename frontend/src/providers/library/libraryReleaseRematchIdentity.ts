import type {
  LibraryProviderLinkResponse,
  MusicBrainzLookupIssueResponse,
} from "../../api/generated/client.schemas";
import { normalizeMusicBrainzBaseURL } from "../musicBrainzWebsite";
import { isUuid } from "./libraryRoute";

/** An ambiguous provider link must never authorize a rematch. */
export function rematchOldMBID(
  links:
    | readonly Pick<
        LibraryProviderLinkResponse,
        "provider_code" | "provider_key"
      >[]
    | null
    | undefined,
  issue:
    | Pick<MusicBrainzLookupIssueResponse, "status" | "can_rematch">
    | null
    | undefined,
): string | undefined {
  if (!issue?.can_rematch) return undefined;
  const keys = (links ?? [])
    .filter((link) => link.provider_code.trim().toLowerCase() === "musicbrainz")
    .map((link) => link.provider_key.trim().toLowerCase());
  if (keys.some((key) => !isUuid(key))) return undefined;
  const ids = new Set(keys);
  return ids.size === 1 ? [...ids][0] : undefined;
}

/** Entity rematches require explicit backend eligibility. */
export function entityRematchOldMBID(
  links: Parameters<typeof rematchOldMBID>[0],
  issue:
    | Pick<MusicBrainzLookupIssueResponse, "status" | "can_rematch">
    | null
    | undefined,
): string | undefined {
  return rematchOldMBID(links, issue);
}

/** Accept a bare MBID or an exact release page on the configured website. */
export function parseRematchTarget(
  value: string,
  website: string,
): string | undefined {
  const input = value.trim();
  if (isUuid(input)) return input.toLowerCase();
  const base = normalizeMusicBrainzBaseURL(website);
  if (!base) return undefined;
  try {
    const url = new URL(input);
    const root = new URL(base);
    if (
      url.origin !== root.origin ||
      url.username ||
      url.password ||
      url.search ||
      url.hash
    )
      return undefined;
    const prefix = `${root.pathname.replace(/\/$/, "")}/release/`;
    if (!url.pathname.startsWith(prefix)) return undefined;
    const id = url.pathname.slice(prefix.length);
    return isUuid(id) ? id.toLowerCase() : undefined;
  } catch {
    return undefined;
  }
}
