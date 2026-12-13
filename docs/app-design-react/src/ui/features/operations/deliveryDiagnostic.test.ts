import { expect, it } from "vitest";
import { formatDeliveryDiagnostic } from "./deliveryDiagnostic";
import catalog from "./deliveryDiagnosticCatalog.json";
import {
  deliveryDurationLabels,
  deliveryFactLabels,
} from "./deliveryDiagnosticCopy";
import { presentOperationRow } from "./operationsRowPresentation";

const referenceId = "d1_124f6ad549cb1a87488ebcfae58b7030";
const diagnostic = {
  referenceId,
  action: "create_writer_marker",
  stage: "preparing_file",
  osCode: 13,
  sqlState: "55P03",
  databaseAction: "lock_publication_binding_rows",
};

it("localizes every supported diagnostic context value", () => {
  expect(Object.keys(deliveryDurationLabels).sort()).toEqual(
    [...catalog.parameters.durationBasis.values].sort(),
  );
  for (const key of Object.keys(
    deliveryFactLabels,
  ) as (keyof typeof deliveryFactLabels)[]) {
    expect(Object.keys(deliveryFactLabels[key]).sort()).toEqual(
      [...catalog.parameters[key].values].sort(),
    );
  }
});

it.each(
  Object.entries(catalog.reasons),
)("presents the catalogued reason %s in English and Russian", (deliveryReason, labels) => {
  const row = {
    id: "operation",
    kind: "analyze_source_file",
    state: "failed",
    deliveryReason,
    deliveryDiagnostic: diagnostic,
  };
  for (const locale of ["en", "ru"] as const) {
    const presentation = presentOperationRow(row, locale);
    expect(presentation.error).toBe(labels[locale]);
    expect(presentation.diagnostic?.facts).toContainEqual(
      expect.objectContaining({ value: referenceId }),
    );
  }
});

it("preserves confirmed facts independently when the reason is not recognized", () => {
  const secret = "secret://token@example.com/private";
  const input = {
    deliveryReason: secret,
    deliveryHTTPStatus: 503,
    deliveryDiagnostic: { ...diagnostic, action: secret, sqlState: secret },
  };
  expect(formatDeliveryDiagnostic(input, "en")).toMatchObject({
    label: "Reason not established",
    guidance: "Search the logs for this ID.",
    facts: [
      { label: "Stage", value: "Preparing file" },
      { label: "Database action", value: "Lock publication bindings" },
      { label: "HTTP", value: "503" },
      { label: "OS code", value: "13" },
      { label: "Diagnostic ID", value: referenceId },
    ],
  });
  expect(formatDeliveryDiagnostic(input, "ru")).toMatchObject({
    label: "Причина не установлена",
    guidance: "Найдите этот ID в журнале.",
    facts: [
      { label: "Этап", value: "Подготовка файла" },
      { label: "Действие в БД", value: "Блокировка привязок публикации" },
      { label: "HTTP", value: "503" },
      { label: "Код ОС", value: "13" },
      { label: "ID диагностики", value: referenceId },
    ],
  });
});

it("drops malformed parameters and rejects inherited properties as reason codes", () => {
  const secret = "secret://token@example.com/private";
  expect(
    formatDeliveryDiagnostic(
      {
        deliveryReason: "__proto__",
        deliveryHTTPStatus: 600,
        deliveryDiagnostic: {
          referenceId: secret,
          action: secret,
          stage: secret,
          osCode: 4096,
          sqlState: secret,
          databaseAction: secret,
        },
      },
      "en",
    ),
  ).toMatchObject({
    label: "Reason not established",
    guidance: "Check the logs.",
    facts: [],
  });
});

it("keeps confirmed facts when the reference is malformed or missing", () => {
  for (const referenceId of [
    "d1_124f6ad549cb1a87488ebcfae58b7030\n",
    "d1_124F6AD549CB1A87488EBCFAE58B7030",
    undefined,
  ]) {
    expect(
      formatDeliveryDiagnostic(
        {
          deliveryDiagnostic: { referenceId, action: "create_writer_marker" },
        },
        "en",
      ),
    ).toMatchObject({
      label: "Reason not established",
      guidance: "Check the logs.",
      facts: [
        { label: "Last confirmed action", value: "Create writer marker" },
      ],
    });
  }
});

it("only names EACCES for a confirmed write-setup permission failure", () => {
  const verified = {
    kind: "publish_track_v1",
    deliveryReason: "permission_denied",
    deliveryDiagnostic: {
      action: "create_writer_marker",
      role: "writer_marker",
      osCode: 13,
      impact: "failed",
      nextStep: "check_permissions",
      cleanup: { reason: "database_contention", sqlState: "55P03" },
    },
  };
  const presentation = formatDeliveryDiagnostic(verified, "ru");
  expect(presentation).toMatchObject({
    label: "Не удалось создать маркер записи: нет прав на запись.",
    settingsLabel: "Открыть настройки выходного каталога",
    facts: expect.arrayContaining([
      { label: "Код ОС", value: "EACCES (13)" },
      { label: "Последствие для этой попытки", value: "Сбой" },
    ]),
    cleanup: { facts: [{ label: "SQLSTATE", value: "55P03" }] },
  });
  for (const deliveryDiagnostic of [
    { ...verified.deliveryDiagnostic, osCode: 1 },
    { ...verified.deliveryDiagnostic, role: "source_file" },
    { ...verified.deliveryDiagnostic, action: "acquire_writer_marker" },
  ]) {
    expect(
      formatDeliveryDiagnostic({ ...verified, deliveryDiagnostic }, "en"),
    ).toMatchObject({ label: "Permission denied", settingsLabel: undefined });
  }
  for (const kind of [
    "analyze_source",
    "prepare_publication_cover",
    undefined,
  ]) {
    const otherKind = formatDeliveryDiagnostic({ ...verified, kind }, "en");
    expect(otherKind).toMatchObject({
      label: "Permission denied",
      settingsLabel: undefined,
      facts: expect.arrayContaining([{ label: "OS code", value: "13" }]),
    });
  }
});

it("does not echo unrecognized context or recurse into cleanup of cleanup", () => {
  const secret = "https://private.example/file";
  const unrecognized = {
    role: secret,
    impact: "__proto__",
    retryCondition: secret,
    nextStep: secret,
  };
  const deeper = { cleanup: { reason: "http_status", httpStatus: 502 } };
  const presentation = formatDeliveryDiagnostic(
    {
      deliveryReason: "filesystem_error",
      deliveryDiagnostic: {
        ...unrecognized,
        cleanup: { ...deeper, ...unrecognized, reason: "database_contention" },
      },
    },
    "en",
  );
  expect(presentation).toMatchObject({
    facts: [],
    cleanup: { label: "Another task is changing the same data", facts: [] },
  });
  expect(JSON.stringify(presentation)).not.toMatch(/502|private|__proto__/);
});

it.each([
  {
    locale: "en",
    exchange: "HTTP exchange duration",
    body: "Response body read duration",
    unit: "ms",
  },
  {
    locale: "ru",
    exchange: "Длительность HTTP-обмена",
    body: "Длительность чтения тела ответа",
    unit: "мс",
  },
] as const)("shows only measured spans in $locale", ({
  locale,
  exchange,
  body,
  unit,
}) => {
  const secret = "https://private.example/caa?signature=never-display";
  const presentation = formatDeliveryDiagnostic(
    {
      deliveryReason: "http_status",
      deliveryHTTPStatus: 503,
      deliveryDiagnostic: {
        durationMs: 412,
        durationBasis: "http_exchange",
        cleanup: { durationMs: 91, durationBasis: "response_body" },
      },
    },
    locale,
  );
  expect(presentation.facts).toContainEqual({
    label: exchange,
    value: `412 ${unit}`,
  });
  expect(presentation.cleanup?.facts).toEqual([
    { label: body, value: `91 ${unit}` },
  ]);
  // An explicitly measured sub-millisecond span may round down to zero.
  expect(
    formatDeliveryDiagnostic(
      {
        deliveryDiagnostic: { durationMs: 0, durationBasis: "http_exchange" },
      },
      locale,
    ).facts,
  ).toEqual([{ label: exchange, value: `0 ${unit}` }]);

  for (const diagnostic of [
    { durationMs: -1, durationBasis: "http_exchange" },
    { durationMs: 86_400_001, durationBasis: "response_body" },
    { durationMs: 412.5, durationBasis: "http_exchange" },
    { durationMs: 412 },
    { durationBasis: "response_body" },
    { durationMs: 0, durationBasis: secret },
    { durationMs: 412, durationBasis: "__proto__" },
  ]) {
    const invalid = formatDeliveryDiagnostic(
      { deliveryDiagnostic: { ...diagnostic, cleanup: diagnostic } },
      locale,
    );
    expect(invalid.facts).toEqual([]);
    expect(invalid.cleanup).toBeUndefined();
    expect(JSON.stringify(invalid)).not.toContain(secret);
  }
});
