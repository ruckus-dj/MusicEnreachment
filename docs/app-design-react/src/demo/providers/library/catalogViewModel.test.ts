import { expect, it } from "vitest";
import type { CatalogArtist } from "./catalogData";
import {
  type AbsentCatalogGroup,
  albumSearchText,
  artistReleases,
  catalogArtistMatchesForAxes,
  missingCatalogGroupsForAxes,
  normalizeCatalogSearch,
  trackSearchText,
} from "./catalogViewModel";

type CatalogRelease = Parameters<typeof albumSearchText>[0];
type CatalogTrack = CatalogRelease["tracks"][number];

const filters = {
  all: { publication: "all", availability: "all" },
  missing: { publication: "all", availability: "missing" },
  available: { publication: "all", availability: "available" },
  published: { publication: "published", availability: "all" },
} as const;

const artists: CatalogArtist[] = [
  { id: "lead", name: "Lead Artist", genre: "Ambient" },
  { id: "guest", name: "Guest Artist", genre: "Jazz" },
  { id: "missing", name: "Missing Artist", genre: "Folk" },
];

const track = (id: string, artistId: string | null = null) =>
  ({ id, title: `Track ${id}`, artistId, published: false }) as CatalogTrack;

const release = (partial: Partial<CatalogRelease> = {}) =>
  ({
    id: "album",
    title: "Shared Album",
    artistId: "lead",
    year: "2024",
    country: "GB",
    catalog: "CAT-1",
    tracks: [track("one"), track("two")],
    ...partial,
  }) as CatalogRelease;

const missingGroup: AbsentCatalogGroup = {
  id: "missing-release",
  title: "Unreleased Album",
  artistId: "missing",
  groupId: "absent-group",
  editions: [
    {
      id: "edition",
      year: "1999",
      country: "JP",
      format: "Vinyl",
      disambiguation: "Deluxe pressing",
      titles: ["Hidden Song"],
    },
  ],
};

it("uses de-duplicated, credit-aware artist release membership", () => {
  const credited = release({
    credits: [
      { artistId: "guest", credit: "Guest billing" },
      { artistId: "guest", name: "Guest Artist" },
    ],
  });
  expect(artistReleases([credited], "guest")).toEqual([credited]);
  expect(artistReleases([credited], "lead")).toEqual([credited]);
  expect(artistReleases([credited], "missing")).toEqual([]);
});

it("includes missing-only artists for the catalog filters and excludes represented groups", () => {
  const visible = missingCatalogGroupsForAxes(
    [missingGroup],
    [],
    artists,
    "Hidden Song",
    filters.all,
  );
  expect(visible).toEqual([missingGroup]);
  expect(
    missingCatalogGroupsForAxes(
      [missingGroup],
      [],
      artists,
      "",
      filters.missing,
    ),
  ).toEqual([missingGroup]);
  expect(
    catalogArtistMatchesForAxes(
      artists[2],
      [],
      visible,
      "Hidden Song",
      filters.all,
      () => false,
    ),
  ).toBe(true);
  expect(
    missingCatalogGroupsForAxes(
      [missingGroup],
      [release({ releaseGroupId: "absent-group" })],
      artists,
      "",
      filters.all,
    ),
  ).toEqual([]);
  expect(
    missingCatalogGroupsForAxes(
      [missingGroup],
      [],
      artists,
      "",
      filters.available,
    ),
  ).toEqual([]);
  expect(
    missingCatalogGroupsForAxes(
      [missingGroup],
      [],
      artists,
      "",
      filters.published,
    ),
  ).toEqual([]);
});

it("matches library artists by unified availability and publication state", () => {
  const mixed = release({
    tracks: [
      { ...track("available-published"), published: true },
      { ...track("unavailable-unpublished"), published: false },
    ],
  });
  const hasAudio = (item: CatalogTrack) => item.id === "available-published";
  for (const filter of ["all", "available", "published"] as const) {
    expect(
      catalogArtistMatchesForAxes(
        artists[0],
        [mixed],
        [],
        "Lead",
        filters[filter],
        hasAudio,
      ),
    ).toBe(true);
  }
  expect(
    catalogArtistMatchesForAxes(
      artists[0],
      [mixed],
      [],
      "Lead",
      filters.missing,
      hasAudio,
    ),
  ).toBe(true);
  expect(
    catalogArtistMatchesForAxes(
      artists[0],
      [mixed],
      [],
      "Lead",
      filters.available,
      () => false,
    ),
  ).toBe(false);
});

it("searches normalized artist, credit, track, and complete absent-edition metadata", () => {
  const creditedRelease = release({
    credits: [{ artistId: "guest", credit: "Guest Artist" }],
  });
  const guestRelease = release({
    credits: [{ artistId: "guest", credit: "Guest Artist" }],
  });
  expect(
    catalogArtistMatchesForAxes(
      artists[1],
      [guestRelease],
      [],
      "jazz",
      filters.all,
      () => false,
    ),
  ).toBe(false);
  expect(
    normalizeCatalogSearch(albumSearchText(creditedRelease, artists)).includes(
      normalizeCatalogSearch(" Guest   Artist "),
    ),
  ).toBe(true);
  expect(
    albumSearchText(
      release({ credits: [{ artistId: "guest", name: "Guest Name" }] }),
      artists,
    ),
  ).toContain("Guest Name");
  expect(
    normalizeCatalogSearch(
      trackSearchText(track("one", "guest"), creditedRelease, artists),
    ).includes(normalizeCatalogSearch("guest artist")),
  ).toBe(true);
  for (const query of [
    "1999",
    "jp",
    "vinyl",
    "deluxe pressing",
    "hidden song",
  ]) {
    expect(
      missingCatalogGroupsForAxes(
        [missingGroup],
        [],
        artists,
        query,
        filters.all,
      ),
    ).toEqual([missingGroup]);
  }
  expect(normalizeCatalogSearch("  Ｇｕｅｓｔ\t Artist ")).toBe("guest artist");
});
