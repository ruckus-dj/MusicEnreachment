import { expect, it } from "vitest";
import {
  libraryReleasePrimaryArtistHref,
  parseLibraryArtistAddress as parseLibraryArtistRoute,
  parseLibraryPositionAddress,
  parseLibraryPrimaryArtistResolution,
  parseLibraryReleaseAddress,
} from "../../ui/features/library/libraryDetailRoute";
import { isUuid, libraryArtistRouteHref } from "./libraryRoute";

const releaseId = "3f1c8e59-2a4b-4c7d-9e0f-1a2b3c4d5e6f";
const positionId = "4f1c8e59-2a4b-4c7d-9e0f-1a2b3c4d5e6f";

const parseLibraryReleaseRoute = (hash: string) =>
  parseLibraryReleaseAddress(hash, isUuid);
const parseLibraryPositionRoute = (hash: string) =>
  parseLibraryPositionAddress(hash, isUuid);

it("parses exact UUID release and position routes", () => {
  expect(parseLibraryReleaseRoute(`#/library/releases/${releaseId}`)).toEqual({
    releaseId,
  });
  expect(
    parseLibraryPositionRoute(
      `#/library/releases/${releaseId}/positions/${positionId}`,
    ),
  ).toEqual({ releaseId, positionId });
  expect(
    parseLibraryPositionRoute(
      `#/library/releases/${releaseId}/positions/${positionId}?from=catalog`,
    ),
  ).toEqual({ releaseId, positionId });
  expect(
    parseLibraryPositionRoute(
      `#/library/releases/${releaseId}/positions/${positionId}?tab=publication&from=publication-queue`,
    ),
  ).toEqual({
    releaseId,
    positionId,
    tab: "publication",
    from: "publication-queue",
  });
});

it("recognizes the release primary-artist resolution marker", () => {
  expect(
    parseLibraryPrimaryArtistResolution(
      `#/library/releases/${releaseId}?resolve=primary-artist`,
    ),
  ).toEqual({});
  expect(
    parseLibraryPrimaryArtistResolution(`#/library/releases/${releaseId}`),
  ).toBeUndefined();
  expect(
    parseLibraryPrimaryArtistResolution(
      `#/library/releases/${releaseId}?resolve=other`,
    ),
  ).toBeUndefined();
  expect(
    parseLibraryPrimaryArtistResolution(
      libraryReleasePrimaryArtistHref(releaseId, positionId),
      isUuid,
    ),
  ).toEqual({ positionId });
  expect(
    parseLibraryPrimaryArtistResolution(
      `#/library/releases/${releaseId}?resolve=primary-artist&position=invalid`,
      isUuid,
    ),
  ).toEqual({});
});

it("does not accept malformed UUIDs or extra path segments", () => {
  expect(
    parseLibraryReleaseRoute("#/library/releases/not-a-uuid"),
  ).toBeUndefined();
  expect(
    parseLibraryPositionRoute(
      `#/library/releases/${releaseId}/positions/not-a-uuid`,
    ),
  ).toBeUndefined();
  expect(
    parseLibraryPositionRoute(
      `#/library/releases/${releaseId}/positions/${positionId}/extra`,
    ),
  ).toBeUndefined();
  expect(
    parseLibraryReleaseRoute(
      "#/library/releases/%33f1c8e59-2a4b-4c7d-9e0f-1a2b3c4d5e6f",
    ),
  ).toBeUndefined();
  expect(
    parseLibraryPositionRoute(
      `#/library/releases/${releaseId}/positions/%34f1c8e59-2a4b-4c7d-9e0f-1a2b3c4d5e6f`,
    ),
  ).toBeUndefined();
});

it("reads the requested artist view", () => {
  expect(
    parseLibraryArtistRoute("#/library/artists/artist-id?view=albums"),
  ).toMatchObject({ artistId: "artist-id", view: "albums" });
});

it("reads artist filters and round-trips the artist address", () => {
  expect(
    parseLibraryArtistRoute(
      "#/library/artists/artist-id?availability=available&publication=published",
    ),
  ).toMatchObject({ availability: "available", publication: "published" });

  const route = {
    view: "tracks" as const,
    query: "blue note",
    publication: "unpublished" as const,
    availability: "missing" as const,
    offset: 50,
  };
  expect(
    parseLibraryArtistRoute(libraryArtistRouteHref("artist-id", route)),
  ).toMatchObject({ ...route, artistId: "artist-id" });
});
