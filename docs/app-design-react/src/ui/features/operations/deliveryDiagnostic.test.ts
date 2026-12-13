import { expect, it } from "vitest";
import { formatDeliveryDiagnostic } from "./deliveryDiagnostic";
import catalog from "./deliveryDiagnosticCatalog.json";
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
    if (deliveryReason === "reason_unknown") {
      expect(presentation.deliveryDetail).toContain(referenceId);
    } else {
      expect(presentation.deliveryDetail).toBeUndefined();
    }
  }
});

it("preserves confirmed facts independently when the reason is not recognized", () => {
  const secret = "secret://token@example.com/private";
  const input = {
    deliveryReason: secret,
    deliveryHTTPStatus: 503,
    deliveryDiagnostic: { ...diagnostic, action: secret, sqlState: secret },
  };
  expect(formatDeliveryDiagnostic(input, "en")).toEqual({
    label: "Reason not established",
    detail: `Stage: preparing_file · HTTP 503 · OS code: 13 · Database action: lock_publication_binding_rows · Diagnostic ID: ${referenceId}. Search the logs for this ID.`,
  });
  expect(formatDeliveryDiagnostic(input, "ru")).toEqual({
    label: "Причина не установлена",
    detail: `Этап: preparing_file · HTTP 503 · Код ОС: 13 · Действие в БД: lock_publication_binding_rows · ID диагностики: ${referenceId}. Найдите этот ID в журнале.`,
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
  ).toEqual({ label: "Reason not established", detail: "Check the logs." });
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
    ).toEqual({
      label: "Reason not established",
      detail: "Last confirmed action: create_writer_marker. Check the logs.",
    });
  }
});
