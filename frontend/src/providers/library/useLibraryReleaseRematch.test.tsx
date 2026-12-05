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
  positions: [{ id: "position", title: "Song" }],
  onConfirmed: vi.fn(),
};

beforeEach(() => {
  vi.clearAllMocks();
  api.start.mockResolvedValue({
    status: 202,
    data: { id: "operation", state: "succeeded" },
  });
  api.candidate.mockResolvedValue({
    status: 200,
    data: {
      local_id: "release",
      old_mbid: old,
      target_mbid: target,
      positions: [
        {
          position_id: "position",
          medium: 1,
          position: 1,
          compatible_target_track_id: "track",
        },
      ],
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
  api.preview.mockResolvedValue({
    status: 200,
    data: { preview_digest: "digest" },
  });
  api.confirm.mockResolvedValue({ status: 204 });
});

it("loads an exact candidate, previews an explicit selection, and confirms the same evidence", async () => {
  const { result } = renderHook(() => useLibraryReleaseRematch(input));
  act(() => result.current?.onCandidateChange(target));
  act(() => result.current?.onLoad());
  await waitFor(() => expect(result.current?.positions).toHaveLength(1));
  expect(result.current?.positions?.[0].choices[0].id).toBe("track");
  act(() => result.current?.onSelect("position", "track"));
  act(() => result.current?.onPreview());
  await waitFor(() => expect(result.current?.preview).not.toBeNull());
  act(() => result.current?.onConfirm());
  await waitFor(() => expect(input.onConfirmed).toHaveBeenCalledOnce());
  expect(api.confirm).toHaveBeenCalledWith(
    "release",
    expect.objectContaining({
      old_mbid: old,
      target_mbid: target,
      preview_digest: "digest",
      assignments: [{ position_id: "position", target_track_id: "track" }],
    }),
    expect.anything(),
  );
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
    data: { id: "operation", state: "running" },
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
