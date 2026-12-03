/**
 * Host-neutral model for background queue and process limits.
 *
 * The queue identifiers are API contract values, not display copy. They stay
 * untranslated. Numeric drafts are kept as strings so invalid raw input can be
 * restored without being normalized or applied.
 */

export const backgroundLoadMaxWorkers = 32;

export const backgroundLoadQueueIDs = [
  "source-scan",
  "matching-local",
  "publication-preparation",
  "publication-assets",
  "library-artist-photo",
  "library-release-covers",
  "provider-acoustid",
] as const;

export type BackgroundLoadQueueID = (typeof backgroundLoadQueueIDs)[number];

export type BackgroundLoadNumbers = {
  queue_workers: Record<BackgroundLoadQueueID, number>;
  subprocess_limit: number;
  musicbrainz_self_hosted_concurrency: number;
};

export type BackgroundLoadValues = {
  queueWorkers: Record<BackgroundLoadQueueID, string>;
  subprocessLimit: string;
  musicBrainzSelfHostedConcurrency: string;
};

export type BackgroundLoadFieldID =
  | `queue:${BackgroundLoadQueueID}`
  | "subprocess_limit"
  | "musicbrainz_self_hosted_concurrency";

export const backgroundLoadQueueFieldIDs: Record<
  BackgroundLoadQueueID,
  BackgroundLoadFieldID
> = {
  "source-scan": "queue:source-scan",
  "matching-local": "queue:matching-local",
  "publication-preparation": "queue:publication-preparation",
  "publication-assets": "queue:publication-assets",
  "library-artist-photo": "queue:library-artist-photo",
  "library-release-covers": "queue:library-release-covers",
  "provider-acoustid": "queue:provider-acoustid",
};

export const backgroundLoadFieldIDs: readonly BackgroundLoadFieldID[] = [
  ...backgroundLoadQueueIDs.map((queue) => backgroundLoadQueueFieldIDs[queue]),
  "subprocess_limit",
  "musicbrainz_self_hosted_concurrency",
];

function backgroundLoadFieldSuffix(field: BackgroundLoadFieldID) {
  return field.replace(/^queue:/, "");
}

export function backgroundLoadFieldInputID(field: BackgroundLoadFieldID) {
  return `settings-background-load-${backgroundLoadFieldSuffix(field)}`;
}

export function backgroundLoadFieldErrorID(field: BackgroundLoadFieldID) {
  return `${backgroundLoadFieldInputID(field)}-error`;
}

function validBackgroundLoadNumber(value: string) {
  const trimmed = value.trim();
  return (
    /^[1-9]\d*$/.test(trimmed) &&
    Number(trimmed) >= 1 &&
    Number(trimmed) <= backgroundLoadMaxWorkers
  );
}

export function emptyBackgroundLoadValues(): BackgroundLoadValues {
  return {
    queueWorkers: Object.fromEntries(
      backgroundLoadQueueIDs.map((queue) => [queue, ""]),
    ) as Record<BackgroundLoadQueueID, string>,
    subprocessLimit: "",
    musicBrainzSelfHostedConcurrency: "",
  };
}

export function backgroundLoadValues(
  numbers: BackgroundLoadNumbers,
): BackgroundLoadValues {
  return {
    queueWorkers: Object.fromEntries(
      backgroundLoadQueueIDs.map((queue) => [
        queue,
        String(numbers.queue_workers[queue] ?? ""),
      ]),
    ) as Record<BackgroundLoadQueueID, string>,
    subprocessLimit: String(numbers.subprocess_limit),
    musicBrainzSelfHostedConcurrency: String(
      numbers.musicbrainz_self_hosted_concurrency,
    ),
  };
}

export function backgroundLoadNumbers(
  values: BackgroundLoadValues,
): BackgroundLoadNumbers | undefined {
  for (const field of backgroundLoadFieldIDs) {
    if (!validBackgroundLoadNumber(backgroundLoadFieldValue(values, field)))
      return undefined;
  }
  return {
    queue_workers: Object.fromEntries(
      backgroundLoadQueueIDs.map((queue) => [
        queue,
        Number(values.queueWorkers[queue].trim()),
      ]),
    ) as Record<BackgroundLoadQueueID, number>,
    subprocess_limit: Number(values.subprocessLimit.trim()),
    musicbrainz_self_hosted_concurrency: Number(
      values.musicBrainzSelfHostedConcurrency.trim(),
    ),
  };
}

function backgroundLoadFieldValue(
  values: BackgroundLoadValues,
  field: BackgroundLoadFieldID,
): string {
  if (field === "subprocess_limit") return values.subprocessLimit;
  if (field === "musicbrainz_self_hosted_concurrency")
    return values.musicBrainzSelfHostedConcurrency;
  return values.queueWorkers[
    field.slice("queue:".length) as BackgroundLoadQueueID
  ];
}

export function withBackgroundLoadField(
  values: BackgroundLoadValues,
  field: BackgroundLoadFieldID,
  value: string,
): BackgroundLoadValues {
  if (field === "subprocess_limit")
    return { ...values, subprocessLimit: value };
  if (field === "musicbrainz_self_hosted_concurrency")
    return { ...values, musicBrainzSelfHostedConcurrency: value };
  const queue = field.slice("queue:".length) as BackgroundLoadQueueID;
  return {
    ...values,
    queueWorkers: { ...values.queueWorkers, [queue]: value },
  };
}

export function backgroundLoadValuesEqual(
  left: BackgroundLoadValues,
  right: BackgroundLoadValues,
) {
  return backgroundLoadFieldIDs.every(
    (field) =>
      backgroundLoadFieldValue(left, field) ===
      backgroundLoadFieldValue(right, field),
  );
}

export function backgroundLoadInvalidFields(
  values: BackgroundLoadValues,
): Record<BackgroundLoadFieldID, boolean> {
  return Object.fromEntries(
    backgroundLoadFieldIDs.map((field) => [
      field,
      !validBackgroundLoadNumber(backgroundLoadFieldValue(values, field)),
    ]),
  ) as Record<BackgroundLoadFieldID, boolean>;
}
