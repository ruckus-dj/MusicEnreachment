import type {
  LibraryProviderLinkResponse,
  MusicBrainzLookupIssueResponse,
} from "../../api/generated/client.schemas";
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
