import type { MatchingPreparationRequest } from "../../../ui/features/matching/matchingWorkspaceData";
import type { OriginalRelease } from "../library/catalogData";

const canonicalMBID =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;

/** Resolve only identities available in the fixture catalog. */
export async function prepareDemoMatchingEdition(
  { value, selectedId }: MatchingPreparationRequest,
  releases: OriginalRelease[],
) {
  const segment =
    /^https:\/\/musicbrainz\.org\/release\/([^/]+)$/.exec(value)?.[1] ?? value;
  const identity =
    selectedId ??
    (canonicalMBID.test(segment) ? segment.toLowerCase() : undefined);
  if (!identity) return undefined;
  return releases.find(
    (release) =>
      release.provider !== "Local" &&
      release.tracks.length > 0 &&
      (release.id === identity || release.providerId === identity),
  )?.id;
}
