import type { QueryClient, QueryFilters } from "@tanstack/react-query";
import { createUUID } from "../../api/client/uuid";
import {
  confirmCatalogMatch,
  getCatalogMatchReceipt,
  getGetLibraryReleaseQueryKey,
} from "../../api/generated/client";
import type {
  CatalogMatchDraft,
  CatalogMatchPreviewResponse,
  CatalogMatchReceipt,
} from "../../api/generated/client.schemas";
import type { ReceiptState } from "../../ui/features/library/CommandReceipt";
import { matchCounts, matchToken } from "./catalogMatchPreview";
import { identityId } from "./recordingIdentityPreview";

type Listener = (receipt: ReceiptState, busy: boolean) => void;
const listeners = new Map<string, Set<Listener>>();
const pending = new Map<string, CatalogMatchReceipt>();
const reading = new Set<CatalogMatchReceipt>();

function key(id: string) {
  return `catalog-match:${id}`;
}

function restore(id: string) {
  try {
    const value: CatalogMatchReceipt = JSON.parse(
      sessionStorage.getItem(key(id)) ?? "null",
    );
    if (
      value &&
      value.release_id === id &&
      identityId(value.request_id) &&
      matchToken(value.token) &&
      Number.isSafeInteger(value.changed) &&
      value.changed >= 0 &&
      Number.isSafeInteger(value.new_manual) &&
      value.new_manual >= 0
    )
      return value;
  } catch {
    // In-memory requests survive remounts without session storage.
  }
}

function matches(value: CatalogMatchReceipt, expected: CatalogMatchReceipt) {
  return (
    value &&
    value.request_id === expected.request_id &&
    value.release_id === expected.release_id &&
    value.token === expected.token &&
    value.changed === expected.changed &&
    value.new_manual === expected.new_manual
  );
}

export function invalidateMatch(client: QueryClient, releaseId: string) {
  const path = getGetLibraryReleaseQueryKey(releaseId)[0];
  const filters: QueryFilters = {
    predicate: ({ queryKey: [key, id] }) =>
      (key === "album-review" && id === releaseId) ||
      (typeof key === "string" && (key === path || key.startsWith(`${path}/`))),
  };
  // An initial GET may still be reading the snapshot from before the write.
  void client
    .cancelQueries(filters)
    .then(() => client.invalidateQueries(filters));
}

function finish(
  client: QueryClient,
  request: CatalogMatchReceipt,
  saved: boolean,
  reason?: "busy",
) {
  const id = request.release_id;
  if (pending.get(id) !== request) return;
  pending.delete(id);
  try {
    sessionStorage.removeItem(key(id));
  } catch {
    // A later GET can safely resolve the same receipt.
  }
  if (saved) invalidateMatch(client, id);
  for (const listener of listeners.get(id) ?? [])
    listener(
      saved
        ? {
            ...request,
            status: "saved",
            summary: {
              en: "Catalog match saved",
              ru: "Сопоставление сохранено",
            },
          }
        : { status: "rejected", reason },
      false,
    );
}

function unknown(
  client: QueryClient,
  request: CatalogMatchReceipt,
  busy: boolean,
  notFound = false,
) {
  const { release_id, request_id } = request;
  if (pending.get(release_id) !== request) return;
  for (const listener of listeners.get(release_id) ?? [])
    listener(
      {
        status: "unknown",
        id: request_id,
        release_id,
        notFound,
        read(id) {
          if (
            !busy &&
            id === request_id &&
            listeners.get(release_id)?.has(listener)
          )
            void read(client, request);
        },
      },
      busy,
    );
}

async function read(client: QueryClient, request: CatalogMatchReceipt) {
  if (pending.get(request.release_id) !== request || reading.has(request))
    return;
  reading.add(request);
  unknown(client, request, true);
  let missing = false;
  try {
    const result = await getCatalogMatchReceipt(
      request.release_id,
      request.request_id,
      { cache: "no-store" },
    );
    if (result.status === 200 && matches(result.data, request))
      return finish(client, request, true);
    missing = result.status === 404;
  } catch {
    // A receipt read may race the commit or fail independently.
  } finally {
    reading.delete(request);
  }
  unknown(client, request, false, missing);
}

export function observeMatch(
  client: QueryClient,
  id: string,
  listener: Listener,
) {
  const group = listeners.get(id) ?? new Set<Listener>();
  group.add(listener);
  listeners.set(id, group);
  const request = pending.get(id) ?? restore(id);
  if (request) {
    pending.set(id, request);
    if (reading.has(request)) unknown(client, request, true);
    else void read(client, request);
  }
  return () => {
    group.delete(listener);
    if (!group.size) listeners.delete(id);
  };
}

export async function saveMatch(
  client: QueryClient,
  draft: CatalogMatchDraft,
  preview: CatalogMatchPreviewResponse,
  accepted: boolean,
) {
  const { release_id, token, needs_approval } = preview;
  if (
    pending.has(release_id) ||
    preview.blockers.length ||
    !matchToken(token) ||
    (needs_approval && !accepted)
  )
    return;
  const request = {
    release_id,
    token,
    request_id: createUUID(),
    ...matchCounts(preview),
  };
  pending.set(release_id, request);
  try {
    sessionStorage.setItem(key(release_id), JSON.stringify(request));
  } catch {
    // Keep tracking the original request in memory.
  }
  unknown(client, request, true);
  try {
    const result = await confirmCatalogMatch(release_id, {
      ...draft,
      request_id: request.request_id,
      token,
      accept_manual: needs_approval && accepted,
    });
    if (result.status === 200 && matches(result.data, request))
      return finish(client, request, true);
    if (
      result.status === 503 &&
      result.data?.detail === "catalog_match_confirm_busy"
    )
      return finish(client, request, false, "busy");
    if (
      [400, 404, 409, 422].includes(result.status) ||
      (result.status === 503 &&
        result.data?.detail === "catalog_match_unavailable")
    )
      return finish(client, request, false);
  } catch {
    // Never replay the write after losing a response.
  }
  await read(client, request);
}
