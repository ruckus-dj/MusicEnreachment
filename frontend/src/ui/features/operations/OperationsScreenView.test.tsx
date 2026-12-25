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

it.each([
  {
    locale: "en" as const,
    runs: "Scan runs",
    ordinaryDelay: "2 delayed",
    waiting: "Waiting for retry",
    delay: "10 delayed",
    positions: "Affected positions: 5",
    blocked: "6 blocked",
    manual: "Manual decisions needed: 1",
    recordedErrors: "Recorded errors: 4",
    unknownErrors: "Unresolved error count unknown",
    recordedManual: "Recorded manual decisions: 3",
    unknownManual: "Manual decision count unknown",
    manualHistory: "Recorded manual decisions (not current status)",
    historicalTracks: ["Track position-1", "Track position-2"],
    historicalReason: "A usable source or audio stream had to be selected.",
    next: "Next retry:",
    earliest: "Earliest known retry:",
    unknown: "Affected position count unknown",
    zero: "Affected positions: 0",
    details: "Details for River job",
    operation: "Operation ID",
    reason: "Provider returned HTTP 503",
    evidence: "Request provider data",
    completionUnconfirmed: "Automatic completion not confirmed",
  },
  {
    locale: "ru" as const,
    runs: "Прогоны сканирования",
    ordinaryDelay: "2 отложено",
    waiting: "Ожидает повтора",
    delay: "10 отложено",
    positions: "Затронуто позиций: 5",
    blocked: "6 заблокировано",
    manual: "Требуется ручных решений: 1",
    recordedErrors: "Ошибок по журналу: 4",
    unknownErrors: "Число нерешённых ошибок неизвестно",
    recordedManual: "Ручных решений по журналу: 3",
    unknownManual: "Число ручных решений неизвестно",
    manualHistory: "Ручные решения по журналу (не текущий статус)",
    historicalTracks: ["Трек position-1", "Трек position-2"],
    historicalReason:
      "Требовалось выбрать пригодный исходник или аудиодорожку.",
    next: "Следующий повтор:",
    earliest: "Самый ранний из известных повторов:",
    unknown: "Число затронутых позиций неизвестно",
    zero: "Затронуто позиций: 0",
    details: "Подробности задачи River",
    operation: "ID операции",
    reason: "Провайдер вернул HTTP 503",
    evidence: "Запрос данных у провайдера",
    completionUnconfirmed:
      "Завершение автоматической обработки не подтверждено",
  },
])("distinguishes confirmed stage retries and opens exact snapshot details ($locale)", (copy) => {
  window.history.replaceState(null, "", "#/operations");
  const operationId = "9d1e7b42-8a3c-4f60-b7d1-5e2c9a0b9905";
  const detachedJobId = "9007199254740993";
  const scheduledAt = "2026-12-08T15:15:09+03:00";
  const referenceId = "d1_124f6ad549cb1a87488ebcfae58b7030";
  const privateValue = "https://private.example/path";
  const workload = {
    active: 0,
    ready: 0,
    waitingDependency: 0,
    delayed: 2,
    blocked: 0,
    failed: 0,
  };
  const retry = {
    scheduledAt,
    jobKind: "library_edition_artwork_v1",
    deliveryReason: "http_status",
    deliveryHTTPStatus: 503,
    deliveryDiagnostic: {
      action: "provider_request",
      stage: privateValue,
      referenceId,
    },
  };
  const useModel: OperationsModelSource = ({ location }) => ({
    locale: copy.locale,
    rows: [],
    pipeline: {
      status: "ready",
      runs: [
        {
          scanId: "current-scan",
          attempt: 2,
          stages: [
            { name: "analysis", pending: 2, errors: 0, manual: 0, workload },
            {
              name: "publication",
              pending: 10,
              errors: 0,
              manual: 2,
              currentManual: 1,
              manualFailures: [
                {
                  reason: "automatic_album_manual_source_required",
                  positionId: "position-1",
                },
                {
                  reason: "automatic_album_manual_source_required",
                  positionId: "position-2",
                },
              ],
              workload: { ...workload, delayed: 10, blocked: 6 },
              retry: { ...retry, positions: 5, riverJobId: "91", operationId },
            },
            {
              name: "matching",
              pending: 3,
              errors: 4,
              manual: 3,
              retry: { ...retry, partial: true, riverJobId: detachedJobId },
            },
            {
              name: "artwork",
              pending: 0,
              errors: 0,
              manual: 0,
              retry: { ...retry, positions: 0, riverJobId: "93" },
            },
          ],
        },
      ],
    },
    page: { offset: location.offset, total: 0, canClamp: true },
  });
  render(<OperationsScreenView useModel={useModel} />);

  const runs = within(screen.getByRole("list", { name: copy.runs }));
  const ordinary = runs.getByText(copy.ordinaryDelay).closest("li");
  expect(ordinary).not.toHaveTextContent(copy.waiting);
  expect(ordinary?.querySelector("time")).toBeNull();
  expect(runs.getByText(copy.completionUnconfirmed)).toBeVisible();
  expect(runs.getAllByText(copy.waiting)).toHaveLength(3);

  const publication = runs.getByText(copy.delay).closest("li");
  expect(publication).toHaveTextContent(copy.positions);
  expect(publication).toHaveTextContent(copy.blocked);
  expect(publication).toHaveTextContent(copy.manual);
  expect(publication).toHaveTextContent(copy.manualHistory);
  for (const track of copy.historicalTracks) {
    expect(publication).toHaveTextContent(track);
  }
  expect(publication).toHaveTextContent(copy.historicalReason);
  expect(runs.queryByRole("link", { name: /position-[12]/ })).toBeNull();
  expect(publication).toHaveTextContent(copy.next);
  expect(runs.getByText(copy.zero)).toBeVisible();

  const linkedSummary = runs.getByText(`${copy.details} 91`);
  const linkedDetails = linkedSummary.closest("details");
  if (!linkedDetails) throw new Error("Missing linked task disclosure");
  const linked = within(linkedDetails);
  expect(linked.getByText(operationId)).not.toBeVisible();
  fireEvent.click(linkedSummary);
  expect(linked.getByText(copy.operation)).toBeVisible();
  expect(linked.getByText(operationId)).toBeVisible();

  const detachedSummary = runs.getByText(`${copy.details} ${detachedJobId}`);
  const detachedStage = detachedSummary.closest("li");
  expect(detachedStage).toHaveTextContent(copy.recordedErrors);
  expect(detachedStage).toHaveTextContent(copy.unknownErrors);
  expect(detachedStage).toHaveTextContent(copy.recordedManual);
  expect(detachedStage).toHaveTextContent(copy.unknownManual);
  expect(detachedStage).not.toHaveTextContent(copy.manual);
  expect(detachedStage).toHaveTextContent(copy.unknown);
  expect(detachedStage).toHaveTextContent(copy.earliest);
  expect(detachedStage?.querySelector("time")).toHaveAttribute(
    "datetime",
    scheduledAt,
  );
  expect(detachedStage?.querySelector("time")).toHaveTextContent(
    /2026.*12:15:09 UTC/,
  );
  const detachedDetails = detachedSummary.closest("details");
  if (!detachedDetails) throw new Error("Missing detached task disclosure");
  const detached = within(detachedDetails);
  fireEvent.click(detachedSummary);
  expect(detached.getByText(detachedJobId)).toBeVisible();
  expect(detached.queryByText(copy.operation)).not.toBeInTheDocument();
  expect(detached.getByText(copy.reason)).toBeVisible();
  expect(detached.getByText(copy.evidence)).toBeVisible();
  expect(detached.getByText(referenceId)).toBeVisible();
  expect(detached.queryByText(privateValue)).not.toBeInTheDocument();
  expect(detached.queryByRole("link")).not.toBeInTheDocument();
});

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
