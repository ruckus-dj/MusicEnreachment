import { fireEvent, render, screen } from "@testing-library/react";
import { useEffect } from "react";
import { expect, it, vi } from "vitest";
import type { IncomingObserver } from "../incoming/IncomingObservers";
import {
  type ManualSearchModel,
  ManualSearchOutlet,
} from "./ManualSearchOutlet";

type Observation = {
  id: string;
  status: string;
  onMount: (id: string) => void;
  onUpdate: (id: string, status: string) => void;
  onCleanup: (id: string) => void;
};

function useTestObserver({
  id,
  status,
  onMount,
  onUpdate,
  onCleanup,
}: Observation) {
  useEffect(() => {
    onMount(id);
    return () => onCleanup(id);
  }, [id, onMount, onCleanup]);
  useEffect(() => onUpdate(id, status), [id, onUpdate, status]);
}

it.each([
  "direct",
  "lazy",
] as const)("keeps %s search observers mounted by key and cleans up removed observations", (sourceKind) => {
  const onMount = vi.fn();
  const onUpdate = vi.fn();
  const onCleanup = vi.fn();
  const onSearch = vi.fn();
  const observe = (id: string, status = "queued"): IncomingObserver => ({
    key: id,
    useObserver: useTestObserver.bind(null, {
      id,
      status,
      onMount,
      onUpdate,
      onCleanup,
    }),
  });
  const noop = () => {};
  const view = (observers: readonly IncomingObserver[]) => {
    const model: ManualSearchModel = {
      query: "Northern Lines",
      limit: "10",
      offset: 0,
      onQueryChange: noop,
      onLimitChange: noop,
      onSearch,
      onSelectItem: noop,
      onPrevious: noop,
      onNext: noop,
      observers,
    };
    return (
      <ManualSearchOutlet
        locale="en"
        compact
        source={sourceKind === "lazy" ? { useModel: () => model } : model}
      />
    );
  };

  const { rerender, unmount } = render(view([observe("a"), observe("b")]));
  expect(onMount.mock.calls).toEqual([["a"], ["b"]]);
  expect(
    screen.getByRole("textbox", { name: "Search Local and MusicBrainz" }),
  ).toHaveValue("Northern Lines");

  rerender(view([observe("b", "running"), observe("a")]));
  expect(onMount).toHaveBeenCalledTimes(2);
  expect(onCleanup).not.toHaveBeenCalled();
  expect(onUpdate).toHaveBeenLastCalledWith("b", "running");

  rerender(view([observe("b", "running"), observe("c")]));
  expect(onMount.mock.calls).toEqual([["a"], ["b"], ["c"]]);
  expect(onCleanup.mock.calls).toEqual([["a"]]);
  expect(onSearch).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Search" }));
  expect(onSearch).toHaveBeenCalledTimes(1);

  unmount();
  expect(onCleanup.mock.calls).toEqual([["a"], ["b"], ["c"]]);
});
