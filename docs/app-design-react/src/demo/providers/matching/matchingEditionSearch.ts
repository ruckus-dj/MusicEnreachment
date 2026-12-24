import type { ManualSearchViewItem } from "../../../ui/features/matching/manualSearchContract";
import type {
  MatchingSearchRequest,
  MatchingSearchResult,
} from "../../../ui/features/matching/matchingWorkspaceData";
import type { CatalogArtist, OriginalRelease } from "../library/catalogData";
import {
  demoMusicBrainzEntityId,
  musicBrainzEntityHref,
} from "../library/musicBrainzLinks";
import {
  matchingArtistCredit,
  matchingEditionDetails,
  matchingPage,
  searchMatchingReleases,
} from "./matchingSearch";

function viewItem(
  release: OriginalRelease,
  artists: CatalogArtist[],
  baseURL: string,
): ManualSearchViewItem {
  const details = matchingEditionDetails(release);
  return {
    id: release.id,
    title: release.title,
    provider: release.provider ?? "MusicBrainz",
    href:
      (release.provider ?? "MusicBrainz") === "MusicBrainz"
        ? musicBrainzEntityHref(
            baseURL,
            "release",
            demoMusicBrainzEntityId(
              "release",
              release.providerId ?? release.id,
            ),
          )
        : undefined,
    artistCredit: matchingArtistCredit(release, artists),
    disambiguation: details.disambiguation,
    date: details.date,
    country: details.country,
    trackCount: details.trackCount,
    formats: details.formats,
    mediaCount: details.mediaCount,
    labels: details.labels,
  };
}

// The original MusicBrainz fixtures already use route keys in group candidates
// and drafts. Reserve the projection and Local draft prefixes for every new ID.
export function projectionKey(provider: string, id: string) {
  if (provider === "MusicBrainz" && !/^(catalog|local):/.test(id)) return id;
  return `catalog:${encodeURIComponent(provider)}:${encodeURIComponent(id)}`;
}

export function orbitEdition(north: OriginalRelease): OriginalRelease {
  return {
    ...north,
    provider: "Orbit",
    catalog: "OR-101",
    year: "2025",
    tracks: north.tracks.slice(0, 8),
  };
}

export function projectEditions(
  supplied: OriginalRelease[],
  includeOrbit: boolean,
) {
  const sources = [...supplied];
  const north = supplied.find(
    (item) =>
      (item.provider ?? "MusicBrainz") === "MusicBrainz" &&
      item.id === "p-north",
  );
  if (
    includeOrbit &&
    north &&
    !supplied.some((item) => item.provider === "Orbit")
  ) {
    // Deliberately reuse external release and track IDs across catalogs.
    sources.push(orbitEdition(north));
  }
  return sources.map((release) => {
    const provider = release.provider ?? "MusicBrainz";
    if (provider === "Local") return release;
    return {
      ...release,
      providerId: release.providerId ?? release.id,
      id: projectionKey(provider, release.id),
      tracks: release.tracks.map((track) => ({
        ...track,
        id: projectionKey(provider, track.id),
        recordingId: track.recordingId
          ? projectionKey(provider, track.recordingId)
          : track.recordingId,
      })),
    };
  });
}

export function musicBrainzKey(query: string, baseURL: string) {
  const value = query.replace(/[?#].*$/, "").replace(/\/$/, "");
  const id = value.split("/").at(-1)?.toLowerCase();
  if (!id) return;
  for (const root of [baseURL, "https://musicbrainz.org"]) {
    const href = musicBrainzEntityHref(root, "release", id);
    if (
      href &&
      (value.toLowerCase() === href.toLowerCase() || value.toLowerCase() === id)
    )
      return id;
  }
}

export function searchDemoMatchingEditions(
  { query, limit, offset, catalog }: MatchingSearchRequest,
  releases: OriginalRelease[],
  artists: CatalogArtist[],
  baseURL: string,
  unavailable: readonly string[],
): MatchingSearchResult {
  const scope = releases.filter((item) => {
    const name = item.provider ?? "MusicBrainz";
    return (!catalog || name === catalog) && !unavailable.includes(name);
  });
  const key = musicBrainzKey(query, baseURL);
  const link = /^[a-z][\w+.-]*:\/\//i.test(query);
  const invalidLink =
    link &&
    (!key ||
      !scope.some(
        (item) => (item.provider ?? "MusicBrainz") === "MusicBrainz",
      ));
  const matches = key
    ? scope.filter(
        (item) =>
          (item.provider ?? "MusicBrainz") === "MusicBrainz" &&
          demoMusicBrainzEntityId("release", item.providerId ?? item.id) ===
            key,
      )
    : link
      ? []
      : searchMatchingReleases(query, scope, artists);
  const page = matchingPage(matches, Math.floor(offset / limit), limit);
  return {
    count: matches.length,
    offset: page.page * limit,
    items: page.items.map((release) => viewItem(release, artists, baseURL)),
    unavailable,
    invalidLink,
  };
}
