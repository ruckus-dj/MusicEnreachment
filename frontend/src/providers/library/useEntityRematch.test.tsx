import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useEntityRematch } from "./useEntityRematch";

const old = "11111111-1111-4111-8111-111111111111";
const target = "22222222-2222-4222-8222-222222222222";
const candidate = {
  local_id: "local",
  old_mbid: old,
  target_mbid: target,
  label: "Exact name",
  preview_digest: "digest",
};

afterEach(() => vi.unstubAllGlobals());

it("confirms only the verified candidate and refreshes the binding", async () => {
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce({
      status: 202,
      text: async () => JSON.stringify({ id: "op", state: "succeeded" }),
    })
    .mockResolvedValueOnce({
      status: 200,
      text: async () => JSON.stringify(candidate),
    })
    .mockResolvedValueOnce({ status: 204 });
  vi.stubGlobal("fetch", fetcher);
  const refresh = vi.fn();
  const { result } = renderHook(() =>
    useEntityRematch("artist", "local", old, "en", refresh),
  );
  act(() => result.current?.onChange(target));
  act(() => result.current?.onLoad());
  await waitFor(() =>
    expect(result.current?.candidate).toEqual({
      label: "Exact name",
      mbid: target,
    }),
  );
  act(() => result.current?.onConfirm());
  await waitFor(() => expect(refresh).toHaveBeenCalledOnce());
  expect(fetcher.mock.calls[0][0]).toBe(
    "/api/library/musicbrainz/rematch/artist/local/lookup",
  );
  expect(JSON.parse(fetcher.mock.calls[0][1].body)).toEqual({
    old_mbid: old,
    target_mbid: target,
  });
  expect(fetcher.mock.calls[1][0]).toBe(
    `/api/library/musicbrainz/rematch/artist/local/candidate?old_mbid=${old}&target_mbid=${target}`,
  );
  expect(fetcher.mock.calls[2][0]).toBe(
    "/api/library/musicbrainz/rematch/artist/local/confirm",
  );
  expect(JSON.parse(fetcher.mock.calls[2][1].body)).toEqual({
    old_mbid: old,
    target_mbid: target,
    preview_digest: "digest",
  });
});

it("masks a late candidate when the local scope changes", async () => {
  let resolve!: (value: unknown) => void;
  const pending = new Promise((done) => {
    resolve = done;
  });
  vi.stubGlobal(
    "fetch",
    vi
      .fn()
      .mockResolvedValueOnce({
        status: 202,
        text: async () => JSON.stringify({ id: "op", state: "succeeded" }),
      })
      .mockReturnValueOnce(pending),
  );
  const { result, rerender } = renderHook(
    ({ localId }) => useEntityRematch("recording", localId, old, "ru", vi.fn()),
    { initialProps: { localId: "local" } },
  );
  act(() => result.current?.onChange(target));
  act(() => result.current?.onLoad());
  await waitFor(() => expect(fetch).toHaveBeenCalledTimes(2));
  rerender({ localId: "other" });
  await act(async () => {
    resolve({ status: 200, text: async () => JSON.stringify(candidate) });
    await pending;
  });
  expect(result.current?.candidate).toBeUndefined();
  expect(result.current?.input).toBe("");
});
