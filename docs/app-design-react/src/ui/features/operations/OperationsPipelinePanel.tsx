import { useId } from "react";
import type { Locale } from "../../i18n/types";
import { libraryReleaseHref } from "../library/libraryDetailRoute";
import { AutomaticPublicationIssues } from "./AutomaticPublicationIssues";
import { formatDeliveryDiagnostic } from "./deliveryDiagnostic";
import { OperationDiagnosticDetails } from "./OperationDiagnosticDetails";
import {
  isOperationsPipelinePool,
  operationsPipelineCopy,
  operationsPipelineExecutionStageLabel,
  operationsPipelineOperationKindLabel,
  operationsPipelinePoolLabel,
  operationsPipelineStageLabel,
  operationsPipelineStageWorkloadLabel,
} from "./operationsPipelineCopy";
import { formatOperationTimestamp } from "./operationTimestamp";
import type {
  OperationsPipelineDetachedDelivery,
  OperationsPipelinePool,
  OperationsPipelineProviderState,
  OperationsPipelineRun,
  OperationsPipelineRunningOperation,
  OperationsPipelineSnapshot,
  OperationsPipelineStage,
  OperationsPipelineStageRetry,
  OperationsPipelineStageWorkloadBucket,
} from "./pipelineSnapshot";

/**
 * Compact, read-only summary of background pipeline capacity and scan runs.
 *
 * The summary deliberately contains no global `status` or `alert` live
 * region: the Operations list already owns those roles, and a second one would
 * make the list's loading and error states ambiguous. The section reports its
 * own busy state and states load failures as plain localized text.
 */

const panelClass =
  "min-w-0 overflow-hidden rounded-[var(--table-radius)] border border-[var(--line)] bg-[var(--surface)]";
const badgeClass =
  "inline-flex w-max max-w-full items-center rounded-full border px-2 py-0.5 text-xs font-medium";
const neutralBadgeClass =
  "border-[var(--line)] bg-[var(--raised)] text-[var(--muted)]";
const infoBadgeClass =
  "border-[color-mix(in_srgb,var(--info)_25%,transparent)] bg-[var(--info-soft)] text-[var(--info)]";
const warningBadgeClass =
  "border-[color-mix(in_srgb,var(--warning)_30%,transparent)] bg-[var(--warning-soft)] text-[var(--warning)]";
const providerStateToneClass: Record<OperationsPipelineProviderState, string> =
  {
    reading_cache: infoBadgeClass,
    waiting_http_slot: warningBadgeClass,
    waiting_rate_limit: warningBadgeClass,
    http_request: infoBadgeClass,
    processing_response: infoBadgeClass,
    saving_result: infoBadgeClass,
    deferred_retry: warningBadgeClass,
  };

function shortIdentifier(value: string) {
  return value.length > 12 ? `${value.slice(0, 8)}…` : value;
}

function RunningOperation({
  locale,
  kind,
  operationId,
  providerState,
  executionStage,
  count,
}: {
  locale: Locale;
  kind: string;
  operationId?: string;
  providerState?: OperationsPipelineProviderState;
  executionStage?: string;
  count: number;
}) {
  const copy = operationsPipelineCopy[locale];
  const stageLabel = providerState
    ? copy.providerState[providerState]
    : executionStage &&
      operationsPipelineExecutionStageLabel(locale, executionStage);
  return (
    <li className="inline-flex min-w-0 max-w-full flex-wrap items-center gap-x-1.5 gap-y-0.5 rounded-[var(--control-radius)] border border-[var(--line)] bg-[var(--raised)] px-2 py-0.5 text-xs text-[var(--ink)]">
      <span className="min-w-0 truncate">
        {operationsPipelineOperationKindLabel(locale, kind)}
      </span>
      {operationId && (
        <span
          className="font-mono text-[0.7rem] text-[var(--muted)]"
          title={operationId}
        >
          <span aria-hidden="true">{shortIdentifier(operationId)}</span>
          <span className="sr-only">{copy.operationId(operationId)}</span>
        </span>
      )}
      {stageLabel && (
        <span
          className={`${badgeClass} ${providerState ? providerStateToneClass[providerState] : infoBadgeClass}`}
        >
          {stageLabel}
        </span>
      )}
      {count > 1 && (
        <span className="text-[var(--muted)]">{copy.runningCount(count)}</span>
      )}
    </li>
  );
}

function groupRunningOperations(
  running: readonly OperationsPipelineRunningOperation[],
) {
  const groups = new Map<
    string,
    { operation: OperationsPipelineRunningOperation; count: number }
  >();
  for (const operation of running) {
    const key = JSON.stringify([
      operation.kind,
      operation.operationId,
      operation.providerState,
      operation.executionStage,
    ]);
    const group = groups.get(key);
    if (group) group.count += 1;
    else groups.set(key, { operation, count: 1 });
  }
  return groups;
}

function PoolRow({
  locale,
  pool,
}: {
  locale: Locale;
  pool: OperationsPipelinePool;
}) {
  const copy = operationsPipelineCopy[locale];
  return (
    <tr className="border-t border-[var(--line)] first:border-t-0 align-top">
      <th
        scope="row"
        className="py-1 pr-3 text-left text-sm font-medium text-[var(--ink)]"
      >
        {operationsPipelinePoolLabel(locale, pool.name)}
        {pool.running.length > 0 && (
          <ul className="m-0 mt-1 flex min-w-0 flex-wrap gap-1 p-0 font-normal">
            {Array.from(
              groupRunningOperations(pool.running),
              ([key, { operation, count }]) => (
                <RunningOperation
                  key={key}
                  locale={locale}
                  {...operation}
                  count={count}
                />
              ),
            )}
          </ul>
        )}
      </th>
      <td className="py-1 text-right text-xs text-[var(--muted)] [font-variant-numeric:tabular-nums]">
        <span className="inline-block">
          {copy.poolBusy(pool.busy, pool.limit)}
        </span>{" "}
        <span className="inline-block">· {copy.poolReady(pool.ready)}</span>
      </td>
    </tr>
  );
}

const failureLinkClass =
  "text-[var(--accent-strong)] underline underline-offset-2 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--focus)]";

function PublicationFailureDetails({
  releaseIds,
  openRelease,
  explanation,
  nextStep,
  truncatedNotice,
}: {
  releaseIds: readonly string[];
  openRelease: (id: string) => string;
  explanation: string;
  nextStep: string;
  truncatedNotice?: string;
}) {
  return (
    <div className="col-span-full w-full space-y-0.5 pt-1">
      <p className="text-[var(--ink)]">{explanation}</p>
      <p className="text-[var(--muted)]">{nextStep}</p>
      <ul className="m-0 flex list-none flex-wrap gap-x-3 gap-y-1 p-0">
        {releaseIds.map((releaseId) => (
          <li key={releaseId}>
            <a
              className={failureLinkClass}
              href={libraryReleaseHref(releaseId)}
              title={releaseId}
            >
              {openRelease(shortIdentifier(releaseId))}
            </a>
          </li>
        ))}
      </ul>
      {truncatedNotice && (
        <p className="text-[var(--muted)]">{truncatedNotice}</p>
      )}
    </div>
  );
}

const stageWorkloadBuckets = [
  "active",
  "ready",
  "waitingDependency",
  "delayed",
  "blocked",
  "failed",
] as const satisfies readonly OperationsPipelineStageWorkloadBucket[];

const stageCountTone = (
  bucket: OperationsPipelineStageWorkloadBucket,
  count: number,
) => {
  if (count === 0) return "text-[var(--muted)]";
  if (bucket === "blocked") return "text-[var(--warning)]";
  if (bucket === "failed") return "text-[var(--error)]";
  return "text-[var(--ink)]";
};

const utcTimestampOptions = {
  year: "numeric",
  month: "short",
  day: "numeric",
  hour: "2-digit",
  minute: "2-digit",
  second: "2-digit",
  hourCycle: "h23",
  timeZone: "UTC",
} as const;

function StageRetry({
  locale,
  retry,
}: {
  locale: Locale;
  retry: OperationsPipelineStageRetry;
}) {
  const { stageRetry: copy, backgroundTask } = operationsPipelineCopy[locale];
  const {
    scheduledAt,
    positions,
    riverJobId,
    jobKind,
    operationId,
    riverAttempt,
    partial,
  } = retry;
  const scheduledDate = new Date(scheduledAt);
  const taskLabel = operationsPipelineOperationKindLabel(locale, jobKind);
  const diagnostic = formatDeliveryDiagnostic(
    { ...retry, kind: jobKind },
    locale,
  );
  return (
    <div className="col-span-full grid min-w-0 gap-1 py-1 text-[var(--ink)]">
      <div className="flex flex-wrap items-baseline gap-x-3 gap-y-0.5">
        <span className={`${badgeClass} ${warningBadgeClass}`}>
          {copy.waiting}
        </span>
        <span className="text-[var(--muted)]">
          {positions === undefined
            ? copy.positionsUnknown
            : partial
              ? copy.knownPositions(positions)
              : copy.positions(positions)}
        </span>
      </div>
      <p className="m-0 text-[var(--muted)] [font-variant-numeric:tabular-nums]">
        {Number.isNaN(scheduledDate.getTime()) ? (
          copy.scheduleUnknown
        ) : (
          <>
            {partial ? copy.earliestKnown : copy.next}{" "}
            <time dateTime={scheduledAt}>
              {scheduledDate.toLocaleString(locale, {
                ...utcTimestampOptions,
                timeZoneName: "short",
              })}
            </time>
          </>
        )}
      </p>
      <OperationDiagnosticDetails
        key={riverJobId}
        className="wrap-anywhere"
        locale={locale}
        summary={copy.details(riverJobId)}
        diagnostic={{
          ...diagnostic,
          facts: [
            { label: copy.jobId, value: riverJobId },
            {
              label: copy.jobKind,
              value: taskLabel === jobKind ? backgroundTask : taskLabel,
            },
            ...(operationId
              ? [{ label: copy.operationId, value: operationId }]
              : []),
            ...(riverAttempt !== undefined &&
            Number.isSafeInteger(riverAttempt) &&
            riverAttempt > 0
              ? [
                  {
                    label: copy.riverAttempt,
                    value: riverAttempt.toLocaleString(locale),
                  },
                ]
              : []),
            { label: copy.reason, value: diagnostic.label },
            ...diagnostic.facts,
          ],
        }}
      />
    </div>
  );
}

function StageRow({
  locale,
  stage,
}: {
  locale: Locale;
  stage: OperationsPipelineStage;
}) {
  const copy = operationsPipelineCopy[locale];
  const {
    name,
    pending,
    errors,
    currentErrors,
    manual,
    currentManual,
    workload,
    artworkFailures,
    lyricsFailureReleaseIds,
  } = stage;
  // Stage issues can have different units from workload failures, so equal
  // counts do not prove that they describe the same work.
  const showManual =
    currentManual !== undefined ||
    manual > 0 ||
    name === "matching" ||
    name === "publication";
  return (
    <li className="grid min-w-0 grid-cols-[minmax(0,7.5rem)_minmax(0,1fr)] items-baseline gap-x-2 gap-y-0.5 max-[380px]:grid-cols-1">
      <span className="text-[var(--muted)] [overflow-wrap:anywhere]">
        {operationsPipelineStageLabel(locale, name)}
      </span>
      <div className="flex min-w-0 flex-wrap gap-x-3 gap-y-0.5 [font-variant-numeric:tabular-nums]">
        {!workload || workload.partial ? (
          <span className="text-[var(--muted)]">
            {workload ? copy.stageWorkloadPartial : copy.stageWorkloadUnknown}
          </span>
        ) : null}
        {workload
          ? stageWorkloadBuckets.map((bucket) => {
              const count = workload[bucket];
              return workload.partial && count === 0 ? null : (
                <span key={bucket} className={stageCountTone(bucket, count)}>
                  {operationsPipelineStageWorkloadLabel(locale, bucket, count)}
                </span>
              );
            })
          : pending > 0 && (
              <span className="text-[var(--muted)]">
                {copy.stageRecordedPending(pending)}
              </span>
            )}
        <span
          className={
            (currentErrors ?? 0) > 0
              ? "text-[var(--error)]"
              : "text-[var(--muted)]"
          }
        >
          {currentErrors === undefined
            ? copy.stageUnresolvedErrorsUnknown
            : copy.stageUnresolvedErrors(currentErrors)}
        </span>
        {currentErrors === undefined && errors > 0 && (
          <span className="text-[var(--muted)]">
            {copy.stageRecordedErrors(errors)}
          </span>
        )}
        {showManual && (
          <span
            className={
              (currentManual ?? 0) > 0
                ? "text-[var(--warning)]"
                : "text-[var(--muted)]"
            }
          >
            {currentManual === undefined
              ? copy.stageManualDecisionsUnknown
              : copy.stageManualDecisions(currentManual)}
          </span>
        )}
        {currentManual === undefined && manual > 0 && (
          <span className="text-[var(--muted)]">
            {copy.stageHistoricalManual(manual)}
          </span>
        )}
      </div>
      {stage.retry && <StageRetry locale={locale} retry={stage.retry} />}
      {name === "publication" &&
        artworkFailures &&
        artworkFailures.length > 0 && (
          <PublicationFailureDetails
            releaseIds={artworkFailures.map(({ releaseId }) => releaseId)}
            openRelease={copy.openRelease}
            explanation={copy.artworkUnavailable}
            nextStep={copy.artworkNextStep}
            truncatedNotice={
              stage.artworkFailuresTruncated
                ? copy.artworkFailuresTruncated
                : undefined
            }
          />
        )}
      {name === "publication" &&
        lyricsFailureReleaseIds &&
        lyricsFailureReleaseIds.length > 0 && (
          <PublicationFailureDetails
            releaseIds={lyricsFailureReleaseIds}
            openRelease={copy.openRelease}
            explanation={copy.lyricsUnavailable}
            nextStep={copy.lyricsNextStep}
            truncatedNotice={
              stage.lyricsFailuresTruncated
                ? copy.lyricsFailuresTruncated
                : undefined
            }
          />
        )}
      {name === "publication" &&
        stage.manualFailures &&
        stage.manualFailures.length > 0 && (
          <div className="col-span-full w-full space-y-0.5 pt-1">
            <p className="m-0 font-medium text-[var(--muted)]">
              {copy.manualFailureHistory}
            </p>
            <ul className="m-0 list-none space-y-0.5 p-0">
              {stage.manualFailures.map(({ reason, positionId }) => (
                <li
                  key={`${reason}:${positionId}`}
                  className="flex flex-wrap gap-x-2 gap-y-0.5"
                >
                  <span title={positionId}>
                    {copy.manualFailureTrack(shortIdentifier(positionId))}
                  </span>
                  <span className="text-[var(--muted)]">
                    {reason === "automatic_album_manual_source_required"
                      ? copy.manualSourceRecorded
                      : copy.manualLyricsRecorded}
                  </span>
                </li>
              ))}
            </ul>
            {stage.manualFailuresTruncated && (
              <p className="text-[var(--muted)]">
                {copy.manualFailuresTruncated}
              </p>
            )}
          </div>
        )}
    </li>
  );
}

function RunTimestamp({ value, locale }: { value: string; locale: Locale }) {
  return (
    <time dateTime={value} className="[font-variant-numeric:tabular-nums]">
      {new Date(value).toLocaleString(locale, utcTimestampOptions)} UTC
    </time>
  );
}

function RunRow({
  locale,
  run,
}: {
  locale: Locale;
  run: OperationsPipelineRun;
}) {
  const copy = operationsPipelineCopy[locale];
  const target = run.target || copy.runScanId(shortIdentifier(run.scanId));
  const { automaticCompletedAt, lastOutputGeneratedAt } = run;
  return (
    <li className="grid min-w-0 gap-1.5 border-t border-[var(--line)] py-2 first:border-t-0 first:pt-0 last:pb-0">
      <div className="flex min-w-0 flex-wrap items-baseline justify-between gap-x-3 gap-y-1">
        <div className="min-w-0">
          <p
            className="m-0 max-w-full truncate text-sm font-medium text-[var(--ink)]"
            title={run.target}
          >
            {target}
          </p>
          <p className="m-0 text-xs text-[var(--muted)]">
            {copy.runAttempt(run.attempt)}
            <span aria-hidden="true"> · </span>
            <span title={run.scanId}>
              {copy.runScanId(shortIdentifier(run.scanId))}
              <span className="sr-only"> {run.scanId}</span>
            </span>
          </p>
        </div>
        <span
          className={`${badgeClass} ${automaticCompletedAt ? neutralBadgeClass : infoBadgeClass}`}
        >
          {automaticCompletedAt ? (
            <span>
              {copy.runAutomaticCompleted}:{" "}
              <RunTimestamp value={automaticCompletedAt} locale={locale} />
            </span>
          ) : (
            copy.runUnconfirmed
          )}
        </span>
      </div>
      {lastOutputGeneratedAt && (
        <p className="m-0 text-xs text-[var(--muted)]">
          {copy.runLastOutputGenerated}:{" "}
          <RunTimestamp value={lastOutputGeneratedAt} locale={locale} />
        </p>
      )}
      {run.stages.length > 0 ? (
        <ul className="m-0 grid list-none gap-0.5 p-0 text-xs max-[380px]:gap-1.5">
          {run.stages.map((stage) => (
            <StageRow key={stage.name} locale={locale} stage={stage} />
          ))}
        </ul>
      ) : (
        <p className="m-0 text-xs text-[var(--muted)]">{copy.noStages}</p>
      )}
    </li>
  );
}

function DetachedDeliveryList({
  locale,
  title,
  deliveries,
}: {
  locale: Locale;
  title: string;
  deliveries: readonly OperationsPipelineDetachedDelivery[];
}) {
  const copy = operationsPipelineCopy[locale];
  return (
    <details className="min-w-0 border-t border-[var(--line)] px-4 py-2.5">
      <summary className="cursor-pointer rounded-sm text-sm font-medium text-[var(--ink)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--focus)]">
        {title}
      </summary>
      <ul className="m-0 mt-1.5 list-none divide-y divide-[var(--line)] p-0 text-xs">
        {deliveries.map((delivery) => {
          const label = operationsPipelineOperationKindLabel(
            locale,
            delivery.kind,
          );
          const diagnostic = formatDeliveryDiagnostic(delivery, locale);
          return (
            <li
              key={delivery.id}
              className="flex flex-wrap items-baseline gap-x-3 gap-y-0.5 py-1.5"
            >
              <span className="font-medium text-[var(--ink)]">
                {label === delivery.kind ? copy.backgroundTask : label}
              </span>
              <span className="text-[var(--ink)]">{diagnostic.label}</span>
              {delivery.riverAttempt !== undefined &&
                Number.isSafeInteger(delivery.riverAttempt) &&
                delivery.riverAttempt > 0 && (
                  <span className="text-[var(--muted)]">
                    {copy.riverAttempt(delivery.riverAttempt)}
                  </span>
                )}
              <time
                className="text-[var(--muted)] [font-variant-numeric:tabular-nums]"
                dateTime={delivery.at}
              >
                {formatOperationTimestamp(delivery.at, locale)}
              </time>
              <OperationDiagnosticDetails
                className="basis-full"
                diagnostic={diagnostic}
                locale={locale}
              />
            </li>
          );
        })}
      </ul>
    </details>
  );
}

export function OperationsPipelinePanel({
  locale,
  pipeline,
}: {
  locale: Locale;
  pipeline: OperationsPipelineSnapshot;
}) {
  const copy = operationsPipelineCopy[locale];
  const headingId = useId();
  const poolsHeadingId = useId();
  const runsHeadingId = useId();
  const subprocessesHeadingId = useId();
  const pools = (pipeline.pools ?? []).filter((pool) =>
    isOperationsPipelinePool(pool.name),
  );
  const runs = pipeline.runs ?? [];
  const scheduledRetries = pipeline.scheduledRetries ?? [];
  const recentFailures = pipeline.recentDeliveryFailures ?? [];

  return (
    <section
      aria-labelledby={headingId}
      aria-busy={pipeline.status === "loading" || undefined}
      className={panelClass}
    >
      <div className="border-b border-[var(--line)] px-4 py-3">
        <h2
          id={headingId}
          className="m-0 text-base font-semibold text-[var(--ink)]"
        >
          {copy.title}
        </h2>
        <p className="mt-0.5 mb-0 max-w-[75ch] text-xs text-[var(--muted)]">
          {copy.description}
        </p>
      </div>
      {pipeline.status === "loading" ? (
        <p className="m-0 px-4 py-3 text-sm text-[var(--muted)]">
          {copy.loading}
        </p>
      ) : pipeline.status === "error" ? (
        <p className="m-0 px-4 py-3 text-sm text-[var(--error)]">
          {copy.loadError}
        </p>
      ) : (
        <div className="grid gap-5 px-4 py-3 min-[900px]:grid-cols-[minmax(0,1.55fr)_minmax(0,1fr)] min-[900px]:gap-x-8">
          <section aria-labelledby={poolsHeadingId} className="min-w-0">
            <h3
              id={poolsHeadingId}
              className="m-0 text-sm font-semibold text-[var(--ink)]"
            >
              {copy.poolsHeading}
            </h3>
            {pools.length > 0 ? (
              <table
                aria-label={copy.poolsHeading}
                className="mt-1.5 w-full border-collapse"
              >
                <tbody>
                  {pools.map((pool) => (
                    <PoolRow key={pool.name} locale={locale} pool={pool} />
                  ))}
                </tbody>
              </table>
            ) : (
              <p className="mt-1 mb-0 text-sm text-[var(--muted)]">
                {copy.poolsEmpty}
              </p>
            )}
          </section>
          <div className="grid min-w-0 content-start gap-4">
            {pipeline.subprocesses && (
              <section
                aria-labelledby={subprocessesHeadingId}
                className="min-w-0"
              >
                <h3
                  id={subprocessesHeadingId}
                  className="m-0 text-sm font-semibold text-[var(--ink)]"
                >
                  {copy.subprocessesHeading}
                </h3>
                <p className="mt-1 mb-0 text-sm text-[var(--ink)] [font-variant-numeric:tabular-nums]">
                  {copy.subprocessUsage(
                    pipeline.subprocesses.busy,
                    pipeline.subprocesses.limit,
                  )}
                </p>
                <p className="mt-0.5 mb-0 text-xs text-[var(--muted)]">
                  {copy.subprocessesHelp}
                </p>
              </section>
            )}
            <section aria-labelledby={runsHeadingId} className="min-w-0">
              <h3
                id={runsHeadingId}
                className="m-0 text-sm font-semibold text-[var(--ink)]"
              >
                {copy.runsHeading}
              </h3>
              {runs.length > 0 ? (
                <ul
                  aria-label={copy.runsHeading}
                  className="mt-1.5 grid list-none gap-0 p-0"
                >
                  {runs.map((run) => (
                    <RunRow
                      key={`${run.scanId}:${run.attempt}`}
                      locale={locale}
                      run={run}
                    />
                  ))}
                </ul>
              ) : (
                <p className="mt-1 mb-0 text-sm text-[var(--muted)]">
                  {copy.runsEmpty}
                </p>
              )}
            </section>
          </div>
        </div>
      )}
      {pipeline.status === "ready" && (
        <>
          {scheduledRetries.length > 0 && (
            <DetachedDeliveryList
              locale={locale}
              title={copy.scheduledRetries(scheduledRetries.length)}
              deliveries={scheduledRetries}
            />
          )}
          {recentFailures.length > 0 && (
            <DetachedDeliveryList
              locale={locale}
              title={copy.recentDeliveryFailures(recentFailures.length)}
              deliveries={recentFailures}
            />
          )}
          <AutomaticPublicationIssues
            locale={locale}
            issues={pipeline.publicationIssues ?? []}
          />
        </>
      )}
    </section>
  );
}
