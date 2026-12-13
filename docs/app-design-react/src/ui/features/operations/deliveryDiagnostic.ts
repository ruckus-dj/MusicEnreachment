import type { Locale } from "../../i18n/types";
import catalog from "./deliveryDiagnosticCatalog.json";
import {
  deliveryDiagnosticCopy,
  deliveryDurationLabels,
  deliveryFactLabels,
} from "./deliveryDiagnosticCopy";

interface DeliveryDiagnosticContext {
  action?: string;
  stage?: string;
  osCode?: number;
  sqlState?: string;
  databaseAction?: string;
  role?: string;
  impact?: string;
  retryCondition?: string;
  nextStep?: string;
  durationMs?: number;
  durationBasis?: string;
}

export interface DeliveryFailureCause extends DeliveryDiagnosticContext {
  reason?: string;
  httpStatus?: number;
}

export interface DeliveryDiagnostic extends DeliveryDiagnosticContext {
  referenceId?: string;
  cleanup?: DeliveryFailureCause;
}

export interface DeliveryFailure {
  deliveryReason?: string;
  deliveryHTTPStatus?: number;
  deliveryDiagnostic?: DeliveryDiagnostic;
}

export interface DiagnosticFact {
  label: string;
  value: string;
}

export interface FormattedDeliveryDiagnostic {
  label: string;
  facts: DiagnosticFact[];
  guidance?: string;
  settingsLabel?: string;
  cleanup?: Omit<FormattedDeliveryDiagnostic, "cleanup" | "settingsLabel">;
}

const unknownReason = "reason_unknown";
const reasons: Record<string, Record<Locale, string>> = catalog.reasons;
const { httpStatus, sqlState, osCode, durationMs } = catalog.parameters;
const sqlStatePattern = new RegExp(sqlState.pattern);
const referencePattern = new RegExp(catalog.reference.pattern);

function boundedInteger(value: number | undefined, min: number, max: number) {
  return value !== undefined &&
    Number.isInteger(value) &&
    value >= min &&
    value <= max
    ? value
    : undefined;
}

function formatCause(
  reasonInput: string | undefined,
  statusInput: number | undefined,
  diagnostic: DeliveryDiagnosticContext | undefined,
  locale: Locale,
  kind: string | undefined,
) {
  const reason =
    typeof reasonInput === "string" && Object.hasOwn(reasons, reasonInput)
      ? reasonInput
      : unknownReason;
  const status = boundedInteger(
    statusInput,
    httpStatus.minimum,
    httpStatus.maximum,
  );
  const errno = boundedInteger(
    diagnostic?.osCode,
    osCode.minimum,
    osCode.maximum,
  );
  const copy = deliveryDiagnosticCopy[locale];
  const isStaging =
    diagnostic?.action === "create_staging_directory" &&
    diagnostic.role === "publication_staging";
  const isWriterMarker =
    diagnostic?.action === "create_writer_marker" &&
    diagnostic.role === "writer_marker";
  const exactPermissionFailure =
    kind === "publish_track_v1" &&
    reason === "permission_denied" &&
    errno === 13 &&
    (isStaging || isWriterMarker);
  const label = exactPermissionFailure
    ? isStaging
      ? copy.stagingAccess
      : copy.writerAccess
    : reason === "http_status" && status !== undefined
      ? copy.httpError(status)
      : reasons[reason][locale];

  const facts: DiagnosticFact[] = [];
  for (const [field, values] of Object.entries(deliveryFactLabels)) {
    const key = field as keyof typeof deliveryFactLabels;
    const code = diagnostic?.[key];
    if (typeof code === "string" && Object.hasOwn(values, code)) {
      facts.push({
        label: copy[key],
        value: (values as Record<string, Record<Locale, string>>)[code][locale],
      });
    }
  }
  if (status !== undefined)
    facts.push({ label: "HTTP", value: String(status) });
  if (errno !== undefined) {
    facts.push({
      label: copy.osCode,
      value: exactPermissionFailure ? "EACCES (13)" : String(errno),
    });
  }
  if (
    typeof diagnostic?.sqlState === "string" &&
    sqlStatePattern.test(diagnostic.sqlState)
  ) {
    facts.push({ label: "SQLSTATE", value: diagnostic.sqlState });
  }
  const duration = boundedInteger(
    diagnostic?.durationMs,
    durationMs.minimum,
    durationMs.maximum,
  );
  const basis = diagnostic?.durationBasis;
  if (
    duration !== undefined &&
    typeof basis === "string" &&
    Object.hasOwn(deliveryDurationLabels, basis)
  ) {
    facts.push({
      label:
        deliveryDurationLabels[basis as keyof typeof deliveryDurationLabels][
          locale
        ],
      value: new Intl.NumberFormat(locale, {
        style: "unit",
        unit: "millisecond",
      }).format(duration),
    });
  }
  return {
    label,
    facts,
    exactPermissionFailure,
    unknown: reason === unknownReason,
  };
}

/** A gallery item has no operation-level fallback reason or guidance. */
export function formatRecordedFailure(
  failure: Pick<
    DeliveryFailureCause,
    "reason" | "stage" | "httpStatus" | "durationMs" | "durationBasis"
  >,
  locale: Locale,
) {
  const { reason, stage, httpStatus, durationMs, durationBasis } = failure;
  const { unknown, facts } = formatCause(
    reason,
    httpStatus,
    { stage, durationMs, durationBasis },
    locale,
    undefined,
  );
  return {
    reason: !unknown && reason ? reasons[reason][locale] : undefined,
    facts,
  };
}

/** Present only catalogued reasons and independently confirmed, bounded facts. */
export function formatDeliveryDiagnostic(
  {
    kind,
    deliveryReason,
    deliveryHTTPStatus,
    deliveryDiagnostic,
  }: DeliveryFailure & {
    kind?: string;
  },
  locale: Locale,
): FormattedDeliveryDiagnostic {
  const copy = deliveryDiagnosticCopy[locale];
  const primary = formatCause(
    deliveryReason,
    deliveryHTTPStatus,
    deliveryDiagnostic,
    locale,
    kind,
  );
  const reference = deliveryDiagnostic?.referenceId;
  const hasReference =
    typeof reference === "string" && referencePattern.test(reference);
  if (hasReference)
    primary.facts.push({ label: copy.reference, value: reference });
  const secondary = deliveryDiagnostic?.cleanup;
  const cleanup = secondary
    ? formatCause(
        secondary.reason,
        secondary.httpStatus,
        secondary,
        locale,
        kind,
      )
    : undefined;
  return {
    label: primary.label,
    facts: primary.facts,
    guidance: hasReference
      ? copy.findReference
      : primary.unknown
        ? copy.inspectLogs
        : undefined,
    settingsLabel: primary.exactPermissionFailure
      ? copy.openSettings
      : undefined,
    cleanup:
      cleanup && (cleanup.facts.length > 0 || !cleanup.unknown)
        ? { label: cleanup.label, facts: cleanup.facts }
        : undefined,
  };
}
