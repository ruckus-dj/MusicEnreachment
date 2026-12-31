import { useQueries } from "@tanstack/react-query";
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { createUUID } from "../../api/client/uuid";
import type { OperationResponse } from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import type { ManualSearchModel } from "../../ui/features/matching/ManualSearchOutlet";
import {
  type ManualSearchMessageKey,
  type ManualSearchSelection,
  type ManualSearchViewError,
  type ManualSearchViewResults,
  manualSearchMessage,
} from "../../ui/features/matching/manualSearchContract";
import {
  applicableCatalogs,
  catalogName,
  type EditionQuery,
  editionCatalogs,
  isEditionLink,
  localSearch,
  ManualPickerMessageError,
  musicBrainzSearch,
  musicBrainzSlots,
  musicBrainzWindow,
} from "../editionSearch";
import { bindIncomingHook } from "./bindIncomingHook";
import {
  errorAfterSnapshotRead,
  type IncomingOperationError,
  useIncomingOperationFollower,
} from "./IncomingOperationFollower";
import { useManualCatalogs } from "./manualCatalogs";

type ManualSearchPickerProps = {
  groupId: string;
  groupRevision: string;
  suggestedQuery?: string;
  disabled?: boolean;
  selectedReleaseId?: string;
  selectedLocalReleaseId?: string;
  onSelectRelease: (releaseId: string) => void;
  onSelectLocalRelease?: (releaseId: string) => void;
};

type LocalSearchError = {
  detail?: string;
  messageKey: ManualSearchMessageKey;
  status?: number;
};
type SearchRequest = {
  scope: string;
  revision: string;
  query: string;
  limit: number;
  offset: number;
};
type GroupState = {
  catalog?: string;
  query?: string;
  limit: string;
  offset: number;
  body?: EditionQuery;
  request?: SearchRequest;
  local?: ManualSearchViewResults;
  localCount?: number;
  localError?: LocalSearchError;
  operationId?: string;
  admitting?: boolean;
  error?: string;
  errorKey?: ManualSearchMessageKey;
  errorStatus?: number;
};

export function useManualSearchPicker({
  groupId,
  groupRevision,
  suggestedQuery = "",
  disabled = false,
  selectedReleaseId,
  selectedLocalReleaseId,
  onSelectRelease,
  onSelectLocalRelease,
}: ManualSearchPickerProps): ManualSearchModel {
  const { locale } = useI18n();
  const [states, setStates] = useState<Record<string, GroupState>>({});
  const [snapshots, setSnapshots] = useState<Record<string, OperationResponse>>(
    {},
  );
  const [operationErrors, setOperationErrors] = useState<
    Record<string, IncomingOperationError>
  >({});
  const refreshers = useRef<Record<string, () => Promise<void>>>({});
  const submitRuns = useRef<Record<string, number>>({});
  const searchAborts = useRef<Record<string, AbortController>>({});
  useEffect(() => {
    return () => {
      submitRuns.current = {};
      for (const controller of Object.values(searchAborts.current))
        controller.abort();
    };
  }, []);
  const editions = Boolean(onSelectLocalRelease);
  const policies = useManualCatalogs(editions);
  const selectedItem: ManualSearchSelection | undefined = selectedLocalReleaseId
    ? { provider: localSearch.code, id: selectedLocalReleaseId }
    : selectedReleaseId
      ? { provider: musicBrainzSearch.code, id: selectedReleaseId }
      : undefined;
  const state: GroupState = states[groupId] ?? {
    limit: "10",
    offset: 0,
  };
  const query = state.query ?? suggestedQuery;
  const policyError = editions && policies.failed;
  const catalogs = editions ? policies.catalogs : [musicBrainzSearch.code];
  const catalog =
    state.catalog && catalogs.includes(state.catalog) ? state.catalog : "";
  const selected = catalog ? [catalog] : catalogs;
  const scope = selected.join(",");
  const currentSearch = useRef({ groupId, groupRevision, scope });
  currentSearch.current = { groupId, groupRevision, scope };
  // Returning to the same catalog list must not revive an earlier run.
  useLayoutEffect(() => {
    if (!state.request || state.request.scope === scope) return;
    submitRuns.current[groupId] = (submitRuns.current[groupId] ?? 0) + 1;
    searchAborts.current[groupId]?.abort();
    setStates((current) => ({
      ...current,
      [groupId]: { query: state.query, catalog, limit: state.limit, offset: 0 },
    }));
  }, [catalog, groupId, scope, state.limit, state.query, state.request]);
  const link = isEditionLink(query);
  const enabled = applicableCatalogs(selected, query);
  const localEnabled = enabled.includes(localSearch);
  const musicBrainzEnabled = enabled.includes(musicBrainzSearch);
  const operations = Object.entries(states).filter(
    (entry): entry is [string, GroupState & { operationId: string }] =>
      Boolean(entry[1].operationId),
  );
  const resultQueries = useQueries({
    queries: operations.map(([key, item]) => ({
      queryKey: [
        ...musicBrainzSearch.resultKey(key, item.operationId),
        item.body?.requestId,
      ],
      enabled: snapshots[item.operationId]?.state === "succeeded",
      queryFn: async ({ signal }: { signal: AbortSignal }) => {
        if (!item.body)
          throw new ManualPickerMessageError("searchParametersFailed");
        return musicBrainzSearch.read(item.body, item.operationId, signal);
      },
    })),
  });
  const currentIndex = operations.findIndex(([key]) => key === groupId);
  const currentOperationId = operations[currentIndex]?.[1].operationId;
  const operation = snapshots[currentOperationId ?? ""];
  const resultQuery = resultQueries[currentIndex];
  const pageLimit = Number(state.limit);
  const request = state.request;
  const requestBody = state.body;
  const requestIsCurrent = Boolean(
    request &&
      request.scope === scope &&
      request.revision === groupRevision &&
      request.query === query &&
      request.limit === pageLimit &&
      request.offset === state.offset,
  );
  const pending =
    requestIsCurrent &&
    Boolean(
      state.admitting ||
        resultQuery?.isFetching ||
        (state.operationId &&
          !operationErrors[state.operationId] &&
          (!operation ||
            operation.state === "queued" ||
            operation.state === "running")),
    );
  const bodyIsCurrent = Boolean(
    requestIsCurrent &&
      requestBody &&
      requestBody.revision === groupRevision &&
      requestBody.query === request?.query,
  );
  const parsed =
    resultQuery?.data && bodyIsCurrent ? resultQuery.data : undefined;
  const localPage = localEnabled && requestIsCurrent ? state.local : undefined;
  const localError =
    localEnabled && requestIsCurrent ? state.localError : undefined;
  const localItems = localPage?.items ?? [];
  let results: ManualSearchViewResults | undefined;
  if (localPage || parsed) {
    const localCount = state.localCount ?? 0;
    const remaining = musicBrainzSlots(pageLimit, state.offset, localCount);
    results = {
      count: localCount + (parsed?.count ?? 0),
      items: [
        ...localItems,
        ...(parsed
          ? parsed.items
              .slice(0, remaining)
              .map((item) => (editions ? { ...item, score: undefined } : item))
          : []),
      ],
    };
  }

  const errors: ManualSearchViewError[] = [];
  if (policyError) {
    errors.push({
      id: "catalogs",
      message: manualSearchMessage(locale, "offline", {
        provider: editionCatalogs.map(({ name }) => name).join(" / "),
      }),
      onRetry: () => void policies.retry(),
    });
  }
  if (
    requestIsCurrent &&
    (state.error ||
      state.errorKey ||
      (bodyIsCurrent && operation?.state === "failed"))
  ) {
    const invalidLink = state.errorKey === "invalidLink";
    const message =
      state.error ||
      operation?.safe_error ||
      manualSearchMessage(locale, state.errorKey ?? "searchFailed", {
        status: state.errorStatus ?? "",
      });
    errors.push({
      id: "musicbrainz",
      message:
        editions && !invalidLink
          ? `${musicBrainzSearch.name} · ${message}`
          : message,
      onRetry:
        editions && !invalidLink && !pending
          ? () => void submit(state.offset, "musicbrainz")
          : undefined,
    });
  }
  if (
    bodyIsCurrent &&
    currentOperationId &&
    operationErrors[currentOperationId]
  ) {
    errors.push({
      id: "operation",
      message: editions
        ? `${musicBrainzSearch.name} · ${operationErrors[currentOperationId].message}`
        : operationErrors[currentOperationId].message,
      onRetry: () => void refreshers.current[currentOperationId]?.(),
    });
  }
  if (bodyIsCurrent && resultQuery?.isError) {
    const message =
      resultQuery.error instanceof ManualPickerMessageError
        ? manualSearchMessage(locale, resultQuery.error.messageKey)
        : resultQuery.error.message;
    errors.push({
      id: "results",
      onRetry: () => void resultQuery.refetch(),
      message: editions ? `${musicBrainzSearch.name} · ${message}` : message,
    });
  }
  if (localError) {
    const retry = pending
      ? undefined
      : () => void submit(state.offset, "local");
    errors.push({
      id: "local",
      message:
        (localError.detail && `${localSearch.name} · ${localError.detail}`) ||
        manualSearchMessage(
          locale,
          localError.messageKey,
          localError.status === undefined ? {} : { status: localError.status },
        ),
      ...(retry ? { onRetry: retry } : {}),
    });
  }

  function changeSearch(
    change: Pick<GroupState, "query" | "catalog"> | { limit: string },
  ) {
    searchAborts.current[groupId]?.abort();
    submitRuns.current[groupId] = (submitRuns.current[groupId] ?? 0) + 1;
    setStates((current) => ({
      ...current,
      [groupId]: {
        query: state.query,
        catalog,
        limit: state.limit,
        offset: 0,
        ...change,
      },
    }));
  }

  async function submit(
    requestedOffset?: number,
    retry?: "local" | "musicbrainz",
  ) {
    const offset = requestedOffset ?? 0;
    const submittedQuery = query;
    if (
      !scope ||
      !submittedQuery.trim() ||
      !Number.isInteger(pageLimit) ||
      pageLimit < 1 ||
      pageLimit > 100 ||
      pending ||
      disabled
    )
      return;
    // With no Local total, navigation stays MusicBrainz-only until an
    // explicit retry starts the combined list from the beginning.
    const navigating =
      requestIsCurrent && requestedOffset !== undefined && !retry;
    const keepLocalError =
      navigating && state.localCount === undefined && Boolean(state.localError);
    const previousCount = navigating || retry ? state.localCount : undefined;
    const localOffset =
      retry === "local" && previousCount === undefined ? 0 : offset;
    const requestGroup = groupId;
    const run = (submitRuns.current[requestGroup] ?? 0) + 1;
    function stillActive() {
      const active = currentSearch.current;
      return (
        submitRuns.current[requestGroup] === run &&
        active.groupId === requestGroup &&
        active.groupRevision === groupRevision &&
        active.scope === scope
      );
    }
    submitRuns.current[requestGroup] = run;
    searchAborts.current[requestGroup]?.abort();

    const request: SearchRequest = {
      scope,
      revision: groupRevision,
      query: submittedQuery,
      limit: pageLimit,
      offset,
    };
    setStates((current) => ({
      ...current,
      [requestGroup]: {
        ...(current[requestGroup] ?? state),
        query: submittedQuery,
        offset,
        request,
        body: retry === "local" ? state.body : undefined,
        operationId: retry === "local" ? state.operationId : undefined,
        localCount: previousCount,
        local: retry === "musicbrainz" ? state.local : undefined,
        localError: retry === "musicbrainz" ? state.localError : undefined,
        admitting: true,
        error: retry === "local" ? state.error : undefined,
        errorKey: retry === "local" ? state.errorKey : undefined,
        errorStatus: retry === "local" ? state.errorStatus : undefined,
      },
    }));

    let restarted = false;
    let localPage = retry === "musicbrainz" ? state.local : undefined;
    let localError =
      retry === "musicbrainz" || keepLocalError ? state.localError : undefined;
    let controller = new AbortController();
    searchAborts.current[requestGroup] = controller;
    async function loadLocal() {
      if (!localEnabled || retry === "musicbrainz" || keepLocalError) return;
      const timeoutController = new AbortController();
      const { signal } = timeoutController;
      const abortLocal = () => timeoutController.abort();
      controller.signal.addEventListener("abort", abortLocal);
      const timeout = window.setTimeout(abortLocal, 15_000);
      try {
        const readLocal = (start: number) =>
          localSearch.search(
            {
              groupId,
              revision: groupRevision,
              query: submittedQuery,
              limit: pageLimit,
              offset: start,
            },
            signal,
          );
        localPage = await readLocal(localOffset);
        if (
          localOffset > 0 &&
          previousCount !== undefined &&
          localPage.count !== previousCount &&
          stillActive()
        ) {
          // A changed Local prefix invalidates every subsequent MB window.
          restarted = true;
          localPage = undefined;
          localPage = await readLocal(0);
        }
      } catch (reason) {
        if (submitRuns.current[requestGroup] !== run) return;
        localError = signal.aborted
          ? { messageKey: "localResultsFailed" }
          : reason instanceof ManualPickerMessageError
            ? {
                messageKey: reason.messageKey,
                status: reason.status,
                detail: reason.detail,
              }
            : {
                detail: reason instanceof Error ? reason.message : undefined,
                messageKey: "localResultsFailed",
              };
      } finally {
        window.clearTimeout(timeout);
        controller.signal.removeEventListener("abort", abortLocal);
      }
    }

    function startRemote(mbOffset: number, mbLimit: number) {
      // Only an unacknowledged POST can reuse its key. Accepted pages are
      // reread by operation ID, even when reading the result failed.
      const previous = state.operationId ? undefined : state.body;
      const requestId =
        previous &&
        previous.query === submittedQuery &&
        previous.revision === groupRevision &&
        previous.offset === mbOffset &&
        previous.limit === mbLimit
          ? previous.requestId
          : createUUID();
      const body: EditionQuery = {
        groupId,
        query: submittedQuery,
        revision: groupRevision,
        offset: mbOffset,
        limit: mbLimit,
        requestId,
      };
      const admission = musicBrainzSearch.search(body, controller.signal).then(
        (operationId) => ({ operationId }),
        (reason: unknown) => ({ reason }),
      );
      return { body, admission };
    }

    const local = loadLocal();
    const initial = musicBrainzWindow(pageLimit, offset, previousCount);
    const started =
      musicBrainzEnabled && !retry
        ? startRemote(initial.offset, initial.limit)
        : undefined;
    await local;
    function obsolete() {
      if (submitRuns.current[requestGroup] !== run) return true;
      if (stillActive()) return false;
      controller.abort();
      setStates((current) => ({
        ...current,
        [requestGroup]: {
          query: submittedQuery,
          limit: state.limit,
          catalog,
          offset: 0,
        },
      }));
      return true;
    }
    if (obsolete()) return;
    const localCount =
      localPage?.count ?? (restarted ? undefined : previousCount);
    const pageOffset = restarted ? 0 : localPage?.count ? localOffset : offset;
    const { offset: mbOffset, limit: mbLimit } = musicBrainzWindow(
      pageLimit,
      pageOffset,
      localCount,
    );
    // A recovered Local page may shift the MB window. Reuse an existing page
    // only when it covers the new range. Failed providers retry independently.
    const reuseMB =
      retry === "local" &&
      !restarted &&
      (!state.operationId ||
        (state.body?.offset === mbOffset &&
          (state.body.limit ?? 0) >= mbLimit));
    if (!musicBrainzEnabled || reuseMB) {
      setStates((current) => ({
        ...current,
        [requestGroup]: {
          ...(current[requestGroup] ?? state),
          offset: pageOffset,
          request: { ...request, offset: pageOffset },
          admitting: false,
          errorKey:
            link && !musicBrainzEnabled
              ? "invalidLink"
              : reuseMB
                ? state.errorKey
                : undefined,
          localCount,
          local: localPage,
          localError,
        },
      }));
      return;
    }

    const covered = initial.offset === mbOffset && initial.limit >= mbLimit;
    if (started && !covered) {
      // Local has settled. Only the superseded MB admission still uses this signal.
      controller.abort();
      controller = new AbortController();
      searchAborts.current[requestGroup] = controller;
    }
    const { body, admission } =
      started && covered
        ? started
        : startRemote(
            mbOffset,
            retry === "musicbrainz" && state.body?.offset === mbOffset
              ? Math.max(mbLimit, state.body.limit)
              : mbLimit,
          );
    setStates((current) => {
      if (submitRuns.current[requestGroup] !== run) return current;
      return {
        ...current,
        [requestGroup]: {
          ...(current[requestGroup] ?? state),
          offset: pageOffset,
          body,
          operationId: undefined,
          request: { ...request, offset: pageOffset },
          admitting: true,
          localCount,
          local: localPage,
          localError,
          error: undefined,
          errorKey: undefined,
          errorStatus: undefined,
        },
      };
    });
    try {
      const result = await admission;
      if (obsolete()) return;
      if ("reason" in result) throw result.reason;
      const { operationId } = result;
      setStates((current) => ({
        ...current,
        [requestGroup]: {
          ...current[requestGroup],
          admitting: false,
          operationId,
        },
      }));
    } catch (reason) {
      if (!stillActive()) return;
      const failure =
        reason instanceof ManualPickerMessageError ? reason : undefined;
      const status = failure?.status;
      setStates((current) => ({
        ...current,
        [requestGroup]: {
          ...current[requestGroup],
          admitting: false,
          body: status && status >= 400 && status < 500 ? undefined : body,
          error: failure
            ? failure.detail
            : reason instanceof Error
              ? reason.message
              : undefined,
          errorKey: failure?.messageKey ?? "searchFailed",
          errorStatus: status,
        },
      }));
    }
  }

  return {
    observers: operations.map(([, item]) => ({
      key: item.operationId,
      useObserver: bindIncomingHook(useIncomingOperationFollower, {
        operationId: item.operationId,
        enabled:
          snapshots[item.operationId]?.state !== "succeeded" &&
          snapshots[item.operationId]?.state !== "failed",
        refreshers,
        onSnapshot: (snapshot) => {
          setSnapshots((current) => ({
            ...current,
            [snapshot.id]: snapshot,
          }));
          if (snapshot.state === "succeeded" || snapshot.state === "failed")
            setOperationErrors((current) => {
              if (current[snapshot.id]?.kind !== "stream") return current;
              const next = { ...current };
              delete next[snapshot.id];
              return next;
            });
        },
        onSnapshotRead: (_snapshot, source) =>
          setOperationErrors((current) => {
            const error = errorAfterSnapshotRead(
              current[item.operationId],
              source,
            );
            if (error === current[item.operationId]) return current;
            const next = { ...current };
            if (error) next[item.operationId] = error;
            else delete next[item.operationId];
            return next;
          }),
        onError: (error) =>
          setOperationErrors((current) =>
            current[item.operationId]?.kind === "stream"
              ? current
              : {
                  ...current,
                  [item.operationId]: {
                    message: error.message,
                    kind: "rest",
                  },
                },
          ),
        onStreamError: (error) =>
          setOperationErrors((current) => ({
            ...current,
            [item.operationId]: {
              message: error.message,
              kind: "stream",
            },
          })),
      }),
    })),
    variant: editions ? "editions" : "single",
    catalogs: editions ? catalogs : undefined,
    catalogName,
    catalog,
    onCatalogChange: (catalog) => changeSearch({ catalog }),
    query,
    limit: state.limit,
    offset: state.offset,
    disabled: disabled || (!policyError && catalogs.length === 0),
    pending,
    results,
    errors,
    selectedItem,
    onQueryChange: (query) => changeSearch({ query }),
    onLimitChange: (limit) => changeSearch({ limit }),
    onSearch: () => void submit(),
    onSelectItem: (item) => {
      if (
        !results?.items.some(
          ({ provider, id }) => provider === item.provider && id === item.id,
        )
      )
        return;
      const select = {
        [localSearch.code]: onSelectLocalRelease,
        [musicBrainzSearch.code]: onSelectRelease,
      };
      select[item.provider]?.(item.id);
    },
    onPrevious: () => void submit(Math.max(0, state.offset - pageLimit)),
    onNext: () => void submit(state.offset + pageLimit),
  };
}
