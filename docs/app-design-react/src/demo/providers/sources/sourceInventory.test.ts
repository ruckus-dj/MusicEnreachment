import { expect, it } from "vitest";
import { originalFiles, originalReleases } from "../library/catalogData";
import { libraryPositionSourceFacts } from "../library/libraryPositionSourceFacts";
import {
  availableInventorySourceIds,
  removeRootFromInventory,
} from "./sourceInventory";

it("keeps shared variants after one root is removed", () => {
  const next = removeRootFromInventory(
    originalFiles,
    originalReleases,
    "root-inbox",
  );
  expect(next.files["north-f1"].available).toBe(true);
  expect(next.files["north-f1"].locations).toHaveLength(1);
  expect(
    next.releases.find((release) => release.id === "north")?.tracks[0].sourceId,
  ).toBe("north-f1");
  expect(originalFiles["north-f1"].locations).toHaveLength(2);
});

it("clears a final-location source without selecting MP3 or changing current publication", () => {
  const before = originalReleases
    .find((release) => release.id === "north")
    ?.tracks.find((track) => track.id === "north-t3");
  expect(before?.sourceId).toBe("north-f3");
  const next = removeRootFromInventory(
    originalFiles,
    originalReleases,
    "root-library",
  );
  const after = next.releases
    .find((release) => release.id === "north")
    ?.tracks.find((track) => track.id === "north-t3");
  expect(after?.sourceId).toBeNull();
  expect(after?.sourceIds).toEqual(["north-f3-mp3"]);
  expect(after?.published).toEqual(before?.published);
  expect(next.files["north-f3"]).toBeUndefined();
});

it("excludes retained inventory after its root is repointed until a new scan", () => {
  const roots = [
    { id: "root-inbox", path: "/mnt/inbox", available: true },
    { id: "root-library", path: "/mnt/music", available: true },
    {
      id: "root-backup",
      path: "/mnt",
      available: true,
      inventoryPath: "/mnt/backup",
      fixturePath: "/mnt/backup",
      lastSuccessfulScanAt: "2026-09-26T10:20:00.000Z",
    },
  ];

  expect(availableInventorySourceIds(originalFiles, roots)).not.toContain(
    "north-f2",
  );
  expect(availableInventorySourceIds(originalFiles, roots)).toContain(
    "north-f1",
  );

  const rescanned = roots.map((root) =>
    root.id === "root-backup"
      ? { ...root, path: "/mnt/backup", inventoryPath: "/mnt/backup" }
      : root,
  );
  expect(availableInventorySourceIds(originalFiles, rescanned)).toContain(
    "north-f2",
  );

  const northT2 = originalReleases
    .find((release) => release.id === "north")
    ?.tracks.find((track) => track.id === "north-t2");
  if (!northT2) throw new Error("Missing north-t2 fixture");
  expect(
    libraryPositionSourceFacts(
      northT2,
      originalFiles,
      availableInventorySourceIds(originalFiles, roots),
    ).availableSourceCount,
  ).toBe(0);
  expect(
    libraryPositionSourceFacts(
      northT2,
      originalFiles,
      availableInventorySourceIds(originalFiles, rescanned),
    ).availableSourceCount,
  ).toBe(1);
});

it("excludes an otherwise available file on an offline root", () => {
  const roots = [
    { id: "root-inbox", path: "/mnt/inbox", available: true },
    { id: "root-library", path: "/mnt/music", available: true },
    { id: "root-backup", path: "/mnt/backup", available: false },
  ];
  const available = availableInventorySourceIds(originalFiles, roots);

  expect(originalFiles["north-f2"].available).toBe(true);
  expect(available).not.toContain("north-f2");
  expect(available).toContain("north-t1-mp3");
});
