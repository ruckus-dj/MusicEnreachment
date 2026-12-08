import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { navigateHash, useHashLocation } from "../../app/hashLocation";
import type { LibraryStateFilter } from "./LibraryCatalogFilterView";
import {
  type LibraryArtistAddress,
  type LibraryArtistQueryState,
  libraryArtistAddressHref,
  parseLibraryArtistAddress,
} from "./libraryDetailRoute";
import {
  defaultLibraryListQuery,
  LIBRARY_PAGE_SIZE,
  libraryFilterAxes,
  libraryListRouteHref,
} from "./libraryListRoute";
import { libraryFilterFor } from "./libraryRouteState";

const SEARCH_DEBOUNCE_MS = 250;

export type LibraryArtistRequest = LibraryArtistAddress & { limit: number };

/** Owns the editable search and committed hash address, not the artist data. */
export function useLibraryArtistRouteState(artistId: string) {
  const hash = useHashLocation();
  const address = useMemo(() => {
    const parsed = parseLibraryArtistAddress(hash);
    return parsed?.artistId === artistId
      ? parsed
      : { ...defaultLibraryListQuery, artistId };
  }, [hash, artistId]);
  const [searchInput, setSearchInput] = useState(address.query);
  const pendingSearch = useRef<number | null>(null);

  const clearPendingSearch = useCallback(() => {
    if (pendingSearch.current === null) return;
    window.clearTimeout(pendingSearch.current);
    pendingSearch.current = null;
  }, []);

  useEffect(() => {
    clearPendingSearch();
    setSearchInput(address.query);
    return clearPendingSearch;
  }, [address, clearPendingSearch]);

  function currentAddress() {
    const current = parseLibraryArtistAddress(window.location.hash);
    return current?.artistId === artistId ? current : address;
  }

  function href(next: LibraryArtistQueryState) {
    return libraryArtistAddressHref(artistId, next);
  }

  function changeQuery(value: string) {
    setSearchInput(value);
    clearPendingSearch();
    const capturedHash = window.location.hash;
    pendingSearch.current = window.setTimeout(() => {
      pendingSearch.current = null;
      if (window.location.hash !== capturedHash) return;
      const current = currentAddress();
      if (current.query === value) return;
      navigateHash(href({ ...current, query: value, offset: 0 }));
    }, SEARCH_DEBOUNCE_MS);
  }

  function changeAxes(
    axes: Partial<
      Pick<LibraryArtistQueryState, "publication" | "availability">
    >,
    skipUnchanged = false,
  ) {
    clearPendingSearch();
    const current = currentAddress();
    const next = { ...current, ...axes, query: searchInput, offset: 0 };
    if (
      skipUnchanged &&
      current.query === next.query &&
      current.publication === next.publication &&
      current.availability === next.availability &&
      current.offset === next.offset
    )
      return;
    navigateHash(href(next));
  }

  function resetFilters() {
    clearPendingSearch();
    setSearchInput("");
    const current = currentAddress();
    if (
      current.query === "" &&
      current.publication === "all" &&
      current.availability === "all" &&
      current.offset === 0
    )
      return;
    navigateHash(href({ ...defaultLibraryListQuery, view: current.view }));
  }

  const request = useMemo<LibraryArtistRequest>(
    () => ({ ...address, limit: LIBRARY_PAGE_SIZE }),
    [address],
  );
  return {
    request,
    libraryHref: libraryListRouteHref(address),
    pageHref: (offset: number) => href({ ...address, offset }),
    controls: {
      query: searchInput,
      filter: libraryFilterFor(address),
      publication: address.publication,
      availability: address.availability,
      onQueryChange: changeQuery,
      onFilterChange: (value: LibraryStateFilter) =>
        changeAxes(libraryFilterAxes(value), true),
      onPublicationChange: (publication: LibraryArtistAddress["publication"]) =>
        changeAxes({ publication }),
      onAvailabilityChange: (
        availability: LibraryArtistAddress["availability"],
      ) => changeAxes({ availability }),
      onResetFilters: resetFilters,
    },
  };
}
