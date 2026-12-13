import type { Locale } from "../../i18n/types";
import catalog from "./deliveryDiagnosticCatalog.json";

export interface DeliveryDiagnostic {
  referenceId?: string;
  action?: string;
  stage?: string;
  osCode?: number;
  sqlState?: string;
  databaseAction?: string;
}

interface DeliveryFailure {
  deliveryReason?: string;
  deliveryHTTPStatus?: number;
  deliveryDiagnostic?: DeliveryDiagnostic;
}

const unknownReason = "reason_unknown";
const reasons: Record<string, Record<Locale, string>> = catalog.reasons;
const { action, stage, httpStatus, databaseAction, sqlState, osCode } =
  catalog.parameters;
const sqlStatePattern = new RegExp(sqlState.pattern);

function boundedInteger(value: number | undefined, min: number, max: number) {
  return value !== undefined &&
    Number.isInteger(value) &&
    value >= min &&
    value <= max
    ? value
    : undefined;
}

const copy = {
  en: {
    httpError: (status: number) => `Provider returned HTTP ${status}`,
    action: "Last confirmed action",
    stage: "Stage",
    osCode: "OS code",
    databaseAction: "Database action",
    reference: "Diagnostic ID",
    inspectLogs: "Check the logs.",
    findReference: "Search the logs for this ID.",
  },
  ru: {
    httpError: (status: number) => `Провайдер вернул HTTP ${status}`,
    action: "Последнее подтверждённое действие",
    stage: "Этап",
    osCode: "Код ОС",
    databaseAction: "Действие в БД",
    reference: "ID диагностики",
    inspectLogs: "Проверьте журнал.",
    findReference: "Найдите этот ID в журнале.",
  },
};

/** Present only catalogued reasons and independently confirmed, bounded facts. */
export function formatDeliveryDiagnostic(
  { deliveryReason, deliveryHTTPStatus, deliveryDiagnostic }: DeliveryFailure,
  locale: Locale,
) {
  const reason =
    typeof deliveryReason === "string" && Object.hasOwn(reasons, deliveryReason)
      ? deliveryReason
      : unknownReason;
  const status = boundedInteger(
    deliveryHTTPStatus,
    httpStatus.minimum,
    httpStatus.maximum,
  );
  const labels = copy[locale];
  if (reason !== unknownReason) {
    return {
      label:
        reason === "http_status" && status !== undefined
          ? labels.httpError(status)
          : reasons[reason][locale],
    };
  }

  const facts: string[] = [];
  if (
    deliveryDiagnostic?.action &&
    action.values.includes(deliveryDiagnostic.action)
  ) {
    facts.push(`${labels.action}: ${deliveryDiagnostic.action}`);
  }
  if (
    deliveryDiagnostic?.stage &&
    stage.values.includes(deliveryDiagnostic.stage)
  ) {
    facts.push(`${labels.stage}: ${deliveryDiagnostic.stage}`);
  }
  if (status !== undefined) facts.push(`HTTP ${status}`);
  const errno = boundedInteger(
    deliveryDiagnostic?.osCode,
    osCode.minimum,
    osCode.maximum,
  );
  if (errno !== undefined) facts.push(`${labels.osCode}: ${errno}`);
  if (
    typeof deliveryDiagnostic?.sqlState === "string" &&
    sqlStatePattern.test(deliveryDiagnostic.sqlState)
  ) {
    facts.push(`SQLSTATE: ${deliveryDiagnostic.sqlState}`);
  }
  if (
    deliveryDiagnostic?.databaseAction &&
    databaseAction.values.includes(deliveryDiagnostic.databaseAction)
  ) {
    facts.push(
      `${labels.databaseAction}: ${deliveryDiagnostic.databaseAction}`,
    );
  }
  const reference = deliveryDiagnostic?.referenceId;
  const hasReference =
    typeof reference === "string" && /^d1_[0-9a-f]{32}$/.test(reference);
  if (hasReference) {
    facts.push(`${labels.reference}: ${reference}`);
  }
  const nextStep = hasReference ? labels.findReference : labels.inspectLogs;
  return {
    label: reasons[unknownReason][locale],
    detail: facts.length > 0 ? `${facts.join(" · ")}. ${nextStep}` : nextStep,
  };
}
