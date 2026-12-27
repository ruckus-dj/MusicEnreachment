import type { MatchingPreparationRequest } from "../../../ui/features/matching/matchingWorkspaceData";
import type { OriginalRelease } from "../library/catalogData";
import { demoMusicBrainzEntityId } from "../library/musicBrainzLinks";
import { musicBrainzKey } from "./matchingEditionSearch";

/** Resolve only identities available in the fixture catalog. */
export async function prepareDemoMatchingEdition(
  { value, selectedId }: MatchingPreparationRequest,
  releases: OriginalRelease[],
  baseURL: string,
) {
  const identity = selectedId ?? musicBrainzKey(value, baseURL);
  if (!identity) return undefined;
  const selected = releases.find(
    (release) =>
      (release.provider ?? "MusicBrainz") === "MusicBrainz" &&
      release.tracks.length > 0 &&
      (release.id === identity ||
        demoMusicBrainzEntityId("release", release.providerId ?? release.id) ===
          identity),
  );
  return selected ? { provider: "MusicBrainz", id: selected.id } : undefined;
}
