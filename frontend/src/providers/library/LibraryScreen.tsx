import {
  useListLibraryArtists,
  useListLibraryPositions,
  useListLibraryReleases,
} from "../../api/generated/client";
import type { LibraryArtistPage } from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import type { LibraryArtistCard } from "../../ui/features/library/LibraryArtistCards";
import type {
  LibraryCatalogArtistModel,
  LibraryCatalogResults,
} from "../../ui/features/library/LibraryCatalogResults";
import type { LibraryCatalogReader } from "../../ui/features/library/LibraryCatalogRoute";
import { LIBRARY_PAGE_SIZE as PAGE_SIZE } from "../../ui/features/library/libraryRouteState";
import { useLibraryAlbumRowsModel } from "./LibraryAlbumRows";
import { useLibraryArtistCardsModel } from "./LibraryArtistPhotos";
import { libraryPositionRowsModel } from "./LibraryTrackArtistRows";
import { type LibraryRoute, libraryArtistRouteHref } from "./libraryRoute";
import {
  musicBrainzProviderHref,
  useMusicBrainzBaseURL,
} from "./musicBrainzLinks";
import { useLibrarySelectionMembership } from "./useLibrarySelectionMembership";

function requestFailure(response: { status: number; data?: unknown }) {
  const { data, status } = response;
  return {
    status,
    detail:
      typeof data === "object" &&
      data !== null &&
      "detail" in data &&
      typeof data.detail === "string"
        ? data.detail
        : undefined,
  };
}

/**
 * Pure artist-card projection for the portable artist leaf. The live screen
 * and tests can build the typed result without mounting the route.
 */
function libraryArtistCardsModel({
  items,
  route,
  musicBrainzBaseURL,
}: {
  items: LibraryArtistPage["items"];
  route: LibraryRoute;
  musicBrainzBaseURL: string;
}): LibraryCatalogArtistModel {
  const artists: LibraryArtistCard[] = items.map((artist) => ({
    id: artist.id,
    name: artist.name,
    href: libraryArtistRouteHref(artist.id, route),
    genres: artist.genres,
    releaseCount: artist.release_count,
    positionCount: artist.position_count,
    availableCount: artist.available_position_count,
    publishedCount: artist.published_position_count,
    photoEligible: artist.provider_links.some(
      (link) => link.provider_code === "musicbrainz",
    ),
    providerHref: musicBrainzProviderHref(
      musicBrainzBaseURL,
      "artist",
      artist.provider_links,
    ),
  }));
  return {
    artists,
  };
}

export function useProductionLibraryCatalogModel(
  route: Parameters<LibraryCatalogReader>[0],
): ReturnType<LibraryCatalogReader> {
  const { locale } = useI18n();
  const musicBrainzBaseURL = useMusicBrainzBaseURL();
  const { view } = route;
  const artists = useListLibraryArtists(
    {
      limit: PAGE_SIZE,
      offset: route.offset,
      q: route.query || undefined,
      publication: route.publication,
      availability: route.availability,
    },
    { query: { enabled: view === "artists" } },
  );
  const releases = useListLibraryReleases(
    {
      limit: PAGE_SIZE,
      offset: route.offset,
      q: route.query || undefined,
      publication: route.publication,
      availability: route.availability,
    },
    { query: { enabled: view === "albums" } },
  );
  const positions = useListLibraryPositions(
    {
      limit: PAGE_SIZE,
      offset: route.offset,
      q: route.query || undefined,
      publication: route.publication,
      availability: route.availability,
    },
    { query: { enabled: view === "tracks" } },
  );
  const activeQuery =
    view === "artists" ? artists : view === "albums" ? releases : positions;
  const response = activeQuery.data;
  const failure =
    response && response.status !== 200
      ? requestFailure(response)
      : activeQuery.error
        ? {
            detail:
              activeQuery.error instanceof Error
                ? activeQuery.error.message
                : undefined,
          }
        : undefined;
  const artistsBody =
    artists.data?.status === 200 ? artists.data.data : undefined;
  const releasesBody =
    releases.data?.status === 200 ? releases.data.data : undefined;
  const positionsBody =
    positions.data?.status === 200 ? positions.data.data : undefined;
  const body =
    view === "artists"
      ? artistsBody
      : view === "albums"
        ? releasesBody
        : positionsBody;
  const summary = body?.summary;
  const selection = useLibrarySelectionMembership({
    artistIDs:
      view === "artists"
        ? artistsBody?.items.map((artist) => artist.id)
        : undefined,
    releaseIDs:
      view === "albums"
        ? releasesBody?.items.flatMap((item) =>
            item.library_release ? [item.library_release.id] : [],
          )
        : undefined,
    trackPositions:
      view === "tracks"
        ? positionsBody?.items.map((position) => ({
            release_id: position.release.id,
            position_id: position.id,
            title: position.title,
            release_title: position.release.title,
          }))
        : undefined,
    pageReady: !!body && !failure,
  });
  function retry() {
    void activeQuery.refetch();
  }

  const artistCards =
    artistsBody &&
    libraryArtistCardsModel({
      items: artistsBody.items,
      route,
      musicBrainzBaseURL,
    });
  const results: LibraryCatalogResults =
    view === "artists"
      ? artistCards
        ? {
            kind: "artists",
            key: "library-catalog-artists",
            photoEligibleIDs: artistCards.artists
              .filter(({ photoEligible }) => photoEligible)
              .map(({ id }) => id),
            useModel: useLibraryArtistCardsModel.bind(null, artistCards),
          }
        : { kind: "artists", artists: [] }
      : view === "tracks"
        ? {
            kind: "tracks",
            ...(positionsBody
              ? libraryPositionRowsModel({
                  items: positionsBody.items,
                  locale,
                  musicBrainzBaseURL,
                })
              : { rows: [] }),
          }
        : {
            kind: "albums",
            model: {
              key: "library-catalog-albums",
              useModel: useLibraryAlbumRowsModel.bind(
                null,
                releasesBody?.items ?? [],
                musicBrainzBaseURL,
              ),
            },
          };

  return {
    page: {
      summary: summary
        ? {
            artists: summary.artist_count,
            releases: summary.release_count,
            positions: summary.position_count,
            published: summary.published_position_count,
          }
        : null,
      results,
      status: failure
        ? { kind: "failure", ...failure, retry }
        : body
          ? {
              kind: "ready",
              total: body.total,
              hasItems: body.items.length > 0,
            }
          : { kind: "loading" },
    },
    selection,
  };
}
