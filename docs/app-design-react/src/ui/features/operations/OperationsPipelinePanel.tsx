import { useId } from "react";
import type { Locale } from "../../i18n/types";
import {
  operationsPipelineCopy,
  operationsPipelineOperationKindLabel,
  operationsPipelinePoolLabel,
  operationsPipelineStageLabel,
} from "./operationsPipelineCopy";
import { formatOperationTimestamp } from "./operationTimestamp";
import type {
  OperationsPipelinePool,
  OperationsPipelineProviderState,
  OperationsPipelineRun,
  OperationsPipelineRunningOperation,
  OperationsPipelineSnapshot,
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
const waitToneClass: Record<OperationsPipelineProviderState, string> = {
  waiting_limit:
    "border-[color-mix(in_srgb,var(--warning)_30%,transparent)] bg-[var(--warning-soft)] text-[var(--warning)]",
  waiting_response:
    "border-[color-mix(in_srgb,var(--info)_25%,transparent)] bg-[var(--info-soft)] text-[var(--info)]",
};

function shortIdentifier(value: string) {
  return value.length > 12 ? `${value.slice(0, 8)}…` : value;
}

function RunningOperation({
  locale,
  kind,
  operationId,
  providerState,
  count,
}: {
  locale: Locale;
  kind: string;
  operationId?: string;
  providerState?: OperationsPipelineProviderState;
  count: number;
}) {
  const copy = operationsPipelineCopy[locale];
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
      {providerState && (
        <span className={`${badgeClass} ${waitToneClass[providerState]}`}>
          {providerState === "waiting_limit"
            ? copy.waitingLimit
            : copy.waitingResponse}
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
    const key = `${operation.kind}:${operation.operationId ?? ""}:${operation.providerState ?? ""}`;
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
    <li className="grid gap-1 border-t border-[var(--line)] py-2 first:border-t-0 first:pt-0 last:pb-0">
      <div className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1">
        <span className="min-w-0 truncate text-sm font-medium text-[var(--ink)]">
          {operationsPipelinePoolLabel(locale, pool.name)}
        </span>
        <span className="flex flex-wrap items-baseline gap-x-2 text-xs text-[var(--muted)] [font-variant-numeric:tabular-nums]">
          <span>{copy.poolBusy(pool.busy, pool.limit)}</span>
          <span aria-hidden="true">·</span>
          <span>{copy.poolReady(pool.ready)}</span>
        </span>
      </div>
      {pool.running.length > 0 && (
        <div className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1">
          <span className="text-xs text-[var(--muted)]">
            {copy.runningCount(pool.running.length)}
          </span>
          <ul className="m-0 flex min-w-0 flex-wrap gap-1 p-0">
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
        </div>
      )}
    </li>
  );
}

function StageRow({
  locale,
  name,
  pending,
  errors,
  manual,
}: {
  locale: Locale;
  name: string;
  pending: number;
  errors: number;
  manual: number;
}) {
  const copy = operationsPipelineCopy[locale];
  return (
    <li className="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-0.5">
      <span className="min-w-[5.5rem] text-[var(--muted)]">
        {operationsPipelineStageLabel(locale, name)}
      </span>
      <span className="[font-variant-numeric:tabular-nums]">
        {copy.stagePending(pending)}
      </span>
      <span aria-hidden="true" className="text-[var(--muted)]">
        ·
      </span>
      <span
        className={
          errors > 0
            ? "[font-variant-numeric:tabular-nums] text-[var(--error)]"
            : "[font-variant-numeric:tabular-nums] text-[var(--muted)]"
        }
      >
        {copy.stageErrors(errors)}
      </span>
      <span aria-hidden="true" className="text-[var(--muted)]">
        ·
      </span>
      <span
        className={
          manual > 0
            ? "[font-variant-numeric:tabular-nums] text-[var(--warning)]"
            : "[font-variant-numeric:tabular-nums] text-[var(--muted)]"
        }
      >
        {copy.stageManual(manual)}
      </span>
    </li>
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
  return (
    <li className="grid gap-1.5 border-t border-[var(--line)] py-2 first:border-t-0 first:pt-0 last:pb-0">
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
          className={`${badgeClass} ${run.finishedAt ? neutralBadgeClass : infoBadgeClass}`}
        >
          {run.finishedAt
            ? copy.runFinished(formatOperationTimestamp(run.finishedAt, locale))
            : copy.runInProgress}
        </span>
      </div>
      {run.stages.length > 0 ? (
        <ul className="m-0 grid list-none gap-0.5 p-0 text-xs">
          {run.stages.map((stage) => (
            <StageRow
              key={stage.name}
              locale={locale}
              name={stage.name}
              pending={stage.pending}
              errors={stage.errors}
              manual={stage.manual}
            />
          ))}
        </ul>
      ) : (
        <p className="m-0 text-xs text-[var(--muted)]">{copy.noStages}</p>
      )}
    </li>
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
  const pools = pipeline.pools ?? [];
  const runs = pipeline.runs ?? [];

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
              <ul
                aria-label={copy.poolsHeading}
                className="mt-1.5 grid list-none gap-0 p-0"
              >
                {pools.map((pool) => (
                  <PoolRow key={pool.name} locale={locale} pool={pool} />
                ))}
              </ul>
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
    </section>
  );
}
