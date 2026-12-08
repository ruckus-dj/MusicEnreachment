import "@testing-library/jest-dom/vitest";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import {
  ReleasePublicationPreviewDialog,
  type ReleasePublicationPreviewSource,
} from "./ReleasePublicationPreviewDialog";

it("retains the inspected row across preview remounts within one edition", () => {
  const inspectPosition = vi.fn(() => ({ kind: "not-prepared" }) as const);
  const useModel = vi.fn<ReleasePublicationPreviewSource["useModel"]>(() => ({
    positions: [
      { id: "first", label: "First track", status: { kind: "not-prepared" } },
      { id: "second", label: "Second track", status: { kind: "not-prepared" } },
    ],
    inspectPosition,
  }));
  const source = { key: "edition", useModel };
  const view = (activeSource: ReleasePublicationPreviewSource = source) => (
    <ReleasePublicationPreviewDialog
      locale="en"
      count={2}
      source={activeSource}
    />
  );
  const { rerender } = render(view());

  function open() {
    fireEvent.click(
      screen.getByRole("button", { name: /publication preview/i }),
    );
    return within(screen.getByRole("dialog", { name: "Publication preview" }));
  }

  expect(useModel).not.toHaveBeenCalled();
  const dialog = open();
  expect(inspectPosition).toHaveBeenLastCalledWith("first");
  fireEvent.click(dialog.getByRole("button", { name: "Second track" }));
  expect(inspectPosition).toHaveBeenLastCalledWith("second");
  expect(dialog.getByRole("heading", { name: "Second track" })).toBeVisible();
  fireEvent.click(dialog.getByRole("button", { name: "Close" }));

  const retained = open();
  expect(inspectPosition).toHaveBeenLastCalledWith("second");
  fireEvent.click(retained.getByRole("button", { name: "Close" }));

  rerender(<ReleasePublicationPreviewDialog locale="en" count={0} />);
  expect(screen.queryByRole("dialog")).toBeNull();
  rerender(view());
  const returned = open();
  expect(inspectPosition).toHaveBeenLastCalledWith("second");
  fireEvent.click(returned.getByRole("button", { name: "Close" }));

  rerender(view({ ...source, key: "other-edition" }));
  open();
  expect(inspectPosition).toHaveBeenLastCalledWith("first");
});
