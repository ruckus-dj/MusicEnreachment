import "@testing-library/jest-dom/vitest";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import type { LibrarySourceLocationResponse } from "../../api/generated/client.schemas";
import { LibraryPositionSourceTagsOutlet } from "../../ui/features/library/LibraryPositionSourceTagsDrawer";
import { useLibraryPositionSourceInspection } from "./LibraryPositionTagEvidence";

type InspectionProps = Parameters<typeof useLibraryPositionSourceInspection>[0];

function LibraryPositionTagEvidence({
  open,
  variantId,
  locations,
  ...proof
}: Omit<InspectionProps, "sources"> & {
  open: boolean;
  variantId: string;
  locations: LibrarySourceLocationResponse[];
}) {
  if (!open) return null;
  return (
    <LibraryPositionSourceTagsOutlet
      locale="en"
      currentReported
      onClose={() => {}}
      source={{ id: variantId, label: "Test source" }}
      inspection={{
        key: JSON.stringify([proof.releaseId, proof.positionId]),
        useModel: useLibraryPositionSourceInspection.bind(null, {
          ...proof,
          sources: [
            {
              media_variant_id: variantId,
              locations,
              compatible: true,
              decision_method: "manual",
              selected: true,
              metadata: {},
            },
          ],
        }),
      }}
    />
  );
}

function showComparison() {
  fireEvent.click(
    screen.getByRole("tab", { name: "Compare with publication" }),
  );
}

const { readLocation, readComparison } = vi.hoisted(() => ({
  readLocation: vi.fn(),
  readComparison: vi.fn(),
}));

vi.mock("../../api/generated/client", () => ({
  getLibraryPositionTagComparison: readComparison,
  getSourceLocation: readLocation,
}));

beforeEach(() => {
  readLocation.mockReset();
  readComparison.mockReset();
});

it("compares the chosen location and distinguishes missing CURRENT evidence", async () => {
  const variantId = "variant";
  const locations = ["primary", "first", "second"].map(
    (locationId): LibrarySourceLocationResponse => ({
      location_id: locationId,
      root_id: `root-${locationId}`,
      probe_status: "succeeded",
      relative_path: `${locationId}.flac`,
      root_status: "available",
      size_bytes: 1234,
    }),
  );
  const response = (index: number, title: string) => ({
    status: 200,
    data: {
      ...locations[index],
      media_variant_id: variantId,
      steps: [
        {
          name: "metadata",
          metadata: {
            tags: { TITLE: [title], ALBUM: ["Same album"], COMMENT: [""] },
            provenance: { name: "test reader", version: "1", contract: "test" },
          },
        },
      ],
    },
  });
  let finishFirst!: (value: ReturnType<typeof response>) => void;
  const first = new Promise<ReturnType<typeof response>>((resolve) => {
    finishFirst = resolve;
  });
  readLocation
    .mockImplementationOnce(() => new Promise(() => {}))
    .mockReturnValueOnce(first)
    .mockResolvedValueOnce(response(2, "Second location tag"));
  readComparison.mockResolvedValue({
    status: 200,
    data: {
      provider: { name: "MusicBrainz", status: "unavailable" },
      overrides: { ASIN: [] },
    },
  });
  const view = render(
    <LibraryPositionTagEvidence
      releaseId="release"
      positionId="position"
      open
      variantId={variantId}
      locations={locations}
      current={{ state: "unavailable" }}
    />,
  );
  expect(readLocation).toHaveBeenCalledExactlyOnceWith(
    "root-primary",
    "primary",
    expect.objectContaining({ cache: "no-store" }),
  );
  expect(readComparison).not.toHaveBeenCalled();
  showComparison();
  expect(readLocation).toHaveBeenCalledOnce();
  expect(readComparison).toHaveBeenCalledWith(
    "release",
    "position",
    expect.objectContaining({ cache: "no-store" }),
  );
  expect(
    screen.getByText("The current publication tag snapshot is unavailable."),
  ).toBeVisible();
  expect(
    screen.queryByText("This position has no current publication."),
  ).toBeNull();

  const location = screen.getByRole("combobox", { name: "Source location" });
  fireEvent.change(location, { target: { value: "first" } });
  expect(readLocation).toHaveBeenNthCalledWith(
    2,
    "root-first",
    "first",
    expect.objectContaining({ cache: "no-store" }),
  );
  fireEvent.change(location, { target: { value: "second" } });
  expect(readLocation).toHaveBeenNthCalledWith(
    3,
    "root-second",
    "second",
    expect.objectContaining({ cache: "no-store" }),
  );
  expect(readLocation.mock.calls[1][2].signal.aborted).toBe(true);
  expect(await screen.findByText("Second location tag")).toBeVisible();
  expect(
    screen.getByRole("columnheader", { name: "Provider · MusicBrainz" }),
  ).toBeVisible();
  expect(screen.getByText("Provider tags are unavailable.")).toBeVisible();
  expect(screen.getByText("Cleared")).toBeVisible();
  expect(screen.queryByRole("rowheader", { name: / · ISRC$/ })).toBeNull();
  fireEvent.click(screen.getByRole("checkbox", { name: "Show all" }));
  expect(screen.getByRole("rowheader", { name: / · ISRC$/ })).toBeVisible();
  fireEvent.click(screen.getByRole("checkbox", { name: "Show all" }));
  await act(async () => finishFirst(response(1, "Superseded tag")));
  expect(screen.queryByText("Superseded tag")).toBeNull();
  expect(screen.getByText("Second location tag")).toBeVisible();
  expect(
    screen.queryByRole("checkbox", { name: "Differences only" }),
  ).toBeNull();

  view.rerender(
    <LibraryPositionTagEvidence
      releaseId="release"
      positionId="position"
      open
      variantId={variantId}
      locations={locations}
      current={{
        state: "saved",
        tags: { TITLE: ["Published tag"], ALBUM: ["Same album"] },
      }}
    />,
  );
  expect(
    screen.getByRole("columnheader", { name: "Source file" }),
  ).toBeVisible();
  expect(
    screen.getByRole("columnheader", { name: "Current publication" }),
  ).toBeVisible();
  expect(screen.getByRole("rowheader", { name: / · ALBUM$/ })).toBeVisible();
  expect(screen.queryByRole("rowheader", { name: / · COMMENT$/ })).toBeNull();
  fireEvent.click(screen.getByRole("checkbox", { name: "Differences only" }));
  expect(screen.queryByRole("rowheader", { name: / · ALBUM$/ })).toBeNull();
  expect(screen.getByRole("rowheader", { name: / · COMMENT$/ })).toBeVisible();
  expect(screen.getByText("Published tag")).toBeVisible();
  expect(readLocation).toHaveBeenCalledTimes(3);
  expect(readComparison).toHaveBeenCalledTimes(1);
});

it("rereads source tags when the location changes on disk and stops reads on close", () => {
  readLocation.mockImplementation(() => new Promise(() => {}));
  readComparison.mockImplementation(() => new Promise(() => {}));
  const location: LibrarySourceLocationResponse = {
    location_id: "location",
    root_id: "root",
    probe_status: "succeeded",
    relative_path: "track.flac",
    root_status: "available",
    size_bytes: 1234,
  };
  const evidence = (open: boolean, mtime: string) => (
    <LibraryPositionTagEvidence
      open={open}
      releaseId="release"
      positionId="position"
      variantId="variant"
      locations={[{ ...location, mtime }]}
      current={{ state: "unavailable" }}
    />
  );
  const view = render(evidence(false, "2026-01-01T00:00:00Z"));
  expect(readLocation).not.toHaveBeenCalled();
  expect(readComparison).not.toHaveBeenCalled();

  view.rerender(evidence(true, "2026-01-01T00:00:00Z"));
  showComparison();
  view.rerender(evidence(true, "2026-01-01T00:00:01Z"));
  expect(readLocation).toHaveBeenCalledTimes(2);
  expect(readLocation.mock.calls[0][2].signal.aborted).toBe(true);
  expect(readComparison).toHaveBeenCalledOnce();
  expect(readComparison.mock.calls[0][2].signal.aborted).toBe(false);

  view.rerender(evidence(false, "2026-01-01T00:00:01Z"));
  expect(readLocation.mock.calls[1][2].signal.aborted).toBe(true);
  expect(readComparison.mock.calls[0][2].signal.aborted).toBe(true);
});
