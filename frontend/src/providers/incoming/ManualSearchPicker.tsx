import { useQueries } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import {
  getGetIncomingGroupManualPickerSearchQueryKey,
  getIncomingGroupManualPickerSearch,
  listLocalProviderReleases,
  startIncomingGroupManualPickerSearch,
} from "../../api/generated/client";
import type {
  ManualPickerPage,
  ManualPickerSearchBody,
  ManualReleaseCard,
  OperationResponse,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import type { ManualSearchModel } from "../../ui/features/matching/ManualSearchOutlet";
import {
  type ManualSearchMessageKey,
  type ManualSearchSelection,
  type ManualSearchViewError,
  type ManualSearchViewItem,
  type ManualSearchViewResults,
  manualSearchMessage,
} from "../../ui/features/matching/manualSearchContract";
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

type PickerItem = ManualSearchViewItem;
type LocalPickerPage = {
  total: number;
  items: PickerItem[];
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
  body?: ManualPickerSearchBody;
  request?: SearchRequest;
  local?: LocalPickerPage;
  localError?: LocalSearchError;
  operationId?: string;
  admitting?: boolean;
  error?: string;
  errorKey?: ManualSearchMessageKey;
  errorStatus?: number;
};

class ManualPickerMessageError extends Error {
  constructor(readonly messageKey: ManualSearchMessageKey) {
    super(messageKey);
  }
}

const canonicalMBID =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const canonicalUUID = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;

function nonEmptyString(value: unknown) {
  return typeof value === "string" && value.trim() ? value : undefined;
}

function nonNegativeInteger(value: unknown) {
  return Number.isSafeInteger(value) && (value as number) >= 0
    ? (value as number)
    : undefined;
}

function parseArtistCredit(value: ManualReleaseCard["artist-credit"]) {
  if (!Array.isArray(value)) return undefined;
  let credit = "";
  for (const entry of value) {
    if (!entry || typeof entry !== "object" || Array.isArray(entry))
      return undefined;
    const name =
      nonEmptyString(entry.name) ?? nonEmptyString(entry.artist?.name);
    if (!name) return undefined;
    credit += name;
    if (typeof entry.joinphrase === "string") credit += entry.joinphrase;
  }
  return credit.trim() || undefined;
}

function parseMedia(value: ManualReleaseCard["media"]) {
  if (!Array.isArray(value)) return { formats: [], mediaCount: 0 };
  const formats: string[] = [];
  let mediaCount = 0;
  for (const entry of value) {
    if (!entry || typeof entry !== "object" || Array.isArray(entry)) continue;
    mediaCount += 1;
    const format = nonEmptyString(entry.format);
    if (format && !formats.includes(format)) formats.push(format);
  }
  return { formats, mediaCount };
}

function sumMediaTracks(value: ManualReleaseCard["media"]) {
  if (!Array.isArray(value) || !value.length) return undefined;
  let total = 0;
  for (const entry of value) {
    if (!entry || typeof entry !== "object" || Array.isArray(entry))
      return undefined;
    const count = nonNegativeInteger(entry["track-count"]);
    if (count === undefined) return undefined;
    total += count;
  }
  return Number.isSafeInteger(total) ? total : undefined;
}

function parseLabels(value: ManualReleaseCard["label-info"]) {
  if (!Array.isArray(value)) return [];
  const labels: { name?: string; catalogNumber?: string }[] = [];
  for (const entry of value) {
    if (!entry || typeof entry !== "object" || Array.isArray(entry)) continue;
    const name = nonEmptyString(entry.label?.name);
    const catalogNumber = nonEmptyString(entry["catalog-number"]);
    if (name || catalogNumber)
      labels.push({
        ...(name ? { name } : {}),
        ...(catalogNumber ? { catalogNumber } : {}),
      });
  }
  return labels;
}

function parseItems(payload: ManualPickerPage, offset: number, limit: number) {
  if (!payload || typeof payload !== "object" || Array.isArray(payload))
    throw new ManualPickerMessageError("invalidResults");
  const { count, offset: resultOffset, releases: rawItems } = payload;
  if (
    !Array.isArray(rawItems) ||
    !Number.isInteger(count) ||
    count < 0 ||
    !Number.isInteger(resultOffset) ||
    resultOffset !== offset ||
    rawItems.length > limit ||
    count < offset + rawItems.length
  )
    throw new ManualPickerMessageError("invalidResults");
  const seen = new Set<string>();
  const items = rawItems.map((value): PickerItem => {
    if (!value || typeof value !== "object" || Array.isArray(value))
      throw new ManualPickerMessageError("invalidResults");
    const id = value.id;
    const title = value.title;
    if (
      typeof id !== "string" ||
      !canonicalMBID.test(id) ||
      seen.has(id) ||
      typeof title !== "string" ||
      !title.trim() ||
      (value.score !== undefined &&
        (typeof value.score !== "number" || !Number.isFinite(value.score)))
    )
      throw new ManualPickerMessageError("invalidResults");
    seen.add(id);
    const artistCredit = parseArtistCredit(value["artist-credit"]);
    const releaseGroupTitle = nonEmptyString(value["release-group"]?.title);
    const date = nonEmptyString(value.date);
    const country = nonEmptyString(value.country);
    const trackCount =
      nonNegativeInteger(value["track-count"]) ?? sumMediaTracks(value.media);
    const media = parseMedia(value.media);
    return {
      id,
      title,
      provider: "MusicBrainz",
      href: value.url?.startsWith("https://") ? value.url : undefined,
      ...(artistCredit ? { artistCredit } : {}),
      ...(releaseGroupTitle && releaseGroupTitle !== title
        ? { releaseGroupTitle }
        : {}),
      ...(date ? { date } : {}),
      ...(country ? { country } : {}),
      ...(trackCount !== undefined ? { trackCount } : {}),
      formats: media.formats,
      mediaCount: media.mediaCount,
      labels: parseLabels(value["label-info"]),
      ...(typeof value.score === "number" ? { score: value.score } : {}),
    };
  });
  return { count, items };
}

function parseLocalPage(
  payload: unknown,
  offset: number,
  limit: number,
): LocalPickerPage {
  if (!payload || typeof payload !== "object" || Array.isArray(payload))
    throw new ManualPickerMessageError("invalidLocalResults");
  const record = payload as Record<string, unknown>;
  const total = record.total;
  const resultOffset = record.offset;
  const rawItems = record.items;
  if (
    !Number.isSafeInteger(total) ||
    (total as number) < 0 ||
    !Number.isInteger(resultOffset) ||
    resultOffset !== offset ||
    !Array.isArray(rawItems) ||
    rawItems.length > limit ||
    rawItems.length > Math.max(0, (total as number) - offset)
  )
    throw new ManualPickerMessageError("invalidLocalResults");
  const seen = new Set<string>();
  const items = rawItems.map((item): PickerItem => {
    if (!item || typeof item !== "object" || Array.isArray(item))
      throw new ManualPickerMessageError("invalidLocalResults");
    const value = item as Record<string, unknown>;
    const id = value.id;
    const title = value.title;
    if (
      typeof id !== "string" ||
      !canonicalUUID.test(id) ||
      seen.has(id) ||
      typeof title !== "string" ||
      !title.trim()
    )
      throw new ManualPickerMessageError("invalidLocalResults");
    seen.add(id);
    const releaseGroupTitle = nonEmptyString(value.release_group_title);
    const edition =
      value.edition &&
      typeof value.edition === "object" &&
      !Array.isArray(value.edition)
        ? (value.edition as Record<string, unknown>)
        : {};
    const artistCredit = nonEmptyString(edition.artist_credit);
    const trackCount = nonNegativeInteger(edition.track_count);
    const date = nonEmptyString(edition.release_date);
    const country = nonEmptyString(edition.country);
    const format = nonEmptyString(edition.format);
    const label = nonEmptyString(edition.label);
    const catalogNumber = nonEmptyString(edition.catalog_number);
    const disambiguation = nonEmptyString(edition.disambiguation);
    return {
      id,
      title,
      provider: "Local",
      ...(artistCredit ? { artistCredit } : {}),
      ...(trackCount !== undefined ? { trackCount } : {}),
      ...(date ? { date } : {}),
      ...(country ? { country } : {}),
      ...(disambiguation ? { disambiguation } : {}),
      ...(releaseGroupTitle && releaseGroupTitle !== title
        ? { releaseGroupTitle }
        : {}),
      formats: format ? [format] : [],
      mediaCount: 0,
      labels: label || catalogNumber ? [{ name: label, catalogNumber }] : [],
    };
  });
  return { total: total as number, items };
}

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
  const localAborts = useRef<Record<string, AbortController>>({});
  useEffect(() => {
    return () => {
      submitRuns.current = {};
      for (const controller of Object.values(localAborts.current))
        controller.abort();
    };
  }, []);
  const editions = Boolean(onSelectLocalRelease);
  const policies = useManualCatalogs(editions);
  const selectedItem: ManualSearchSelection | undefined = selectedLocalReleaseId
    ? { provider: "Local", id: selectedLocalReleaseId }
    : selectedReleaseId
      ? { provider: "MusicBrainz", id: selectedReleaseId }
      : undefined;
  const state: GroupState = states[groupId] ?? {
    limit: "10",
    offset: 0,
  };
  const query = state.query ?? suggestedQuery;
  const policyError = editions && policies.failed;
  const catalogs = editions ? policies.catalogs : ["MusicBrainz"];
  const catalog =
    state.catalog && catalogs.includes(state.catalog) ? state.catalog : "";
  const selected = catalog ? [catalog] : catalogs;
  const scope = selected.join(",");
  const currentSearch = useRef({ groupId, groupRevision, scope });
  currentSearch.current = { groupId, groupRevision, scope };
  // Only providers interpret links. Local currently accepts text and IDs.
  const link = /:\/\/|^\/\/|^https?:/i.test(query.trim());
  const localEnabled = !link && selected.includes("Local");
  const musicBrainzEnabled = selected.includes("MusicBrainz");
  const operations = Object.entries(states).filter(
    ([, item]) => item.operationId,
  );
  const resultQueries = useQueries({
    queries: operations.map(([key, item]) => ({
      queryKey: [
        ...getGetIncomingGroupManualPickerSearchQueryKey(
          key,
          item.operationId as string,
        ),
        item.body?.request_id,
      ],
      enabled: snapshots[item.operationId as string]?.state === "succeeded",
      queryFn: async ({ signal }: { signal: AbortSignal }) => {
        const response = await getIncomingGroupManualPickerSearch(
          key,
          item.operationId as string,
          { signal, cache: "no-store" },
        );
        if (response.status !== 200) {
          if (response.data.detail) throw new Error(response.data.detail);
          throw new ManualPickerMessageError("readResultsFailed");
        }
        const body = item.body;
        if (
          !body ||
          typeof body.offset !== "number" ||
          typeof body.limit !== "number"
        )
          throw new ManualPickerMessageError("searchParametersFailed");
        return parseItems(response.data.payload, body.offset, body.limit);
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
          (!operation ||
            operation.state === "queued" ||
            operation.state === "running")),
    );
  const bodyIsCurrent = Boolean(
    requestIsCurrent &&
      requestBody &&
      requestBody.entity === "release" &&
      requestBody.expected_group_revision === groupRevision &&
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
    const remaining = Math.max(0, pageLimit - localItems.length);
    results = {
      count: (localPage?.total ?? 0) + (parsed?.count ?? 0),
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
        provider: "Local / MusicBrainz",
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
      message: editions && !invalidLink ? `MusicBrainz · ${message}` : message,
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
        ? `MusicBrainz · ${operationErrors[currentOperationId].message}`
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
      onRetry: editions ? () => void resultQuery.refetch() : undefined,
      message: editions ? `MusicBrainz · ${message}` : message,
    });
  }
  if (localError) {
    const retry = pending
      ? undefined
      : () => void submit(state.offset, "local");
    errors.push({
      id: "local",
      message:
        (localError.detail && `Local · ${localError.detail}`) ||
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
    localAborts.current[groupId]?.abort();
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
    offset = state.offset,
    retry?: "local" | "musicbrainz",
  ) {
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
    const requestGroup = groupId;
    const run = (submitRuns.current[requestGroup] ?? 0) + 1;
    submitRuns.current[requestGroup] = run;
    localAborts.current[requestGroup]?.abort();
    const controller = new AbortController();
    localAborts.current[requestGroup] = controller;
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
        local: retry === "musicbrainz" ? state.local : undefined,
        localError: retry === "musicbrainz" ? state.localError : undefined,
        admitting: true,
        error: retry === "local" ? state.error : undefined,
        errorKey: retry === "local" ? state.errorKey : undefined,
        errorStatus: retry === "local" ? state.errorStatus : undefined,
      },
    }));

    let localPage = retry === "musicbrainz" ? state.local : undefined;
    let localError = retry === "musicbrainz" ? state.localError : undefined;
    if (localEnabled && retry !== "musicbrainz") {
      const timeout = window.setTimeout(() => controller.abort(), 15_000);
      try {
        const response = await listLocalProviderReleases(
          {
            provider: "local",
            q: submittedQuery,
            limit: pageLimit,
            offset,
          },
          { cache: "no-store", signal: controller.signal },
        );
        if (submitRuns.current[requestGroup] !== run) return;
        if (response.status !== 200) {
          localError = response.data.detail
            ? { detail: response.data.detail, messageKey: "localResultsFailed" }
            : { messageKey: "localNotAccepted", status: response.status };
        } else {
          localPage = parseLocalPage(response.data, offset, pageLimit);
        }
      } catch (reason) {
        if (submitRuns.current[requestGroup] !== run) return;
        localError = controller.signal.aborted
          ? { messageKey: "localResultsFailed" }
          : reason instanceof ManualPickerMessageError
            ? { messageKey: reason.messageKey }
            : {
                detail: reason instanceof Error ? reason.message : undefined,
                messageKey: "localResultsFailed",
              };
      } finally {
        window.clearTimeout(timeout);
      }
    }
    if (submitRuns.current[requestGroup] !== run) return;
    const active = currentSearch.current;
    if (
      active.groupId !== requestGroup ||
      active.groupRevision !== groupRevision ||
      active.scope !== scope
    ) {
      // A late Local response must not start another catalog or leave a
      // seemingly complete page behind when the user returns to this group.
      setStates((current) => ({
        ...current,
        [requestGroup]: {
          query: submittedQuery,
          limit: state.limit,
          catalog,
          offset: 0,
        },
      }));
      return;
    }
    const mbOffset = Math.max(0, offset - (localPage?.total ?? 0));
    const mbLimit = Math.max(1, pageLimit - (localPage?.items.length ?? 0));
    // A recovered Local page may shift the MB window. Reuse an existing page
    // only when it covers the new range. Failed providers retry independently.
    const reuseMB =
      retry === "local" &&
      (!state.operationId ||
        (state.body?.offset === mbOffset &&
          (state.body.limit ?? 0) >= mbLimit));
    if (!musicBrainzEnabled || reuseMB) {
      setStates((current) => ({
        ...current,
        [requestGroup]: {
          ...(current[requestGroup] ?? state),
          admitting: false,
          errorKey:
            link && !musicBrainzEnabled
              ? "invalidLink"
              : reuseMB
                ? state.errorKey
                : undefined,
          local: localPage,
          localError,
        },
      }));
      return;
    }

    const previous = operation?.state === "failed" ? undefined : state.body;
    const requestId =
      previous &&
      previous.entity === "release" &&
      previous.query === submittedQuery &&
      previous.expected_group_revision === groupRevision &&
      previous.offset === mbOffset &&
      previous.limit === mbLimit
        ? previous.request_id
        : crypto.randomUUID();
    const body: ManualPickerSearchBody = {
      entity: "release",
      query: submittedQuery,
      expected_group_revision: groupRevision,
      offset: mbOffset,
      limit: mbLimit,
      request_id: requestId,
    };
    setStates((current) => {
      if (submitRuns.current[requestGroup] !== run) return current;
      return {
        ...current,
        [requestGroup]: {
          ...(current[requestGroup] ?? state),
          offset,
          body,
          operationId: undefined,
          request,
          admitting: true,
          local: localPage,
          localError,
          error: undefined,
          errorKey: undefined,
          errorStatus: undefined,
        },
      };
    });
    try {
      const response = await startIncomingGroupManualPickerSearch(
        requestGroup,
        body,
      );
      if (submitRuns.current[requestGroup] !== run) return;
      if (response.status !== 202) {
        setStates((current) => ({
          ...current,
          [requestGroup]: {
            ...current[requestGroup],
            admitting: false,
            body:
              response.status >= 400 && response.status < 500
                ? undefined
                : body,
            error:
              link && response.status === 422
                ? undefined
                : response.data.detail,
            errorKey:
              link && response.status === 422
                ? "invalidLink"
                : response.data.detail
                  ? undefined
                  : "searchNotAccepted",
            errorStatus: response.data.detail ? undefined : response.status,
          },
        }));
        return;
      }
      setStates((current) => ({
        ...current,
        [requestGroup]: {
          ...current[requestGroup],
          admitting: false,
          operationId: response.data.operation_id,
        },
      }));
    } catch (reason) {
      if (submitRuns.current[requestGroup] !== run) return;
      setStates((current) => ({
        ...current,
        [requestGroup]: {
          ...current[requestGroup],
          admitting: false,
          body,
          error: reason instanceof Error ? reason.message : undefined,
          errorKey: reason instanceof Error ? undefined : "searchFailed",
          errorStatus: undefined,
        },
      }));
    }
  }

  return {
    observers: operations.map(([, item]) => ({
      key: item.operationId as string,
      useObserver: bindIncomingHook(useIncomingOperationFollower, {
        operationId: item.operationId as string,
        enabled:
          snapshots[item.operationId as string]?.state !== "succeeded" &&
          snapshots[item.operationId as string]?.state !== "failed",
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
              current[item.operationId as string],
              source,
            );
            if (error === current[item.operationId as string]) return current;
            const next = { ...current };
            if (error) next[item.operationId as string] = error;
            else delete next[item.operationId as string];
            return next;
          }),
        onError: (error) =>
          setOperationErrors((current) =>
            current[item.operationId as string]?.kind === "stream"
              ? current
              : {
                  ...current,
                  [item.operationId as string]: {
                    message: error.message,
                    kind: "rest",
                  },
                },
          ),
        onStreamError: (error) =>
          setOperationErrors((current) => ({
            ...current,
            [item.operationId as string]: {
              message: error.message,
              kind: "stream",
            },
          })),
      }),
    })),
    variant: editions ? "editions" : "musicbrainz",
    catalogs: editions ? catalogs : undefined,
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
    onSearch: () => void submit(0),
    onSelectItem: (item) => {
      if (item.provider === "Local") {
        onSelectLocalRelease?.(item.id);
        return;
      }
      if (item.provider === "MusicBrainz") onSelectRelease(item.id);
    },
    onPrevious: () => void submit(Math.max(0, state.offset - pageLimit)),
    onNext: () => void submit(state.offset + pageLimit),
  };
}
