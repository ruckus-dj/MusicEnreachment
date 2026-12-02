import { QueryClient, useQuery } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  dataChangeMatchesQueryKey,
  useLocalDataLiveRefresh,
} from "./dataChanges";

class TestEventSource extends EventTarget {
  static instances: TestEventSource[] = [];
  readonly url: string;
  close = vi.fn();

  constructor(url: string) {
    super();
    this.url = url;
    TestEventSource.instances.push(this);
  }
}

beforeEach(() => {
  vi.useFakeTimers();
  TestEventSource.instances = [];
  vi.stubGlobal("EventSource", TestEventSource);
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function client() {
  return new QueryClient({ defaultOptions: { queries: { retry: false } } });
}

function dataChange(scope: string, id?: string) {
  return new MessageEvent("data-changed", {
    data: JSON.stringify(id ? { scope, id } : { scope }),
  });
}

it("keeps list, object, and count scopes isolated", () => {
  expect(
    dataChangeMatchesQueryKey({ scope: "incoming-list" }, [
      "/api/incoming-groups",
    ]),
  ).toBe(true);
  expect(
    dataChangeMatchesQueryKey({ scope: "incoming-list" }, [
      "/api/incoming-groups",
      "count",
    ]),
  ).toBe(false);
  expect(
    dataChangeMatchesQueryKey({ scope: "incoming-count" }, [
      "/api/incoming-groups",
      "count",
    ]),
  ).toBe(true);
  expect(
    dataChangeMatchesQueryKey({ scope: "incoming-count" }, [
      "/api/incoming-groups",
    ]),
  ).toBe(false);

  expect(
    dataChangeMatchesQueryKey({ scope: "library-release", id: "release-1" }, [
      "/api/library/releases/release-1",
    ]),
  ).toBe(true);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-release", id: "release-1" }, [
      "/api/library/releases/release-2",
    ]),
  ).toBe(false);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-release", id: "release-1" }, [
      "/api/library/positions",
      { limit: 50, release_id: "release-1" },
    ]),
  ).toBe(true);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-artist", id: "artist-1" }, [
      "/api/library/releases",
      { limit: 50, artist_id: "artist-1" },
    ]),
  ).toBe(true);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-artist", id: "artist-1" }, [
      "/api/library/releases",
      { limit: 50, artist_id: "artist-2" },
    ]),
  ).toBe(false);

  expect(
    dataChangeMatchesQueryKey({ scope: "incoming-group", id: "group-1" }, [
      "/api/incoming-groups/group-1/matching",
    ]),
  ).toBe(true);
  expect(
    dataChangeMatchesQueryKey({ scope: "incoming-group", id: "group-1" }, [
      "/api/incoming-groups/group-1/manual-search/operation-1",
    ]),
  ).toBe(false);

  expect(
    dataChangeMatchesQueryKey({ scope: "library-list" }, [
      "/api/library/releases",
      { limit: 50 },
    ]),
  ).toBe(true);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-list" }, [
      "/api/library/releases",
      { limit: 50, artist_id: "artist-1" },
    ]),
  ).toBe(false);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-list" }, [
      "/api/library/positions",
      { limit: 50, release_id: "release-1" },
    ]),
  ).toBe(false);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-list" }, [
      "library-selection-membership",
      ["artist-1"],
      [],
    ]),
  ).toBe(false);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-list" }, [
      "library-selection-membership",
      [],
      [],
    ]),
  ).toBe(true);

  expect(
    dataChangeMatchesQueryKey({ scope: "library-artist", id: "artist-1" }, [
      "library-selection-membership",
      ["artist-1"],
      [],
    ]),
  ).toBe(true);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-artist", id: "artist-1" }, [
      "library-selection-membership",
      ["artist-2"],
      [],
    ]),
  ).toBe(false);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-release", id: "release-1" }, [
      "library-selection-membership",
      [],
      ["release-1"],
    ]),
  ).toBe(true);
  expect(
    dataChangeMatchesQueryKey({ scope: "library-release", id: "release-1" }, [
      "library-selection-membership",
      [],
      ["release-2"],
    ]),
  ).toBe(false);
  expect(
    dataChangeMatchesQueryKey({ scope: "incoming-list" }, [
      "/api/library/releases",
      { limit: 50 },
    ]),
  ).toBe(false);
});

it("coalesces a burst and refetches only the active matching reads", async () => {
  const queryClient = client();
  const library = vi.fn().mockResolvedValue("library");
  const incoming = vi.fn().mockResolvedValue("incoming");
  const count = vi.fn().mockResolvedValue(3);
  const release = vi.fn().mockResolvedValue("release");
  const { unmount } = renderHook(() => {
    useQuery(
      {
        queryKey: ["/api/library/releases", { limit: 50 }],
        queryFn: library,
      },
      queryClient,
    );
    useQuery(
      { queryKey: ["/api/incoming-groups"], queryFn: incoming },
      queryClient,
    );
    useQuery(
      { queryKey: ["/api/incoming-groups", "count"], queryFn: count },
      queryClient,
    );
    useQuery(
      { queryKey: ["/api/library/releases/release-1"], queryFn: release },
      queryClient,
    );
    useLocalDataLiveRefresh(queryClient);
  });
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(library).toHaveBeenCalledTimes(1);
  expect(incoming).toHaveBeenCalledTimes(1);
  expect(count).toHaveBeenCalledTimes(1);
  expect(release).toHaveBeenCalledTimes(1);

  const source = TestEventSource.instances[0];
  if (!source) throw new Error("EventSource was not created");
  source.dispatchEvent(dataChange("incoming-list"));
  source.dispatchEvent(dataChange("incoming-list"));
  source.dispatchEvent(dataChange("incoming-count"));
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(incoming).toHaveBeenCalledTimes(2);
  expect(count).toHaveBeenCalledTimes(2);
  expect(library).toHaveBeenCalledTimes(1);
  expect(release).toHaveBeenCalledTimes(1);

  unmount();
});

it("does not refresh the shell count for an incoming-list signal", async () => {
  const queryClient = client();
  const count = vi.fn().mockResolvedValue(3);
  const { unmount } = renderHook(() => {
    useQuery(
      { queryKey: ["/api/incoming-groups", "count"], queryFn: count },
      queryClient,
    );
    useLocalDataLiveRefresh(queryClient);
  });
  await act(() => vi.advanceTimersByTimeAsync(0));

  const source = TestEventSource.instances[0];
  if (!source) throw new Error("EventSource was not created");
  source.dispatchEvent(dataChange("incoming-list"));
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(count).toHaveBeenCalledTimes(1);

  source.dispatchEvent(dataChange("incoming-count"));
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(count).toHaveBeenCalledTimes(2);

  unmount();
});

it("keeps artist- and release-owned reads out of a global list refresh", async () => {
  const queryClient = client();
  const globalList = vi.fn().mockResolvedValue("global list");
  const artistReleases = vi.fn().mockResolvedValue("artist releases");
  const releasePositions = vi.fn().mockResolvedValue("release positions");
  const { unmount } = renderHook(() => {
    useQuery(
      {
        queryKey: ["/api/library/releases", { limit: 50 }],
        queryFn: globalList,
      },
      queryClient,
    );
    useQuery(
      {
        queryKey: [
          "/api/library/releases",
          { limit: 50, artist_id: "artist-1" },
        ],
        queryFn: artistReleases,
      },
      queryClient,
    );
    useQuery(
      {
        queryKey: [
          "/api/library/positions",
          { limit: 50, release_id: "release-1" },
        ],
        queryFn: releasePositions,
      },
      queryClient,
    );
    useLocalDataLiveRefresh(queryClient);
  });
  await act(() => vi.advanceTimersByTimeAsync(0));

  const source = TestEventSource.instances[0];
  if (!source) throw new Error("EventSource was not created");
  source.dispatchEvent(dataChange("library-list"));
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(globalList).toHaveBeenCalledTimes(2);
  expect(artistReleases).toHaveBeenCalledTimes(1);
  expect(releasePositions).toHaveBeenCalledTimes(1);

  source.dispatchEvent(dataChange("library-artist", "artist-1"));
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(artistReleases).toHaveBeenCalledTimes(2);
  expect(releasePositions).toHaveBeenCalledTimes(1);

  source.dispatchEvent(dataChange("library-release", "release-1"));
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(releasePositions).toHaveBeenCalledTimes(2);

  unmount();
});

it("revalidates every active local read on the first open and after a reconnect", async () => {
  const queryClient = client();
  const library = vi.fn().mockResolvedValue("library");
  const incoming = vi.fn().mockResolvedValue("incoming");
  const count = vi.fn().mockResolvedValue(3);
  const { unmount } = renderHook(() => {
    useQuery(
      {
        queryKey: ["/api/library/releases", { limit: 50 }],
        queryFn: library,
      },
      queryClient,
    );
    useQuery(
      { queryKey: ["/api/incoming-groups"], queryFn: incoming },
      queryClient,
    );
    useQuery(
      { queryKey: ["/api/incoming-groups", "count"], queryFn: count },
      queryClient,
    );
    useLocalDataLiveRefresh(queryClient);
  });
  await act(() => vi.advanceTimersByTimeAsync(0));

  const source = TestEventSource.instances[0];
  if (!source) throw new Error("EventSource was not created");
  source.dispatchEvent(new Event("open"));
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(library).toHaveBeenCalledTimes(2);
  expect(incoming).toHaveBeenCalledTimes(2);
  expect(count).toHaveBeenCalledTimes(2);

  source.dispatchEvent(new Event("error"));
  source.dispatchEvent(new Event("open"));
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(library).toHaveBeenCalledTimes(3);
  expect(incoming).toHaveBeenCalledTimes(3);
  expect(count).toHaveBeenCalledTimes(3);

  unmount();
});

it("closes the startup gap when the first open arrives during an initial GET", async () => {
  const queryClient = client();
  const key = ["/api/library/releases", { limit: 50 }] as const;
  let releaseInitial = () => {};
  let aborted = false;
  let calls = 0;
  const fetch = vi.fn(
    ({ signal }: { signal: AbortSignal }): Promise<string> => {
      calls += 1;
      if (calls === 1) {
        return new Promise<string>((resolve) => {
          signal.addEventListener(
            "abort",
            () => {
              aborted = true;
            },
            { once: true },
          );
          releaseInitial = () => resolve("initial");
        });
      }
      return Promise.resolve("fresh");
    },
  );
  const { unmount } = renderHook(() => {
    useQuery({ queryKey: key, queryFn: fetch }, queryClient);
    useLocalDataLiveRefresh(queryClient);
  });
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(fetch).toHaveBeenCalledTimes(1);

  const source = TestEventSource.instances[0];
  if (!source) throw new Error("EventSource was not created");
  source.dispatchEvent(new Event("open"));
  await act(() => vi.advanceTimersByTimeAsync(250));
  expect(fetch).toHaveBeenCalledTimes(1);
  expect(aborted).toBe(false);

  releaseInitial();
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(aborted).toBe(false);
  expect(fetch).toHaveBeenCalledTimes(2);
  expect(queryClient.getQueryData(key)).toBe("fresh");

  unmount();
});

it("joins an initial GET before reading again for a signal", async () => {
  const queryClient = client();
  const key = ["/api/library/releases", { limit: 50 }] as const;
  let releaseInitial = () => {};
  let aborted = false;
  let calls = 0;
  const fetch = vi.fn(
    ({ signal }: { signal: AbortSignal }): Promise<string> => {
      calls += 1;
      if (calls === 1) {
        return new Promise<string>((resolve) => {
          signal.addEventListener(
            "abort",
            () => {
              aborted = true;
            },
            { once: true },
          );
          releaseInitial = () => resolve("initial");
        });
      }
      return Promise.resolve("fresh");
    },
  );
  const { unmount } = renderHook(() => {
    useQuery({ queryKey: key, queryFn: fetch }, queryClient);
    useLocalDataLiveRefresh(queryClient);
  });
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(fetch).toHaveBeenCalledTimes(1);

  const source = TestEventSource.instances[0];
  if (!source) throw new Error("EventSource was not created");
  source.dispatchEvent(dataChange("library-list"));
  await act(() => vi.advanceTimersByTimeAsync(250));
  expect(fetch).toHaveBeenCalledTimes(1);
  expect(aborted).toBe(false);

  releaseInitial();
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(aborted).toBe(false);
  expect(fetch).toHaveBeenCalledTimes(2);
  expect(queryClient.getQueryData(key)).toBe("fresh");

  unmount();
});

it("joins a background refetch before reading again for a signal", async () => {
  const queryClient = client();
  const key = ["/api/library/releases", { limit: 50 }] as const;
  let releaseBackground = () => {};
  let calls = 0;
  const fetch = vi.fn().mockImplementation(() => {
    calls += 1;
    if (calls === 1) return Promise.resolve("initial");
    if (calls === 2) {
      return new Promise<string>((resolve) => {
        releaseBackground = () => resolve("background");
      });
    }
    return Promise.resolve("fresh");
  });
  const { unmount } = renderHook(() => {
    useQuery({ queryKey: key, queryFn: fetch }, queryClient);
    useLocalDataLiveRefresh(queryClient);
  });
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(fetch).toHaveBeenCalledTimes(1);

  let background: Promise<void>;
  await act(async () => {
    background = queryClient.refetchQueries(
      { queryKey: key, exact: true },
      { cancelRefetch: false },
    );
    await Promise.resolve();
  });
  expect(fetch).toHaveBeenCalledTimes(2);

  const source = TestEventSource.instances[0];
  if (!source) throw new Error("EventSource was not created");
  source.dispatchEvent(dataChange("library-list"));
  await act(() => vi.advanceTimersByTimeAsync(250));
  expect(fetch).toHaveBeenCalledTimes(2);

  releaseBackground();
  await act(async () => {
    await background;
  });
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(fetch).toHaveBeenCalledTimes(3);
  expect(queryClient.getQueryData(key)).toBe("fresh");

  unmount();
});

it("does not lose a change that arrives during an in-flight refresh", async () => {
  const queryClient = client();
  let releaseRefresh = () => {};
  let calls = 0;
  const fetch = vi.fn().mockImplementation(() => {
    calls += 1;
    if (calls === 1) return Promise.resolve("initial");
    if (calls === 2) {
      return new Promise<string>((resolve) => {
        releaseRefresh = () => resolve("first refresh");
      });
    }
    return Promise.resolve("second refresh");
  });
  const { unmount } = renderHook(() => {
    useQuery(
      {
        queryKey: ["/api/library/releases", { limit: 50 }],
        queryFn: fetch,
      },
      queryClient,
    );
    useLocalDataLiveRefresh(queryClient);
  });
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(fetch).toHaveBeenCalledTimes(1);

  const source = TestEventSource.instances[0];
  if (!source) throw new Error("EventSource was not created");
  source.dispatchEvent(new Event("open"));
  source.dispatchEvent(dataChange("library-list"));
  await act(() => vi.advanceTimersByTimeAsync(250));
  expect(fetch).toHaveBeenCalledTimes(2);

  source.dispatchEvent(dataChange("library-list"));
  releaseRefresh();
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(fetch).toHaveBeenCalledTimes(3);
  expect(
    queryClient.getQueryData(["/api/library/releases", { limit: 50 }]),
  ).toBe("second refresh");

  unmount();
});
