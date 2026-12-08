import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { useEffect, useState } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { SourcesContent } from "../../../ui/features/sources/SourcesRouteOutlet";
import type { SourcesRoute } from "../../../ui/features/sources/sourcesRoute";
import { I18nProvider } from "../demoPreferences";
import type { SourceFiles } from "../library/catalogData";
import {
  initialSourceRoots,
  type SourceRoot,
  useDemoSourcesReaders,
} from "./SourcesScreen";
import { useSourceArtifactCleanupDemoExecution } from "./sourceArtifactCleanupDemoProvider";
import {
  initialSourceProcessingState,
  type SourceProcessingState,
} from "./sourceProcessingModel";
import { useSourceScanDemoProvider } from "./useSourceScanDemoProvider";

const files: SourceFiles = {
  "track-1": {
    id: "track-1",
    name: "01 - First Light.flac",
    duration: 252,
    size: "24.3 MB",
    tags: {},
    available: true,
    path: "/mnt/music/01 - First Light.flac",
    codec: "flac",
    locations: [
      {
        id: "loc-1",
        rootId: "root-library",
        path: "/mnt/music/01 - First Light.flac",
      },
    ],
  },
};

const storageKey = "music-design-v2-language";

function Harness({
  selectedRootId,
  selectedLocationId,
  onRoots,
  onProcessingState,
  sourceFiles = files,
  onRemove,
}: {
  selectedRootId?: string;
  selectedLocationId?: string;
  onRoots: (roots: SourceRoot[]) => void;
  onProcessingState: (state: SourceProcessingState) => void;
  sourceFiles?: SourceFiles;
  onRemove?: (id: string) => void;
}) {
  const [roots, setRoots] = useState(() => structuredClone(initialSourceRoots));
  const [processing, setProcessing] = useState(initialSourceProcessingState);
  const cleanupExecution = useSourceArtifactCleanupDemoExecution({
    locale: "en",
    processing,
    updateProcessing: setProcessing,
  });
  const scans = useSourceScanDemoProvider({
    files: sourceFiles,
    workDirectory: "/work",
    updateRoots: setRoots,
    updateProcessing: setProcessing,
  });
  useEffect(() => onRoots(roots), [onRoots, roots]);
  useEffect(
    () => onProcessingState(processing),
    [onProcessingState, processing],
  );
  const route: SourcesRoute = !selectedRootId
    ? { view: "list" }
    : selectedLocationId
      ? { view: "location", id: selectedRootId, locationId: selectedLocationId }
      : { view: "detail", id: selectedRootId };
  return (
    <SourcesContent
      route={route}
      useReaders={() =>
        useDemoSourcesReaders({
          roots,
          onRoots: setRoots,
          files: sourceFiles,
          onRemove: (id) => {
            onRemove?.(id);
            setRoots((current) => current.filter((root) => root.id !== id));
          },
          workDirectory: "/work",
          processing,
          scans,
          onProcessingState: setProcessing,
          cleanupExecution,
        })
      }
    />
  );
}

const element = (
  selectedRootId: string | undefined,
  onRoots: (roots: SourceRoot[]) => void,
  onProcessingState: (state: SourceProcessingState) => void,
  selectedLocationId?: string,
  options?: Pick<Parameters<typeof Harness>[0], "sourceFiles" | "onRemove">,
) => (
  <I18nProvider>
    <Harness
      selectedRootId={selectedRootId}
      selectedLocationId={selectedLocationId}
      onRoots={onRoots}
      onProcessingState={onProcessingState}
      {...options}
    />
  </I18nProvider>
);

beforeEach(() => {
  vi.useFakeTimers();
  localStorage.setItem(storageKey, "en");
  window.location.hash = "";
});
afterEach(() => vi.useRealTimers());

it("discards removal confirmation when leaving the selected root", () => {
  const onRoots = vi.fn();
  const onProcessingState = vi.fn();
  const view = render(element("root-library", onRoots, onProcessingState));
  fireEvent.click(screen.getByRole("button", { name: /^Remove source/ }));
  expect(screen.getByRole("dialog")).toBeVisible();

  view.rerender(element(undefined, onRoots, onProcessingState));
  view.rerender(element("root-inbox", onRoots, onProcessingState));

  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  expect(
    screen.getByRole("heading", { name: "Входящие", level: 1 }),
  ).toHaveFocus();
});

it("cancels without removing and only returns to the list after accepted removal", async () => {
  const onRemove = vi.fn();
  const onRoots = vi.fn();
  const onProcessingState = vi.fn();
  window.location.hash = "#/sources/root-library";
  const view = render(
    element("root-library", onRoots, onProcessingState, undefined, {
      onRemove,
    }),
  );
  const open = () =>
    fireEvent.click(screen.getByRole("button", { name: /^Remove source/ }));
  open();
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(onRemove).not.toHaveBeenCalled();
  expect(window.location.hash).toBe("#/sources/root-library");

  open();
  expect(screen.getByRole("dialog")).toHaveTextContent(
    "File records in inventory: 1.",
  );
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Confirm removal" }));
  });
  expect(onRemove).toHaveBeenCalledExactlyOnceWith("root-library");
  expect(window.location.hash).toBe("#/sources");
  view.rerender(element(undefined, onRoots, onProcessingState));
  expect(
    screen.getByText("Source removed from the prototype inventory."),
  ).toBeVisible();
  expect(
    screen.queryByRole("link", { name: "Музыкальная библиотека" }),
  ).toBeNull();
  expect(
    within(
      screen.getByRole("grid", { name: "Connected directories" }),
    ).getByRole("link", { name: "Резервный источник" }),
  ).toBeVisible();
});

it("rejects stale confirmation when the inventory membership changes at the same count", async () => {
  const onRemove = vi.fn();
  const onRoots = vi.fn();
  const onProcessingState = vi.fn();
  window.location.hash = "#/sources/root-library";
  const view = render(
    element("root-library", onRoots, onProcessingState, undefined, {
      onRemove,
    }),
  );
  fireEvent.click(screen.getByRole("button", { name: /^Remove source/ }));
  const sourceFiles = structuredClone(files);
  const location = sourceFiles["track-1"].locations?.[0];
  if (!location) throw new Error("Missing file location fixture");
  location.id = "loc-2";
  view.rerender(
    element("root-library", onRoots, onProcessingState, undefined, {
      sourceFiles,
      onRemove,
    }),
  );
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Confirm removal" }));
  });
  expect(onRemove).not.toHaveBeenCalled();
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.getByText(/Confirmation is out of date/)).toBeVisible();
  expect(window.location.hash).toBe("#/sources/root-library");
});

it("guards path changes and removal during a scan without losing the source", async () => {
  const onRoots = vi.fn();
  const onProcessingState = vi.fn();
  render(element("root-library", onRoots, onProcessingState));
  fireEvent.click(screen.getByRole("button", { name: "Scan directory" }));
  fireEvent.click(screen.getByRole("button", { name: /^Remove source/ }));
  expect(screen.getByText(/Removal blocked/)).toBeVisible();
  expect(screen.queryByRole("dialog")).toBeNull();

  await act(async () =>
    fireEvent.click(screen.getByRole("button", { name: "Choose folder" })),
  );
  const picker = screen.getByRole("dialog");
  await act(async () =>
    fireEvent.click(within(picker).getByRole("button", { name: "Albums" })),
  );
  await act(async () =>
    fireEvent.click(
      within(picker).getByRole("button", { name: "Choose folder" }),
    ),
  );
  expect(screen.getByRole("alert")).toHaveTextContent(
    "The folder cannot be changed while this source is being scanned.",
  );
  expect(screen.getByLabelText("Server directory")).toHaveValue("/mnt/music");
});

it("keeps the name draft in the UI until saved and discards it on Escape", async () => {
  const onRoots = vi.fn<(roots: SourceRoot[]) => void>();
  const onProcessingState = vi.fn();
  render(element("root-library", onRoots, onProcessingState));
  const name = screen.getByRole("textbox", { name: "Source name" });
  fireEvent.change(name, { target: { value: "  Archive  " } });
  expect(onRoots).toHaveBeenCalledOnce();
  fireEvent.keyDown(name, { key: "Escape" });
  expect(name).toHaveValue("Музыкальная библиотека");
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();

  fireEvent.change(name, { target: { value: "  Archive  " } });
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
  });
  expect(
    onRoots.mock.calls.at(-1)?.[0].find((item) => item.id === "root-library")
      ?.name,
  ).toBe("Archive");
  expect(name).toHaveValue("Archive");
});

it("registers without scanning, opens its route, and scans only on explicit start", async () => {
  const onRoots = vi.fn<(roots: SourceRoot[]) => void>();
  const onProcessingState = vi.fn<(state: SourceProcessingState) => void>();
  const lastRoots = () => onRoots.mock.calls.at(-1)?.[0] ?? [];
  const lastProcessing = () => onProcessingState.mock.calls.at(-1)?.[0];
  const view = render(element(undefined, onRoots, onProcessingState));

  // Directories link to their own route; rendering the list does not scan.
  const libraryLink = within(
    screen.getByRole("grid", { name: "Connected directories" }),
  ).getByRole("link", { name: /Музыкальная библиотека/ });
  expect(libraryLink).toHaveAttribute("href", "#/sources/root-library");
  expect(lastProcessing()?.files).toEqual([]);

  // Registration: create a source and submit.
  fireEvent.click(screen.getByRole("button", { name: "Add source" }));
  const form = screen.getByRole("form", { name: "New source" });
  fireEvent.change(within(form).getByLabelText("Source name"), {
    target: { value: "Новый источник" },
  });
  fireEvent.click(within(form).getByRole("radio", { name: "In place" }));
  await act(async () => {
    fireEvent.click(within(form).getByRole("button", { name: "Add source" }));
  });

  const added = lastRoots().find(
    (root) => !initialSourceRoots.some((item) => item.id === root.id),
  );
  if (!added) throw new Error("Registration did not add a source root");
  // Opening the new root is the whole result of registration.
  expect(window.location.hash).toBe(
    `#/sources/${encodeURIComponent(added.id)}`,
  );
  expect(added.available).toBeNull();
  expect(added.lastSuccessfulScanAt).toBeUndefined();
  expect(added.inventoryCount).toBeUndefined();
  expect(
    screen.getByText(/No server directory was opened or scanned/),
  ).toBeInTheDocument();
  expect(screen.queryByText("Scan queued.")).not.toBeInTheDocument();
  expect(lastProcessing()?.files).toEqual([]);
  const rootsCallsAfterRegistration = onRoots.mock.calls.length;

  // The opened route shows a never-scanned source with an empty queue. An
  // unchecked (unknown) source is scannable, but nothing has started yet: the
  // route alone neither changes the scan state nor queues processing.
  view.rerender(element(added.id, onRoots, onProcessingState));
  expect(
    screen.getByRole("heading", { name: "Новый источник" }),
  ).toBeInTheDocument();
  expect(screen.getAllByText("Never scanned").length).toBeGreaterThan(0);
  expect(
    screen.queryByRole("table", { name: "Inventory files" }),
  ).not.toBeInTheDocument();
  expect(screen.queryByText("Scan queued.")).not.toBeInTheDocument();
  const scanStart = screen.getByRole("button", { name: "Scan directory" });
  expect(scanStart).toBeEnabled();
  expect(onRoots.mock.calls.length).toBe(rootsCallsAfterRegistration);
  expect(lastProcessing()?.files).toEqual([]);

  // Explicit start on the newly registered unknown source: queued, then the
  // staged fixture stages. Scan state and inventory stay untouched until the
  // staged scan succeeds.
  fireEvent.click(scanStart);
  expect(screen.getByText("Scan queued.")).toBeInTheDocument();
  expect(scanStart).toBeDisabled();
  expect(onRoots.mock.calls.length).toBe(rootsCallsAfterRegistration);
  expect(
    lastRoots().find((root) => root.id === added.id)?.lastSuccessfulScanAt,
  ).toBeUndefined();

  act(() => vi.advanceTimersByTime(350));
  expect(screen.getByText("Reading the directory…")).toBeInTheDocument();
  expect(onRoots.mock.calls.length).toBe(rootsCallsAfterRegistration);

  act(() => vi.advanceTimersByTime(600));
  expect(screen.getByText("Updating inventory…")).toBeInTheDocument();
  expect(onRoots.mock.calls.length).toBe(rootsCallsAfterRegistration);

  act(() => vi.advanceTimersByTime(550));
  expect(screen.getByText("Scan completed.")).toBeInTheDocument();
  expect(onRoots.mock.calls.length).toBe(rootsCallsAfterRegistration + 1);
  const scannedNewRoot = lastRoots().find((root) => root.id === added.id);
  expect(scannedNewRoot?.available).toBe(true);
  expect(scannedNewRoot?.lastSuccessfulScanAt).toBeTruthy();
  expect(scannedNewRoot?.inventoryCount).toBe(0);
  expect(lastProcessing()?.files).toEqual([]);

  // Start from the list without navigating; the detail adopts the same scan.
  window.location.hash = "/sources";
  view.rerender(element(undefined, onRoots, onProcessingState));
  const grid = within(
    screen.getByRole("grid", { name: "Connected directories" }),
  );
  expect(lastProcessing()?.files).toEqual([]);
  const rootsCallsBeforeLibraryScan = onRoots.mock.calls.length;
  fireEvent.click(
    grid.getByRole("button", { name: "Scan: Музыкальная библиотека" }),
  );
  expect(
    grid.getByRole("button", { name: "Scanning…: Музыкальная библиотека" }),
  ).toBeDisabled();
  expect(
    grid.getByRole("button", { name: "Scan: Резервный источник" }),
  ).toBeEnabled();
  expect(window.location.hash).toBe("#/sources");
  view.rerender(element("root-library", onRoots, onProcessingState));
  expect(screen.getByText("Scan queued.")).toBeInTheDocument();
  expect(lastProcessing()?.files).toEqual([]);
  expect(onRoots.mock.calls.length).toBe(rootsCallsBeforeLibraryScan);

  act(() => vi.advanceTimersByTime(1500));
  expect(screen.getByText("Scan completed.")).toBeInTheDocument();
  const scannedRoot = lastRoots().find((root) => root.id === "root-library");
  expect(scannedRoot?.lastSuccessfulScanAt).toBeTruthy();
  expect(scannedRoot?.inventoryCount).toBe(1);
  expect(screen.getByText("1 file")).toBeInTheDocument();
  // The removed scan-started notice is not fabricated by the adapter.
  expect(screen.queryByText(/processing started for/)).not.toBeInTheDocument();
  const processing = lastProcessing();
  if (!processing) throw new Error("Missing processing state");
  expect(processing.files.map((file) => file.id)).toEqual([
    "root-library:loc-1",
  ]);
  expect(processing.copies).toEqual([]);
  expect(
    within(screen.getByRole("table", { name: "Inventory files" })).getByRole(
      "link",
      { name: "01 - First Light.flac" },
    ),
  ).toHaveAttribute("href", "#/sources/root-library/locations/loc-1");
  expect(
    screen.queryByRole("heading", { name: "File processing" }),
  ).not.toBeInTheDocument();

  view.rerender(element("root-library", onRoots, onProcessingState, "loc-1"));
  expect(screen.getByRole("heading", { name: "File inspector" })).toHaveFocus();
  expect(screen.getByText("01 - First Light.flac")).toBeInTheDocument();
  expect(
    screen.queryByRole("heading", { name: "Saved technical result" }),
  ).not.toBeInTheDocument();
  fireEvent.click(
    screen.getByRole("button", { name: /Retry step .*fingerprint/i }),
  );
  expect(
    screen.getByRole("heading", { name: "Acoustic fingerprint" }),
  ).toHaveFocus();
  const fingerprintRow = screen
    .getByRole("heading", { name: "Acoustic fingerprint" })
    .closest("li");
  if (!fingerprintRow) throw new Error("Missing fingerprint row");
  expect(within(fingerprintRow).getByText("State: Ready")).toBeInTheDocument();
  expect(
    within(fingerprintRow).queryByText(/fpcalc version/i),
  ).not.toBeInTheDocument();
  expect(
    lastProcessing()?.files[0].steps.find((step) => step.id === "fingerprint")
      ?.status,
  ).toBe("succeeded");
});
