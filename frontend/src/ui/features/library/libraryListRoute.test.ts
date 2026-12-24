import { expect, it } from "vitest";
import {
  libraryListRouteHref,
  parseLibraryListRoute,
} from "./libraryListRoute";

it("round-trips both filters, encoded search and an arbitrary offset", () => {
  const route = {
    view: "tracks" as const,
    query: "blue note",
    publication: "unpublished" as const,
    availability: "available" as const,
    offset: 75,
  };
  const href = libraryListRouteHref(route);
  expect(href).toBe(
    "#/library?view=tracks&q=blue+note&publication=unpublished&availability=available&offset=75",
  );
  expect(parseLibraryListRoute(href)).toEqual(route);
});

it("defaults missing or invalid parameters independently", () => {
  expect(parseLibraryListRoute("#/library")).toEqual({
    view: "artists",
    query: "",
    publication: "all",
    availability: "all",
    offset: 0,
  });
  expect(
    parseLibraryListRoute("#/library?availability=missing&offset=0"),
  ).toMatchObject({ publication: "all", availability: "missing", offset: 0 });
  expect(
    parseLibraryListRoute(
      "#/library?publication=invalid&availability=unknown&offset=invalid",
    ),
  ).toMatchObject({ publication: "all", availability: "all", offset: 0 });
});
