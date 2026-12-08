import { expect, it } from "vitest";
import type { OriginalRelease } from "./catalogData";
import type { AbsentCatalogGroup } from "./catalogViewModel";
import {
  combineLibraryAlbumEntries,
  libraryOffsetSlice,
} from "./libraryCatalogPage";

it("pages a filtered result at 50 items without shifting boundaries", () => {
  // Filtering happens before paging: 130 rows narrow to 65, so page 2 is a
  // short last page rather than a skipped or duplicated slice.
  const filtered = Array.from(
    { length: 130 },
    (_, index) => `id-${index}`,
  ).filter((_, index) => index % 2 === 0);
  expect(filtered).toHaveLength(65);
  expect(libraryOffsetSlice(filtered, 0)).toEqual(filtered.slice(0, 50));
  expect(libraryOffsetSlice(filtered, 50)).toEqual(filtered.slice(50));
  expect(libraryOffsetSlice(filtered, 100)).toEqual([]);
  expect(libraryOffsetSlice(filtered, -1)).toEqual(filtered.slice(0, 50));
  expect(libraryOffsetSlice(filtered, 7)).toEqual(filtered.slice(7, 57));
});

const release = (index: number): OriginalRelease => ({
  id: `release-${index}`,
  title: `Release ${index}`,
  artistId: null,
  year: "2026",
  country: "",
  catalog: "",
  label: "",
  providerId: null,
  tracks: [],
});

const group = (index: number): AbsentCatalogGroup => ({
  id: `group-${index}`,
  title: `Group ${index}`,
  artistId: "artist-1",
  groupId: `mbid-${index}`,
  editions: [],
});

it("applies one page boundary after combining releases and missing groups", () => {
  const releases = Array.from({ length: 60 }, (_, index) => release(index + 1));
  const groups = Array.from({ length: 5 }, (_, index) => group(index + 1));
  const entries = combineLibraryAlbumEntries(releases, groups);
  expect(entries).toHaveLength(65);

  expect(libraryOffsetSlice(entries, 0)).toEqual(
    releases.slice(0, 50).map((release) => ({ kind: "release", release })),
  );
  expect(libraryOffsetSlice(entries, 50)).toEqual([
    ...releases.slice(50).map((release) => ({ kind: "release", release })),
    ...groups.map((group) => ({ kind: "missing", group })),
  ]);
});
