import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import {
  abandonMatchingRecheckPublications,
  dismissOperation,
  getListCurrentOperationsQueryKey,
  getOperationsPipeline,
  listCurrentOperations,
  type listCurrentOperationsResponse,
  previewMatchingRecheckAbandonment,
  retryLibraryReleaseProviderFront,
  retryOperation,
  useGetOperationsPipeline,
  useListCurrentOperations,
} from "../../api/generated/client";
import type {
  CurrentOperationsBody,
  ListCurrentOperationsParams,
  OperationResponse,
  OperationsPipelineBody,
  OperationTargetRef,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import { incomingGroupMatchingHref } from "../../ui/features/incoming/incomingGroupsRoute";
import {
  libraryPositionHref,
  libraryReleaseHref,
} from "../../ui/features/library/libraryDetailRoute";
import type { DeliveryDiagnostic } from "../../ui/features/operations/deliveryDiagnostic";
import type {
  OperationsReadRequest,
  OperationsScreenModel,
} from "../../ui/features/operations/OperationsScreenView";
import type {
  OperationCommandKind,
  OperationsAbandonPreview,
  OperationsAbandonResult,
  OperationsActionFailure,
  OperationsCommand,
  OperationsFailure,
  OperationsNotice,
  OperationsPendingAction,
  OperationsReadStatus,
  OperationsRowAction,
  OperationsScreenRow,
} from "../../ui/features/operations/operationsScreenModel";
import {
  type AutomaticPublicationIssue,
  parseOperationsPipelineProviderState,
} from "../../ui/features/operations/pipelineSnapshot";
import {
  sourceDetailHref,
  sourceLocationHref,
} from "../../ui/features/sources/sourcesRoute";
import { libraryArtistRouteHref } from "../library/libraryRoute";
import { toolInstallIdentity } from "./operationPresentation";
import { useOperationsLiveRefresh } from "./operationsLiveRefresh";

const operationsListQueryKey = getListCurrentOperationsQueryKey();

function operationDeliveryDiagnostic(
  detail: OperationResponse["delivery_diagnostic"],
): DeliveryDiagnostic | undefined {
  if (!detail) return undefined;
  return {
    referenceId: detail.reference,
    action: detail.action,
    stage: detail.stage,
    osCode: detail.os_code,
    sqlState: detail.sqlstate,
    databaseAction: detail.database_action,
    role: detail.role,
    impact: detail.impact,
    retryCondition: detail.retry_condition,
    nextStep: detail.next_step,
    durationMs: detail.duration_ms,
    durationBasis: detail.duration_basis,
    cleanup: detail.cleanup && {
      reason: detail.cleanup.reason,
      httpStatus: detail.cleanup.http_status,
      action: detail.cleanup.action,
      stage: detail.cleanup.stage,
      osCode: detail.cleanup.os_code,
      sqlState: detail.cleanup.sqlstate,
      databaseAction: detail.cleanup.database_action,
      role: detail.cleanup.role,
      impact: detail.cleanup.impact,
      retryCondition: detail.cleanup.retry_condition,
      nextStep: detail.cleanup.next_step,
      durationMs: detail.cleanup.duration_ms,
      durationBasis: detail.cleanup.duration_basis,
    },
  };
}

function mandatoryArtistSearch(
  progress: OperationResponse["mandatory_artist_search"],
) {
  return (
    progress && {
      reservedAttempts: progress.reserved_attempts,
      maxAttempts: progress.max_attempts,
    }
  );
}

function providerFailureDiagnostic(
  detail: OperationResponse["provider_failure_diagnostic"],
) {
  return (
    detail && {
      operationId: detail.operation_id,
      operationAttempt: detail.operation_attempt,
      riverAttempt: detail.river_attempt,
      riverJobId: detail.river_job_id,
      mandatoryArtistSearch: mandatoryArtistSearch(
        detail.mandatory_artist_search,
      ),
      deliveryReason: detail.delivery_reason,
      deliveryHTTPStatus: detail.delivery_http_status,
      deliveryDiagnostic: operationDeliveryDiagnostic(
        detail.delivery_diagnostic,
      ),
    }
  );
}

function automaticPublicationIssues(
  outcomes: OperationsPipelineBody["automatic_publication_outcomes"],
): AutomaticPublicationIssue[] {
  const issues = new Map<string, AutomaticPublicationIssue>();
  for (const outcome of outcomes ?? []) {
    const releaseId = outcome.release_id;
    const positionId = outcome.position_id;
    if (outcome.state === "blocked" && !issues.has(positionId)) {
      issues.set(positionId, {
        id: positionId,
        releaseId,
        positionId,
        label: outcome.track_title || positionId.slice(0, 8),
        kind: "blocked",
        reason: outcome.reason,
      });
    }
    const coverKey = `cover:${releaseId}`;
    if (outcome.warning && !issues.has(coverKey)) {
      issues.set(coverKey, {
        id: coverKey,
        releaseId,
        positionId,
        label: outcome.release_title || releaseId.slice(0, 8),
        kind: "cover",
        retryCover: async () => {
          const response = await retryLibraryReleaseProviderFront(releaseId);
          return response.status === 202;
        },
      });
    }
  }
  return [...issues.values()];
}

const DISMISSIBLE_TOOL_KINDS = new Set(["install", "move_tools_root"]);
const GENERIC_RETRY_KINDS = new Set([
  "install",
  "move_tools_root",
  "matching_evaluation_v1",
  "matching_apply_v1",
  "publish_track_v1",
  "provider_release_lookup",
  "provider_recording_lookup",
  "provider_release_search",
  "provider_recording_search",
  "provider_artist_search",
  "provider_artist_release_browse",
  "provider_acoustid_lookup",
  "scan_source",
  "analyze_source",
]);

function pageShowsState(
  state: string,
  status: ListCurrentOperationsParams["status"],
) {
  switch (status) {
    case "all":
      return true;
    case "failed":
    case "running":
      return state === status;
    case "queued":
      return (
        state === "queued" ||
        state === "waiting_dependency" ||
        state === "waiting_retry"
      );
    default:
      return (
        state === "failed" ||
        state === "running" ||
        state === "waiting_retry" ||
        state === "unconfirmed"
      );
  }
}

// A retry response is a durable snapshot, not a current-list projection. A
// durable "running" row without display_state must not be presented as active
// work on its own; mark it unconfirmed until the authoritative list projects it.
function retryDisplayState(operation: OperationResponse) {
  if (operation.display_state) return operation.display_state;
  return operation.state === "running" ? "unconfirmed" : operation.state;
}

function reconcilePage(
  current: CurrentOperationsBody,
  id: string,
  next: OperationResponse | null,
  page: ListCurrentOperationsParams,
): CurrentOperationsBody {
  const operations = current.operations ?? [];
  const previous = operations.find((operation) => operation.id === id);
  if (!previous) return current;
  const nextDisplayState = next ? retryDisplayState(next) : undefined;
  const issueCount =
    typeof current.issue_count === "number" &&
    (previous.display_state ?? previous.state) === "failed" &&
    nextDisplayState !== "failed"
      ? Math.max(0, current.issue_count - 1)
      : current.issue_count;
  const staysInResult =
    next?.id === id &&
    nextDisplayState !== undefined &&
    pageShowsState(nextDisplayState, page.status);
  if (
    staysInResult &&
    (page.sort !== "state" ||
      (previous.display_state ?? previous.state) === nextDisplayState)
  ) {
    return {
      ...current,
      issue_count: issueCount,
      operations: operations.map((operation) =>
        operation.id === id
          ? {
              ...next,
              ...(next.display_state === undefined && next.state === "running"
                ? { display_state: "unconfirmed" as const }
                : {}),
              target_label: next.target_label ?? operation.target_label,
              target_ref: next.target_ref ?? operation.target_ref,
            }
          : operation,
      ),
    };
  }
  return {
    ...current,
    issue_count: issueCount,
    operations: operations.filter((operation) => operation.id !== id),
    // The row may still count, but only the server can place it on a page.
    total: staysInResult ? current.total : Math.max(0, current.total - 1),
  };
}

function targetHref(ref: OperationTargetRef | undefined) {
  if (!ref) return undefined;
  const {
    group_id: groupId,
    release_id: releaseId,
    position_id: positionId,
    artist_id: artistId,
    root_id: rootId,
    location_id: locationId,
  } = ref;
  if (ref.kind === "group" && groupId)
    return incomingGroupMatchingHref(groupId);
  if (ref.kind === "position" && releaseId && positionId)
    return libraryPositionHref(releaseId, positionId);
  if (ref.kind === "release" && releaseId) return libraryReleaseHref(releaseId);
  if (ref.kind === "artist" && artistId)
    return libraryArtistRouteHref(artistId);
  if (ref.kind === "source_location" && rootId && locationId)
    return sourceLocationHref(rootId, locationId);
  if (ref.kind === "source_root" && rootId) return sourceDetailHref(rootId);
  return undefined;
}

function responseFailure({
  status,
  data,
}: {
  status: number;
  data?: unknown;
}): OperationsFailure {
  return {
    httpStatus: status,
    safeDetail:
      typeof data === "object" &&
      data !== null &&
      "detail" in data &&
      typeof data.detail === "string"
        ? data.detail || undefined
        : undefined,
  };
}

// Report the committed change independently of the revalidation that keeps
// the action pending. The UI can restore focus without waiting for that read.
function removalOutcome(run: (removed: () => void) => Promise<void>) {
  return new Promise<"removed" | undefined>((resolve, reject) => {
    run(() => resolve("removed")).then(() => resolve(undefined), reject);
  });
}

async function readWithAdmissionRetry<
  T extends { status: number; headers: Headers },
>(read: () => Promise<T>, signal: AbortSignal): Promise<T> {
  for (let attempt = 0; ; attempt += 1) {
    signal.throwIfAborted();
    const response = await read();
    signal.throwIfAborted();
    if (
      response.status !== 503 ||
      response.headers.get("Retry-After") !== "1" ||
      attempt >= 2
    ) {
      return response;
    }
    await new Promise<void>((resolve, reject) => {
      const onAbort = () => {
        clearTimeout(timer);
        reject(signal.reason);
      };
      const timer = setTimeout(
        () => {
          signal.removeEventListener("abort", onAbort);
          resolve();
        },
        1000 + Math.random() * 250,
      );
      signal.addEventListener("abort", onAbort, { once: true });
      if (signal.aborted) onAbort();
    });
  }
}

function operationRow(
  operation: OperationResponse,
  perform: (
    id: string,
    action: Exclude<OperationCommandKind, "abandon">,
  ) => ReturnType<OperationsCommand>,
  readAbandonPreview: (
    id: string,
  ) => Promise<OperationsAbandonPreview | undefined>,
  actionsAvailable: boolean,
): OperationsScreenRow {
  const failed = operation.state === "failed";
  const actions: OperationsRowAction[] = [];

  const canRetry = GENERIC_RETRY_KINDS.has(operation.kind);
  if (actionsAvailable && failed && canRetry) {
    actions.push({
      kind: "retry",
      onPress: () => perform(operation.id, "retry"),
    });
  }
  if (actionsAvailable && failed && operation.matching_recheck_member) {
    actions.push({
      kind: "abandon",
      readPreview: () => readAbandonPreview(operation.id),
    });
  }
  if (
    actionsAvailable &&
    failed &&
    DISMISSIBLE_TOOL_KINDS.has(operation.kind)
  ) {
    actions.push({
      kind: "dismiss",
      onPress: () => perform(operation.id, "dismiss"),
    });
  }

  return {
    id: operation.id,
    targetLabel: operation.target_label,
    targetHref: targetHref(operation.target_ref),
    tool: toolInstallIdentity(operation),
    kind: operation.kind,
    state: operation.state,
    displayState: operation.display_state,
    stage: operation.stage,
    retryScheduledAt: operation.retry_scheduled_at,
    deliveryReason: operation.delivery_reason,
    deliveryHTTPStatus: operation.delivery_http_status,
    deliveryDiagnostic: operationDeliveryDiagnostic(
      operation.delivery_diagnostic,
    ),
    operationAttempt: operation.operation_attempt,
    riverAttempt: operation.river_attempt,
    mandatoryArtistSearch: mandatoryArtistSearch(
      operation.mandatory_artist_search,
    ),
    progress: {
      completed: operation.bytes_completed,
      total: operation.bytes_total,
    },
    createdAt: operation.created_at,
    safeError: operation.safe_error || undefined,
    providerFailure: operation.provider_failure || undefined,
    providerFailureDiagnostic: providerFailureDiagnostic(
      operation.provider_failure_diagnostic,
    ),
    actions: actions.length > 0 ? actions : undefined,
  };
}

export function useOperationsModel({
  location: route,
  search,
}: OperationsReadRequest): OperationsScreenModel {
  const { locale } = useI18n();
  const queryClient = useQueryClient();
  const pendingGuard = useRef(false);
  const manualRefreshGuard = useRef(false);
  const lastGood = useRef<
    { key: string; body: CurrentOperationsBody } | undefined
  >(undefined);
  const [pending, setPending] = useState<OperationsPendingAction>();
  const [notice, setNotice] = useState<OperationsNotice>();
  const [actionError, setActionError] = useState<OperationsActionFailure>();
  const [manualRefreshing, setManualRefreshing] = useState(false);

  const localeSorting = route.sort === "target" || route.sort === "operation";
  const params = {
    status: route.status,
    kind: route.kind === "all" ? undefined : route.kind,
    q: search || undefined,
    sort: route.sort,
    direction: route.direction,
    ...(localeSorting ? { locale } : {}),
    offset: route.offset,
  };
  const paramsKey = JSON.stringify(params);

  const operationsQuery = useListCurrentOperations(params, {
    fetch: { cache: "no-store" },
    query: {
      queryFn: ({ signal }) =>
        readWithAdmissionRetry(
          () => listCurrentOperations(params, { cache: "no-store", signal }),
          signal,
        ),
      refetchOnWindowFocus: false,
      refetchOnReconnect: false,
    },
  });
  const pipelineQuery = useGetOperationsPipeline({
    fetch: { cache: "no-store" },
    query: {
      queryFn: ({ signal }) =>
        readWithAdmissionRetry(
          () => getOperationsPipeline({ cache: "no-store", signal }),
          signal,
        ),
      refetchOnWindowFocus: false,
      refetchOnReconnect: false,
    },
  });
  useOperationsLiveRefresh(
    queryClient,
    operationsQuery.queryKey,
    pipelineQuery.queryKey,
  );

  const pipelineData =
    !pipelineQuery.isError && pipelineQuery.data?.status === 200
      ? pipelineQuery.data.data
      : undefined;
  const pipeline: OperationsScreenModel["pipeline"] = pipelineData
    ? {
        status: "ready",
        pools: (pipelineData.pools ?? []).map((pool) => ({
          name: pool.name,
          busy: pool.busy,
          limit: pool.limit,
          ready: pool.ready,
          running: (pool.running ?? []).map((job) => ({
            kind: job.kind,
            operationId: job.operation_id,
            providerState: parseOperationsPipelineProviderState(
              job.provider_state,
            ),
            executionStage: job.execution_stage,
          })),
        })),
        subprocesses: pipelineData.subprocesses,
        publicationIssues: automaticPublicationIssues(
          pipelineData.automatic_publication_outcomes,
        ),
        scheduledRetries: pipelineData.scheduled_retries?.map((job) => ({
          id: job.job_id,
          kind: job.kind,
          riverAttempt: job.river_attempt,
          deliveryReason: job.delivery_reason,
          deliveryHTTPStatus: job.delivery_http_status,
          deliveryDiagnostic: operationDeliveryDiagnostic(
            job.delivery_diagnostic,
          ),
          at: job.retry_scheduled_at,
        })),
        recentDeliveryFailures: pipelineData.recent_delivery_failures?.map(
          (job) => ({
            id: job.job_id,
            kind: job.kind,
            riverAttempt: job.river_attempt,
            deliveryReason: job.delivery_reason,
            deliveryHTTPStatus: job.delivery_http_status,
            deliveryDiagnostic: operationDeliveryDiagnostic(
              job.delivery_diagnostic,
            ),
            at: job.finished_at,
          }),
        ),
        runs: (pipelineData.runs ?? []).map((run) => ({
          scanId: run.scan_id,
          attempt: run.attempt,
          target: run.target,
          automaticCompletedAt: run.automatic_completed_at,
          lastOutputGeneratedAt: run.last_output_generated_at,
          stages: (run.stages ?? []).map((stage) => ({
            name: stage.name,
            pending: stage.pending,
            errors: stage.errors,
            currentErrors: stage.current_errors,
            manual: stage.manual,
            currentManual: stage.current_manual,
            workload: stage.workload
              ? {
                  active: stage.workload.active,
                  ready: stage.workload.ready,
                  waitingDependency: stage.workload.waiting_dependency,
                  delayed: stage.workload.delayed,
                  blocked: stage.workload.blocked,
                  failed: stage.workload.failed,
                  partial: stage.workload.partial,
                }
              : undefined,
            retry: stage.retry && {
              positions: stage.retry.positions,
              partial: stage.retry.partial,
              scheduledAt: stage.retry.scheduled_at,
              riverJobId: stage.retry.river_job_id,
              operationId: stage.retry.operation_id,
              jobKind: stage.retry.job_kind,
              riverAttempt: stage.retry.river_attempt,
              deliveryReason: stage.retry.delivery_reason,
              deliveryHTTPStatus: stage.retry.delivery_http_status,
              deliveryDiagnostic: operationDeliveryDiagnostic(
                stage.retry.delivery_diagnostic,
              ),
            },
            artworkFailures: (stage.current_errors == null
              ? stage.artwork_failures
              : stage.current_artwork_failures
            )?.map((failure) => ({
              reason: failure.reason,
              releaseId: failure.release_id,
            })),
            artworkFailuresTruncated:
              stage.current_errors == null
                ? stage.artwork_failures_truncated
                : stage.current_artwork_failures_truncated,
            lyricsFailureReleaseIds:
              stage.current_errors == null
                ? stage.lyrics_failures?.map((failure) => failure.release_id)
                : undefined,
            lyricsFailuresTruncated: stage.lyrics_failures_truncated,
            manualFailures: stage.manual_failures?.map((failure) => ({
              reason: failure.reason,
              positionId: failure.position_id,
            })),
            manualFailuresTruncated: stage.manual_failures_truncated,
          })),
        })),
      }
    : { status: pipelineQuery.isPending ? "loading" : "error" };

  const currentData =
    operationsQuery.data?.status === 200
      ? operationsQuery.data.data
      : undefined;

  useEffect(() => {
    if (!currentData) return;
    lastGood.current = { key: paramsKey, body: currentData };
  }, [currentData, paramsKey]);

  const cached =
    lastGood.current?.key === paramsKey ? lastGood.current.body : undefined;
  const body = currentData ?? cached;
  const operations = body?.operations ?? [];
  const total = body?.total ?? 0;

  const responseError =
    operationsQuery.data && operationsQuery.data.status !== 200
      ? operationsQuery.data
      : undefined;
  const read: OperationsReadStatus = operationsQuery.isError
    ? { kind: "error" }
    : responseError
      ? { kind: "error", ...responseFailure(responseError) }
      : {
          kind:
            operationsQuery.isPending && operations.length === 0
              ? "loading"
              : "ready",
        };

  async function reconcileCachedPages(
    id: string,
    next: OperationResponse | null,
  ) {
    await queryClient.cancelQueries({ queryKey: operationsListQueryKey });
    for (const query of queryClient.getQueryCache().findAll({
      queryKey: operationsListQueryKey,
    })) {
      const page = (query.queryKey[1] ?? {}) as ListCurrentOperationsParams;
      const pageKey = JSON.stringify(page);
      const updated = queryClient.setQueryData<listCurrentOperationsResponse>(
        query.queryKey,
        (current) =>
          current?.status === 200
            ? { ...current, data: reconcilePage(current.data, id, next, page) }
            : current,
      );
      if (lastGood.current?.key === pageKey) {
        // A refresh can fail while a write is in flight. Its fallback must not
        // resurrect the operation or delivery evidence the write replaced.
        lastGood.current.body =
          updated?.status === 200
            ? updated.data
            : reconcilePage(lastGood.current.body, id, next, page);
      }
    }
  }

  async function perform(
    id: string,
    action: "retry" | "dismiss",
    removed?: () => void,
  ) {
    if (pendingGuard.current) return;
    pendingGuard.current = true;
    setPending({ rowId: id, action });
    setActionError(undefined);
    setNotice(undefined);
    try {
      if (action === "retry") {
        const response = await retryOperation(id);
        if (response.status !== 200) {
          setActionError({ rowId: id, action, ...responseFailure(response) });
          return;
        }
        await reconcileCachedPages(id, response.data);
        if (response.data.state !== "failed") setNotice({ kind: "retried" });
      } else {
        const response = await dismissOperation(id);
        if (response.status !== 204) {
          setActionError({ rowId: id, action, ...responseFailure(response) });
          return;
        }
        await reconcileCachedPages(id, null);
        setNotice({ kind: "dismissed" });
        removed?.();
      }
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: operationsListQueryKey }),
        queryClient.invalidateQueries({ queryKey: pipelineQuery.queryKey }),
      ]);
    } catch {
      setActionError({ rowId: id, action });
    } finally {
      pendingGuard.current = false;
      setPending(undefined);
    }
  }

  async function readAbandonPreview(
    id: string,
  ): Promise<OperationsAbandonPreview | undefined> {
    if (pendingGuard.current) return;
    pendingGuard.current = true;
    setPending({ rowId: id, action: "abandon" });
    setActionError(undefined);
    setNotice(undefined);
    try {
      const response = await previewMatchingRecheckAbandonment(id, {
        cache: "no-store",
      });
      if (response.status !== 200) {
        setActionError({
          rowId: id,
          action: "abandon",
          ...responseFailure(response),
        });
        return;
      }
      const { revision } = response.data;
      return {
        positions: (response.data.positions ?? []).map((position) => ({
          operationId: position.operation_id,
          relativePath: position.relative_path,
          committed: position.committed,
        })),
        confirm: () => confirmAbandon(id, revision),
      };
    } catch {
      setActionError({ rowId: id, action: "abandon" });
    } finally {
      pendingGuard.current = false;
      setPending(undefined);
    }
  }

  async function confirmAbandon(
    id: string,
    revision: string,
  ): Promise<OperationsAbandonResult> {
    if (pendingGuard.current) return { kind: "error", failure: {} };
    pendingGuard.current = true;
    setPending({ rowId: id, action: "abandon" });
    try {
      const response = await abandonMatchingRecheckPublications(id, {
        revision,
      });
      if (response.status !== 204) {
        if (response.status === 409) {
          setActionError({
            rowId: id,
            action: "abandon",
            ...responseFailure(response),
          });
          void queryClient.invalidateQueries({
            queryKey: operationsListQueryKey,
          });
          return { kind: "stale" };
        }
        return { kind: "error", failure: responseFailure(response) };
      }
      await reconcileCachedPages(id, null);
      setNotice({ kind: "abandoned" });
      void queryClient.invalidateQueries({ queryKey: operationsListQueryKey });
      return { kind: "removed" };
    } catch {
      return { kind: "error", failure: {} };
    } finally {
      pendingGuard.current = false;
      setPending(undefined);
    }
  }

  const rows = operations.map((operation) =>
    operationRow(
      operation,
      (id, action) => {
        if (action === "dismiss")
          return removalOutcome((removed) => perform(id, action, removed));
        return perform(id, action);
      },
      readAbandonPreview,
      read.kind !== "error",
    ),
  );
  async function refresh() {
    if (manualRefreshGuard.current) return;
    manualRefreshGuard.current = true;
    setManualRefreshing(true);
    try {
      await Promise.all([
        operationsQuery.refetch({ cancelRefetch: false }),
        pipelineQuery.refetch({ cancelRefetch: false }),
      ]);
    } finally {
      manualRefreshGuard.current = false;
      setManualRefreshing(false);
    }
  }

  return {
    locale,
    issueCount: body?.issue_count,
    pipeline,
    rows,
    read,
    notice,
    actionError,
    pendingAction: pending,
    onRefresh: () => {
      void refresh();
    },
    isRefreshing: manualRefreshing,
    page: {
      offset: route.offset,
      total,
      canClamp: Boolean(
        currentData &&
          read.kind !== "error" &&
          !pending &&
          !operationsQuery.isFetching,
      ),
    },
  };
}
