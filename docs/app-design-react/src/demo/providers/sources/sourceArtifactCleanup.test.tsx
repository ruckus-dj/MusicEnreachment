import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { SourceArtifactCleanupView } from "../../../ui/features/sources/SourceArtifactCleanupView";
import { initialSourceRoots } from "./SourcesScreen";
import {
  sourceArtifactCleanupDemoModel,
  useSourceArtifactCleanupDemoExecution,
} from "./sourceArtifactCleanupDemoProvider";
import type { SourceProcessingState } from "./sourceProcessingModel";

function Cleanup({
  blocked,
  updateProcessing,
}: {
  blocked?: string;
  updateProcessing: (state: SourceProcessingState) => void;
}) {
  const tracks = ["first", "second", "unselected"];
  const processing: SourceProcessingState = {
    files: tracks.map((track) => ({
      id: track,
      fileId: track,
      rootId: "root-library",
      path: `/mnt/music/${track}.flac`,
      mode: "staged",
      status: track === blocked ? "running" : "completed",
      steps: [],
      copyId: `copy-${track}`,
    })),
    copies: tracks.map((track) => ({
      id: `copy-${track}`,
      rootId: "root-library",
      fileId: track,
      ownerFileId: track,
      status: "retained",
    })),
  };
  const execution = useSourceArtifactCleanupDemoExecution({
    locale: "en",
    processing,
    updateProcessing,
  });
  return (
    <SourceArtifactCleanupView
      {...sourceArtifactCleanupDemoModel({
        locale: "en",
        roots: initialSourceRoots,
        files: {},
        processing,
        execution,
      })}
    />
  );
}

function choose(track: string) {
  fireEvent.click(screen.getByRole("checkbox", { name: new RegExp(track) }));
}

async function confirm() {
  await act(async () =>
    fireEvent.click(screen.getByRole("button", { name: "Confirm cleanup" })),
  );
}

beforeEach(() => vi.useFakeTimers());
afterEach(() => vi.useRealTimers());

it("keeps the confirmation's original scope and preserves a rejected stale selection", async () => {
  const updateProcessing = vi.fn();
  const view = render(<Cleanup updateProcessing={updateProcessing} />);
  choose("first");
  fireEvent.click(
    screen.getByRole("button", { name: "Clean up selected (1)" }),
  );

  view.rerender(
    <Cleanup blocked="first" updateProcessing={updateProcessing} />,
  );
  expect(screen.getByRole("dialog")).toHaveTextContent("first.flac");
  expect(screen.getByRole("dialog")).not.toHaveTextContent("second.flac");
  await confirm();
  expect(screen.getByRole("alert")).toHaveTextContent("no longer all eligible");
  expect(screen.getByRole("alert")).toHaveFocus();
  const outsideBatch = screen.getByRole("region", {
    name: "Selected copies outside the current selection",
  });
  expect(outsideBatch).toHaveTextContent("copy-first");
  act(() => vi.runAllTimers());
  expect(updateProcessing).not.toHaveBeenCalled();

  fireEvent.click(
    within(outsideBatch).getByRole("button", { name: "Deselect" }),
  );
  expect(outsideBatch).not.toBeInTheDocument();
  expect(
    screen.getByRole("button", { name: "Clean up selected (0)" }),
  ).toBeDisabled();
});

it("settles only the confirmed IDs, preserves partial results, and clears the draft", async () => {
  const updateProcessing = vi.fn<(state: SourceProcessingState) => void>();
  const view = render(<Cleanup updateProcessing={updateProcessing} />);
  choose("first");
  choose("second");
  fireEvent.click(
    screen.getByRole("button", { name: "Clean up selected (2)" }),
  );
  await confirm();
  expect(screen.getByRole("checkbox", { name: /first/ })).toBeDisabled();
  expect(screen.getByRole("checkbox", { name: /first/ })).toBeChecked();

  view.rerender(
    <Cleanup blocked="second" updateProcessing={updateProcessing} />,
  );
  act(() => vi.advanceTimersByTime(600));
  expect(updateProcessing).toHaveBeenCalledOnce();
  const settledCopies = updateProcessing.mock.calls[0][0].copies;
  expect(settledCopies.map((copy) => copy.id)).toEqual([
    "copy-second",
    "copy-unselected",
  ]);
  expect(screen.getByText(/Operation completed: Failed/)).toBeVisible();
  expect(screen.getByText(/No cleanup result reported/)).toHaveTextContent(
    "copy-second",
  );
  expect(screen.getByRole("checkbox", { name: /first/ })).not.toBeChecked();
  expect(screen.getByRole("checkbox", { name: /first/ })).toBeEnabled();
  expect(
    screen.queryByRole("region", {
      name: "Selected copies outside the current selection",
    }),
  ).toBeNull();
});
