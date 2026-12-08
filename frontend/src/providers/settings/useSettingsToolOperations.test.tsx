import { act, renderHook } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { subscribeToOperation } from "../../api/client/operations";
import { getOperation } from "../../api/generated/client";
import type { OperationResponse } from "../../api/generated/client.schemas";
import { useSettingsToolOperations } from "./useSettingsToolOperations";

vi.mock("../../api/client/operations", () => ({
  subscribeToOperation: vi.fn(),
}));
vi.mock("../../api/generated/client", () => ({
  getOperation: vi.fn(),
}));

function operation(id: string): OperationResponse {
  return {
    id,
    kind: "install",
    state: "running",
    stage: "download",
    bytes_completed: 0,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:01Z",
  };
}

it("keeps each active follower by ID and disposes completed or unmounted followers", async () => {
  const first = operation("first");
  const second = operation("second");
  const completed = {
    ...first,
    state: "succeeded",
    updated_at: "2026-01-01T00:00:02Z",
  };
  const stops = { first: vi.fn(), second: vi.fn() };
  const onSnapshot = vi.fn();
  vi.mocked(getOperation).mockImplementation(async (id) => ({
    status: 200,
    data: id === first.id ? first : second,
    headers: new Headers(),
  }));
  vi.mocked(subscribeToOperation).mockImplementation((id) =>
    id === first.id ? stops.first : stops.second,
  );
  const hook = renderHook(
    ({ operations }) => useSettingsToolOperations(true, operations, onSnapshot),
    { initialProps: { operations: [first, second] } },
  );
  await act(async () => {});
  expect(getOperation).toHaveBeenCalledTimes(2);
  expect(onSnapshot).not.toHaveBeenCalled();

  const firstSubscription = vi.mocked(subscribeToOperation).mock.calls[0];
  if (!firstSubscription) throw new Error("Missing first subscription");
  act(() => firstSubscription[1](completed));
  expect(onSnapshot).toHaveBeenCalledExactlyOnceWith(completed);

  hook.rerender({ operations: [second, completed] });
  expect(stops.first).toHaveBeenCalledOnce();
  expect(stops.second).not.toHaveBeenCalled();
  expect(subscribeToOperation).toHaveBeenCalledTimes(2);
  act(() => firstSubscription[1](completed));
  expect(onSnapshot).toHaveBeenCalledTimes(1);

  hook.unmount();
  expect(stops.second).toHaveBeenCalledOnce();
});
