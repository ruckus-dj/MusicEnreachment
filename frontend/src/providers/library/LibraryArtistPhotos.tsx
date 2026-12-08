import { useQueries, useQuery } from "@tanstack/react-query";
import type { LibraryArtistPhoto } from "../../ui/features/library/LibraryArtistPhoto";
import type { LibraryCatalogArtistModel } from "../../ui/features/library/LibraryCatalogResults";
import {
  fetchLibraryArtistPhoto,
  libraryArtistPhotoQueryKey,
} from "./libraryArtistPhoto";

const PHOTO_QUERY_STALE_TIME = 5 * 60_000;
const PHOTO_QUERY_CACHE_TIME = 30 * 60_000;

/**
 * Reads the same optional credited portrait for one artist detail heading.
 * The caller enables the lookup only for an exact MusicBrainz link; a missing,
 * empty or failed response keeps the monogram.
 */
export function useLibraryArtistPhoto(
  artistId: string,
  enabled = true,
): LibraryArtistPhoto | null {
  const query = useQuery({
    queryKey: libraryArtistPhotoQueryKey(artistId),
    queryFn: ({ signal }) => fetchLibraryArtistPhoto(artistId, signal),
    enabled: enabled && Boolean(artistId),
    staleTime: PHOTO_QUERY_STALE_TIME,
    gcTime: PHOTO_QUERY_CACHE_TIME,
    retry: false,
  });
  return query.data ?? null;
}

/** Read and cache pictures for the eligible artists requested by the UI. */
export function useLibraryArtistCardsModel(
  model: LibraryCatalogArtistModel,
  visibleIDs?: ReadonlySet<string>,
): LibraryCatalogArtistModel {
  const requestedIDs = model.artists
    .filter(({ id, photoEligible }) => photoEligible && visibleIDs?.has(id))
    .map(({ id }) => id);
  const queries = useQueries({
    queries: requestedIDs.map((id) => ({
      queryKey: libraryArtistPhotoQueryKey(id),
      queryFn: ({ signal }) => fetchLibraryArtistPhoto(id, signal),
      staleTime: PHOTO_QUERY_STALE_TIME,
      gcTime: PHOTO_QUERY_CACHE_TIME,
      retry: false,
    })),
  });

  const photos = new Map<string, LibraryArtistPhoto>();
  requestedIDs.forEach((id, index) => {
    const photo = queries[index]?.data;
    if (photo) photos.set(id, photo);
  });
  return {
    ...model,
    artists: model.artists.map((artist) => {
      const photo = photos.get(artist.id);
      return photo ? { ...artist, photo } : artist;
    }),
  };
}
