import type { LibraryPositionTagEvidenceModel } from "../../../ui/features/library/LibraryPositionTagEvidenceView";
import original from "../../fixtures/original-fixtures.json";
import {
  type CatalogArtist,
  desiredTags,
  type OriginalRelease,
  type OriginalTrack,
  originalArtists,
  originalProviders,
  positionScalarOverrideTags,
  recordingScalarOverrideTags,
  releaseScalarOverrideTags,
  type SourceFiles,
  sameEdition,
} from "./catalogData";
import { projectMetadataValues } from "./metadata/projection";
import {
  creditTagKeys,
  scopedCreditComparisonTags,
} from "./metadata/scopedArtistCredits";
import { projectCompositionTags } from "./metadata/scopedComposition";
import {
  contributorProjectionIntent,
  contributorTagKeys,
  projectScopedContributorTags,
} from "./metadata/scopedContributors";

type TagsComparisonProps = {
  release: OriginalRelease;
  track: OriginalTrack;
  providers?: OriginalRelease[];
  artists?: CatalogArtist[];
  files: SourceFiles;
  fileId?: string | null;
};

function nativePairs(release: OriginalRelease, track: OriginalTrack) {
  const pair = track.providerTrackId;
  const local = track.localProviderTrackId;
  if (release.provider !== "Local" || !pair)
    return {
      local,
      mb:
        (release.provider ?? "MusicBrainz") === "MusicBrainz"
          ? pair
          : undefined,
    };

  // The Local adapter qualifies the native track ID with the edition ID.
  // Resolve ownership from the original catalog, independent of cache availability.
  const owners: string[] = [];
  for (const item of original.localProvider.releases) {
    if (item.provider !== "Local" || item.key !== release.providerId) continue;
    // Missing inventory cannot rule out Local ownership. An empty list can.
    if (!item.tracks) return { local, mb: undefined };
    for (const row of item.tracks) {
      if (!("id" in row) || !row.id) continue;
      const qualified = item.id + "-" + row.id;
      if (pair === row.id || pair === qualified) owners.push(qualified);
    }
  }
  if (owners.length)
    return {
      local: local ?? (owners.length === 1 ? owners[0] : undefined),
      mb: undefined,
    };
  const mb = originalProviders
    .filter((item) => (item.provider ?? "MusicBrainz") === "MusicBrainz")
    .flatMap((item) => item.tracks.filter((row) => row.id === pair));
  return { local, mb: mb.length === 1 ? pair : undefined };
}

export function tagsComparisonModel(
  {
    release,
    track,
    providers = originalProviders,
    artists = originalArtists,
    files,
    fileId,
  }: TagsComparisonProps,
  locationId: string,
): LibraryPositionTagEvidenceModel {
  const file = fileId ? files[fileId] : undefined;
  const locations = file?.locations ?? [];
  const location =
    locations.length === 1
      ? locations[0]
      : locations.find(({ id }) => id === locationId);
  const primary = release.provider ?? "MusicBrainz";
  const matches = release.catalogueMatches;
  const native = nativePairs(release, track);
  // A saved map supersedes its native link even when this position is a gap.
  // Choose the binding before looking at cached editions.
  const mb = matches?.MusicBrainz
    ? matches.MusicBrainz.positions[track.id]
    : native.mb;
  const local = matches?.Local
    ? matches.Local.positions[track.id]
    : native.local;
  const providerName = mb ? "MusicBrainz" : local ? "Local" : primary;
  const match = release.catalogueMatches?.[providerName];
  const pair =
    mb ||
    local ||
    (primary !== "MusicBrainz" && primary !== "Local"
      ? match
        ? match.positions[track.id]
        : track.providerTrackId
      : undefined);
  const isPair = (item: OriginalTrack) =>
    !!pair &&
    (item.id === pair ||
      (providerName === "Local" && item.localProviderTrackId === pair));
  const editions = providers.filter((candidate) => {
    if ((candidate.provider ?? "MusicBrainz") !== providerName) return false;
    if (match)
      return (
        candidate.id === match.edition || candidate.providerId === match.edition
      );
    if (providerName === primary) return sameEdition(release, candidate);
    return candidate.tracks.some(isPair);
  });
  const boundRelease = editions.length === 1 ? editions[0] : undefined;
  const positions = boundRelease?.tracks.filter(isPair);
  const providerTrack = positions?.length === 1 ? positions[0] : undefined;
  const provider = !pair
    ? { status: "unlinked" as const }
    : boundRelease && providerTrack
      ? {
          name: providerName,
          status: "saved" as const,
          tags: desiredTags(boundRelease, providerTrack, originalArtists, null),
        }
      : { name: providerName, status: "unavailable" as const };
  const overrides = {
    ...projectMetadataValues(release.comparisonOverrides ?? {}).tags,
    ...releaseScalarOverrideTags(release),
    ...projectMetadataValues({
      ...(fileId ? (track.audioComparisonOverrides?.[fileId] ?? {}) : {}),
      ...(track.recordingComparisonOverrides ?? {}),
    }).tags,
    ...recordingScalarOverrideTags(track, "comparison"),
    ...projectMetadataValues(track.positionComparisonOverrides ?? {}).tags,
    ...positionScalarOverrideTags(track, "comparison"),
    ...projectCompositionTags({
      works:
        track.positionComposition?.works ?? track.recordingComposition?.works,
      movement:
        track.positionComposition?.movement ??
        track.recordingComposition?.movement,
    }),
  };
  const positionTitleOverride = track.positionComparisonOverrides?.title;
  const contributors = contributorProjectionIntent(
    track.positionContributors,
    track.recordingContributors,
    "comparison",
  );
  if (contributors) {
    for (const key of contributorTagKeys()) delete overrides[key];
    Object.assign(overrides, projectScopedContributorTags(contributors));
  }
  const trackCredit = track.positionArtistCredit ?? track.recordingArtistCredit;
  if (trackCredit) {
    for (const key of creditTagKeys("ARTIST")) delete overrides[key];
    Object.assign(
      overrides,
      scopedCreditComparisonTags(trackCredit, artists, "ARTIST"),
    );
  }
  if (release.releaseArtistCredit) {
    for (const key of creditTagKeys("ALBUMARTIST")) delete overrides[key];
    Object.assign(
      overrides,
      scopedCreditComparisonTags(
        release.releaseArtistCredit,
        artists,
        "ALBUMARTIST",
      ),
    );
  }
  if (positionTitleOverride) overrides.TITLE = [...positionTitleOverride];
  return {
    frame: {
      hasSource: Boolean(file),
      locations: locations.map(({ id, path, rootId }) => ({
        id,
        label: path,
        rootId,
      })),
      locationId: location?.id,
    },
    evidence: {
      locationPath: location?.path,
      source:
        location && file ? { state: "saved", tags: file.tags } : undefined,
      current: track.published
        ? { state: "saved", tags: track.published.tags }
        : { state: "absent" },
      comparison: { state: "saved", provider, overrides },
    },
  };
}
