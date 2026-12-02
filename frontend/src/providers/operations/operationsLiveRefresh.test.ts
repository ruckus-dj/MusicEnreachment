import { QueryClient, useQuery } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useOperationsLiveRefresh } from "./operationsLiveRefresh";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("keeps a wake-up during an in-flight read without polling or parallel reads", async () => {
  vi.useFakeTimers();
  const stream = new EventTarget();
  vi.stubGlobal(
    "EventSource",
    class {
      addEventListener = stream.addEventListener.bind(stream);
      removeEventListener = stream.removeEventListener.bind(stream);
      close() {}
    },
  );
  const queryClient = new QueryClient();
  const pipelineKey = ["pipeline"];
  let releaseInitial = () => {};
  const initial = new Promise<string>((resolve) => {
    releaseInitial = () => resolve("older snapshot");
  });
  const fetchPipeline = vi
    .fn()
    .mockReturnValueOnce(initial)
    .mockResolvedValue("fresh snapshot");
  const { unmount } = renderHook(() => {
    useQuery({ queryKey: pipelineKey, queryFn: fetchPipeline }, queryClient);
    useOperationsLiveRefresh(queryClient, ["operations"], pipelineKey);
  });

  stream.dispatchEvent(new Event("pipeline-changed"));
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(fetchPipeline).toHaveBeenCalledTimes(1);
  releaseInitial();
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(fetchPipeline).toHaveBeenCalledTimes(2);
  expect(queryClient.getQueryData(pipelineKey)).toBe("fresh snapshot");

  await act(() => vi.advanceTimersByTimeAsync(60_000));
  expect(fetchPipeline).toHaveBeenCalledTimes(2);
  stream.dispatchEvent(new Event("pipeline-changed"));
  unmount();
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(fetchPipeline).toHaveBeenCalledTimes(2);
});
