import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { useState } from "react";
import { expect, it, vi } from "vitest";
import {
  OperationsList,
  type OperationsListCopy,
  type OperationsListRow,
} from "../../../ui/features/operations/OperationsList";

const copy: OperationsListCopy = {
  title: "Current operations",
  description: "Work in progress and errors that need attention.",
  refresh: "Refresh",
  refreshing: "Refreshing…",
  loading: "Loading operations…",
  loadError: "Could not load operations.",
  retryLoad: "Retry loading",
  emptyTitle: "No current operations",
  emptyDescription: "Work in progress will appear here.",
  target: "Target",
  operation: "Operation",
  stateStage: "Status / stage",
  progress: "Progress",
  created: "Created",
  error: "Error",
  actions: "Actions",
  footnote: "Completed operations are hidden.",
  search: "Search by target",
  statusFilter: "Status",
  kindFilter: "Operation type",
  details: "Details",
  close: "Close",
  previous: "Previous",
  next: "Next",
};

const row: OperationsListRow = {
  id: "publication-1",
  target: "Northern Lines · position 01",
  targetHref: "#/library/releases/north/positions/north-t1",
  operation: "Publish position",
  state: "Running",
  stateTone: "info",
  stage: "Preparing result",
  progress: "42%",
  created: "12:04",
  error: "EACCES: no write access to the temporary directory",
  actions: [{ id: "dismiss", label: "Dismiss", onPress: vi.fn() }],
};

it("renders an operation row and forwards row actions and refresh", async () => {
  const onRefresh = vi.fn();
  render(<OperationsList copy={copy} rows={[row]} onRefresh={onRefresh} />);
  expect(
    screen.getByRole("link", { name: "Northern Lines · position 01" }),
  ).toHaveAttribute("href", "#/library/releases/north/positions/north-t1");
  expect(screen.getByText("Preparing result")).toBeVisible();
  expect(screen.queryByText("42%")).not.toBeInTheDocument();
  expect(screen.queryByText(row.error ?? "")).not.toBeInTheDocument();
  expect(
    screen.queryByRole("columnheader", { name: /progress|error/i }),
  ).not.toBeInTheDocument();
  expect(screen.getByText("12:04")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: /Details/ }));
  const details = screen.getByRole("dialog");
  expect(details).toHaveTextContent("42%");
  expect(details).toHaveTextContent(
    "EACCES: no write access to the temporary directory",
  );
  fireEvent.click(screen.getByRole("button", { name: "Close" }));
  fireEvent.click(
    screen.getByRole("button", { name: /Actions: Northern Lines/ }),
  );
  fireEvent.click(await screen.findByRole("menuitem", { name: "Dismiss" }));
  await waitFor(() =>
    expect(row.actions?.[0]?.onPress).toHaveBeenCalledTimes(1),
  );
  expect(row.actions?.[0]?.onPress).toHaveBeenCalledWith();
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
  expect(onRefresh).toHaveBeenCalledTimes(1);
});

it.each([
  {
    name: "moves owned focus to the heading after removal",
    outcome: "removed",
    focus: "heading",
    keyboard: true,
  },
  {
    name: "preserves user-moved focus after removal",
    outcome: "removed",
    focus: "refresh",
    keyboard: true,
  },
  {
    name: "returns keyboard focus to the trigger when no row was removed",
    outcome: undefined,
    focus: "overflow",
    keyboard: true,
  },
  {
    name: "keeps the trigger focused after virtual activation without removal",
    outcome: undefined,
    focus: "overflow",
    keyboard: false,
  },
  {
    name: "returns from the first button restored by the grid",
    outcome: undefined,
    focus: "grid",
    keyboard: false,
  },
  {
    name: "keeps an explicit move to the first button during restoration",
    outcome: undefined,
    focus: "details",
    keyboard: false,
  },
] as const)("$name", async ({ outcome, focus, keyboard }) => {
  let finish!: (result: "removed" | undefined) => void;
  const dismiss = vi.fn(
    () =>
      new Promise<"removed" | undefined>((resolve) => {
        finish = resolve;
      }),
  );
  render(
    <OperationsList
      copy={copy}
      rows={[
        {
          ...row,
          actions: [{ id: "dismiss", label: "Dismiss", onPress: dismiss }],
        },
      ]}
      onRefresh={() => undefined}
    />,
  );

  const heading = screen.getByRole("heading", {
    name: "Current operations",
    level: 1,
  });
  const overflow = screen.getByRole("button", {
    name: /Actions: Northern Lines/,
  });
  const details = screen.getByRole("button", { name: /Details/ });
  if (keyboard) {
    act(() => overflow.focus());
    fireEvent.keyDown(overflow, { key: "Enter", code: "Enter" });
    fireEvent.keyUp(overflow, { key: "Enter", code: "Enter" });
  } else {
    fireEvent.click(overflow);
  }
  const dismissItem = await screen.findByRole("menuitem", { name: "Dismiss" });
  if (keyboard) {
    await waitFor(() => expect(dismissItem).toHaveFocus());
    fireEvent.keyDown(dismissItem, { key: "Enter", code: "Enter" });
    fireEvent.keyUp(dismissItem, { key: "Enter", code: "Enter" });
  } else {
    // React Aria moves virtual focus asynchronously. The item can be
    // mounted while the grid still owns focus and has a row update queued.
    const menu = screen.getByRole("menu");
    await waitFor(() =>
      expect(menu.contains(document.activeElement)).toBe(true),
    );
    // Run both closing frames before React commits the grid's focus update.
    vi.useFakeTimers({
      toFake: ["requestAnimationFrame", "cancelAnimationFrame"],
    });
    try {
      fireEvent.click(dismissItem);
      act(() => {
        vi.advanceTimersToNextFrame();
        if (focus === "grid" || focus === "details") {
          if (focus === "details") fireEvent.pointerDown(details);
          details.focus();
        }
        vi.advanceTimersToNextFrame();
        // Effects scheduled at commit need the real frame queue.
        vi.useRealTimers();
      });
    } finally {
      vi.useRealTimers();
    }
  }
  await waitFor(() => expect(dismiss).toHaveBeenCalledWith());
  expect(focus === "details" ? details : overflow).toHaveFocus();
  const refresh = screen.getByRole("button", { name: "Refresh" });
  if (focus === "refresh") act(() => refresh.focus());

  await act(async () => finish(outcome));
  await act(
    () =>
      new Promise<void>((resolve) => requestAnimationFrame(() => resolve())),
  );
  expect(
    { heading, refresh, overflow, grid: overflow, details }[focus],
  ).toHaveFocus();
});

it("shows only nondefault filters and restores the canonical defaults", () => {
  const statusOptions = [
    { value: "attention", label: "Needs attention" },
    { value: "all", label: "All" },
    { value: "queued", label: "Queued" },
  ];
  const kindOptions = [
    { value: "all", label: "All kinds" },
    { value: "publication", label: "Publication" },
  ];
  const onResetFilters = vi.fn();

  function FilterHarness() {
    const [query, setQuery] = useState("north");
    const [status, setStatus] = useState("all");
    const [kind, setKind] = useState("publication");
    const reset = () => {
      setQuery("");
      setStatus("attention");
      setKind("all");
      onResetFilters();
    };
    return (
      <OperationsList
        copy={copy}
        locale="en"
        rows={[]}
        filters={{
          query,
          onQueryChange: setQuery,
          status,
          statusOptions,
          onStatusChange: setStatus,
          kind,
          kindOptions,
          onKindChange: setKind,
          onResetFilters: reset,
        }}
      />
    );
  }

  render(<FilterHarness />);
  expect(screen.getByText("Search: north")).toBeVisible();
  expect(screen.getByText("Status: All")).toBeVisible();
  expect(screen.getByText("Kind: Publication")).toBeVisible();
  expect(screen.queryByText("Status: Needs attention")).toBeNull();
  expect(screen.queryByText("Kind: All kinds")).toBeNull();

  const statusTag = screen
    .getByText("Status: All")
    .closest<HTMLElement>('[role="row"]');
  if (!statusTag) throw new Error("Missing status filter tag");
  fireEvent.click(within(statusTag).getByRole("button"));
  expect(screen.queryByText("Status: All")).toBeNull();
  expect(screen.getByText("Search: north")).toBeVisible();
  expect(screen.getByText("Kind: Publication")).toBeVisible();

  fireEvent.click(screen.getByRole("button", { name: "Reset all" }));
  expect(onResetFilters).toHaveBeenCalledTimes(1);
  expect(screen.queryByText("Search: north")).toBeNull();
  expect(screen.queryByText("Kind: Publication")).toBeNull();
  expect(screen.queryByRole("button", { name: "Reset all" })).toBeNull();
  expect(
    screen.getByRole("searchbox", { name: "Search by target" }),
  ).toHaveFocus();
});

it("returns focus to the query input after the last chip is removed", () => {
  function LastChipHarness() {
    const [query, setQuery] = useState("north");
    return (
      <OperationsList
        copy={copy}
        locale="en"
        rows={[]}
        filters={{
          query,
          onQueryChange: setQuery,
          status: "attention",
          statusOptions: [{ value: "attention", label: "Needs attention" }],
          onStatusChange: vi.fn(),
          kind: "all",
          kindOptions: [{ value: "all", label: "All kinds" }],
          onKindChange: vi.fn(),
        }}
      />
    );
  }

  render(<LastChipHarness />);
  const input = screen.getByRole("searchbox", { name: "Search by target" });
  const tag = screen
    .getByText("Search: north")
    .closest<HTMLElement>('[role="row"]');
  if (!tag) throw new Error("Missing query filter tag");
  fireEvent.click(within(tag).getByRole("button"));

  expect(input).toHaveFocus();
  expect(screen.queryByText("Search: north")).toBeNull();
});

it("shows loading, error and empty states instead of rows", () => {
  const onRefresh = vi.fn();
  const { rerender } = render(
    <OperationsList copy={copy} rows={[]} status="loading" />,
  );
  expect(screen.getByText("Loading operations…")).toBeVisible();
  rerender(
    <OperationsList
      copy={copy}
      rows={[]}
      status="error"
      error="Operations API is unavailable."
      onRefresh={onRefresh}
    />,
  );
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Operations API is unavailable.",
  );
  fireEvent.click(screen.getByRole("button", { name: "Retry loading" }));
  expect(onRefresh).toHaveBeenCalledTimes(1);
  rerender(
    <OperationsList
      copy={copy}
      rows={[row]}
      status="error"
      isRefreshing
      onRefresh={onRefresh}
      actionError={{
        rowId: row.id,
        message: "Could not dismiss the operation.",
      }}
    />,
  );
  expect(screen.getByText("Northern Lines · position 01")).toBeVisible();
  expect(
    screen.getByText(copy.loadError).closest('[role="alert"]'),
  ).not.toBeNull();
  expect(screen.getByText("Could not dismiss the operation.")).toHaveRole(
    "alert",
  );
  expect(screen.getByRole("button", { name: "Retry loading" })).toBeDisabled();
  rerender(<OperationsList copy={copy} rows={[]} />);
  expect(screen.getByText("No current operations")).toBeVisible();
  expect(screen.queryByRole("button", { name: "Retry loading" })).toBeNull();
});
