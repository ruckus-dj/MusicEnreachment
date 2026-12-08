import { useEffect, useRef } from "react";
import { subscribeToOperation } from "../../api/client/operations";
import { isOperationSnapshotNewer } from "../../api/client/useOperationFollower";
import { getOperation } from "../../api/generated/client";
import type { OperationResponse } from "../../api/generated/client.schemas";

type OperationFollow = {
  observe: (snapshot: OperationResponse) => void;
  stop: () => void;
};

function followToolOperation(
  initial: OperationResponse,
  onSnapshot: (snapshot: OperationResponse) => void,
): OperationFollow {
  const { id } = initial;
  let latest = initial;
  let disposed = false;
  let request: AbortController | undefined;

  function observe(snapshot: OperationResponse) {
    if (snapshot.id !== id || !isOperationSnapshotNewer(latest, snapshot))
      return false;
    latest = snapshot;
    return true;
  }

  async function reread() {
    if (disposed) return;
    request?.abort();
    const read = new AbortController();
    request = read;
    try {
      const response = await getOperation(id, {
        signal: read.signal,
        cache: "no-store",
      });
      if (
        !disposed &&
        !read.signal.aborted &&
        response.status === 200 &&
        observe(response.data)
      )
        onSnapshot(response.data);
    } catch {
      // Settings falls back to the last snapshot on read failure.
    } finally {
      if (request === read) request = undefined;
    }
  }

  const unsubscribe = subscribeToOperation(
    id,
    (snapshot) => {
      if (!disposed && observe(snapshot)) {
        request?.abort();
        onSnapshot(snapshot);
      }
    },
    () => void reread(),
  );
  void reread();
  return {
    observe,
    stop: () => {
      disposed = true;
      unsubscribe();
      request?.abort();
    },
  };
}

/**
 * Follow active tool operations for automatic Settings refresh only.
 * Reconcile by ID so one operation changing does not restart the others.
 */
export function useSettingsToolOperations(
  enabled: boolean,
  operations: readonly OperationResponse[],
  onSnapshot: (snapshot: OperationResponse) => void,
) {
  const followers = useRef(new Map<string, OperationFollow>());
  const onSnapshotRef = useRef(onSnapshot);
  onSnapshotRef.current = onSnapshot;

  useEffect(() => {
    const active = followers.current;
    return () => {
      for (const follower of active.values()) follower.stop();
      active.clear();
    };
  }, []);

  useEffect(() => {
    const pending = new Map<string, OperationResponse>();
    if (enabled) {
      for (const operation of operations) {
        if (operation.state === "queued" || operation.state === "running")
          pending.set(operation.id, operation);
      }
    }
    const active = followers.current;
    for (const [id, follower] of active) {
      if (!pending.has(id)) {
        follower.stop();
        active.delete(id);
      }
    }
    for (const [id, operation] of pending) {
      const follower = active.get(id);
      if (follower) follower.observe(operation);
      else
        active.set(
          id,
          followToolOperation(operation, (snapshot) =>
            onSnapshotRef.current(snapshot),
          ),
        );
    }
  }, [enabled, operations]);
}
