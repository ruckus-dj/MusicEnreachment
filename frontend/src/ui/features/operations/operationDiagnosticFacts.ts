import type { Locale } from "../../i18n/types";
import {
  type DiagnosticFact,
  formatDeliveryDiagnostic,
} from "./deliveryDiagnostic";
import { deliveryDiagnosticCopy } from "./deliveryDiagnosticCopy";
import type {
  OperationAttemptMetadata,
  ProviderFailureDiagnostic,
} from "./operationsScreenModel";

function isCount(value: number | undefined, minimum: number): value is number {
  return value !== undefined && Number.isSafeInteger(value) && value >= minimum;
}

function artistSearchBudget({
  mandatoryArtistSearch,
}: OperationAttemptMetadata) {
  const { reservedAttempts, maxAttempts } = mandatoryArtistSearch ?? {};
  if (
    isCount(reservedAttempts, 0) &&
    isCount(maxAttempts, 1) &&
    reservedAttempts <= maxAttempts
  ) {
    return { reservedAttempts, maxAttempts };
  }
}

export function operationAttemptFacts(
  attempts: OperationAttemptMetadata,
  locale: Locale,
): DiagnosticFact[] {
  const copy = deliveryDiagnosticCopy[locale];
  const number = new Intl.NumberFormat(locale);
  const facts: DiagnosticFact[] = [];
  for (const key of ["operationAttempt", "riverAttempt"] as const) {
    if (isCount(attempts[key], 1)) {
      facts.push({ label: copy[key], value: number.format(attempts[key]) });
    }
  }
  const budget = artistSearchBudget(attempts);
  if (budget) {
    facts.push({
      label: copy.artistSearch,
      value: `${number.format(budget.reservedAttempts)} / ${number.format(budget.maxAttempts)}`,
    });
  }
  return facts;
}

export function mandatoryArtistSearchTimeout(
  delivery: OperationAttemptMetadata & { deliveryReason?: string },
  locale: Locale,
) {
  if (
    artistSearchBudget(delivery) &&
    (delivery.deliveryReason === "http_deadline" ||
      delivery.deliveryReason === "deadline_exceeded")
  ) {
    return deliveryDiagnosticCopy[locale].mandatoryArtistTimeout;
  }
}

const operationIdPattern =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const riverJobIdPattern = /^[1-9][0-9]{0,18}$/;

export function providerFailureFacts(
  child: ProviderFailureDiagnostic,
  locale: Locale,
) {
  if (
    typeof child.operationId !== "string" ||
    !operationIdPattern.test(child.operationId)
  )
    return;
  const copy = deliveryDiagnosticCopy[locale];
  const facts: DiagnosticFact[] = [
    { label: copy.operationId, value: child.operationId },
  ];
  if (
    typeof child.riverJobId === "string" &&
    riverJobIdPattern.test(child.riverJobId)
  ) {
    facts.push({ label: copy.riverJobId, value: child.riverJobId });
  }
  const diagnostic =
    child.deliveryReason || child.deliveryDiagnostic || child.deliveryHTTPStatus
      ? formatDeliveryDiagnostic(child, locale)
      : undefined;
  return {
    label: mandatoryArtistSearchTimeout(child, locale) ?? diagnostic?.label,
    facts: [
      ...facts,
      ...operationAttemptFacts(child, locale),
      ...(diagnostic?.facts ?? []),
    ],
    guidance: diagnostic?.guidance,
    cleanup: diagnostic?.cleanup,
  };
}
