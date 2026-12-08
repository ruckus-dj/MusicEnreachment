import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import {
  LibraryDeletionControlOutlet,
  type LibraryMountedDeletionModel,
} from "./LibraryDeletionControlOutlet";

const model: LibraryMountedDeletionModel = {
  targetKey: "edition:A",
  trigger: { label: "Remove edition" },
  dialog: {
    targetLabel: "Edition A",
    scope: "The exact edition",
    cancelLabel: "Cancel",
    dismissable: true,
    actions: [],
  },
};

function control(data: LibraryMountedDeletionModel) {
  return (
    <LibraryDeletionControlOutlet
      kind="release"
      locale="en"
      source={{ key: "mounted", useModel: () => data }}
    />
  );
}

it("keeps the mounted operation visible, without reopening after it clears", () => {
  const retry = vi.fn();
  const { rerender } = render(control(model));
  fireEvent.click(screen.getByRole("button", { name: "Remove edition" }));
  expect(screen.getByRole("dialog")).toBeVisible();
  rerender(
    control({
      ...model,
      trigger: undefined,
      operation: {
        status: "Failed",
        retry: { label: "Retry", onPress: retry, isDisabled: false },
      },
    }),
  );
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.getByRole("status")).toHaveTextContent("Failed");
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(retry).toHaveBeenCalledOnce();
  rerender(control(model));
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.getByRole("button", { name: "Remove edition" })).toBeVisible();
});

it("honors the dismissal lock without inheriting an open dialog on another target", () => {
  const { rerender } = render(control(model));
  fireEvent.click(screen.getByRole("button", { name: "Remove edition" }));
  fireEvent.click(
    within(screen.getByRole("dialog")).getByRole("button", { name: "Cancel" }),
  );
  expect(screen.queryByRole("dialog")).toBeNull();

  fireEvent.click(screen.getByRole("button", { name: "Remove edition" }));
  rerender(
    control({ ...model, dialog: { ...model.dialog, dismissable: false } }),
  );
  const locked = screen.getByRole("dialog");
  expect(within(locked).getByRole("button", { name: "Cancel" })).toBeDisabled();
  fireEvent.keyDown(locked, { key: "Escape" });
  expect(locked).toBeVisible();

  rerender(control({ ...model, targetKey: "edition:B" }));
  expect(screen.queryByRole("dialog")).toBeNull();
});
