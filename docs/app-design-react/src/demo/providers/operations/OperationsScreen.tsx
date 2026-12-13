import { useMemo, useRef, useState } from "react";
import { meloTrovePaths } from "../../../ui/app/MeloTroveRoute";
import { libraryPositionHref } from "../../../ui/features/library/libraryDetailRoute";
import type {
  OperationsReadRequest,
  OperationsScreenModel,
} from "../../../ui/features/operations/OperationsScreenView";
import { operationMessages } from "../../../ui/features/operations/operationMessages";
import {
  type OperationsKindSelection,
  type OperationsStatusFilter,
  operationsLastPageOffset,
  operationsPageSize,
} from "../../../ui/features/operations/operationsFilters";
import { presentOperationRow } from "../../../ui/features/operations/operationsRowPresentation";
import type {
  OperationsRowAction,
  OperationsScreenRow,
} from "../../../ui/features/operations/operationsScreenModel";
import { settingsMessages } from "../../../ui/features/settings/settingsFormMessages";
import { sourceDetailHref } from "../../../ui/features/sources/sourcesRoute";
import { matchingRecheckAbandonFixture } from "../../fixtures/matchingRecheckAbandonFixture";
import {
  type QueuedOperationFixture,
  queuedOperationFixtures,
} from "../../fixtures/operationsQueueFixtures";
import { useI18n } from "../demoPreferences";
import { originalPositionHref, recoveryFixture } from "../library/catalogData";
import type { DeletionOperation } from "../library/DeletionRequest";
import {
  demoToolDownloadPercent,
  type SetupToolDownload,
  type SetupToolMove,
} from "../setup/useSetupToolDownloadsDemoProvider";
import type { SourceRoot } from "../sources/SourcesScreen";
import type { SourceArtifactCleanupDemoExecution } from "../sources/sourceArtifactCleanupDemoProvider";
import { sourceMessage } from "../sources/sourceInventoryMessages";
import type {
  DemoScanAttempt,
  DemoScanState,
} from "../sources/useSourceScanDemoProvider";
import {
  mandatoryArtistSearchRetry,
  publicationPermissionFailure,
} from "./operationDiagnosticFixtures";
import { operationsDemoMessages } from "./operationsDemoMessages";
import type {
  DemoOperationStatus,
  OperationsDemoProvider,
} from "./useOperationsDemoProvider";

const emptyScanAttempts: readonly DemoScanAttempt[] = [];
const emptySourceRoots: readonly SourceRoot[] = [];
const emptyToolDownloads: readonly SetupToolDownload[] = [];
const emptyToolMoves: readonly SetupToolMove[] = [];

const queueOperationKinds = {
  publishTrack: "publish_track_v1",
  analyzeSource: "analyze_source_file",
  removeLibrary: "remove_library",
  matchIncoming: "match_incoming_files",
} as const satisfies Record<QueuedOperationFixture["operation"], string>;

type VisibleOperationStatus =
  | Exclude<DemoOperationStatus, "succeeded">
  | "waiting_retry";
type OperationsKindFilter = Exclude<OperationsKindSelection, "all">;

interface ScreenRow {
  row: OperationsScreenRow;
  status: VisibleOperationStatus;
  category?: OperationsKindFilter;
  createdAt: number;
}

function toolActions(
  id: string,
  onRetry?: (id: string) => void,
  onDismiss?: (id: string) => void,
): OperationsRowAction[] {
  const actions: OperationsRowAction[] = [];
  if (onRetry) actions.push({ kind: "retry", onPress: () => onRetry(id) });
  if (onDismiss)
    actions.push({ kind: "dismiss", onPress: () => onDismiss(id) });
  return actions;
}

const statusOrder: Record<VisibleOperationStatus, number> = {
  failed: 0,
  running: 1,
  waiting_retry: 2,
  queued: 3,
};

function matchesStatus(row: ScreenRow, filter: OperationsStatusFilter) {
  if (filter === "all") return true;
  if (row.status === "waiting_retry")
    return filter === "attention" || filter === "queued";
  if (filter === "attention")
    return row.status === "failed" || row.status === "running";
  return row.status === filter;
}

function scanAttemptStatus(state: DemoScanState): DemoOperationStatus {
  switch (state.kind) {
    case "queued":
      return "queued";
    case "traversing":
    case "applying":
      return "running";
    case "fixtureFailure":
      return "failed";
    default:
      return "succeeded";
  }
}

interface DemoOperationsScreenProps {
  deletions: DeletionOperation[];
  provider: OperationsDemoProvider;
  isTargetCurrent?: (href: string) => boolean;
  /** Resolves a removal's track to its owning release in the current catalog. */
  positionHrefForTrack?: (positionId: string) => string | undefined;
  /** Scan attempts owned by the source controller; history stays outside Operations. */
  scanAttempts?: readonly DemoScanAttempt[];
  sourceRoots?: readonly SourceRoot[];
  onScanRoot?: (root: SourceRoot) => void;
  sourceCleanup?: Pick<
    SourceArtifactCleanupDemoExecution,
    "operation" | "isPending" | "failedOperations"
  >;
  queue?: readonly QueuedOperationFixture[];
  toolDownloads?: readonly SetupToolDownload[];
  onRetryToolDownload?: (id: string) => void;
  onDismissToolDownload?: (id: string) => void;
  toolMoves?: readonly SetupToolMove[];
  onRetryToolMove?: (id: string) => void;
  onDismissToolMove?: (id: string) => void;
}

export function useDemoOperationsModel(
  {
    deletions,
    provider,
    isTargetCurrent,
    positionHrefForTrack,
    scanAttempts = emptyScanAttempts,
    sourceRoots = emptySourceRoots,
    onScanRoot,
    sourceCleanup,
    queue = queuedOperationFixtures,
    toolDownloads = emptyToolDownloads,
    onRetryToolDownload,
    onDismissToolDownload,
    toolMoves = emptyToolMoves,
    onRetryToolMove,
    onDismissToolMove,
  }: DemoOperationsScreenProps,
  { location, search }: OperationsReadRequest,
): OperationsScreenModel {
  const { locale } = useI18n();
  const copy = operationsDemoMessages[locale];
  const [demoStartedAt] = useState(() =>
    Math.max(Date.now(), (queue[0]?.createdAt ?? 0) + 60_000),
  );
  const deletionRows = useRef(
    new WeakMap<DeletionOperation, { id: string; createdAt: number }>(),
  );
  const nextDeletionId = useRef(0);
  const collator = useMemo(
    () => new Intl.Collator(locale, { sensitivity: "base", numeric: true }),
    [locale],
  );

  const rows = useMemo(() => {
    const result: ScreenRow[] = [];
    function currentHref(href?: string) {
      return href && (!isTargetCurrent || isTargetCurrent(href))
        ? href
        : undefined;
    }

    function addRow(
      rowStatus: DemoOperationStatus,
      category: OperationsKindFilter | undefined,
      row: Omit<OperationsScreenRow, "state" | "createdAt">,
      createdAt = demoStartedAt,
    ) {
      if (rowStatus === "succeeded") return;
      result.push({
        status:
          row.displayState === "waiting_retry" ? "waiting_retry" : rowStatus,
        category,
        createdAt,
        row: {
          ...row,
          createdAt,
          targetHref: currentHref(row.targetHref),
          state: rowStatus,
        },
      });
    }

    addRow(provider.signals, "publication", {
      id: "signals",
      targetLabel: copy.signalsTrack,
      targetHref: matchingRecheckAbandonFixture.targetHref,
      kind: "publish_track_v1",
      ...(provider.signals === "failed"
        ? {
            ...publicationPermissionFailure,
            safeError: `${copy.writeAccessFailure}. ${copy.prepareAgain}`,
          }
        : {}),
      actions: [
        { kind: "retry", onPress: provider.retrySignals },
        {
          kind: "abandon",
          readPreview: () =>
            provider.signals === "failed"
              ? {
                  positions: matchingRecheckAbandonFixture.positions,
                  confirm: () => {
                    provider.abandonSignals();
                    return { kind: "removed" };
                  },
                }
              : undefined,
        },
      ],
    });
    addRow(provider.recovery, "publication", {
      id: "recovery",
      targetLabel: copy.recoveryTrack,
      targetHref: originalPositionHref(recoveryFixture.trackId),
      kind: "publish_track_v1",
      safeError: copy.knownTargetMissingResult,
      actions: [{ kind: "retry", onPress: provider.retryRecovery }],
    });
    if (provider.mandatoryArtistSearchWaiting) {
      addRow(
        "running",
        "matching",
        {
          ...mandatoryArtistSearchRetry,
          safeError: copy.mandatoryArtistSearchTimeout,
        },
        mandatoryArtistSearchRetry.createdAt,
      );
    }

    for (const operation of deletions) {
      let identity = deletionRows.current.get(operation);
      if (!identity) {
        identity = {
          id: `removal-${++nextDeletionId.current}`,
          createdAt: Math.max(
            Date.now(),
            demoStartedAt + nextDeletionId.current,
          ),
        };
        deletionRows.current.set(operation, identity);
      }
      const state = provider.deletionStates.get(operation);
      const failure = state?.failure;
      const singleTrackId =
        operation.kind === "publication" &&
        operation.libraryTrackIds?.length === 1
          ? operation.libraryTrackIds[0]
          : undefined;
      addRow(
        state?.status ?? "queued",
        "removal",
        {
          id: identity.id,
          targetLabel: operation.target,
          targetDetail: operation.scope,
          targetHref: singleTrackId
            ? positionHrefForTrack?.(singleTrackId)
            : undefined,
          kind:
            operation.kind === "publication"
              ? "remove_publications"
              : operation.kind === "artist"
                ? "remove_artist"
                : "remove_library",
          safeError:
            failure === "stale"
              ? copy.removalStale
              : failure === "conflict"
                ? copy.removalConflict
                : copy.removalRetry,
          stage:
            failure === "stale"
              ? "removal_scope_stale"
              : failure === "conflict"
                ? "removal_path_conflict"
                : failure === "retry"
                  ? "removal_incomplete"
                  : undefined,
          actions:
            failure === "stale"
              ? [
                  {
                    kind: "reviewRemoval",
                    href: meloTrovePaths.library,
                  },
                ]
              : [
                  {
                    kind: "retry",
                    onPress: () => provider.retryDeletion(operation),
                  },
                ],
        },
        identity.createdAt,
      );
    }

    for (const job of provider.publicationJobs ?? []) {
      addRow(
        provider.publicationStates?.get(job.id) ?? "queued",
        "publication",
        {
          id: job.id,
          targetLabel: job.title,
          targetHref: libraryPositionHref(job.releaseId, job.positionId),
          kind: "publish_track_v1",
          safeError: `${operationMessages[locale].staleScope} ${copy.prepareAgain}`,
        },
        job.createdAt,
      );
    }

    for (const attempt of toolDownloads) {
      const { kind, release } = attempt.preflight;
      addRow(
        attempt.status,
        undefined,
        {
          id: attempt.id,
          kind: "install",
          tool: { kind, release },
          stage: attempt.status === "running" ? attempt.stage : undefined,
          progress: { completed: demoToolDownloadPercent, total: 100 },
          safeError: settingsMessages[locale].staleInstall,
          actions:
            attempt.status === "failed"
              ? toolActions(
                  attempt.id,
                  onRetryToolDownload,
                  onDismissToolDownload,
                )
              : undefined,
        },
        attempt.createdAt,
      );
    }

    for (const move of toolMoves) {
      addRow(
        move.status,
        undefined,
        {
          id: move.id,
          kind: "move_tools_root",
          stage:
            move.status === "running"
              ? "copy"
              : move.status === "queued"
                ? "queued"
                : undefined,
          safeError: settingsMessages[locale].staleMove,
          actions:
            move.status === "failed"
              ? toolActions(move.id, onRetryToolMove, onDismissToolMove)
              : undefined,
        },
        move.createdAt,
      );
    }

    for (const attempt of scanAttempts) {
      const root = sourceRoots.find((item) => item.id === attempt.rootId);
      if (!root) continue;
      const status = scanAttemptStatus(attempt.state);
      addRow(
        status,
        "analysis",
        {
          id: attempt.id,
          targetLabel: root.name,
          targetHref: sourceDetailHref(root.id),
          kind: "scan_source",
          stage: attempt.phase,
          safeError: sourceMessage(locale, "scanFailedFixture"),
          actions:
            status === "failed" &&
            onScanRoot &&
            root.path === attempt.path &&
            root.mode === attempt.mode
              ? [
                  {
                    kind: "retry",
                    onPress: () => onScanRoot(root),
                  },
                ]
              : undefined,
        },
        attempt.createdAt,
      );
    }

    const cleanups = [...(sourceCleanup?.failedOperations ?? [])];
    if (sourceCleanup?.isPending && sourceCleanup.operation)
      cleanups.push(sourceCleanup.operation);
    for (const attempt of cleanups) {
      addRow(
        attempt.state,
        "removal",
        {
          id: attempt.id,
          kind: "cleanup_source_analysis_artifacts",
          stage: attempt.stage,
          safeError: attempt.safe_error,
        },
        attempt.createdAt,
      );
    }

    for (const fixture of queue) {
      addRow(
        "queued",
        fixture.kind,
        {
          id: fixture.id,
          targetLabel: fixture.target,
          targetDetail: fixture.targetDetail,
          targetHref: fixture.targetHref,
          kind: queueOperationKinds[fixture.operation],
        },
        fixture.createdAt,
      );
    }

    return result;
  }, [
    copy,
    demoStartedAt,
    deletions,
    isTargetCurrent,
    locale,
    onScanRoot,
    onRetryToolDownload,
    onDismissToolDownload,
    onRetryToolMove,
    onDismissToolMove,
    queue,
    scanAttempts,
    sourceCleanup,
    sourceRoots,
    toolDownloads,
    toolMoves,
    provider.deletionStates,
    provider.mandatoryArtistSearchWaiting,
    provider.publicationJobs,
    provider.publicationStates,
    provider.recovery,
    provider.retryDeletion,
    provider.retryRecovery,
    provider.retrySignals,
    provider.signals,
  ]);

  const normalizedQuery = search.toLocaleLowerCase(locale);
  const filteredRows = useMemo(
    () =>
      rows.filter(
        (entry) =>
          matchesStatus(entry, location.status) &&
          (location.kind === "all" || entry.category === location.kind) &&
          (normalizedQuery === "" ||
            presentOperationRow(entry.row, locale)
              .target.toLocaleLowerCase(locale)
              .includes(normalizedQuery)),
      ),
    [location.kind, location.status, locale, normalizedQuery, rows],
  );

  // Provide the last available page immediately; the screen corrects the URL.
  const start = Math.min(
    location.offset,
    operationsLastPageOffset(filteredRows.length),
  );
  const sortedRows = useMemo(() => {
    const direction = location.direction === "asc" ? 1 : -1;
    const sort = location.sort;
    if (sort === "target" || sort === "operation") {
      return filteredRows
        .map((entry) => ({
          entry,
          label: presentOperationRow(entry.row, locale)[sort],
        }))
        .sort(
          (left, right) =>
            direction * collator.compare(left.label, right.label),
        )
        .map(({ entry }) => entry);
    }
    return [...filteredRows].sort(
      (left, right) =>
        direction *
        (sort === "state"
          ? statusOrder[left.status] - statusOrder[right.status]
          : left.createdAt - right.createdAt),
    );
  }, [collator, filteredRows, locale, location.direction, location.sort]);
  const pageRows = sortedRows.slice(start, start + operationsPageSize);

  return {
    locale,
    rows: pageRows.map(({ row }) => row),
    pipeline: provider.pipeline,
    notice:
      provider.notice === "dismissed" || provider.notice === "abandoned"
        ? { kind: provider.notice }
        : provider.notice
          ? { kind: "detail", text: copy[provider.notice] }
          : undefined,
    onRefresh: provider.refresh,
    isRefreshing: provider.isRefreshing,
    page: { offset: start, total: filteredRows.length, canClamp: true },
  };
}
