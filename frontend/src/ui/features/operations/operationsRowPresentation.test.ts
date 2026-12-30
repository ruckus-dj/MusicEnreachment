import { expect, it, vi } from "vitest";
import {
  presentOperationRow,
  presentOperationsFailure,
  presentOperationsNotice,
} from "./operationsRowPresentation";
import type { OperationsScreenRow } from "./operationsScreenModel";

const download: OperationsScreenRow = {
  id: "tool",
  kind: "install",
  state: "running",
  stage: "retry:download",
  tool: { kind: "ffmpeg", release: "9.0" },
  progress: { completed: 429, total: 1000 },
};

it("derives localized labels and rounds measured download progress down", () => {
  expect(presentOperationRow(download, "ru")).toMatchObject({
    target: "FFmpeg, версия 9.0",
    operation: "Загрузка инструмента",
    state: "Выполняется",
    stateTone: "info",
    stage: "Повтор: загрузка файлов",
    progress: "42 %",
  });
  expect(
    presentOperationRow({ ...download, targetLabel: "Supplied title" }, "en")
      .target,
  ).toBe("Supplied title");
});

it("hides stale progress while waiting for the registered retry", () => {
  const retryScheduledAt = Date.UTC(2026, 11, 8, 12, 15);
  const retrying = { ...download, retryScheduledAt };
  expect(presentOperationRow(retrying, "en")).toMatchObject({
    state: "Waiting for retry",
    stateTone: "neutral",
    retrySchedule: `Retry scheduled for ${new Date(retryScheduledAt).toLocaleString("en")}`,
    stage: "Reason not established",
    progress: undefined,
    actions: undefined,
  });
  expect(
    presentOperationRow({ ...retrying, state: "failed" }, "en"),
  ).toMatchObject({ state: "Failed", retrySchedule: undefined });
});

it("keeps delivery reasons separate from durable and attributed failures", () => {
  const retryScheduledAt = Date.UTC(2026, 11, 8, 12, 15);
  expect(
    presentOperationRow(
      { ...download, retryScheduledAt, deliveryReason: "database_error" },
      "en",
    ),
  ).toMatchObject({
    state: "Waiting for retry",
    stage: "Database error",
    actions: undefined,
  });
  expect(
    presentOperationRow(
      {
        ...download,
        state: "failed",
        deliveryReason: "database_error",
        safeError: "Required response unavailable.",
        providerFailure: "MusicBrainz returned HTTP 503.",
      },
      "en",
    ),
  ).toMatchObject({
    error: "Required response unavailable. MusicBrainz returned HTTP 503.",
    failureReason: "Database error",
    diagnostic: { facts: [] },
  });
  expect(
    presentOperationRow(
      { ...download, displayState: "unconfirmed", deliveryReason: "secret" },
      "en",
    ),
  ).toMatchObject({
    stage: "Reason not established",
    actions: undefined,
  });
});

it("attributes the verified MusicBrainz timeout without inferring retry timing or HTTP", () => {
  const childId = "064329d2-e593-4aea-adf7-b562b2b9676d";
  const row: OperationsScreenRow = {
    ...download,
    kind: "match_release",
    state: "failed",
    displayState: "failed",
    operationAttempt: 1,
    deliveryReason: "dependency_pending",
    safeError: "Matching needs attention.",
    providerFailureDiagnostic: {
      operationId: childId,
      riverJobId: "9007199254740993",
      operationAttempt: 2,
      riverAttempt: 4,
      mandatoryArtistSearch: { reservedAttempts: 1, maxAttempts: 3 },
      deliveryReason: "http_deadline",
      deliveryDiagnostic: {
        stage: "http_request",
        retryCondition: "provider_available",
      },
    },
  };
  const presentation = presentOperationRow(row, "en");
  expect(presentation).toMatchObject({
    summary: "Required MusicBrainz artist search timed out.",
    error: "Matching needs attention.",
    retrySchedule: undefined,
    diagnostic: {
      facts: expect.arrayContaining([
        { label: "Operation attempt", value: "1" },
      ]),
      child: {
        facts: expect.arrayContaining([
          { label: "Provider operation ID", value: childId },
          { label: "River job ID", value: "9007199254740993" },
          { label: "Operation attempt", value: "2" },
          { label: "River attempt", value: "4" },
          {
            label: "MusicBrainz artist-search requests reserved",
            value: "1 / 3",
          },
          {
            label: "Condition for another attempt",
            value: "Provider becomes available",
          },
        ]),
      },
    },
  });
  expect(JSON.stringify(presentation)).not.toMatch(
    /60 seconds|401|Retry scheduled/,
  );
  expect(presentation.diagnostic?.child?.facts).not.toContainEqual(
    expect.objectContaining({ label: "HTTP" }),
  );
});

it("keeps an attributed provider's safe error unless the child explanation repeats it", () => {
  const operationId = "064329d2-e593-4aea-adf7-b562b2b9676d";
  const row: OperationsScreenRow = {
    id: "matching",
    kind: "matching_evaluation_v1",
    state: "failed",
    safeError: "Matching needs attention.",
    providerFailure: "A required provider request did not finish.",
    providerFailureDiagnostic: { operationId },
  };
  expect(presentOperationRow(row, "en")).toMatchObject({
    error:
      "Matching needs attention. A required provider request did not finish.",
    diagnostic: {
      child: {
        label: undefined,
        facts: [{ label: "Provider operation ID", value: operationId }],
      },
    },
  });
  const timedOut: OperationsScreenRow = {
    ...row,
    providerFailureDiagnostic: {
      operationId,
      deliveryReason: "http_deadline",
    },
  };
  expect(presentOperationRow(timedOut, "en")).toMatchObject({
    failureReason: "HTTP request timed out",
    error:
      "Matching needs attention. A required provider request did not finish.",
  });
  expect(
    presentOperationRow(
      {
        ...timedOut,
        providerFailure: "HTTP request timed out",
      },
      "en",
    ),
  ).toMatchObject({
    failureReason: "HTTP request timed out",
    error: "Matching needs attention.",
  });
});

it("keeps safe retry text but drops failure evidence after success", () => {
  const retrying: OperationsScreenRow = {
    ...download,
    displayState: "waiting_retry",
    safeError: "The result could not be saved.",
    deliveryReason: "database_error",
    deliveryDiagnostic: { sqlState: "55P03" },
  };
  expect(presentOperationRow(retrying, "en")).toMatchObject({
    summary: retrying.safeError,
    error: retrying.safeError,
    retrySchedule: undefined,
  });
  expect(
    presentOperationRow(
      { ...retrying, state: "succeeded", displayState: "succeeded" },
      "en",
    ),
  ).toMatchObject({
    summary: undefined,
    error: undefined,
    retrySchedule: undefined,
    diagnostic: { facts: [] },
  });
});

it("names database contention separately from a generic database error", () => {
  const retryScheduledAt = Date.UTC(2026, 11, 8, 12, 15);
  const contended = {
    ...download,
    retryScheduledAt,
    deliveryReason: "database_contention",
  };
  expect(presentOperationRow(contended, "en")).toMatchObject({
    state: "Waiting for retry",
    stage: "Another task is changing the same data",
  });
  expect(presentOperationRow(contended, "ru")).toMatchObject({
    state: "Ожидает повтора",
    stage: "Другая задача одновременно меняет эти данные",
  });
});

it("distinguishes reading scan state from traversing source folders", () => {
  const scan: OperationsScreenRow = {
    id: "scan",
    kind: "scan_source",
    state: "running",
    stage: "reading_state",
  };
  expect(presentOperationRow(scan, "en").stage).toBe("Reading scan state");
  expect(presentOperationRow(scan, "ru").stage).toBe(
    "Чтение состояния сканирования",
  );
  expect(
    presentOperationRow({ ...scan, stage: "traversing" }, "en").stage,
  ).toBe("Reading source folders");
});

it("distinguishes waiting for an HTTP slot from a request timing out", () => {
  const lookup: OperationsScreenRow = {
    id: "lookup",
    kind: "provider_release_lookup",
    state: "queued",
    retryScheduledAt: Date.UTC(2026, 11, 8, 12, 15),
  };
  expect(
    presentOperationRow(
      { ...lookup, deliveryReason: "http_slot_deadline" },
      "ru",
    ),
  ).toMatchObject({ stage: "Слот HTTP не освободился вовремя" });
  expect(
    presentOperationRow({ ...lookup, deliveryReason: "http_deadline" }, "ru"),
  ).toMatchObject({ stage: "Истекло время HTTP-запроса" });
  expect(
    presentOperationRow(
      { ...lookup, deliveryReason: "http_status", deliveryHTTPStatus: 503 },
      "ru",
    ),
  ).toMatchObject({ stage: "Провайдер вернул HTTP 503" });
});

it("labels an expired retry window separately from an HTTP deadline", () => {
  const failedLookup: OperationsScreenRow = {
    id: "lookup",
    kind: "provider_release_lookup",
    state: "failed",
    deliveryReason: "retry_window_expired",
  };
  expect(presentOperationRow(failedLookup, "en").error).toBe(
    "Retry window expired",
  );
  expect(presentOperationRow(failedLookup, "ru").error).toBe(
    "Истекло окно повторных попыток",
  );
});

it("uses the current projection instead of suggesting a dormant phase is running", () => {
  const preparing: OperationsScreenRow = {
    id: "publication",
    kind: "publish_track_v1",
    state: "running",
    stage: "preparing",
  };
  expect(
    presentOperationRow({ ...preparing, displayState: "queued" }, "ru"),
  ).toMatchObject({
    state: "В очереди",
    stage: "Ожидает запуска",
  });
  expect(
    presentOperationRow({ ...preparing, displayState: "running" }, "ru"),
  ).toMatchObject({
    state: "Выполняется",
    stage: "Подготовка публикации",
  });
  expect(
    presentOperationRow(
      {
        ...preparing,
        kind: "matching_evaluation_v1",
        stage: "waiting_provider",
        displayState: "waiting_dependency",
      },
      "en",
    ),
  ).toMatchObject({
    state: "Waiting for provider data",
    stage: undefined,
  });

  const apply: OperationsScreenRow = {
    id: "apply",
    kind: "matching_apply_v1",
    state: "running",
    stage: "waiting_local",
    displayState: "waiting_dependency",
  };
  for (const locale of ["ru", "en"] as const) {
    const ru = locale === "ru";
    expect(
      presentOperationRow(
        { ...apply, retryScheduledAt: Date.UTC(2026, 11, 8, 12, 15) },
        locale,
      ),
    ).toMatchObject({
      state: ru
        ? "Ожидает результата проверки Local"
        : "Waiting for Local check results",
      stage: ru
        ? "Проверка изменений изданий в Local"
        : "Checking for edition changes in Local",
      stateTone: "neutral",
      retrySchedule: undefined,
      progress: undefined,
    });
    const resumed: OperationsScreenRow = {
      ...apply,
      state: "queued",
      stage: "queued",
      displayState: "queued",
    };
    expect(presentOperationRow(resumed, locale)).toMatchObject({
      state: ru ? "В очереди" : "Queued",
      stage: ru ? "Ожидает запуска" : "Waiting to start",
      stateTone: "info",
    });
    // River claims the delivery without changing the stored state or stage.
    expect(
      presentOperationRow({ ...resumed, displayState: "running" }, locale),
    ).toMatchObject({
      state: ru ? "Выполняется" : "Running",
      stage: undefined,
      stateTone: "info",
    });
    expect(
      presentOperationRow({ ...apply, displayState: "unconfirmed" }, locale),
    ).toMatchObject({
      state: ru ? "Выполнение не подтверждено" : "Execution unconfirmed",
      stage: ru
        ? "Активная попытка не подтверждена."
        : "No active delivery has been confirmed.",
    });
  }
});

it("omits unmeasurable or stale progress and does not display raw codes", () => {
  expect(
    presentOperationRow({ ...download, stage: "extract" }, "en").progress,
  ).toBeUndefined();
  expect(
    presentOperationRow({ ...download, progress: { completed: 100 } }, "en")
      .progress,
  ).toBeUndefined();
  expect(
    presentOperationRow({ ...download, stage: "queued", state: "queued" }, "en")
      .stage,
  ).toBeUndefined();
  expect(
    presentOperationRow(
      {
        id: "new",
        kind: "unknown_kind",
        state: "unknown_state",
        stage: "unknown_stage",
      },
      "en",
    ),
  ).toMatchObject({
    operation: "Operation",
    state: "Operation status",
    stage: undefined,
  });
  expect(
    presentOperationRow(
      {
        ...download,
        kind: "move_tools_root",
        stage: "copy",
        progress: { completed: 1001, total: 1000 },
      },
      "en",
    ).progress,
  ).toBe("100%");
});

it("keeps safe detail and derives standard actions, pending state and feedback", () => {
  const retry = vi.fn(() => "removed" as const);
  const failed: OperationsScreenRow = {
    ...download,
    state: "failed",
    safeError: "Safe row detail",
    actions: [
      { kind: "retry", onPress: retry },
      { kind: "dismiss", onPress: vi.fn() },
    ],
  };
  const result = presentOperationRow(failed, "ru", {
    rowId: failed.id,
    action: "retry",
  });
  expect(result).toMatchObject({
    state: "Ошибка",
    error: "Safe row detail",
    actions: [
      { id: "retry", label: "Повтор…", isPending: true, isDisabled: false },
      { id: "dismiss", label: "Скрыть", isPending: false, isDisabled: true },
    ],
  });
  expect(result.actions?.[0]?.onPress?.()).toBe("removed");
  expect(
    presentOperationRow({ ...failed, state: "queued" }, "en"),
  ).toMatchObject({ actions: undefined, error: undefined });
  expect(
    presentOperationsFailure(
      { httpStatus: 409, safeDetail: "Safe response detail" },
      "retry",
      "ru",
    ),
  ).toBe("Safe response detail");
  expect(presentOperationsFailure({ httpStatus: 409 }, "abandon", "ru")).toBe(
    "Не удалось прервать незавершённые перепубликации (HTTP 409).",
  );
  expect(presentOperationsFailure({}, "load", "en")).toBe(
    "Could not load operations.",
  );
  expect(presentOperationsNotice({ kind: "dismissed" }, "ru")).toBe(
    "Операция скрыта.",
  );
  expect(
    presentOperationsNotice(
      { kind: "detail", text: "Supplied feedback" },
      "ru",
    ),
  ).toBe("Supplied feedback");
});
