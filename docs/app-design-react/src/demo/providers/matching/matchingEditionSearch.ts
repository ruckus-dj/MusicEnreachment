import type { ManualSearchViewItem } from "../../../ui/features/matching/manualSearchContract";
import type { MatchingSearchRequest } from "../../../ui/features/matching/matchingWorkspaceData";
import type { CatalogArtist, OriginalRelease } from "../library/catalogData";
import {
  matchingArtistCredit,
  matchingEditionDetails,
  matchingPage,
  searchMatchingReleases,
} from "./matchingSearch";

function viewItem(
  release: OriginalRelease,
  artists: CatalogArtist[],
): ManualSearchViewItem {
  const details = matchingEditionDetails(release);
  return {
    id: release.id,
    title: release.title,
    provider: release.provider === "Local" ? "Local" : "MusicBrainz",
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

export function searchDemoMatchingEditions(
  { query, limit, offset }: MatchingSearchRequest,
  releases: OriginalRelease[],
  artists: CatalogArtist[],
) {
  const matches = searchMatchingReleases(query, releases, artists);
  const page = matchingPage(matches, Math.floor(offset / limit), limit);
  return {
    count: matches.length,
    offset: page.page * limit,
    items: page.items.map((release) => viewItem(release, artists)),
  };
}
