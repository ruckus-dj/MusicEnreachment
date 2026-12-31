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
  getConfirmLibraryReleaseRematchUrl: (id: string) =>
    `/api/library/releases/${id}/musicbrainz-rematch/confirm`,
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
    data: { preview_digest: "a".repeat(64) },
  });
  api.confirm.mockResolvedValue(new Response(null, { status: 204 }));
  vi.stubGlobal("fetch", api.confirm);
  return () => {
    vi.unstubAllGlobals();
  };
});

it("prefills only suggested matches and confirms a weak compatible track after manual selection", async () => {
  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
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
  api.confirm.mockRejectedValueOnce(new TypeError("Соединение потеряно"));
  const first = result.current;
  act(() => first?.onConfirm());
  await waitFor(() =>
    expect(result.current?.preview?.retryConfirmation).toBe(true),
  );
  act(() => first?.onConfirm());
  expect(api.confirm).toHaveBeenCalledOnce();
  expect(input.onConfirmed).not.toHaveBeenCalled();
  const [url, options] = api.confirm.mock.calls[0];
  expect(url).toBe("/api/library/releases/release/musicbrainz-rematch/confirm");
  expect(options).toMatchObject({
    method: "POST",
    headers: { "Content-Type": "application/json" },
    signal: expect.anything(),
  });
  const command = JSON.parse(options.body);
  expect(command.request_id).toMatch(
    /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
  );
  const retry = result.current;
  act(() => {
    retry?.onConfirm();
    retry?.onConfirm();
  });
  await waitFor(() => expect(input.onConfirmed).toHaveBeenCalledOnce());
  act(() => retry?.onConfirm());
  expect(api.confirm).toHaveBeenCalledTimes(2);
  expect(api.confirm.mock.calls[1]).toStrictEqual([url, options]);
  expect(command).toMatchObject({
    old_mbid: old,
    target_mbid: target,
    preview_digest: "a".repeat(64),
    assignments: [suggested, manual],
  });
  expect(result.current?.positions).toBeNull();
});

it("keeps explicit clears and manual picks only for the same candidate", async () => {
  let generation = 1;
  let releaseVersion = 1;
  let reading = false;
  const { result, rerender } = renderHook((positionId?: string) => {
    const read = generation;
    return useLibraryReleaseRematch({
      ...input,
      positionId,
      releaseVersion,
      reading,
      isCurrent: () => generation === read,
    });
  });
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
  act(() => result.current?.onSelect("weak", "other-track"));
  const rejections = [
    200,
    409,
    502,
    504,
    new DOMException("Cancelled", "AbortError"),
    new SyntaxError("Invalid JSON"),
    new TypeError("Invalid response"),
  ];
  for (const rejection of rejections) {
    act(() => result.current?.onPreview());
    await waitFor(() => expect(result.current?.preview).not.toBeNull());
    const checked = result.current;
    if (typeof rejection === "number") {
      api.confirm.mockResolvedValueOnce(
        new Response("not JSON", { status: rejection }),
      );
    } else if (rejection instanceof TypeError) {
      // A synchronous throw does not represent a rejected Fetch promise.
      api.confirm.mockImplementationOnce(() => {
        throw rejection;
      });
    } else {
      api.confirm.mockRejectedValueOnce(rejection);
    }
    act(() => checked?.onConfirm());
    await waitFor(() => expect(result.current?.error).toBeTruthy());
    expect(result.current?.preview).toBeNull();
    act(() => checked?.onConfirm());
    act(() => result.current?.onConfirm());
    act(() => result.current?.onSelect("weak", "other-track"));
  }
  expect(api.confirm).toHaveBeenCalledTimes(rejections.length);
  expect(input.onConfirmed).not.toHaveBeenCalled();
  act(() => result.current?.onPreview());
  await waitFor(() => expect(result.current?.preview).not.toBeNull());
  const beforeEdit = result.current;
  let loseReply!: (error: Error) => void;
  api.confirm.mockReturnValueOnce(
    new Promise((_, reject) => {
      loseReply = reject;
    }),
  );
  act(() => beforeEdit?.onConfirm());
  generation++;
  reading = true;
  rerender(undefined);
  await act(async () => loseReply(new TypeError("Failed to fetch")));
  expect(result.current?.preview).toBeNull();
  const duringRead = result.current;
  act(() => duringRead?.onConfirm());
  reading = false;
  rerender(undefined);
  expect(result.current?.busy).toBe(false);
  expect(result.current?.preview?.retryConfirmation).toBe(true);
  expect(selections()).toEqual(["track", "other-track"]);
  act(() => duringRead?.onConfirm());
  const lost = result.current;
  generation++;
  rerender(undefined);
  act(() => lost?.onConfirm());
  expect(api.confirm).toHaveBeenCalledTimes(rejections.length + 1);
  act(() => result.current?.onSelect("weak", ""));
  act(() => result.current?.onSelect("weak", "other-track"));
  expect(result.current?.preview).toBeNull();
  act(() => result.current?.onPreview());
  await waitFor(() => expect(result.current?.preview).not.toBeNull());
  act(() => lost?.onConfirm());
  expect(api.confirm).toHaveBeenCalledTimes(rejections.length + 1);
  const previous = result.current;
  releaseVersion++;
  rerender(undefined);
  expect(result.current?.preview).toBeNull();
  expect(result.current?.candidate).toBe("");
  expect(result.current?.positions).toBeNull();
  act(() => previous?.onConfirm());
  expect(api.confirm).toHaveBeenCalledTimes(rejections.length + 1);
  act(() => result.current?.onCandidateChange(next));
  await load(4);
  act(() => result.current?.onSelect("weak", "other-track"));
  act(() => result.current?.onPreview());
  await waitFor(() => expect(result.current?.preview).not.toBeNull());
  const oldScreen = result.current;
  rerender("position");
  rerender(undefined);
  act(() => oldScreen?.onConfirm());
  expect(api.confirm).toHaveBeenCalledTimes(rejections.length + 1);
  act(() => oldScreen?.onLoad());
  expect(api.start).toHaveBeenCalledTimes(4);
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
