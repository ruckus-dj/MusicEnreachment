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
import { matchToken, requireMatch } from "./catalogMatchPreview";
import { isUuid } from "./libraryRoute";
import { identityId } from "./recordingIdentityPreview";

type Operation = NonNullable<
  NonNullable<ReleaseRematchModel["search"]>["operation"]
>;
type Input = CatalogMatchLookup | CatalogMatchSearch;
export type Discovery = {
  page?: CatalogMatchResults;
  searchId?: string;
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

function results(
  input: CatalogMatchSearch,
  page?: CatalogMatchResults,
  searchId?: string,
) {
  requireMatch(
    page &&
      page.provider === input.provider &&
      page.offset === input.offset &&
      page.limit === input.limit &&
      Array.isArray(page.items) &&
      page.items.length <= page.limit &&
      Number.isSafeInteger(page.total) &&
      page.total >= 0 &&
      (!page.items.length || page.offset + page.items.length <= page.total),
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
  return { page, searchId };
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
    operationId = start.data.operation_id;
  }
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
  requireMatch(state === "succeeded");
  if ("query" in input) {
    const response = await getCatalogMatchSearch(
      releaseId,
      operationId,
      options,
    );
    requireMatch(response.status === 200);
    return results(input, response.data, operationId);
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
