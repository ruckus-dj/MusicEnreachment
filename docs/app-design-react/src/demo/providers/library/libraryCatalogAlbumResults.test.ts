import { expect, it } from "vitest";
import {
  originalArtists,
  originalFiles,
  originalReleases,
} from "./catalogData";
import { libraryCatalogAlbumResults } from "./LibraryCatalogRows";

it("describes expanded album positions with selected-source facts", () => {
  const model = libraryCatalogAlbumResults({
    locale: "en",
    artists: originalArtists,
    releases: originalReleases,
    hasAudio: () => false,
    files: originalFiles,
    expanded: "north",
    onToggleAlbum: () => undefined,
  });

  if (model.detail?.kind !== "positions")
    throw new Error("Expected expanded album positions");
  const positions = new Map(
    model.detail.positions.map((position) => [position.id, position]),
  );

  expect(positions.get("north-t1")).toMatchObject({
    sourceCount: 2,
    availableSourceCount: 2,
    properties: "24 bit · 48 kHz",
  });
  expect(positions.get("north-t1")).not.toHaveProperty("hasAudio");
  expect(positions.get("north-t9")).toMatchObject({
    sourceCount: 0,
    availableSourceCount: 0,
    properties: "—",
  });
});
