import { expect, it } from "vitest";
import {
  originalArtists,
  originalFiles,
  originalReleases,
} from "./catalogData";
import { libraryCatalogAlbumResults } from "./LibraryCatalogRows";

const albumRows: Parameters<typeof libraryCatalogAlbumResults>[0] = {
  locale: "en",
  artists: originalArtists,
  releases: originalReleases,
  hasAudio: () => false,
  files: originalFiles,
  expanded: "north",
};

it("describes expanded album positions with selected-source facts", () => {
  const model = libraryCatalogAlbumResults(albumRows);

  if (model.detail?.kind !== "positions")
    throw new Error("Expected expanded album positions");
  const positions = new Map(
    model.detail.positions.map((position) => [position.id, position]),
  );

  expect(positions.get("north-t1")).toMatchObject({
    sourceCount: 2,
    availableSourceCount: 2,
    audio: { bitsPerSample: 24, sampleRateHz: 48000 },
  });
  expect(positions.get("north-t1")).not.toHaveProperty("hasAudio");
  expect(positions.get("north-t9")).toMatchObject({
    sourceCount: 0,
    availableSourceCount: 0,
    audio: null,
  });
});

it("reads details only for the album requested by the UI", () => {
  const closed = libraryCatalogAlbumResults({ ...albumRows, expanded: null });
  const opened = libraryCatalogAlbumResults(albumRows);

  expect(closed.detail).toBeNull();
  expect(opened.detail).toMatchObject({ kind: "positions" });
  expect(opened).not.toHaveProperty("expandedId");
  expect(opened).not.toHaveProperty("onToggleExpanded");
});
