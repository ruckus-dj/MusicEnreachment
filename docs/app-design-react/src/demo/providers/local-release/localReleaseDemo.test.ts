import { expect, it, onTestFinished, vi } from "vitest";
import { incomingGroupPlan } from "../../../test/incomingGroupPlan";
import { GroupRevisionConflict } from "../../../ui/features/local-release/localReleaseFormModel";
import {
  appendDemoLocalRecord,
  findDemoRecordings,
  newDemoLocalRecord,
  selectDemoRelease,
} from "../../fixtures/localReleaseDemo";
import {
  createIncomingState,
  getDraft,
  type IncomingState,
  incomingFixtures,
} from "../incoming/incomingModel";
import { createLocalProviderState } from "../local-catalog/localProviderModel";
import { groupReleaseCommand, prepareGroupRelease } from "./createGroupRelease";

function groupById(state: IncomingState, id: string) {
  const group = state.groups.find((item) => item.id === id);
  if (!group) throw new Error(`missing incoming group ${id}`);
  return group;
}

it("preserves unrelated publication plans and confirms reordered group sources once", () => {
  const state = createIncomingState();
  const files = structuredClone(incomingFixtures.files);
  const north = groupById(state, "north");
  const hours = groupById(state, "hours");
  getDraft(north, files);
  getDraft(hours, files);
  state.plan = incomingGroupPlan(
    state,
    files,
    incomingFixtures.releases,
    north.id,
  );
  state.inventoryVersion = 7;
  state.selectedTarget = "north-f1";
  state.notice = "previous";
  state.noticeDescriptor = { code: "nothingToPublish" };
  const plan = structuredClone(state.plan);
  const groupsBefore = structuredClone(state.groups);

  const saved = newDemoLocalRecord({
    title: "Small Hours (Local)",
    artistIds: ["arden"],
  });
  const savedTarget = { id: saved.id, title: saved.title ?? "" };
  const next = selectDemoRelease(state, "hours", savedTarget);
  const nextHours = groupById(next, "hours");

  expect(nextHours).toEqual({
    ...hours,
    mode: "provider",
    candidateId: saved.id,
  });
  expect(next.groups.filter((item) => item.id !== "hours")).toEqual(
    groupsBefore.filter((item) => item.id !== "hours"),
  );

  expect(next.groupId).toBe("hours");
  expect(next.selectedTarget).toBeNull();
  expect(next.notice).toBe("");
  expect(next.noticeDescriptor).toBeNull();
  expect(next.uiNotice).toEqual({
    namespace: "library",
    id: "localReleaseSelected",
    params: { title: saved.title },
  });

  expect(next.plan).toEqual(plan);
  expect(next.plan?.groupId).toBe("north");
  expect(next.plan?.target.title).toBe("Northern Lines");
  expect(next.inventoryVersion).toBe(7);

  expect(state.groups).toEqual(groupsBefore);
  expect(state.groupId).toBe("north");
  expect(selectDemoRelease(state, "missing", savedTarget)).toBe(state);

  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
  onTestFinished(() => {
    vi.unstubAllGlobals();
  });
  const [one, two] = hours.fileIds;
  files[one].tags.ARTISTS = [" Guest, Jr. ", "", "Duo"];
  files[one].tags.ARTIST = ["Guest, Jr. feat. Duo"];
  files[two].tags.ARTISTS = [" "];
  files[two].tags.ARTIST = ["A & B", "C"];
  const prepared = prepareGroupRelease(hours, files, incomingFixtures.artists);
  const tracks = [...(prepared.initial.tracks ?? [])].reverse();
  const byFile = new Map(
    tracks.map((track) => [prepared.sources.get(track.id), track]),
  );
  expect(byFile.get(one)?.sourceArtists).toEqual(["Guest, Jr.", "Duo"]);
  expect(byFile.get(two)?.sourceArtists).toEqual(["A & B", "C"]);
  const firstSource = prepared.sources.get(tracks[0].id);
  tracks[0].sourceArtists = ["Guest, Jr.", "Solo"];
  tracks[0].titleOverride = "Edited";
  expect(tracks[0].durationOverrideMs).toBeGreaterThan(0);
  tracks[0].durationOverrideMs = null;
  const command = groupReleaseCommand(state.inventoryVersion);
  const commit = vi.fn<Parameters<typeof command>[1]>();
  const input = {
    groupId: hours.id,
    incoming: state,
    files,
    sources: prepared.sources,
    releases: incomingFixtures.releases,
    localProvider: createLocalProviderState(),
    draft: {
      title: "Test",
      release_group_title: "Test",
      artistIds: [],
      genres: [],
      tracks,
    },
  };
  expect(() => command(input, commit)).toThrow(GroupRevisionConflict);
  expect(commit).not.toHaveBeenCalled();
  const id = command(input, commit);
  expect(command(input, commit)).toBe(id);
  expect(commit).toHaveBeenCalledOnce();
  const [result] = commit.mock.calls[0];
  expect(result.catalog.items.recordings).toContainEqual(
    expect.objectContaining({ title: "Edited", duration_ms: null }),
  );
  const imported = result.library.find((release) => release.id === id);
  expect(imported?.tracks[0].recordingCredits).toMatchObject([
    { creditName: "Guest, Jr.", joinPhrase: ", " },
    { creditName: "Solo", joinPhrase: "" },
  ]);
  expect(result.artists.map((artist) => artist.name)).toEqual(
    expect.arrayContaining(["Guest, Jr.", "Solo"]),
  );
  expect(result.state.plan).toEqual(plan);
  expect(result.state.receipts[0].positions[0]).toMatchObject({
    title: "Edited",
    sourceIds: [firstSource],
  });
  expect(result.state.receipts[0].localCreation?.checkGroupIds).not.toContain(
    hours.id,
  );
  expect(groupById(result.state, hours.id).processed).toBe(true);
  expect(state.groups).toEqual(groupsBefore);
});

it("finds the fixture recordings and appends one catalog kind without touching the other", () => {
  const local = createLocalProviderState();
  const recordings = local.items.recordings;
  const releases = local.items.releases;

  expect(
    findDemoRecordings(recordings, "First Light").map(
      ({ id, provider, title }) => ({ id, provider, title }),
    ),
  ).toEqual([
    { id: "demo-rec-north-1", provider: "MusicBrainz", title: "First Light" },
  ]);
  expect(findDemoRecordings(recordings, "Still Water")).toEqual([
    expect.objectContaining({ provider: "Local", title: "Still Water" }),
  ]);
  expect(findDemoRecordings(recordings, "Unlisted recording")).toEqual([]);

  const localRecording = recordings.find(
    (item) => item.provider === "Local" && item.id === "local-recording-green",
  );
  expect(localRecording).toBeDefined();

  const savedRecording = newDemoLocalRecord({
    title: "First Light",
    artistIds: ["local-artist-vale"],
  });
  const withRecording = appendDemoLocalRecord(
    local,
    "recordings",
    savedRecording,
  );

  expect(withRecording.items.releases).toEqual(releases);
  expect(withRecording.items.recordings).toContainEqual(localRecording);
  expect(
    findDemoRecordings(withRecording.items.recordings, "First Light").map(
      (item) => item.provider,
    ),
  ).toEqual(["MusicBrainz", "Local"]);

  const savedRelease = newDemoLocalRecord({
    title: "First Light",
    artistIds: ["local-artist-vale"],
  });
  const withRelease = appendDemoLocalRecord(
    withRecording,
    "releases",
    savedRelease,
  );

  expect(withRelease.items.recordings).toEqual(withRecording.items.recordings);
  expect(withRelease.items.releases).toEqual([...releases, savedRelease]);
  expect(local.items.recordings).not.toContainEqual(savedRecording);
  expect(local.items.releases).not.toContainEqual(savedRelease);
});
