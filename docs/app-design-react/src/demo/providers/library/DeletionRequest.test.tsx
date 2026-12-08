import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { LibraryDeletionControlOutlet } from "../../../ui/features/library/LibraryDeletionControlOutlet";
import { type OriginalRelease, originalReleases } from "./catalogData";
import {
  type DeletionOperation,
  deletionRequestSource,
} from "./DeletionRequest";

function PublicationDeletion({
  release,
  onQueue,
}: {
  release: OriginalRelease;
  onQueue: (operation: DeletionOperation) => void;
}) {
  const track = release.tracks[0];
  return (
    <LibraryDeletionControlOutlet
      locale="ru"
      kind="publication"
      source={deletionRequestSource({ locale: "ru", release, track, onQueue })}
    />
  );
}

it("queues only the frozen demo publication after confirmation", () => {
  const release = structuredClone(originalReleases[0]);
  const track = release.tracks[0];
  if (!track.published) throw new Error("Expected a published demo track");
  const publishedPath = track.published.path;
  const onQueue = vi.fn();
  const { rerender } = render(
    <PublicationDeletion release={release} onQueue={onQueue} />,
  );
  const open = () =>
    fireEvent.click(screen.getByRole("button", { name: "Удалить публикацию" }));

  open();
  fireEvent.click(
    within(screen.getByRole("dialog")).getByRole("button", { name: "Отмена" }),
  );
  expect(onQueue).not.toHaveBeenCalled();
  expect(window.location.hash).not.toBe("#/operations");

  open();
  const replacement = structuredClone(release);
  const replacementOutput = replacement.tracks[0].published;
  if (!replacementOutput) throw new Error("Expected a published demo track");
  replacementOutput.path = "/replacement.mka";
  rerender(<PublicationDeletion release={replacement} onQueue={onQueue} />);

  const dialog = within(screen.getByRole("dialog"));
  expect(dialog.getByText(publishedPath)).toBeVisible();
  expect(dialog.queryByText(replacementOutput.path)).toBeNull();
  fireEvent.click(dialog.getByRole("button", { name: "Подтвердить" }));

  expect(onQueue).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ kind: "publication", paths: [publishedPath] }),
  );
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(window.location.hash).toBe("#/operations");
  window.history.replaceState(null, "", window.location.pathname);
});
