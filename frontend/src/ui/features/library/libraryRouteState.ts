import type { LibraryStateFilter } from "./LibraryCatalogFilterView";
import {
  defaultLibraryListQuery,
  type LibraryListQuery,
  libraryFilterAxes,
  libraryListRouteHref,
} from "./libraryListRoute";

export { LIBRARY_PAGE_SIZE } from "./libraryListRoute";
export type { LibraryView } from "./libraryView";

export type LibraryRouteState = LibraryListQuery;

export const defaultLibraryRouteState: LibraryRouteState =
  defaultLibraryListQuery;

/** Collapses the two canonical filter axes into the single visible filter. */
export function libraryFilterFor(
  state: Pick<LibraryRouteState, "publication" | "availability">,
): LibraryStateFilter {
  if (state.publication === "published") return "published";
  if (state.availability === "available") return "available";
  if (state.availability === "missing") return "missing";
  return "all";
}

/** Applies the single visible filter to both canonical filter axes. */
export function withLibraryFilter(
  state: LibraryRouteState,
  filter: LibraryStateFilter,
): LibraryRouteState {
  return { ...state, ...libraryFilterAxes(filter) };
}

/** Produces the canonical `#/library` hash route. */
export function buildLibraryRouteHref(state: LibraryRouteState): string {
  return libraryListRouteHref(state);
}
