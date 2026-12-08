import { expect, it } from "vitest";
import {
  libraryListRouteHref,
  parseLibraryListRoute,
} from "./libraryListRoute";

it("reads legacy list aliases but writes only canonical query names", () => {
  const route = parseLibraryListRoute(
    "#/library?view=tracks&q=blue+note&filter=missing&page=3",
  );
  expect(route).toEqual({
    view: "tracks",
    query: "blue note",
    publication: "all",
    availability: "missing",
    offset: 100,
  });
  if (!route) throw new Error("expected a library list route");
  expect(libraryListRouteHref(route)).toBe(
    "#/library?view=tracks&q=blue+note&publication=all&availability=missing&offset=100",
  );
});

it.each([
  [
    "publication=unpublished&availability=available&offset=75",
    "unpublished",
    "available",
    75,
  ],
  ["availability=missing&offset=0", "all", "missing", 0],
  ["publication=invalid&offset=invalid", "all", "all", 0],
])("prefers explicit axes and offsets to aliases: %s", (explicit, publication, availability, offset) => {
  expect(
    parseLibraryListRoute(`#/library?filter=published&page=3&${explicit}`),
  ).toMatchObject({ publication, availability, offset });
});
