import { expect, it } from "vitest";
import { originalArtists, originalFiles } from "./catalogData";
import type { AbsentCatalogGroup } from "./catalogViewModel";
import { libraryCatalogAlbumResults } from "./LibraryCatalogRows";
import { demoMissingEditionSource } from "./LibraryMissingEditionDemo";

const firstEdition = {
  id: "edition-one",
  year: "1999",
  country: "US",
  format: "CD",
  disambiguation: "",
  titles: ["One"],
};

const groupWith = (
  editions: AbsentCatalogGroup["editions"],
): AbsentCatalogGroup => ({
  id: "group-one",
  title: "Only Album",
  artistId: originalArtists[0]?.id ?? "",
  groupId: "mb-group-one",
  editions,
});

it("projects only the requested page and exact edition tracks", () => {
  const groupKey = "group-one";
  const secondEdition = {
    ...firstEdition,
    id: "edition-two",
    format: "Vinyl",
    titles: ["Two", "Two"],
  };
  const source = demoMissingEditionSource(groupKey, [
    firstEdition,
    secondEdition,
  ]);
  const page = source.useEditionPage({
    groupKey,
    offset: 1,
    limit: 1,
    enabled: true,
  });

  expect(page.total).toBe(2);
  expect(page.editions.map((edition) => edition.key)).toEqual([
    secondEdition.id,
  ]);
  expect(
    source.useEditionTracks({ groupKey, editionKey: null }).tracks,
  ).toBeNull();
  const { tracks } = source.useEditionTracks({
    groupKey,
    editionKey: secondEdition.id,
  });
  expect(tracks?.tracks).toEqual([
    { key: "edition-two:0", title: "Two" },
    { key: "edition-two:1", title: "Two" },
  ]);
  expect(tracks?.trackCount).toBeNull();
});

it("passes the absent group's edition reader into the expanded album detail", () => {
  const group = groupWith([firstEdition]);
  const model = libraryCatalogAlbumResults({
    locale: "en",
    artists: originalArtists,
    releases: [],
    hasAudio: () => true,
    files: originalFiles,
    albumEntries: [{ kind: "missing", group }],
    expanded: `provider:${group.groupId}`,
  });

  const detail = model.detail;
  if (detail?.kind !== "missing-edition")
    throw new Error("missing edition detail");
  expect(detail.chooser.key).toBe(group.id);
  expect(
    detail.chooser.useEditionPage({
      groupKey: group.id,
      enabled: true,
      limit: 50,
      offset: 0,
    }).editions,
  ).toEqual([
    { key: firstEdition.id, label: "1999 · US · CD", trackCount: null },
  ]);
});
