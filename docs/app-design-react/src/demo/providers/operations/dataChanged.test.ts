import { expect, it, vi } from "vitest";
import { parseMeloTroveRoute } from "../../../ui/app/MeloTroveRoute";
import {
  createIncomingState,
  type IncomingGroup,
} from "../incoming/incomingModel";
import { originalArtists, originalReleases } from "../library/catalogData";
import {
  createDemoDataChangedStream,
  demoDataChanged,
  demoDataChangedAppliesToRoute,
  mergeDemoLibraryReleases,
  replaceDemoIncomingGroup,
  replaceDemoIncomingGroups,
  replaceDemoLibraryArtist,
  replaceDemoLibraryRelease,
  retainDemoSelectedTracks,
} from "./dataChanged";

function draftGroup(group: IncomingGroup): IncomingGroup {
  return {
    ...group,
    drafts: {
      "p-north": {
        "p-north-t1": {
          sourceIds: ["north-f1"],
          selectedSourceId: "north-f1",
          sourceMeta: {
            "north-f1": { method: "Авто", confidence: "high" },
          },
          method: "Авто",
          confidence: "high",
          providerTrackId: "p-north-t1",
          included: true,
        },
      },
    },
  };
}

it("merges a targeted artist and release read without replacing other entries", () => {
  const artist = { ...originalArtists[0], name: "Updated artist" };
  const artists = replaceDemoLibraryArtist(originalArtists, artist);
  expect(artists.find((item) => item.id === artist.id)?.name).toBe(
    "Updated artist",
  );
  expect(artists.find((item) => item.id === originalArtists[1].id)).toBe(
    originalArtists[1],
  );

  const release = { ...originalReleases[0], title: "Updated release" };
  const releases = mergeDemoLibraryReleases(originalReleases, [release]);
  expect(releases.find((item) => item.id === release.id)?.title).toBe(
    "Updated release",
  );
  expect(releases.find((item) => item.id === originalReleases[1].id)).toBe(
    originalReleases[1],
  );
});

it("applies one exact release snapshot and appends a new edition", () => {
  const current = originalReleases;
  const replacement = { ...originalReleases[0], title: "Replacement" };
  expect(replaceDemoLibraryRelease(current, replacement)[0]?.title).toBe(
    "Replacement",
  );
  const added = { ...originalReleases[0], id: "added-release" };
  expect(replaceDemoLibraryRelease(current, added).at(-1)?.id).toBe(
    "added-release",
  );
});

it("retains selected positions that still exist", () => {
  const selected = new Set(["north-t1", "removed-track"]);
  const retained = retainDemoSelectedTracks(selected, originalReleases);
  expect(retained.has("north-t1")).toBe(true);
  expect(retained.has("removed-track")).toBe(false);
});

it("keeps local drafts while replacing the incoming list and selection", () => {
  const current = createIncomingState();
  const north = current.groups.find((group) => group.id === "north");
  if (!north) throw new Error("Missing north group");
  current.groups = current.groups.map((group) =>
    group.id === "north" ? draftGroup(group) : group,
  );
  const retainedDrafts = structuredClone(
    current.groups.find((group) => group.id === "north")?.drafts,
  );
  current.notice = "Retained notice";

  const groups = current.groups.map((group) =>
    group.id === "north"
      ? { ...group, title: "Updated north", drafts: {} }
      : group,
  );
  const next = replaceDemoIncomingGroups(current, groups);

  expect(next.groups.find((group) => group.id === "north")?.title).toBe(
    "Updated north",
  );
  expect(next.groups.find((group) => group.id === "north")?.drafts).toEqual(
    retainedDrafts,
  );
  expect(next.groupId).toBe("north");
  expect(next.notice).toBe("Retained notice");
});

it("replaces one incoming group and retains only its own drafts", () => {
  const current = createIncomingState();
  current.groups = current.groups.map((group) =>
    group.id === "north" ? draftGroup(group) : group,
  );
  const retainedDrafts = structuredClone(
    current.groups.find((group) => group.id === "north")?.drafts,
  );
  const north = current.groups.find((group) => group.id === "north");
  const hours = current.groups.find((group) => group.id === "hours");
  if (!north || !hours) throw new Error("Missing fixture groups");

  const next = replaceDemoIncomingGroup(current, {
    ...north,
    title: "Updated north",
    drafts: {},
  });

  expect(next.groups.find((group) => group.id === "north")?.title).toBe(
    "Updated north",
  );
  expect(next.groups.find((group) => group.id === "north")?.drafts).toEqual(
    retainedDrafts,
  );
  expect(next.groups.find((group) => group.id === "hours")).toBe(hours);
});

it("applies only the scope of the open route", () => {
  const library = parseMeloTroveRoute("#/library");
  const artist = parseMeloTroveRoute("#/library/artists/mira");
  const release = parseMeloTroveRoute("#/library/releases/north");
  const incoming = parseMeloTroveRoute("#/incoming-groups");
  const publication = parseMeloTroveRoute("#/incoming-groups?tab=publication");
  const matching = parseMeloTroveRoute("#/incoming-groups/north/matching");

  expect(
    demoDataChangedAppliesToRoute(
      demoDataChanged.libraryList(originalArtists, originalReleases),
      library,
    ),
  ).toBe(true);
  expect(
    demoDataChangedAppliesToRoute(
      demoDataChanged.libraryRelease("north", originalReleases[0]),
      library,
    ),
  ).toBe(false);
  expect(
    demoDataChangedAppliesToRoute(
      demoDataChanged.libraryArtist(
        "mira",
        originalArtists[0],
        originalReleases,
      ),
      artist,
    ),
  ).toBe(true);
  expect(
    demoDataChangedAppliesToRoute(
      demoDataChanged.libraryArtist(
        "arden",
        originalArtists[0],
        originalReleases,
      ),
      artist,
    ),
  ).toBe(false);
  expect(
    demoDataChangedAppliesToRoute(
      demoDataChanged.libraryRelease("north", originalReleases[0]),
      release,
    ),
  ).toBe(true);
  expect(
    demoDataChangedAppliesToRoute(
      demoDataChanged.libraryList(originalArtists, originalReleases),
      publication,
    ),
  ).toBe(true);
  expect(
    demoDataChangedAppliesToRoute(
      demoDataChanged.libraryRelease("north", originalReleases[0]),
      publication,
    ),
  ).toBe(true);
  expect(
    demoDataChangedAppliesToRoute(
      demoDataChanged.incomingList(createIncomingState().groups),
      incoming,
    ),
  ).toBe(true);
  expect(
    demoDataChangedAppliesToRoute(
      demoDataChanged.incomingList(createIncomingState().groups),
      matching,
    ),
  ).toBe(false);
  expect(
    demoDataChangedAppliesToRoute(
      demoDataChanged.incomingGroup("north", createIncomingState().groups[0]),
      matching,
    ),
  ).toBe(true);
  expect(
    demoDataChangedAppliesToRoute(demoDataChanged.incomingCount(42), library),
  ).toBe(true);
});

it("models a signal, a suppressed disconnected publish, and a reconnect read", () => {
  const read = vi.fn((scope: string) =>
    scope === "all"
      ? demoDataChanged.all({
          artists: originalArtists,
          releases: originalReleases,
          groups: createIncomingState().groups,
          count: 3,
        })
      : demoDataChanged.libraryList(originalArtists, originalReleases),
  );
  const stream = createDemoDataChangedStream(read);
  const listener = vi.fn();
  const unsubscribe = stream.subscribe(listener);

  stream.publish("library-list");
  expect(listener).toHaveBeenCalledWith("library-list");

  stream.disconnect();
  stream.publish("library-list");
  expect(listener).toHaveBeenCalledTimes(1);

  stream.reconnect();
  expect(listener).toHaveBeenLastCalledWith("all");

  unsubscribe();
  stream.publish("incoming-count");
  expect(listener).toHaveBeenCalledTimes(2);
});
