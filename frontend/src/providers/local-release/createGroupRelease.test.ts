import { act, fireEvent, render, renderHook } from "@testing-library/react";
import { createElement } from "react";
import { expect, it, onTestFinished, vi } from "vitest";
import type { IncomingFileResponse } from "../../api/generated/client.schemas";
import { LocalReleaseForm } from "../../ui/features/local-release/LocalReleaseForm";
import {
  GroupRevisionConflict,
  type LocalReleaseDraft,
} from "../../ui/features/local-release/localReleaseFormModel";
import { useLocalReleaseForm } from "../../ui/features/local-release/useLocalReleaseForm";
import { releaseDraftToWrite } from "../local-catalog/ownCatalogModel";
import {
  createGroupReleaseOwner,
  prepareGroupRelease,
} from "./createGroupRelease";

vi.mock(
  "../../ui/features/local-release/LocalReleaseGenreCatalogOutlet",
  () => ({
    LocalReleaseGenreCatalogOutlet: () => null,
  }),
);

const group = {
  id: "group",
  revision: "original",
  members: ["a", "b"],
  manual: false,
  diagnostics: null,
  unready_members: null,
};
const files: IncomingFileResponse[] = [
  {
    variant_id: "b",
    capture_analysis_id: "second",
    capture_identity: "b",
    tags: { ALBUM: ["Night"], DATE: ["2025"], TRACKNUMBER: ["3"] },
    display_tags: { TRACKNUMBER: ["1"] },
    locations: [
      {
        relative_path: "disc/Dawn.flac",
        configured_path: "",
        inventory_path: "",
        root_id: "root",
        location_id: "second",
        mtime: "",
        size_bytes: 1,
        technical_identity: "",
        work_id: "",
      },
    ],
  },
  {
    variant_id: "a",
    capture_analysis_id: "first",
    capture_identity: "a",
    tags: {
      ALBUM_ARTIST: ["Duo"],
      TITLE: ["Raw"],
      TRACKNUMBER: ["2"],
      ARTIST: ["Guest, Jr.", "Duo"],
    },
    display_tags: { TITLE: ["Dusk"] },
    locations: null,
  },
];

const draft: LocalReleaseDraft = {
  title: "Night live",
  release_group_title: "Night",
  groupArtist: "Duo",
  artistIds: [],
  genres: [],
  tracks: [],
};

it("rebuilds ordered tracks from partial tags and file names after edits", () => {
  const [first] = prepareGroupRelease(group, files, 3).initial.tracks ?? [];
  first.titleOverride = "Discarded";
  const tagged = structuredClone(files);
  tagged[0].tags = {
    ...tagged[0].tags,
    ARTISTS: ["  "],
    ARTIST: ["A feat. B, C", " D "],
  };
  tagged[1].display_tags = { ARTISTS: [" Duo ", "", "Guest, Jr."] };
  expect(prepareGroupRelease(group, tagged, 3).initial.tracks).toMatchObject([
    { id: "b", sourceArtists: ["A feat. B, C", "D"] },
    { id: "a", sourceArtists: ["Duo", "Guest, Jr."] },
  ]);
  expect(prepareGroupRelease(group, files, 3).initial).toMatchObject({
    title: "Night",
    artist: "Duo",
    editionDetails: { release_date: "2025" },
    tracks: [
      { id: "b", titleOverride: "Dawn", sourceArtists: ["Duo"] },
      { id: "a", titleOverride: "Dusk", sourceArtists: ["Guest, Jr.", "Duo"] },
    ],
  });
});

it("rejects duplicate members and duplicate assignments before sending", async () => {
  expect(() =>
    prepareGroupRelease({ ...group, members: ["a", "a"] }, files, 3),
  ).toThrow(GroupRevisionConflict);
  const prepared = prepareGroupRelease(group, files, 3);
  const [first] = prepared.initial.tracks ?? [];
  const send = vi.fn();
  await expect(
    createGroupReleaseOwner().command(prepared)(
      { ...draft, tracks: [first, first] },
      prepared,
      send,
    ),
  ).rejects.toBeInstanceOf(GroupRevisionConflict);
  expect(send).not.toHaveBeenCalled();
});

it("keeps the edited duplicate artist input mounted when its neighbor is cleared or removed", async () => {
  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
  onTestFinished(() => {
    vi.unstubAllGlobals();
  });
  const initialValues = prepareGroupRelease(group, files, 3).initial;
  const [track] = initialValues.tracks ?? [];
  initialValues.tracks = [{ ...track, sourceArtists: ["Duo", "Duo"] }];
  const onSave = vi.fn<(draft: LocalReleaseDraft) => void>();
  let form: ReturnType<typeof useLocalReleaseForm>;
  function Editor() {
    form = useLocalReleaseForm({ fromGroup: true, initialValues, onSave });
    return createElement(LocalReleaseForm, {
      form,
      fromGroup: true,
      locale: "en",
      heading: "Release",
      artists: [],
      recordings: [],
      findArtists: vi.fn(),
      findRecordings: vi.fn(),
      saveArtist: vi.fn(),
      saveRecording: vi.fn(),
    });
  }
  const view = render(createElement(Editor));
  act(() => form.setEditId(track.id));
  const first = view.getByLabelText("Artist 1");
  const second = view.getByLabelText("Artist 2");
  fireEvent.change(second, { target: { value: "Solo" } });
  fireEvent.change(first, { target: { value: "" } });
  expect(view.getByDisplayValue("Solo")).toBe(second);
  fireEvent.click(view.getByRole("button", { name: "Remove artist 1" }));
  expect(view.getByDisplayValue("Solo")).toBe(second);
  fireEvent.click(view.getByRole("button", { name: "Add artist" }));
  fireEvent.change(view.getByLabelText("Artist 2"), {
    target: { value: "New, Jr." },
  });
  fireEvent.click(view.getByRole("button", { name: "Move artist down 1" }));
  expect(view.getByLabelText("Artist 2")).toBe(second);
  expect(
    view.getByRole("button", { name: "Move artist down 2" }),
  ).toBeDisabled();
  await act(() => form.save());
  expect(onSave.mock.calls[0][0].tracks[0].sourceArtists).toEqual([
    "New, Jr.",
    "Solo",
  ]);
  fireEvent.click(view.getByRole("button", { name: "Move artist up 2" }));
  expect(view.getByLabelText("Artist 1")).toBe(second);
  fireEvent.click(view.getByRole("button", { name: "Remove artist 2" }));
  expect(view.getByDisplayValue("Solo")).toBe(second);
  await act(() => form.save());
  expect(onSave.mock.calls[1][0].tracks[0].sourceArtists).toEqual(["Solo"]);
  view.unmount();

  const standalone = renderHook(() =>
    useLocalReleaseForm({ initialValues: { title: "Night" }, onSave }),
  );
  act(() => standalone.result.current.add({ id: "song", provider: "Local" }));
  await act(() => standalone.result.current.save());
  const saved = onSave.mock.calls[2][0];
  const id = saved.tracks[0].id;
  expect(id).toMatch(
    /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
  );
  expect(releaseDraftToWrite(undefined, saved, new Map()).tracks).toEqual([
    { id, recording_id: "song" },
  ]);
  standalone.unmount();
});

it("replays reordered edits with the original request and revisions after a lost reply", async () => {
  const location = files[0].locations?.[0];
  if (!location) throw new Error("Missing probe location");
  const prepared = prepareGroupRelease(
    group,
    files,
    3,
    (rootId, locationId) => ({
      ...location,
      root_id: rootId,
      location_id: locationId,
      media_variant_id: files[0].variant_id,
      analysis_state: "analyzed",
      probe_status: "audio",
      matching_eligible: true,
      root: { status: "available", stale: false },
      staged_artifact: {
        state: "unknown",
        requested_steps: null,
        requested_steps_known: false,
      },
      steps: null,
      result: {
        analysis_policy_version: 1,
        applied_operation_id: "probe",
        container: { duration_ms: 90500 },
        ffprobe_version: "test",
        inspected_at: "2026-01-01T00:00:00Z",
        raw_json: {},
        streams: null,
        tags: {},
      },
    }),
  );
  const owner = createGroupReleaseOwner();
  const save = owner.command(prepared);
  const onSave = vi.fn<(draft: LocalReleaseDraft) => void>();
  const form = renderHook(() =>
    useLocalReleaseForm({
      fromGroup: true,
      initialValues: prepared.initial,
      onSave,
    }),
  );
  act(() => {
    const [b, a] = form.result.current.positions;
    form.result.current.changeSourceArtist(
      a,
      a.sourceArtists[1].key,
      "Solo, Sr.",
    );
    expect(b.durationOverrideMs).toBe(90500);
    form.result.current.change(a.id, { durationInput: "0:12" });
    form.result.current.change(b.id, {
      titleOverride: "Sunrise",
      durationInput: "",
    });
    form.result.current.move(1, 0);
    form.result.current.setEdition("Night live");
  });
  await act(() => form.result.current.save());
  const [[edited]] = onSave.mock.calls;
  const send = vi
    .fn<Parameters<typeof save>[2]>()
    .mockRejectedValueOnce(new Error("lost reply"))
    .mockRejectedValueOnce(new Error("lost retry reply"))
    .mockResolvedValueOnce({ kind: "accepted", releaseId: "release" });
  await expect(save(edited, prepared, send)).rejects.toMatchObject({
    outcomeUncertain: true,
  });
  form.unmount();
  const originalDraft = structuredClone(edited);
  edited.tracks[1].titleOverride = "Changed after submission";
  const other = prepareGroupRelease({ ...group, id: "other" }, files, 3);
  expect(owner.recover(other.groupId)).toBeUndefined();
  await expect(save(originalDraft, other, send)).rejects.toBeInstanceOf(
    GroupRevisionConflict,
  );
  const sendOther = vi
    .fn<Parameters<typeof save>[2]>()
    .mockRejectedValueOnce(new Error("other lost reply"))
    .mockResolvedValueOnce({ kind: "accepted", releaseId: "other release" });
  await expect(
    owner.command(other)(originalDraft, other, sendOther),
  ).rejects.toMatchObject({ outcomeUncertain: true });
  expect(owner.recover(other.groupId)?.prepared.groupId).toBe(other.groupId);
  await expect(
    owner.command(other)(originalDraft, undefined, sendOther),
  ).resolves.toBe("other release");

  const restored = owner.recover(group.id);
  if (!restored) throw new Error("Missing pending release");
  expect(restored.draft).toStrictEqual(originalDraft);
  expect(restored.prepared).toEqual(prepared);
  const retrySave = owner.command(restored.prepared);
  await expect(retrySave(edited, undefined, send)).rejects.toMatchObject({
    outcomeUncertain: true,
  });
  expect(send).toHaveBeenCalledTimes(1);
  const current = prepareGroupRelease({ ...group, revision: "new" }, files, 4);
  await expect(retrySave(restored.draft, current, send)).rejects.toMatchObject({
    outcomeUncertain: true,
  });

  await expect(
    Promise.all([
      save(originalDraft, current, send),
      retrySave(restored.draft, current, send),
    ]),
  ).resolves.toEqual(["release", "release"]);
  expect(owner.recover(group.id)).toBeUndefined();
  await expect(save(originalDraft, prepared, send)).resolves.toBe("release");
  expect(send).toHaveBeenCalledTimes(3);
  const [[original], [retry], [replay]] = send.mock.calls;
  expect(original).toMatchObject({
    request_id: expect.stringMatching(/.+/),
    expected_group_revision: "original",
    expected_authority_revision: 3,
    title: "Night live",
    tracks: [
      {
        file_member_id: "a",
        title: "Dusk",
        artists: ["Guest, Jr.", "Solo, Sr."],
        duration_ms: 12000,
      },
      {
        file_member_id: "b",
        title: "Sunrise",
        artists: ["Duo"],
      },
    ],
  });
  expect(original.tracks[1]).not.toHaveProperty("duration_ms");
  expect(retry).toStrictEqual(original);
  expect(replay).toStrictEqual(original);

  send.mockResolvedValueOnce({ kind: "accepted", releaseId: "new release" });
  await expect(owner.command(current)(edited, current, send)).resolves.toBe(
    "new release",
  );
  const [next] = send.mock.calls[3];
  expect(next.request_id).not.toBe(original.request_id);
  expect(next).toMatchObject({
    expected_group_revision: "new",
    expected_authority_revision: 4,
  });
});
