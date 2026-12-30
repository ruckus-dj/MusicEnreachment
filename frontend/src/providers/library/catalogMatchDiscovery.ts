import {
  getCatalogMatchLookup,
  getCatalogMatchRefreshAction,
  getCatalogMatchSearch,
  getOperation,
  lookupCatalogMatch,
  searchCatalogMatch,
} from "../../api/generated/client";
import type {
  CatalogMatchEdition,
  CatalogMatchLookup,
  CatalogMatchRefreshAction,
  CatalogMatchRefreshStatus,
  CatalogMatchResults,
  CatalogMatchSearch,
} from "../../api/generated/client.schemas";
import type { ReleaseRematchModel } from "../../ui/features/library/ReleaseRematchView";
import {
  applicableCatalogs,
  localSearch,
  musicBrainzSearch,
  musicBrainzWindow,
} from "../editionSearch";
import { matchToken, requireMatch } from "./catalogMatchPreview";
import { isUuid } from "./libraryRoute";
import { identityId } from "./recordingIdentityPreview";

type Operation = NonNullable<
  NonNullable<ReleaseRematchModel["search"]>["operation"]
>;
type Input = CatalogMatchLookup | CatalogMatchSearch;
export type Discovery = {
  page?: CatalogMatchResults;
  operation?: Omit<Operation, "read"> & { input: Input };
  refresh?: {
    action: CatalogMatchRefreshAction;
    lookupId: string;
    requestId?: string;
    operationId?: string;
    result?: CatalogMatchRefreshStatus["result"];
    missing?: boolean;
    rejected?: boolean;
  };
  edition?: CatalogMatchEdition;
};

function selectedId(input: CatalogMatchLookup) {
  // The server validates the website and path. Compare the returned key as well.
  const id = input.selected.split("/").at(-1)?.toLowerCase();
  requireMatch(identityId(id));
  return id;
}

function results(input: CatalogMatchSearch, page?: CatalogMatchResults) {
  requireMatch(
    page &&
      page.provider === input.provider &&
      page.offset === input.offset &&
      page.limit === input.limit &&
      Array.isArray(page.items) &&
      page.items.length ===
        Math.min(page.limit, Math.max(0, page.total - page.offset)) &&
      (input.provider === "local" ||
        !page.offset ||
        page.offset < page.total) &&
      Number.isSafeInteger(page.total) &&
      page.total >= 0,
  );
  const ids = new Set<string>();
  for (const item of page.items) {
    requireMatch(
      identityId(item.id) &&
        !ids.has(item.id) &&
        typeof item.title === "string",
    );
    ids.add(item.id);
  }
  return { page };
}

function resolved(input: CatalogMatchLookup, edition?: CatalogMatchEdition) {
  requireMatch(
    edition &&
      edition.provider === input.provider &&
      identityId(edition.edition_id) &&
      edition.id === selectedId(input) &&
      (input.provider !== "local" || edition.id === edition.edition_id),
  );
  return { edition };
}

export async function discover(
  releaseId: string,
  input: Input,
  signal: AbortSignal,
  operationId?: string,
  rememberSearch?: (id?: string) => void,
): Promise<Discovery> {
  const options = { signal, cache: "no-store" } satisfies RequestInit;
  if (!operationId) {
    if ("selected" in input) selectedId(input);
    const start =
      "query" in input
        ? await searchCatalogMatch(releaseId, input, options)
        : await lookupCatalogMatch(releaseId, input, options);
    signal.throwIfAborted();
    if (input.provider === "local") {
      requireMatch(start.status === 200 && !start.data.operation_id);
      return "query" in input
        ? results(input, start.data.page)
        : resolved(input, start.data.edition);
    }
    requireMatch(start.status === 202 && identityId(start.data.operation_id));
    if ("selected" in input)
      requireMatch(start.data.operation_id !== input.search_operation_id);
    operationId = start.data.operation_id;
  }
  rememberSearch?.(operationId);
  const op = await getOperation(operationId, options);
  signal.throwIfAborted();
  requireMatch(
    op.status === 200 &&
      op.data.id === operationId &&
      op.data.kind ===
        ("query" in input
          ? "provider_release_search"
          : "provider_release_lookup"),
  );
  const { state, stage } = op.data;
  if (state === "queued" || state === "running")
    return { operation: { operation_id: operationId, input, state } };
  if (state === "failed") rememberSearch?.();
  requireMatch(state === "succeeded");
  if ("query" in input) {
    const response = await getCatalogMatchSearch(
      releaseId,
      operationId,
      options,
    );
    if (
      response.status === 409 &&
      response.data.detail === "catalog_match_stale"
    )
      rememberSearch?.();
    requireMatch(response.status === 200);
    return results(input, response.data);
  }
  if (stage === "refresh_required") {
    const action = await readRefreshAction(
      releaseId,
      operationId,
      selectedId(input),
      signal,
    );
    return { refresh: { action, lookupId: operationId } };
  }
  const response = await getCatalogMatchLookup(releaseId, operationId, options);
  requireMatch(response.status === 200);
  return resolved(input, response.data);
}

type Provider = CatalogMatchSearch["provider"];

export type CatalogPage = {
  scope: string;
  offset: number;
  local?: CatalogMatchResults;
  localTotal?: number;
  localFailed?: boolean;
  remote?: CatalogMatchResults;
  remoteFailed?: boolean;
  remoteId?: string;
  remoteInput?: CatalogMatchSearch;
  operation?: Discovery["operation"];
};

// A retry keeps the other catalog's page. An operation read always uses the
// original provider window, never the offset of the combined list.
export async function findCatalogPage(
  releaseId: string,
  catalogs: string[],
  request: Omit<CatalogMatchSearch, "provider">,
  signal: AbortSignal,
  previous?: CatalogPage,
  retry?: Provider,
): Promise<CatalogPage> {
  const { query, limit, offset } = request;
  const enabled = applicableCatalogs(catalogs, query);
  const scope = catalogs.join(",");
  const page: CatalogPage = { scope, offset };
  let restarted = false;
  async function loadLocal() {
    if (!enabled.includes(localSearch)) return;
    const unknown = previous?.localFailed && previous.localTotal === undefined;
    if (retry === "musicbrainz" || (unknown && !retry)) {
      page.local = previous?.local;
      page.localFailed = previous?.localFailed;
      page.localTotal = previous?.localTotal;
    } else {
      const read = (offset: number) =>
        discover(releaseId, { ...request, provider: "local", offset }, signal);
      page.localTotal = previous?.localTotal;
      try {
        const start = unknown ? 0 : offset;
        let { page: local } = await read(start);
        signal.throwIfAborted();
        requireMatch(local);
        if (start && local.total !== previous?.localTotal) {
          restarted = true;
          page.offset = 0;
          page.localTotal = undefined;
          local = (await read(0)).page;
          requireMatch(local);
        } else if (unknown && local.total) page.offset = 0;
        page.local = local;
        page.localTotal = local.total;
      } catch {
        signal.throwIfAborted();
        page.localFailed = true;
      }
    }
  }

  async function loadRemote(
    input: CatalogMatchSearch,
    signal: AbortSignal,
    readId?: string,
  ) {
    const remote: Omit<CatalogPage, "scope" | "offset"> = {
      remoteInput: input,
    };
    try {
      const result = await discover(releaseId, input, signal, readId, (id) => {
        remote.remoteId = id;
      });
      remote.operation = result.operation;
      remote.remote = result.page;
    } catch {
      remote.remoteFailed = true;
    }
    return remote;
  }

  const local = loadLocal();
  const enabledMB = enabled.includes(musicBrainzSearch);
  const initial: CatalogMatchSearch = {
    provider: "musicbrainz",
    query,
    ...musicBrainzWindow(limit, offset, previous?.localTotal),
  };
  const tentative = new AbortController();
  const cancel = () => tentative.abort();
  const start = enabledMB && !retry;
  if (start) signal.addEventListener("abort", cancel, { once: true });
  const started = start
    ? loadRemote(initial, tentative.signal).finally(() =>
        signal.removeEventListener("abort", cancel),
      )
    : undefined;
  await local;
  signal.throwIfAborted();
  if (!enabledMB) return page;
  const input = {
    ...initial,
    ...musicBrainzWindow(limit, page.offset, page.localTotal),
  };
  const last = previous?.remoteInput;
  if (
    retry === "local" &&
    !restarted &&
    previous &&
    last &&
    (!previous.remoteId ||
      (last.offset === input.offset && last.limit >= input.limit))
  ) {
    return {
      ...page,
      remote: previous.remote,
      remoteFailed: previous.remoteFailed,
      remoteId: previous.remoteId,
      remoteInput: last,
      operation: previous.operation,
    };
  }
  const readId = retry === "musicbrainz" ? previous?.remoteId : undefined;
  const remoteInput =
    retry === "musicbrainz" &&
    last &&
    last.offset === input.offset &&
    last.limit >= input.limit
      ? last
      : input;
  const covered =
    initial.offset === input.offset && initial.limit >= input.limit;
  if (started && !covered) cancel();
  const remote =
    started && covered
      ? await started
      : await loadRemote(remoteInput, signal, readId);
  signal.throwIfAborted();
  return { ...remote, ...page };
}

export async function readRefreshAction(
  releaseId: string,
  lookupId: string,
  mbid: string,
  signal: AbortSignal,
) {
  const response = await getCatalogMatchRefreshAction(releaseId, lookupId, {
    signal,
    cache: "no-store",
  });
  requireMatch(response.status === 200);
  const action = response.data;
  requireMatch(action.mbid === mbid && isUuid(action.edition_id));
  requireMatch(
    action.action === "unavailable" ||
      (identityId(action.edition_id) &&
        matchToken(action.refresh_token) &&
        ((action.action === "standard" && action.reason === "live_binding") ||
          (action.action === "accepted" && action.reason === "accepted_map"))),
  );
  return action;
}

export function refreshResult(
  refresh: NonNullable<Discovery["refresh"]>,
  value: CatalogMatchRefreshStatus,
) {
  const { action, operationId, requestId, lookupId } = refresh;
  requireMatch(
    value.request_id === requestId &&
      value.lookup_operation_id === lookupId &&
      identityId(value.operation_id) &&
      value.operation_id !== lookupId &&
      (!operationId || operationId === value.operation_id) &&
      value.edition_id === action.edition_id &&
      value.mbid === action.mbid &&
      ["pending", "failed", "stale", "incomplete", "preview_required"].includes(
        value.result,
      ),
  );
  // A failed operation may have committed a response. The status endpoint
  // checks that evidence before it permits another preview.
  return {
    ...refresh,
    operationId: value.operation_id,
    result: value.result,
    missing: false,
  };
}
