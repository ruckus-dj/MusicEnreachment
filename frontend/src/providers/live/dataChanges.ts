import type { QueryClient, QueryKey } from "@tanstack/react-query";
import { useEffect, useEffectEvent } from "react";
import {
  type DataChange,
  subscribeToDataChanges,
} from "../../api/client/operations";

const BATCH_MS = 200;

function pathOf(queryKey: QueryKey) {
  return typeof queryKey[0] === "string" ? queryKey[0] : undefined;
}

function paramsOf(queryKey: QueryKey): Record<string, unknown> | undefined {
  const value = queryKey[1];
  return typeof value === "object" && value !== null && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : undefined;
}

function isPublicationQueueKey(queryKey: QueryKey) {
  return queryKey[0] === "incoming" && queryKey[1] === "publication-queue";
}

function isSelectionMembershipKey(queryKey: QueryKey) {
  return queryKey[0] === "library-selection-membership";
}

function membershipIDs(queryKey: QueryKey, index: 1 | 2) {
  const value = queryKey[index];
  return Array.isArray(value) ? value : [];
}

function isLibraryListKey(queryKey: QueryKey) {
  const path = pathOf(queryKey);
  const params = paramsOf(queryKey);
  if (path === "/api/library/artists") return true;
  if (path === "/api/library/releases") return !params?.artist_id;
  if (path === "/api/library/positions")
    return !params?.artist_id && !params?.release_id;
  if (isSelectionMembershipKey(queryKey))
    return (
      membershipIDs(queryKey, 1).length === 0 &&
      membershipIDs(queryKey, 2).length === 0
    );
  return false;
}

function isLibraryArtistKey(queryKey: QueryKey, id: string | undefined) {
  const path = pathOf(queryKey);
  const params = paramsOf(queryKey);
  if (isSelectionMembershipKey(queryKey)) {
    const artists = membershipIDs(queryKey, 1);
    return id ? artists.includes(id) : artists.length > 0;
  }
  if (id) {
    const base = `/api/library/artists/${id}`;
    if (path === base || path?.startsWith(`${base}/`)) return true;
    return (
      (path === "/api/library/releases" || path === "/api/library/positions") &&
      params?.artist_id === id
    );
  }
  if (path?.startsWith("/api/library/artists/")) return true;
  return (
    (path === "/api/library/releases" || path === "/api/library/positions") &&
    typeof params?.artist_id === "string"
  );
}

function isLibraryReleaseKey(queryKey: QueryKey, id: string | undefined) {
  const path = pathOf(queryKey);
  const params = paramsOf(queryKey);
  if (isSelectionMembershipKey(queryKey)) {
    const releases = membershipIDs(queryKey, 2);
    return id ? releases.includes(id) : releases.length > 0;
  }
  if (id) {
    const base = `/api/library/releases/${id}`;
    if (path === base || path?.startsWith(`${base}/`)) return true;
    return path === "/api/library/positions" && params?.release_id === id;
  }
  if (path?.startsWith("/api/library/releases/")) return true;
  return (
    path === "/api/library/positions" && typeof params?.release_id === "string"
  );
}

function isIncomingListKey(queryKey: QueryKey) {
  return pathOf(queryKey) === "/api/incoming-groups" && queryKey.length === 1;
}

function isIncomingCountKey(queryKey: QueryKey) {
  return pathOf(queryKey) === "/api/incoming-groups" && queryKey[1] === "count";
}

function isIncomingGroupKey(queryKey: QueryKey, id: string | undefined) {
  const path = pathOf(queryKey);
  // Manual search results belong to an explicit operation; their follower
  // already reads operation state and a committed data change must not turn
  // them into a broad refresh.
  if (id) {
    const base = `/api/incoming-groups/${id}`;
    if (path === base) return true;
    return Boolean(
      path?.startsWith(`${base}/`) &&
        !path.startsWith(`${base}/manual-search/`),
    );
  }
  return Boolean(
    path?.startsWith("/api/incoming-groups/") &&
      path !== "/api/incoming-groups/count" &&
      !path.includes("/manual-search/"),
  );
}

/** True when a committed change can affect the cached read behind `queryKey`. */
export function dataChangeMatchesQueryKey(
  change: DataChange,
  queryKey: QueryKey,
) {
  switch (change.scope) {
    case "library-list":
      return isLibraryListKey(queryKey) || isPublicationQueueKey(queryKey);
    case "library-artist":
      return isLibraryArtistKey(queryKey, change.id);
    case "library-release":
      return (
        isLibraryReleaseKey(queryKey, change.id) ||
        isPublicationQueueKey(queryKey)
      );
    case "incoming-list":
      return isIncomingListKey(queryKey);
    case "incoming-group":
      return isIncomingGroupKey(queryKey, change.id);
    case "incoming-count":
      return isIncomingCountKey(queryKey);
    case "all":
      return (
        isLibraryListKey(queryKey) ||
        isLibraryArtistKey(queryKey, undefined) ||
        isLibraryReleaseKey(queryKey, undefined) ||
        isIncomingListKey(queryKey) ||
        isIncomingGroupKey(queryKey, undefined) ||
        isIncomingCountKey(queryKey) ||
        isPublicationQueueKey(queryKey)
      );
  }
}

async function refreshChangedData(
  queryClient: QueryClient,
  changes: readonly DataChange[],
) {
  const queries = queryClient.getQueryCache().findAll({
    predicate: ({ queryKey }) =>
      changes.some((change) => dataChangeMatchesQueryKey(change, queryKey)),
    type: "active",
  });
  await Promise.allSettled(
    queries.map(async (query) => {
      const filters = {
        queryKey: query.queryKey,
        exact: true,
        type: "active",
      } as const;
      // A read that started before the change may already be stale. Let it
      // finish, then read again; an idle query is read once.
      if (query.state.fetchStatus === "fetching") {
        await queryClient.refetchQueries(filters, { cancelRefetch: false });
      }
      await queryClient.refetchQueries(filters, { cancelRefetch: false });
    }),
  );
}

function changeKey(change: DataChange) {
  return change.scope === "all" ? "all" : `${change.scope}:${change.id ?? ""}`;
}

/**
 * Coalesces committed data changes and revalidates active local reads.
 *
 * Every stream open queues `all`. The first open closes the startup gap
 * between an initial REST read and the subscription; a reconnect closes the
 * gap left by the dropped connection. Changes that arrive during a refresh
 * stay queued for another pass, so a burst never loses the last one.
 */
export function useDataChangeSubscription(
  onChanges: (changes: readonly DataChange[]) => void | Promise<void>,
) {
  const handleChanges = useEffectEvent(onChanges);
  useEffect(() => {
    let timer: ReturnType<typeof setTimeout> | undefined;
    let pending = new Map<string, DataChange>();
    let flushing = false;
    let closed = false;

    function schedule() {
      if (closed || flushing || timer !== undefined || pending.size === 0)
        return;
      timer = setTimeout(() => {
        timer = undefined;
        if (closed || flushing) return;
        const batch = [...pending.values()];
        pending = new Map();
        flushing = true;
        void Promise.resolve()
          .then(() => handleChanges(batch))
          .catch(() => {})
          .finally(() => {
            flushing = false;
            if (!closed) schedule();
          });
      }, BATCH_MS);
    }

    function enqueue(change: DataChange) {
      if (pending.has("all")) return;
      if (change.scope === "all") {
        pending = new Map([["all", change]]);
      } else {
        pending.set(changeKey(change), change);
      }
      schedule();
    }

    const unsubscribe = subscribeToDataChanges({
      connected() {
        enqueue({ scope: "all" });
      },
      changed: enqueue,
    });
    return () => {
      closed = true;
      if (timer !== undefined) clearTimeout(timer);
      unsubscribe();
    };
  }, []);
}

/** Revalidates the active Library and Incoming reads on committed changes. */
export function useLocalDataLiveRefresh(queryClient: QueryClient) {
  useDataChangeSubscription((changes) =>
    refreshChangedData(queryClient, changes),
  );
}
