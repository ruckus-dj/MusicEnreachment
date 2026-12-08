import { libraryArtistAddressHref } from "../../ui/features/library/libraryDetailRoute";
import type { LibraryListQuery } from "../../ui/features/library/libraryListRoute";

export { libraryReleasePrimaryArtistHref } from "../../ui/features/library/libraryDetailRoute";
export type LibraryRoute = LibraryListQuery;

const uuidPattern =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
/** Exact host identifier policy for live release and position path segments. */
export const isUuid = (rawId: string) => uuidPattern.test(rawId);

export const libraryArtistRouteHref = libraryArtistAddressHref;
