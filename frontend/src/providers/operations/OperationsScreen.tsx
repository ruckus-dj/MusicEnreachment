import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useRef, useState } from "react";
import { apiResponseError, errorMessage } from "../../api/client/errors";
import {
  abandonMatchingRecheckPublications,
  dismissOperation,
  getListCurrentOperationsQueryKey,
  getOperationsPipeline,
  listCurrentOperations,
  type listCurrentOperationsResponse,
  previewMatchingRecheckAbandonment,
  retryOperation,
  useGetOperationsPipeline,
  useListCurrentOperations,
} from "../../api/generated/client";
import type {
  ListCurrentOperationsParams,
  OperationResponse,
  OperationTargetRef,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import { useHashLocation } from "../../app/navigation/hashLocation";
import {
  ApplicationOperationsBinder,
  type ApplicationOperationsModel,
  type ApplicationRouteProviderProps,
} from "../../ui/app/ApplicationRouteOutlet";
import { incomingGroupMatchingHref } from "../../ui/features/incoming/incomingGroupsRoute";
import {
  libraryPositionHref,
  libraryReleaseHref,
} from "../../ui/features/library/libraryDetailRoute";
import type { MatchingRecheckAbandonPosition } from "../../ui/features/operations/MatchingRecheckAbandonDialog";
import type {
  OperationsListAction,
  OperationsListRow,
  OperationsListStatus,
} from "../../ui/features/operations/OperationsList";
import {
  defaultOperationsLocation,
  type OperationsLocation,
  operationsLocationHref,
  parseOperationsLocation,
} from "../../ui/features/operations/operationsLocation";
import { operationsControllerCopy as messages } from "../../ui/features/operations/operationsScreenCopy";
import { formatOperationTimestamp } from "../../ui/features/operations/operationTimestamp";
import { useOperationsHeadingFocus } from "../../ui/features/operations/useOperationsHeadingFocus";
import {
  sourceDetailHref,
  sourceLocationHref,
} from "../../ui/features/sources/sourcesRoute";
import type { Locale } from "../../ui/i18n/locale";
import { libraryArtistRouteHref } from "../library/libraryRoute";
import {
  operationKindLabel,
  operationStageLabel,
  operationStateLabel,
  operationTargetLabel,
  toolInstallProgressBar,
} from "./operationPresentation";
import { useOperationsLiveRefresh } from "./operationsLiveRefresh";

const PAGE_SIZE = 50;
const MAX_QUERY_LENGTH = 200;
const operationsListQueryKey = getListCurrentOperationsQueryKey();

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

type Copy = (typeof messages)[Locale];

function pageShowsState(
  state: string,
  status: ListCurrentOperationsParams["status"],
) {
  switch (status) {
    case "all":
      return true;
    case "failed":
    case "running":
    case "queued":
      return state === status;
    default:
      return state === "failed" || state === "running";
  }
}

function reconcilePage(
  current: listCurrentOperationsResponse | undefined,
  id: string,
  next: OperationResponse | null,
  page: ListCurrentOperationsParams,
): listCurrentOperationsResponse | undefined {
  if (current?.status !== 200) return current;
  const operations = current.data.operations ?? [];
  const previous = operations.find((operation) => operation.id === id);
  if (!previous) return current;
  const staysInResult =
    next?.id === id && pageShowsState(next.state, page.status);
  if (
    staysInResult &&
    (page.sort !== "state" || previous.state === next.state)
  ) {
    return {
      ...current,
      data: {
        ...current.data,
        operations: operations.map((operation) =>
          operation.id === id
            ? {
                ...next,
                target_label: next.target_label ?? operation.target_label,
                target_ref: next.target_ref ?? operation.target_ref,
              }
            : operation,
        ),
      },
    };
  }
  return {
    ...current,
    data: {
      ...current.data,
      operations: operations.filter((operation) => operation.id !== id),
      // The row may still count, but only the server can place it on a page.
      total: staysInResult
        ? current.data.total
        : Math.max(0, current.data.total - 1),
    },
  };
}

type OperationAction = "retry" | "dismiss" | "abandon";

type ActionFailure = { rowId: string } & (
  | {
      action: OperationAction;
      response: { status: number; data?: unknown };
    }
  | { action: OperationAction; reason: unknown }
);

/**
 * Measured progress only. Operations without an observable count stay hidden
 * rather than showing a fabricated or zero percentage.
 */
function measuredProgressLabel(
  operation: OperationResponse,
  locale: Locale,
): string | undefined {
  if (operation.kind === "move_tools_root") {
    const total = operation.bytes_total;
    if (operation.stage !== "copy" || total == null || total <= 0)
      return undefined;
    const completed = Math.max(0, Math.min(operation.bytes_completed, total));
    const percent = Math.floor((completed / total) * 100);
    return new Intl.NumberFormat(locale, {
      style: "percent",
      maximumFractionDigits: 0,
    }).format(percent / 100);
  }
  if (operation.kind === "install") {
    // Share the wizard formatter: only the download stage reports a truthful
    // total, and later install/extract stages stay without a stale percentage.
    const progress = toolInstallProgressBar(operation, locale);
    return progress?.kind === "determinate" ? progress.text : undefined;
  }
  return undefined;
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

function actionErrorText(failure: ActionFailure, copy: Copy) {
  if ("response" in failure) {
    const { status } = failure.response;
    return apiResponseError(
      failure.response,
      failure.action === "retry"
        ? copy.retryHttpError(status)
        : failure.action === "dismiss"
          ? copy.dismissHttpError(status)
          : copy.abandonHttpError(status),
    ).message;
  }
  return errorMessage(
    failure.reason,
    failure.action === "retry"
      ? copy.retryError
      : failure.action === "dismiss"
        ? copy.dismissError
        : copy.abandonError,
  );
}

interface PendingAction {
  id: string;
  action: OperationAction;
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
  locale: Locale,
  pending: PendingAction | undefined,
  perform: (id: string, action: OperationAction, trigger: Element) => void,
  copy: Copy,
  actionsAvailable: boolean,
): OperationsListRow {
  const targetLabel =
    operation.target_label || operationTargetLabel(operation, locale);
  const stageLabel = operationStageLabel(operation.stage, locale);
  const stage =
    operation.kind === "install" &&
    stageLabel === operationStateLabel(operation.state, locale)
      ? ""
      : stageLabel;
  const failed = operation.state === "failed";
  const actions: OperationsListAction[] = [];

  const canRetry =
    GENERIC_RETRY_KINDS.has(operation.kind) ||
    (operation.kind === "publication_reconcile_v1" &&
      operation.stage === "failed");
  if (actionsAvailable && failed && canRetry) {
    const isPending =
      pending?.id === operation.id && pending.action === "retry";
    actions.push({
      id: "retry",
      label: isPending ? copy.retrying : copy.retry,
      onPress: (trigger) => perform(operation.id, "retry", trigger),
      isPending,
      isDisabled: Boolean(pending) && !isPending,
    });
  }
  if (actionsAvailable && failed && operation.matching_recheck_member) {
    const isPending =
      pending?.id === operation.id && pending.action === "abandon";
    actions.push({
      id: "abandon",
      label: isPending ? copy.abandoning : copy.abandon,
      onPress: (trigger) => perform(operation.id, "abandon", trigger),
      isPending,
      isDisabled: Boolean(pending) && !isPending,
    });
  }
  if (
    actionsAvailable &&
    failed &&
    DISMISSIBLE_TOOL_KINDS.has(operation.kind)
  ) {
    const isPending =
      pending?.id === operation.id && pending.action === "dismiss";
    actions.push({
      id: "dismiss",
      label: isPending ? copy.dismissing : copy.dismiss,
      onPress: (trigger) => perform(operation.id, "dismiss", trigger),
      isPending,
      isDisabled: Boolean(pending) && !isPending,
    });
  }

  return {
    id: operation.id,
    target: targetLabel,
    targetHref: targetHref(operation.target_ref),
    operation: operationKindLabel(operation.kind, locale),
    state: operationStateLabel(operation.state, locale),
    stateTone: failed
      ? "error"
      : operation.state === "running" || operation.state === "queued"
        ? "info"
        : "neutral",
    stage: stage || undefined,
    progress: measuredProgressLabel(operation, locale),
    created: formatOperationTimestamp(operation.created_at, locale),
    error: failed ? operation.safe_error || undefined : undefined,
    actions: actions.length > 0 ? actions : undefined,
  };
}

export function ProductionOperationsBinder({
  children,
}: ApplicationRouteProviderProps) {
  const model = useOperationsModel();
  return (
    <ApplicationOperationsBinder model={model}>
      {children}
    </ApplicationOperationsBinder>
  );
}

function useOperationsModel(): ApplicationOperationsModel {
  const { locale } = useI18n();
  const copy = messages[locale];
  const queryClient = useQueryClient();
  const hash = useHashLocation();
  const route = parseOperationsLocation(hash);
  const { headingRef, focusHeading, restoreHeadingFocus } =
    useOperationsHeadingFocus();
  // PageHeader only makes its heading programmatically focusable when it also
  // receives an id, and the portable operations list does not pass one. Keep
  // the shared heading focusable so post-action focus restoration works.
  useEffect(() => {
    const heading = headingRef.current;
    if (heading && !heading.hasAttribute("tabindex")) heading.tabIndex = -1;
  });
  const pendingGuard = useRef(false);
  const manualRefreshGuard = useRef(false);
  const lastGood = useRef<
    | {
        key: string;
        operations: OperationResponse[];
        total: number;
      }
    | undefined
  >(undefined);
  const [searchText, setSearchText] = useState("");
  const [pending, setPending] = useState<PendingAction>();
  const [notice, setNotice] = useState<"dismissed" | "abandoned">();
  const [actionError, setActionError] = useState<ActionFailure | null>(null);
  const [abandonPreview, setAbandonPreview] = useState<{
    id: string;
    revision: string;
    positions: MatchingRecheckAbandonPosition[];
  }>();
  const [abandonBusy, setAbandonBusy] = useState(false);
  const [abandonError, setAbandonError] = useState<string>();
  const [manualRefreshing, setManualRefreshing] = useState(false);

  const updateRoute = useCallback(
    (next: Partial<OperationsLocation>, replace = false) => {
      const href = operationsLocationHref({
        status: route.status,
        kind: route.kind,
        sort: route.sort,
        direction: route.direction,
        offset: route.offset,
        ...next,
      });
      if (replace) window.location.replace(href);
      else window.location.hash = href;
    },
    [route.direction, route.kind, route.offset, route.sort, route.status],
  );

  const search = searchText.trim().slice(0, MAX_QUERY_LENGTH);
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
  const pipeline: ApplicationOperationsModel["pipeline"] = pipelineData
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
            providerState:
              job.provider_state === "waiting_limit" ||
              job.provider_state === "waiting_response"
                ? job.provider_state
                : undefined,
          })),
        })),
        subprocesses: pipelineData.subprocesses,
        runs: (pipelineData.runs ?? []).map((run) => ({
          scanId: run.scan_id,
          attempt: run.attempt,
          target: run.target,
          finishedAt: run.finished_at,
          stages: run.stages ?? [],
        })),
      }
    : { status: pipelineQuery.isPending ? "loading" : "error" };

  const currentData =
    operationsQuery.data?.status === 200
      ? operationsQuery.data.data
      : undefined;

  useEffect(() => {
    if (!currentData) return;
    lastGood.current = {
      key: paramsKey,
      operations: currentData.operations ?? [],
      total: currentData.total,
    };
  }, [currentData, paramsKey]);

  const cached =
    lastGood.current?.key === paramsKey ? lastGood.current : undefined;
  const body = currentData ?? cached;
  const operations = body?.operations ?? [];
  const total = body?.total ?? 0;

  const responseError =
    operationsQuery.data && operationsQuery.data.status !== 200
      ? operationsQuery.data
      : undefined;
  const loadError = operationsQuery.isError
    ? errorMessage(operationsQuery.error, copy.loadError)
    : responseError
      ? apiResponseError(
          responseError,
          copy.loadHttpError(responseError.status),
        ).message
      : undefined;
  const listStatus: OperationsListStatus = loadError
    ? "error"
    : operationsQuery.isPending && operations.length === 0
      ? "loading"
      : "ready";

  const lastOffset =
    currentData && currentData.total > 0
      ? Math.floor((currentData.total - 1) / PAGE_SIZE) * PAGE_SIZE
      : 0;
  useEffect(() => {
    if (!currentData || loadError || pending || operationsQuery.isFetching)
      return;
    if (route.offset > lastOffset) updateRoute({ offset: lastOffset }, true);
  }, [
    currentData,
    lastOffset,
    loadError,
    operationsQuery.isFetching,
    pending,
    route.offset,
    updateRoute,
  ]);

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
        (current) => reconcilePage(current, id, next, page),
      );
      if (updated?.status === 200 && lastGood.current?.key === pageKey) {
        lastGood.current = {
          key: pageKey,
          operations: updated.data.operations ?? [],
          total: updated.data.total,
        };
      }
    }
  }

  async function perform(
    id: string,
    action: "retry" | "dismiss",
    trigger: Element,
  ) {
    if (pendingGuard.current) return;
    pendingGuard.current = true;
    setPending({ id, action });
    setActionError(null);
    setNotice(undefined);
    try {
      if (action === "retry") {
        const response = await retryOperation(id);
        if (response.status !== 200) {
          setActionError({ rowId: id, action, response });
          return;
        }
        await reconcileCachedPages(id, response.data);
      } else {
        const response = await dismissOperation(id);
        if (response.status !== 204) {
          setActionError({ rowId: id, action, response });
          return;
        }
        await reconcileCachedPages(id, null);
        setNotice("dismissed");
        restoreHeadingFocus(trigger);
      }
      await queryClient.invalidateQueries({ queryKey: operationsListQueryKey });
    } catch (reason) {
      setActionError({ rowId: id, action, reason });
    } finally {
      pendingGuard.current = false;
      setPending(undefined);
    }
  }

  async function openAbandon(id: string) {
    if (pendingGuard.current) return;
    pendingGuard.current = true;
    setPending({ id, action: "abandon" });
    setActionError(null);
    setNotice(undefined);
    try {
      const response = await previewMatchingRecheckAbandonment(id, {
        cache: "no-store",
      });
      if (response.status !== 200) {
        setActionError({ rowId: id, action: "abandon", response });
        return;
      }
      setAbandonError(undefined);
      setAbandonPreview({
        id,
        revision: response.data.revision,
        positions: (response.data.positions ?? []).map((position) => ({
          operationId: position.operation_id,
          relativePath: position.relative_path,
          committed: position.committed,
        })),
      });
    } catch (reason) {
      setActionError({ rowId: id, action: "abandon", reason });
    } finally {
      pendingGuard.current = false;
      setPending(undefined);
    }
  }

  async function confirmAbandon() {
    if (!abandonPreview || abandonBusy) return;
    setAbandonBusy(true);
    setAbandonError(undefined);
    try {
      const response = await abandonMatchingRecheckPublications(
        abandonPreview.id,
        { revision: abandonPreview.revision },
      );
      if (response.status !== 204) {
        if (response.status === 409) {
          setAbandonPreview(undefined);
          setActionError({
            rowId: abandonPreview.id,
            action: "abandon",
            response,
          });
          await queryClient.invalidateQueries({
            queryKey: operationsListQueryKey,
          });
          return;
        }
        setAbandonError(
          apiResponseError(response, copy.abandonHttpError(response.status))
            .message,
        );
        return;
      }
      const { id } = abandonPreview;
      setAbandonPreview(undefined);
      await reconcileCachedPages(id, null);
      setNotice("abandoned");
      focusHeading();
      await queryClient.invalidateQueries({ queryKey: operationsListQueryKey });
    } catch (reason) {
      setAbandonError(errorMessage(reason, copy.abandonError));
    } finally {
      setAbandonBusy(false);
    }
  }

  const rows = operations.map((operation) =>
    operationRow(
      operation,
      locale,
      pending,
      (id, action, trigger) => {
        if (action === "abandon") {
          void openAbandon(id);
          return;
        }
        void perform(id, action, trigger);
      },
      copy,
      !loadError,
    ),
  );
  const pagination =
    rows.length > 0 && total > 0
      ? {
          from: Math.min(route.offset + 1, total),
          to: Math.min(route.offset + PAGE_SIZE, total),
          total,
          onPrevious:
            route.offset > 0
              ? () =>
                  updateRoute({
                    offset: Math.max(0, route.offset - PAGE_SIZE),
                  })
              : undefined,
          onNext:
            route.offset + PAGE_SIZE < total
              ? () => updateRoute({ offset: route.offset + PAGE_SIZE })
              : undefined,
        }
      : undefined;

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
    pipeline,
    rows,
    status: listStatus,
    error: loadError,
    notice: notice ? copy[notice] : undefined,
    actionError: actionError
      ? {
          rowId: actionError.rowId,
          message: actionErrorText(actionError, copy),
        }
      : undefined,
    headingRef,
    sortColumn: route.sort,
    sortDirection: route.direction,
    onSortChange: (sort, direction) =>
      updateRoute({ sort, direction, offset: 0 }),
    onRefresh: () => {
      void refresh();
    },
    isRefreshing: manualRefreshing,
    filters: {
      query: searchText,
      onQueryChange: (value) => {
        setSearchText(value);
        if (route.offset !== 0) updateRoute({ offset: 0 });
      },
      status: route.status,
      onStatusChange: (value) => {
        updateRoute({ status: value, offset: 0 });
      },
      kind: route.kind,
      onKindChange: (value) => {
        updateRoute({ kind: value, offset: 0 });
      },
      onResetFilters: () => {
        setSearchText("");
        updateRoute({
          status: defaultOperationsLocation.status,
          kind: defaultOperationsLocation.kind,
          offset: 0,
        });
      },
    },
    pagination,
    matchingRecheckAbandon: abandonPreview
      ? {
          positions: abandonPreview.positions,
          busy: abandonBusy,
          error: abandonError,
          onConfirm: () => {
            void confirmAbandon();
          },
          onCancel: () => {
            if (abandonBusy) return;
            setAbandonPreview(undefined);
            setAbandonError(undefined);
          },
        }
      : undefined,
  };
}
