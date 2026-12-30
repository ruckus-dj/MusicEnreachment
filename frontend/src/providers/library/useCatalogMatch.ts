import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useLayoutEffect, useMemo, useRef, useState } from "react";
import { createUUID } from "../../api/client/uuid";
import {
  getCatalogMatchCandidate,
  getCatalogMatchRefresh,
  previewCatalogMatch,
  refreshCatalogMatch,
} from "../../api/generated/client";
import type {
  CatalogMatchCandidate,
  CatalogMatchDraft,
  CatalogMatchLookup,
  CatalogMatchPreviewResponse,
  LibraryReleaseDetailResponse,
} from "../../api/generated/client.schemas";
import type { ReleaseRematchModel } from "../../ui/features/library/ReleaseRematchView";
import {
  type ManualSearchViewError,
  manualSearchMessage,
} from "../../ui/features/matching/manualSearchContract";
import type { Locale } from "../../ui/i18n/types";
import {
  applicableCatalogs,
  catalogName,
  editionCatalogs,
  musicBrainzSlots,
} from "../editionSearch";
import { useManualCatalogs } from "../incoming/manualCatalogs";
import {
  type CatalogPage,
  type Discovery,
  discover,
  findCatalogPage,
  readRefreshAction,
  refreshResult,
} from "./catalogMatchDiscovery";
import {
  changedPair,
  matchCounts,
  matchPositions,
  matchToken,
  pairImpact,
  requireMatch,
  validateMatch,
} from "./catalogMatchPreview";
import {
  invalidateMatch,
  observeMatch,
  saveMatch,
} from "./catalogMatchReceipt";
import { identityId } from "./recordingIdentityPreview";

type State = Discovery & {
  catalog?: string;
  listing?: CatalogPage;
  provider: CatalogMatchDraft["provider"];
  query: string;
  limit: string;
  candidate: string;
  busy?: boolean;
  error?: string;
  stale?: boolean;
  receipt?: ReleaseRematchModel["receipt"];
  draft?: CatalogMatchDraft;
  plan?: CatalogMatchCandidate;
  preview?: CatalogMatchPreviewResponse;
  accepted?: boolean;
};

function initial(): State {
  return { provider: "musicbrainz", query: "", limit: "10", candidate: "" };
}

type Target = NonNullable<Discovery["refresh"]>;
type Refresh = Target & { requestId: string };

function sameTarget(left: Target, right: Target) {
  return (
    left.lookupId === right.lookupId &&
    left.action.edition_id === right.action.edition_id &&
    left.action.mbid === right.action.mbid &&
    left.action.action === right.action.action
  );
}

// The write belongs to the release. A new screen may only read its status.
const pendingRefresh = new Map<string, Refresh>();
const refreshListeners = new Set<
  (id: string, requestId: string, refresh?: Refresh, renew?: boolean) => void
>();

function refreshKey(id: string) {
  return `catalog-match-refresh:${id}`;
}

function rememberRefresh(id: string, refresh?: Refresh) {
  if (refresh) pendingRefresh.set(id, refresh);
  else pendingRefresh.delete(id);
  try {
    if (!refresh) {
      sessionStorage.removeItem(refreshKey(id));
      return;
    }
    // Only persist what a status GET needs. Never serialize the lookup token.
    const { requestId, lookupId, operationId, action } = refresh;
    sessionStorage.setItem(
      refreshKey(id),
      JSON.stringify({
        releaseId: id,
        requestId,
        lookupId,
        operationId,
        action: action.action,
        editionId: action.edition_id,
        mbid: action.mbid,
      }),
    );
  } catch {
    // Remounts can still recover from memory when storage is unavailable.
  }
}

function restoreRefresh(id: string): Refresh | undefined {
  const known = pendingRefresh.get(id);
  if (known) return known;
  try {
    const raw = sessionStorage.getItem(refreshKey(id));
    if (!raw) return;
    const {
      releaseId,
      requestId,
      lookupId,
      operationId,
      action,
      editionId,
      mbid,
    }: Record<string, unknown> = JSON.parse(raw);
    if (
      releaseId !== id ||
      !identityId(requestId) ||
      !identityId(lookupId) ||
      !identityId(editionId) ||
      !identityId(mbid) ||
      (operationId !== undefined &&
        (!identityId(operationId) || operationId === lookupId)) ||
      (action !== "standard" && action !== "accepted")
    )
      return;
    const refresh: Refresh = {
      requestId,
      lookupId,
      operationId,
      action: {
        action,
        edition_id: editionId,
        mbid,
        reason: action === "standard" ? "live_binding" : "accepted_map",
      },
    };
    pendingRefresh.set(id, refresh);
    return refresh;
  } catch {
    // Ignore unreadable session data.
  }
}

async function renewRefresh(
  id: string,
  previous: Refresh,
  signal: AbortSignal,
) {
  const { lookupId, action } = previous;
  try {
    const next = await readRefreshAction(id, lookupId, action.mbid, signal);
    requireMatch(next.edition_id === action.edition_id);
    return { action: next, lookupId, rejected: true };
  } catch {
    // Drop the rejected token. A new lookup can establish authority again.
    return undefined;
  }
}

async function readRefresh(id: string, expected: Refresh, signal: AbortSignal) {
  const response = await getCatalogMatchRefresh(id, expected.requestId, {
    signal,
    cache: "no-store",
  });
  signal.throwIfAborted();
  const current = pendingRefresh.get(id);
  requireMatch(
    current &&
      current.requestId === expected.requestId &&
      sameTarget(current, expected),
  );
  if (response.status === 404) {
    const missing = { ...current, missing: true };
    pendingRefresh.set(id, missing);
    return missing;
  }
  requireMatch(response.status === 200);
  const status = {
    ...refreshResult(current, response.data),
    requestId: current.requestId,
  };
  rememberRefresh(id, status.result === "pending" ? status : undefined);
  return status;
}

function stale(state: State): State {
  return {
    ...state,
    stale: Boolean(state.draft),
    preview: undefined,
    accepted: false,
  };
}

type Options = {
  release?: LibraryReleaseDetailResponse;
  positionId?: string;
  locale: Locale;
  onConfirmed: () => Promise<void>;
};

export function useCatalogMatch({
  release,
  positionId,
  locale,
  onConfirmed,
}: Options) {
  const client = useQueryClient();
  const id = release?.id;
  const policies = useManualCatalogs(Boolean(id));
  const catalogs = policies.catalogs;
  const scope = useMemo(() => ({ id, positionId }), [id, positionId]);
  const [stored, setStored] = useState<{ scope: typeof scope; state: State }>();
  const active = useRef(stored);
  const controller = useRef<AbortController | undefined>(undefined);
  const callbacks = useRef({ release, onConfirmed });
  const policyKey = useRef(policies.key);
  const draftProvider = stored?.state.draft?.provider;
  const disabledDraft =
    !!draftProvider && !policies.failed && !catalogs.includes(draftProvider);
  const update = useCallback(
    (state: State) => {
      const next = { scope, state };
      active.current = next;
      setStored(next);
      return next;
    },
    [scope],
  );

  const invalidateCatalogPreview = useCallback(() => {
    const current = active.current;
    if (current?.scope !== scope || !current.state.draft) return;
    controller.current?.abort();
    update({
      ...stale(current.state),
      busy: current.state.receipt?.status === "unknown" && current.state.busy,
    });
  }, [scope, update]);

  useLayoutEffect(() => {
    if (!disabledDraft && policyKey.current === policies.key) return;
    policyKey.current = policies.key;
    const current = active.current;
    if (current?.scope !== scope) return;
    const state = current.state;
    if (disabledDraft) return invalidateCatalogPreview();
    if (state.draft || state.refresh || state.receipt) return;
    controller.current?.abort();
    update({
      ...initial(),
      query: state.query,
      limit: state.limit,
      catalog: state.catalog,
      candidate: state.listing ? "" : state.candidate,
    });
  }, [disabledDraft, invalidateCatalogPreview, policies.key, scope, update]);

  useLayoutEffect(() => {
    if (callbacks.current.release !== release) invalidateCatalogPreview();
    callbacks.current = { release, onConfirmed };
  });

  useLayoutEffect(() => {
    update(initial());
    if (!identityId(id)) return;
    const stop = observeMatch(client, id, (receipt, busy) => {
      controller.current?.abort();
      const previous = active.current?.state ?? initial();
      update({
        ...(receipt.status === "saved"
          ? initial()
          : receipt.status === "rejected" && receipt.reason !== "busy"
            ? stale(previous)
            : { ...previous, preview: undefined, accepted: false }),
        receipt,
        busy,
      });
      if (receipt.status === "saved")
        void callbacks.current.onConfirmed().catch(() => undefined);
    });
    const pending = restoreRefresh(id);
    function onStart(
      releaseId: string,
      requestId: string,
      started?: Refresh,
      renew?: boolean,
    ) {
      const current = active.current?.state;
      if (
        releaseId !== id ||
        !pending ||
        requestId !== pending.requestId ||
        !current?.refresh
      )
        return;
      if (!sameTarget(current.refresh, pending)) {
        // Publish a late operation ID or rejection without replacing the new selection.
        if (!current.busy) update({ ...current });
        return;
      }
      if (current.refresh.requestId !== requestId || current.refresh.result)
        return;
      if (started) {
        if (!current.busy)
          update({
            ...current,
            refresh: { ...current.refresh, operationId: started.operationId },
          });
      } else {
        controller.current?.abort();
        if (!renew) {
          update({
            ...current,
            busy: false,
            refresh: {
              action: pending.action,
              lookupId: pending.lookupId,
              rejected: true,
            },
          });
          return;
        }
        const request = new AbortController();
        controller.current = request;
        const loading = update({ ...current, busy: true, refresh: undefined });
        void renewRefresh(releaseId, pending, request.signal).then(
          (refresh) => {
            if (active.current === loading)
              update({ ...current, busy: false, refresh });
          },
        );
      }
    }
    if (pending && !active.current?.state.receipt) {
      refreshListeners.add(onStart);
      const request = new AbortController();
      controller.current = request;
      const base = {
        ...initial(),
        candidate: pending.action.mbid,
        refresh: pending,
      };
      const loading = update({ ...base, busy: true });
      void readRefresh(id, pending, request.signal)
        .then((refresh) => {
          if (active.current !== loading) return;
          update({ ...base, refresh });
          if (refresh.result && refresh.result !== "pending") {
            invalidateMatch(client, id);
            void callbacks.current.onConfirmed().catch(() => undefined);
          }
        })
        .catch(() => {
          if (active.current === loading)
            update({ ...base, refresh: pendingRefresh.get(id) ?? pending });
        });
    }
    return () => {
      refreshListeners.delete(onStart);
      stop();
      active.current = undefined;
      controller.current?.abort();
    };
  }, [client, id, update]);

  if (!release || !identityId(id) || stored?.scope !== scope)
    return { invalidateCatalogPreview, model: undefined };

  const releaseId = id;
  const state = stored.state;
  const { provider, query, limit, candidate, draft, plan, preview } = state;
  const refresh = state.refresh;
  const outstanding = pendingRefresh.get(releaseId);
  const previous =
    refresh && outstanding && !sameTarget(refresh, outstanding)
      ? outstanding
      : undefined;
  const valid = () =>
    active.current === stored &&
    !state.busy &&
    state.receipt?.status !== "unknown";
  const ru = locale === "ru";
  const failure = ru
    ? "Не удалось проверить сопоставление."
    : "Could not verify the catalog match.";
  const occupied = ru
    ? "Обновление уже выполняется. Повторите позже."
    : "Refresh already in progress. Try again later.";
  const catalog =
    state.catalog && catalogs.includes(state.catalog) ? state.catalog : "";
  const selected = catalog ? [catalog] : catalogs;
  const listing =
    state.listing?.scope === selected.join(",") ? state.listing : undefined;
  const operation = state.operation ?? listing?.operation;
  const search: State = { catalog, provider, query, limit, candidate: "" };
  const selection = { ...search, candidate, listing };

  function change(next: State) {
    if (valid()) update(next);
  }

  function dismiss() {
    const pending = pendingRefresh.get(releaseId);
    change(
      pending
        ? { ...initial(), candidate: pending.action.mbid, refresh: pending }
        : initial(),
    );
  }

  async function run(
    base: State,
    task: (signal: AbortSignal) => Promise<State>,
  ) {
    if (!valid()) return;
    const request = new AbortController();
    controller.current = request;
    const loading = update({ ...base, busy: true, error: undefined });
    try {
      const result = await task(request.signal);
      if (active.current === loading) update(result);
    } catch {
      if (active.current === loading) update({ ...base, error: failure });
    }
  }

  async function load(
    base: State,
    editionId: string,
    signal: AbortSignal,
  ): Promise<State> {
    const draft: CatalogMatchDraft = {
      provider: base.provider,
      edition_id: editionId,
      pairs: base.draft?.pairs ?? [],
    };
    const response = await getCatalogMatchCandidate(releaseId, draft, {
      signal,
    });
    signal.throwIfAborted();
    requireMatch(response.status === 200 && callbacks.current.release);
    const plan = response.data;
    validateMatch(plan, callbacks.current.release, draft, true);
    // Candidate fills every gap. On reload a gap may be a deliberate removal.
    const pairs = base.draft
      ? draft.pairs.filter(
          (pair) =>
            plan.positions.some(
              (row) => row.position_id === pair.position_id,
            ) &&
            plan.targets.some(
              (target) => target.provider_track_id === pair.provider_track_id,
            ),
        )
      : plan.positions.flatMap((row) =>
          row.after
            ? [
                {
                  position_id: row.position_id,
                  provider_track_id: row.after.provider_track_id,
                  explicit: row.explicit,
                },
              ]
            : [],
        );
    return {
      ...base,
      refresh: undefined,
      stale: false,
      draft: { ...draft, pairs },
      plan,
    };
  }

  function lookup(input: CatalogMatchLookup, operationId?: string) {
    if (
      policyKey.current !== policies.key ||
      !catalogs.includes(input.provider)
    )
      return;
    const base = {
      ...selection,
      provider: input.provider,
      candidate: input.selected,
    };
    void run(base, async (signal) => {
      const result = await discover(releaseId, input, signal, operationId);
      signal.throwIfAborted();
      const pending = pendingRefresh.get(releaseId);
      if (result.refresh && pending && sameTarget(result.refresh, pending))
        return { ...base, refresh: pending };
      return result.edition
        ? load({ ...base, ...result }, result.edition.edition_id, signal)
        : { ...base, ...result };
    });
  }

  function find(
    requestedOffset?: number,
    retry?: CatalogMatchDraft["provider"],
  ) {
    const offset = requestedOffset ?? 0;
    if (
      !selected.length ||
      policyKey.current !== policies.key ||
      state.operation ||
      (listing?.operation && !retry)
    )
      return;
    const input = { query: query.trim(), limit: Number(limit), offset };
    const previousPage = requestedOffset === undefined ? undefined : listing;
    const base = retry ? state : search;
    void run(base, async (signal) => {
      requireMatch(
        input.query &&
          input.query.length <= 1024 &&
          Number.isInteger(input.limit) &&
          input.limit >= 1 &&
          input.limit <= 100 &&
          offset >= 0 &&
          offset <= 2147483647,
      );
      return {
        ...base,
        listing: await findCatalogPage(
          releaseId,
          selected,
          input,
          signal,
          previousPage,
          retry,
        ),
      };
    });
  }

  function readPrevious(requestId: string) {
    if (
      !previous ||
      !refresh ||
      requestId !== previous.requestId ||
      pendingRefresh.get(releaseId) !== previous
    )
      return;
    void run(state, async (signal) => {
      const status = await readRefresh(releaseId, previous, signal);
      if (!status.result || status.result === "pending")
        return { ...state, error: undefined };
      invalidateMatch(client, releaseId);
      await callbacks.current.onConfirmed().catch(() => undefined);
      signal.throwIfAborted();
      // The completed write may have changed the selected edition's permission.
      const { lookupId, action } = refresh;
      try {
        const next = await readRefreshAction(
          releaseId,
          lookupId,
          action.mbid,
          signal,
        );
        const renewed = { lookupId, action: next };
        requireMatch(sameTarget(refresh, renewed));
        return { ...selection, refresh: renewed };
      } catch {
        return { ...selection, error: failure };
      }
    });
  }

  function refreshEdition(readId?: string) {
    if (
      !refresh ||
      refresh.action.action === "unavailable" ||
      refresh.requestId !== readId ||
      (refresh.result && refresh.result !== "pending")
    )
      return;
    const { action, lookupId } = refresh;
    const token = action.refresh_token;
    const pending = pendingRefresh.get(releaseId);
    if (readId) {
      if (
        !pending ||
        pending.requestId !== readId ||
        !sameTarget(pending, refresh)
      )
        return;
    } else if (pending) return;
    const requestId = readId ?? createUUID();
    const base = { ...selection, refresh: { ...refresh, requestId } };
    void run(base, async (signal) => {
      let expected = base.refresh;
      if (!readId) {
        requireMatch(matchToken(token));
        rememberRefresh(releaseId, expected);
        try {
          const start = await refreshCatalogMatch(releaseId, {
            request_id: requestId,
            lookup_operation_id: lookupId,
            refresh_token: token,
          });
          if (
            start.status === 409 ||
            start.status === 400 ||
            start.status === 422 ||
            start.status === 404 ||
            (start.status === 503 &&
              start.data?.detail === "catalog_match_unavailable")
          ) {
            const busy =
              start.status === 409 &&
              start.data?.detail === "catalog_match_busy";
            const renew =
              busy ||
              (start.status === 409 &&
                start.data?.detail === "catalog_match_stale");
            if (pendingRefresh.get(releaseId)?.requestId === requestId) {
              rememberRefresh(releaseId);
              for (const notify of refreshListeners)
                notify(releaseId, requestId, undefined, renew);
            }
            const retry = renew
              ? await renewRefresh(releaseId, expected, signal)
              : { action, lookupId, rejected: true };
            return {
              ...selection,
              refresh: retry,
              error: busy && retry ? occupied : failure,
            };
          }
          if (
            start.status === 202 &&
            identityId(start.data.operation_id) &&
            start.data.operation_id !== lookupId
          ) {
            expected = { ...expected, operationId: start.data.operation_id };
            const current = pendingRefresh.get(releaseId);
            if (current?.requestId === requestId && !current.operationId) {
              rememberRefresh(releaseId, expected);
              for (const notify of refreshListeners)
                notify(releaseId, requestId, expected);
            }
          }
        } catch {
          // The POST may have committed. Only read our own request below.
        }
      }
      signal.throwIfAborted();
      try {
        const status = await readRefresh(releaseId, expected, signal);
        const result = { ...selection, refresh: status };
        if (!status.result || status.result === "pending") return result;
        invalidateMatch(client, releaseId);
        await callbacks.current.onConfirmed().catch(() => undefined);
        signal.throwIfAborted();
        return result;
      } catch {
        return { ...base, refresh: expected, error: failure };
      }
    });
  }

  const counts = preview && matchCounts(preview);
  const offset = listing?.offset ?? 0;
  const localTotal = listing?.localTotal ?? 0;
  const total = localTotal + (listing?.remote?.total ?? 0);
  const items = [listing?.local, listing?.remote].flatMap((page) => {
    if (!page) return [];
    const size =
      page.provider === "local"
        ? Number(limit)
        : musicBrainzSlots(Number(limit), offset, localTotal);
    return page.items.slice(0, size).map((item) => ({
      ...item,
      provider: page.provider,
    }));
  });
  const hit = items.find(
    (item) => item.provider === provider && item.id === candidate,
  );
  function choose(code: string, id: string) {
    if (
      (code !== "local" && code !== "musicbrainz") ||
      !items.some((item) => item.provider === code && item.id === id)
    )
      return;
    if (code === "local") lookup({ provider: code, selected: id });
    else if (listing?.remoteId)
      lookup({
        provider: code,
        selected: id,
        search_operation_id: listing.remoteId,
      });
  }
  const errors: ManualSearchViewError[] = [];
  if (policies.failed)
    errors.push({
      id: "catalogs",
      message: manualSearchMessage(locale, "offline", {
        provider: editionCatalogs.map(({ name }) => name).join(" / "),
      }),
      onRetry: () => void policies.retry(),
    });
  if (listing && !applicableCatalogs(selected, query).length)
    errors.push({
      id: "link",
      message: manualSearchMessage(locale, "invalidLink"),
    });
  for (const code of ["local", "musicbrainz"] as const) {
    if (code === "local" ? listing?.localFailed : listing?.remoteFailed)
      errors.push({
        id: code,
        message: manualSearchMessage(locale, "offline", {
          provider: catalogName(code),
        }),
        onRetry: state.operation ? undefined : () => find(offset, code),
      });
  }
  const href = (url?: string) =>
    url?.startsWith("https://") ? url : undefined;
  const canRefresh =
    refresh &&
    refresh.action.action !== "unavailable" &&
    matchToken(refresh.action.refresh_token);
  const model: ReleaseRematchModel = {
    locale,
    candidate,
    editions:
      plan && !state.error
        ? [
            {
              id: candidate,
              edition: {
                provider: catalogName(provider),
                title: hit?.title || candidate,
                artist: hit?.artist_credit,
                year: hit?.date,
                country: hit?.country,
                trackCount: hit?.track_count,
                href: href(hit?.url),
              },
            },
          ]
        : undefined,
    busy: Boolean(state.busy),
    stale: state.stale,
    error: previous
      ? ru
        ? "Проверьте статус предыдущего обновления."
        : "Check the status of the previous refresh."
      : state.error,
    receipt: state.receipt,
    disabledDraftCatalog: disabledDraft ? catalogName(provider) : undefined,
    directLookupDisabled:
      !plan && !refresh && !hit && !catalogs.includes("musicbrainz"),
    search: {
      locale,
      variant: "editions",
      compact: true,
      catalogs,
      errors,
      catalogName,
      catalog,
      query,
      limit,
      offset,
      disabled: Boolean(
        state.busy ||
          state.receipt?.status === "unknown" ||
          (!policies.failed && !catalogs.length),
      ),
      pending: Boolean(operation),
      operation: operation && {
        operation_id: operation.operation_id,
        state: operation.state,
        read(id) {
          if (id !== operation.operation_id) return;
          const input = operation.input;
          if ("query" in input) find(offset, "musicbrainz");
          else lookup(input, id);
        },
      },
      results: listing && {
        count: total,
        items: items.map((item) => ({
          id: item.id,
          title: item.title,
          href: href(item.url),
          provider: item.provider,
          artistCredit: item.artist_credit,
          date: item.date,
          country: item.country,
          trackCount: item.track_count,
          formats: [],
          labels: [],
          mediaCount: 0,
        })),
      },
      selectedItem: hit ? { provider, id: candidate } : null,
      onCatalogChange(code) {
        if (!code || catalogs.includes(code))
          change({ ...search, catalog: code });
      },
      onQueryChange: (query) => change({ ...search, query }),
      onLimitChange: (limit) => change({ ...search, limit }),
      onSearch: () => find(),
      onNext() {
        if (offset + Number(limit) < total) find(offset + Number(limit));
      },
      onPrevious() {
        if (offset > 0) find(Math.max(0, offset - Number(limit)));
      },
      onSelectItem: (item) => choose(item.provider, item.id),
    },
    refresh: refresh && {
      editionId: refresh.action.edition_id,
      mbid: refresh.action.mbid,
      action: refresh.action.action,
      reason:
        refresh.action.action === "unavailable"
          ? ru
            ? "Обновление этого издания недоступно."
            : "This edition cannot be refreshed."
          : (refresh.rejected && !canRefresh) ||
              (refresh.result &&
                refresh.result !== "pending" &&
                refresh.result !== "preview_required")
            ? failure
            : undefined,
      pending: Boolean(
        previous ||
          (refresh.requestId &&
            (!refresh.result || refresh.result === "pending")),
      ),
      refreshed: refresh.result === "preview_required",
      retry: refresh.rejected,
      onRefresh:
        !previous && !refresh.requestId && canRefresh
          ? () => refreshEdition()
          : undefined,
      receipt: previous
        ? {
            status: "unknown",
            id: previous.requestId,
            release_id: releaseId,
            notFound: previous.missing,
            read: readPrevious,
          }
        : refresh.requestId && (!refresh.result || refresh.missing)
          ? {
              status: "unknown",
              id: refresh.requestId,
              release_id: releaseId,
              notFound: refresh.missing,
              read: refreshEdition,
            }
          : undefined,
      operation:
        refresh.requestId && refresh.operationId
          ? {
              lookupOperationId: refresh.lookupId,
              requestId: refresh.requestId,
              operationId: refresh.operationId,
              result: refresh.result,
              read:
                !refresh.result || refresh.result === "pending"
                  ? refreshEdition
                  : undefined,
            }
          : undefined,
    },
    positions: plan && draft ? matchPositions(plan, draft) : null,
    threshold: plan && Number((plan.threshold * 100).toFixed(8)),
    preview:
      preview && counts
        ? {
            token: preview.token,
            summary: ru
              ? `Изменено пар — ${counts.changed}. Новых ручных назначений — ${counts.new_manual}.`
              : `Changed pairs — ${counts.changed}. New manual assignments — ${counts.new_manual}.`,
            changes: preview.positions
              .filter(changedPair)
              .map((row) => row.position_id),
            pairs: preview.positions.map((row) => pairImpact(preview, row)),
            blockers: preview.blockers,
          }
        : null,
    manual: preview?.needs_approval
      ? {
          accepted: Boolean(state.accepted),
          change: (accepted) => change({ ...state, accepted }),
        }
      : undefined,
    onCandidateChange: (candidate) => change({ ...search, candidate }),
    onLoad() {
      if (draft) {
        if (disabledDraft) return;
        const base = { ...stale(state), receipt: undefined, error: undefined };
        void run(base, (signal) => load(base, draft.edition_id, signal));
      } else if (refresh?.result === "preview_required") {
        const base = { ...selection, refresh };
        void run(base, (signal) =>
          load(base, refresh.action.edition_id, signal),
        );
      } else if (hit && !operation && !refresh) choose(provider, candidate);
      else if (
        !state.listing &&
        candidate.trim() &&
        !operation &&
        (!refresh || refresh.rejected)
      )
        lookup({ provider: "musicbrainz", selected: candidate.trim() });
    },
    onSelect(positionId, targetId) {
      if (
        !draft ||
        !plan?.positions.some((row) => row.position_id === positionId) ||
        (targetId &&
          !plan.targets.some((target) => target.provider_track_id === targetId))
      )
        return;
      const pairs = draft.pairs.filter(
        (pair) => pair.position_id !== positionId,
      );
      if (targetId)
        pairs.push({
          position_id: positionId,
          provider_track_id: targetId,
          explicit: true,
        });
      change({
        ...state,
        draft: { ...draft, pairs },
        accepted: false,
        preview: undefined,
        error: undefined,
        receipt: undefined,
      });
    },
    onPreview() {
      if (!draft || state.stale || disabledDraft) return;
      const base = { ...stale(state), receipt: undefined, error: undefined };
      void run(base, async (signal) => {
        const result = await previewCatalogMatch(releaseId, draft, { signal });
        signal.throwIfAborted();
        requireMatch(
          result.status === 200 &&
            matchToken(result.data.token) &&
            callbacks.current.release,
        );
        validateMatch(result.data, callbacks.current.release, draft, false);
        return {
          ...base,
          plan: result.data,
          preview: result.data,
          stale: false,
        };
      });
    },
    onConfirm() {
      if (valid() && draft && preview && !state.stale)
        void saveMatch(client, draft, preview, state.accepted === true);
    },
    onDismiss() {
      if (state.accepted) change({ ...state, accepted: false });
    },
    onCancel: dismiss,
  };
  return { model, invalidateCatalogPreview };
}
