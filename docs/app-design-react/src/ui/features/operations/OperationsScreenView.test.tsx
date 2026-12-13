import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { pushHashState } from "../../app/hashLocation";
import {
  type OperationsModelSource,
  OperationsScreenView,
} from "./OperationsScreenView";
import type { OperationsAbandonPreview } from "./operationsScreenModel";

it("adds unknown delivery facts to the existing details without replacing the safe error", async () => {
  window.history.replaceState(null, "", "#/operations");
  const secret = "secret://token@example.com/private";
  const useModel: OperationsModelSource = ({ location }) => ({
    locale: "en",
    rows: [
      {
        id: "failed",
        kind: "publish_track_v1",
        state: "failed",
        safeError: "Publication needs attention.",
        deliveryReason: secret,
        deliveryDiagnostic: {
          referenceId: "d1_124f6ad549cb1a87488ebcfae58b7030",
          action: "create_writer_marker",
          stage: secret,
        },
      },
    ],
    page: { offset: location.offset, total: 1, canClamp: true },
  });
  render(<OperationsScreenView useModel={useModel} />);

  fireEvent.click(screen.getByRole("button", { name: "Details" }));
  const details = await screen.findByRole("dialog");
  expect(within(details).getByText("Reason not established")).toBeVisible();
  expect(
    within(details).getByText("Publication needs attention."),
  ).toBeVisible();
  const disclosure = within(details).getByText("Execution details");
  const action = within(details).getByText("Create writer marker");
  expect(action).not.toBeVisible();
  fireEvent.click(disclosure);
  expect(action).toBeVisible();
  expect(
    within(details).getByText("d1_124f6ad549cb1a87488ebcfae58b7030"),
  ).toBeVisible();
  expect(
    within(details).getByText("Search the logs for this ID."),
  ).toBeVisible();
  expect(details).not.toHaveTextContent(secret);
});

it("labels detached deliveries as River attempts and only shows reported HTTP", () => {
  window.history.replaceState(null, "", "#/operations");
  const useModel: OperationsModelSource = ({ location }) => ({
    locale: "en",
    rows: [],
    pipeline: {
      status: "ready",
      scheduledRetries: [
        {
          id: 8,
          kind: "library_edition_artwork_v1",
          riverAttempt: 2,
          deliveryReason: "http_deadline",
          at: "2026-11-30T19:44:00Z",
        },
      ],
    },
    page: { offset: location.offset, total: 0, canClamp: true },
  });
  render(<OperationsScreenView useModel={useModel} />);
  const scheduledRetries = screen.getByText("Scheduled retries (1)");
  fireEvent.click(scheduledRetries);
  expect(screen.getByText("River attempt 2")).toBeVisible();
  expect(scheduledRetries.closest("details")).toHaveTextContent(
    "HTTP request timed out",
  );
  expect(scheduledRetries.closest("details")).not.toHaveTextContent(/HTTP \d/);
});

function renderOperations(
  readPreview: () => Promise<OperationsAbandonPreview | undefined>,
) {
  window.history.replaceState(null, "", "#/operations");
  const useModel: OperationsModelSource = ({ location }) => ({
    locale: "en",
    rows: [
      {
        id: "failed",
        kind: "publish_track_v1",
        state: "failed",
        actions: [{ kind: "abandon", readPreview }],
      },
    ],
    page: { offset: location.offset, total: 99, canClamp: true },
  });
  render(<OperationsScreenView useModel={useModel} />);
}

async function abandon() {
  fireEvent.click(screen.getByRole("button", { name: "Actions: Track" }));
  fireEvent.click(await screen.findByRole("menuitem", { name: "Abandon…" }));
}

it("keeps review visibility in the UI and commits only the accepted preview", async () => {
  const firstCommit = vi.fn(() => ({ kind: "removed" as const }));
  const secondCommit = vi.fn(() => ({ kind: "removed" as const }));
  const readPreview = vi
    .fn()
    .mockResolvedValueOnce({
      positions: [
        { operationId: "first", relativePath: "First.flac", committed: false },
      ],
      confirm: firstCommit,
    })
    .mockResolvedValueOnce({
      positions: [
        {
          operationId: "second",
          relativePath: "Second.flac",
          committed: false,
        },
      ],
      confirm: secondCommit,
    });
  renderOperations(readPreview);

  expect(readPreview).not.toHaveBeenCalled();
  await abandon();
  const first = await screen.findByRole("dialog");
  expect(within(first).getByText("First.flac")).toBeVisible();
  fireEvent.click(within(first).getByRole("button", { name: "Cancel" }));
  expect(firstCommit).not.toHaveBeenCalled();

  await abandon();
  const second = await screen.findByRole("dialog");
  expect(within(second).getByText("Second.flac")).toBeVisible();
  await act(async () => {
    await new Promise<void>((done) =>
      requestAnimationFrame(() => requestAnimationFrame(() => done())),
    );
  });
  const cancel = within(second).getByRole("button", { name: "Cancel" });
  cancel.focus();
  expect(cancel).toHaveFocus();
  const heading = screen.getByRole("heading", {
    name: "Current operations",
    level: 1,
    hidden: true,
  });
  const focusWhileDialogOpen: boolean[] = [];
  const originalFocus = heading.focus.bind(heading);
  vi.spyOn(heading, "focus").mockImplementation((options) => {
    focusWhileDialogOpen.push(second.isConnected);
    originalFocus(options);
  });
  fireEvent.click(
    within(second).getByRole("button", { name: "Abandon republications" }),
  );
  expect(readPreview).toHaveBeenCalledTimes(2);
  expect(firstCommit).not.toHaveBeenCalled();
  expect(secondCommit).toHaveBeenCalledTimes(1);
  await waitFor(() => {
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(
      screen.getByRole("heading", { name: "Current operations", level: 1 }),
    ).toHaveFocus();
  });
  await act(async () => {
    await new Promise<void>((done) => requestAnimationFrame(() => done()));
  });
  expect(
    screen.getByRole("heading", { name: "Current operations", level: 1 }),
  ).toHaveFocus();
  expect(focusWhileDialogOpen).toEqual([false]);
});

it("ignores an abandon preview requested on a previous Operations page", async () => {
  let resolve!: (preview: OperationsAbandonPreview) => void;
  const preview = new Promise<OperationsAbandonPreview>((done) => {
    resolve = done;
  });
  const readPreview = vi.fn(() => preview);
  renderOperations(readPreview);

  await abandon();
  await waitFor(() => expect(readPreview).toHaveBeenCalledTimes(1));
  act(() => pushHashState("#/operations?status=failed"));
  await act(async () => {
    resolve({
      positions: [],
      confirm: vi.fn(() => ({ kind: "removed" as const })),
    });
  });

  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});

it("cancels a menu action that has not dispatched when the Operations page changes", async () => {
  const readPreview = vi.fn().mockResolvedValue({
    positions: [],
    confirm: vi.fn(),
  });
  renderOperations(readPreview);

  fireEvent.click(screen.getByRole("button", { name: "Actions: Track" }));
  const menuItem = await screen.findByRole("menuitem", { name: "Abandon…" });
  act(() => {
    fireEvent.click(menuItem);
    pushHashState("#/operations?status=failed");
  });
  await act(async () => {
    await new Promise<void>((done) => {
      requestAnimationFrame(() => requestAnimationFrame(() => done()));
    });
  });

  expect(readPreview).not.toHaveBeenCalled();
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});

it("reports an unexpected preview read failure without opening a dialog", async () => {
  renderOperations(() => Promise.reject(new Error("network read failure")));
  await abandon();

  expect(
    await screen.findByText("Could not abandon unfinished republications."),
  ).toBeVisible();
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});
