import { act, renderHook, waitFor } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { useLibraryReleaseRematch } from "./useLibraryReleaseRematch";

const api = vi.hoisted(() => ({
  start: vi.fn(),
  candidate: vi.fn(),
  preview: vi.fn(),
  confirm: vi.fn(),
  operation: vi.fn(),
}));
vi.mock("../../api/generated/client", () => ({
  startLibraryReleaseRematchLookup: api.start,
  getLibraryReleaseRematchCandidate: api.candidate,
  previewLibraryReleaseRematch: api.preview,
  confirmLibraryReleaseRematch: api.confirm,
  getOperation: api.operation,
}));
vi.mock("../../api/client/operations", () => ({
  subscribeToOperation: vi.fn(() => () => {}),
}));

const old = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa";
const target = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb";
const input = {
  releaseId: "release",
  oldMBID: old,
  locale: "en" as const,
  website: "https://musicbrainz.org",
  positions: [
    { id: "position", title: "Song" },
    { id: "weak", title: "Another song" },
  ],
  onConfirmed: vi.fn(),
};

const suggested = { position_id: "position", target_track_id: "track" };
const manual = { position_id: "weak", target_track_id: "other-track" };

function mockCandidate(mbid: string) {
  api.start.mockResolvedValue({
    status: 202,
    data: { id: "operation", state: "succeeded", target_mbid: mbid },
  });
  api.candidate.mockResolvedValue({
    status: 200,
    data: {
      local_id: "release",
      old_mbid: old,
      target_mbid: mbid,
      suggested_assignments: [suggested],
      positions: [suggested, manual].map((item, index) => ({
        position_id: item.position_id,
        medium: 1,
        position: index + 1,
        compatible_target_track_id: item.target_track_id,
      })),
      tracks: [suggested, manual].map((item, index) => ({
        target_track_id: item.target_track_id,
        medium: 1,
        position: index + 1,
        track_mbid: `native-${index}`,
        recording_mbid: `recording-${index}`,
      })),
    },
  });
}

beforeEach(() => {
  vi.clearAllMocks();
  mockCandidate(target);
  api.preview.mockResolvedValue({
    status: 200,
    data: { preview_digest: "digest" },
  });
  api.confirm.mockResolvedValue({ status: 204 });
});

it("prefills only suggested matches and confirms a weak compatible track after manual selection", async () => {
  const { result } = renderHook(() => useLibraryReleaseRematch(input));
  const selected = `https://musicbrainz.org/release/${target.toUpperCase()}`;
  act(() => result.current?.onCandidateChange(` ${selected} `));
  act(() => result.current?.onLoad());
  await waitFor(() => expect(result.current?.positions).toHaveLength(2));
  expect(api.start).toHaveBeenCalledWith(
    "release",
    { old_mbid: old, selected_release: selected },
    expect.anything(),
  );
  expect(api.candidate).toHaveBeenCalledWith(
    "release",
    { old_mbid: old, target_mbid: target },
    expect.anything(),
  );
  expect(result.current?.positions?.[0].selectedTargetId).toBe("track");
  expect(result.current?.positions?.[1].selectedTargetId).toBeFalsy();
  expect(result.current?.positions?.[1].choices[0].id).toBe("other-track");
  act(() => result.current?.onPreview());
  expect(api.preview).not.toHaveBeenCalled();
  act(() => result.current?.onSelect("weak", "other-track"));
  act(() => result.current?.onPreview());
  await waitFor(() => expect(result.current?.preview).not.toBeNull());
  expect(api.preview).toHaveBeenCalledWith(
    "release",
    { old_mbid: old, target_mbid: target, assignments: [suggested, manual] },
    expect.anything(),
  );
  act(() => result.current?.onConfirm());
  await waitFor(() => expect(input.onConfirmed).toHaveBeenCalledOnce());
  expect(api.confirm).toHaveBeenCalledWith(
    "release",
    expect.objectContaining({
      old_mbid: old,
      target_mbid: target,
      preview_digest: "digest",
      assignments: [suggested, manual],
    }),
    expect.anything(),
  );
  expect(result.current?.positions).toBeNull();
});

it("keeps explicit clears and manual picks only for the same candidate", async () => {
  const { result, rerender } = renderHook((positionId?: string) =>
    useLibraryReleaseRematch({ ...input, positionId }),
  );
  const selections = () =>
    result.current?.positions?.map((row) => row.selectedTargetId ?? "");
  async function load(count: number) {
    act(() => result.current?.onLoad());
    await waitFor(() => {
      expect(api.candidate).toHaveBeenCalledTimes(count);
      expect(result.current?.busy).toBe(false);
    });
  }
  act(() => result.current?.onCandidateChange(target));
  await load(1);
  expect(selections()).toEqual(["track", ""]);
  act(() => result.current?.onSelect("position", ""));
  act(() => result.current?.onSelect("weak", "other-track"));
  await load(2);
  expect(selections()).toEqual(["", "other-track"]);

  // Keep the choice IDs identical so only the new release invalidates the edits.
  const next = "cccccccc-cccc-4ccc-8ccc-cccccccccccc";
  mockCandidate(next);
  act(() => result.current?.onCandidateChange(next));
  await load(3);
  expect(selections()).toEqual(["track", ""]);
  const oldScreen = result.current;
  rerender("position");
  rerender(undefined);
  act(() => oldScreen?.onLoad());
  expect(api.start).toHaveBeenCalledTimes(3);
  expect(result.current?.candidate).toBe("");
  expect(result.current?.positions).toBeNull();
});

it("does not apply an obsolete candidate response or expose unverified choices", async () => {
  let resolve!: (value: unknown) => void;
  api.candidate.mockImplementationOnce(
    () =>
      new Promise((done) => {
        resolve = done;
      }),
  );
  const { result } = renderHook(() => useLibraryReleaseRematch(input));
  act(() => result.current?.onCandidateChange(target));
  act(() => result.current?.onLoad());
  await waitFor(() => expect(api.candidate).toHaveBeenCalled());
  act(() => result.current?.onCandidateChange("new"));
  await act(async () =>
    resolve({
      status: 200,
      data: {
        local_id: "release",
        old_mbid: old,
        target_mbid: target,
        suggested_assignments: [],
        positions: [],
        tracks: [],
      },
    }),
  );
  expect(result.current?.candidate).toBe("new");
  expect(result.current?.positions).toBeNull();
});

it("does not show a preview on request failure", async () => {
  api.start.mockResolvedValue({ status: 409, data: {} });
  const { result } = renderHook(() => useLibraryReleaseRematch(input));
  act(() => result.current?.onCandidateChange(target));
  act(() => result.current?.onLoad());
  await waitFor(() => expect(result.current?.error).toBeTruthy());
  expect(result.current?.preview).toBeNull();
});

it("reads the operation snapshot before using the candidate and omits unverified targets", async () => {
  api.start.mockResolvedValue({
    status: 202,
    data: { id: "operation", state: "running", target_mbid: target },
  });
  api.operation.mockResolvedValue({
    status: 200,
    data: { id: "operation", state: "succeeded" },
  });
  api.candidate.mockResolvedValue({
    status: 200,
    data: {
      local_id: "release",
      old_mbid: old,
      target_mbid: target,
      suggested_assignments: [],
      positions: [{ position_id: "position", medium: 1, position: 1 }],
      tracks: [
        {
          target_track_id: "track",
          medium: 1,
          position: 1,
          track_mbid: "native",
        },
      ],
    },
  });
  const { result } = renderHook(() => useLibraryReleaseRematch(input));
  act(() => result.current?.onCandidateChange(target));
  act(() => result.current?.onLoad());
  await waitFor(() => expect(result.current?.positions).toHaveLength(1));
  expect(api.operation).toHaveBeenCalledWith(
    "operation",
    expect.objectContaining({ cache: "no-store" }),
  );
  expect(result.current?.positions?.[0].choices).toEqual([]);
  act(() => result.current?.onSelect("position", "track"));
  act(() => result.current?.onPreview());
  expect(api.preview).not.toHaveBeenCalled();
});
