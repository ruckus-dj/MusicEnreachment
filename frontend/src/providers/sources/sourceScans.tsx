import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useRef, useState } from "react";
import { subscribeToOperation } from "../../api/client/operations";
import { isOperationSnapshotNewer } from "../../api/client/useOperationFollower";
import {
  getOperation,
  listOperations,
  retryOperation,
  startSourceScan,
} from "../../api/generated/client";
import type { OperationResponse } from "../../api/generated/client.schemas";
import { incomingGroupCountQueryKey } from "../incoming/incomingGroupsQueryKeys";
import {
  message,
  type SourceError,
  sourceError,
  sourceMessageFailure,
  sourceResponseError,
} from "./sourcesApi";

const pending = (scan: OperationResponse | undefined) =>
  scan?.state === "queued" || scan?.state === "running";

export type SourceScansModel = {
  checking: boolean;
  discoveryError: SourceError | null;
  revision: number;
  rootRevision: (root: string) => number;
  operation: (root: string) => OperationResponse | undefined;
  busy: (root: string) => boolean;
  scanning: (root: string) => boolean;
  error: (root: string) => SourceError | null;
  streamError: (root: string) => boolean;
  start: (root: string) => Promise<void>;
  retry: (root: string) => Promise<void>;
  discover: () => Promise<void>;
};

function scanFailure(response: { status: number; data?: { detail?: string } }) {
  if (
    response.status === 409 &&
    response.data?.detail === "source root has an active scan"
  )
    return sourceMessageFailure("scanAlreadyRunning");
  if (response.status === 404) return sourceMessageFailure("sourceMissing");
  if (response.status === 400) return sourceMessageFailure("scanRejected");
  return sourceResponseError(
    response,
    sourceError("serverError", { status: response.status }),
  );
}

function followsRoot(scan: OperationResponse, root: string) {
  // Terminal delivery releases the active root selector. For a followed ID
  // or a root-scoped POST, the caller already knows the owning root.
  return (
    scan.kind === "scan_source" &&
    (scan.target_source_root_id === root ||
      (scan.target_source_root_id === undefined && !pending(scan)))
  );
}

function followScan(
  id: string,
  onSnapshot: (snapshot: OperationResponse) => boolean,
  onConnection: (failed: boolean) => void,
) {
  let request: AbortController | undefined;
  const reread = async () => {
    request?.abort();
    const current = new AbortController();
    request = current;
    try {
      const response = await getOperation(id, {
        cache: "no-store",
        signal: current.signal,
      });
      if (current.signal.aborted) return;
      if (response.status === 200) onSnapshot(response.data);
      else onConnection(true);
    } catch {
      if (!current.signal.aborted) onConnection(true);
    } finally {
      if (request === current) request = undefined;
    }
  };
  const unsubscribe = subscribeToOperation(
    id,
    (snapshot) => {
      const accepted = onSnapshot(snapshot);
      onConnection(false);
      if (accepted) request?.abort();
    },
    () => {
      onConnection(true);
      void reread();
    },
  );
  void reread();
  return () => {
    unsubscribe();
    request?.abort();
  };
}

/** Owns discovery and all scan followers for a mounted Sources route family. */
export function useSourceScansModel(): SourceScansModel {
  const queryClient = useQueryClient();
  const [operations, setOperations] = useState<Map<string, OperationResponse>>(
    () => new Map(),
  );
  const tracked = useRef(operations);
  const [actions, setActions] = useState<ReadonlySet<string>>(() => new Set());
  const inFlight = useRef(new Set<string>());
  const [errors, setErrors] = useState<Record<string, SourceError | null>>({});
  const [connectionErrors, setConnectionErrors] = useState<
    Record<string, boolean>
  >({});
  const [revisions, setRevisions] = useState<Record<string, number>>({});
  const [revision, setRevision] = useState(0);
  const [checking, setChecking] = useState(true);
  const [discoveryError, setDiscoveryError] = useState<SourceError | null>(
    null,
  );
  const discovery = useRef<AbortController | null>(null);
  const discoveryReady = useRef(false);
  const reconcileRoots = useRef(new Set<string>());
  const followers = useRef(new Map<string, { id: string; stop: () => void }>());
  const rearmedFrom = useRef(new Map<string, OperationResponse>());
  const lifetime = useRef<AbortController | null>(null);

  const publish = useCallback((next: Map<string, OperationResponse>) => {
    tracked.current = next;
    setOperations(next);
  }, []);

  const refreshRoot = useCallback(
    (root: string) => {
      setRevisions((value) => ({ ...value, [root]: (value[root] ?? 0) + 1 }));
      setRevision((value) => value + 1);
      void queryClient.invalidateQueries({
        queryKey: incomingGroupCountQueryKey(),
        exact: true,
      });
    },
    [queryClient],
  );

  const acceptAdmission = useCallback(
    (root: string, scan: OperationResponse) => {
      const previous = tracked.current.get(root);
      if (previous?.id === scan.id && !pending(previous) && pending(scan)) {
        rearmedFrom.current.set(root, previous);
      } else {
        rearmedFrom.current.delete(root);
      }
      publish(new Map(tracked.current).set(root, scan));
    },
    [publish],
  );

  const discover = useCallback(async () => {
    if (!lifetime.current) return;
    discovery.current?.abort();
    const request = new AbortController();
    discovery.current = request;
    discoveryReady.current = false;
    const before = tracked.current;
    setChecking(true);
    setDiscoveryError(null);
    try {
      // One discovery for the whole Sources screen, not a query per directory.
      const response = await listOperations(
        { active_source_scans: true },
        { cache: "no-store", signal: request.signal },
      );
      if (request.signal.aborted) return;
      if (response.status !== 200) {
        setDiscoveryError(
          sourceError("discoverScanError", { status: response.status }),
        );
        return;
      }
      for (const scan of response.data.operations ?? []) {
        const root = scan.target_source_root_id;
        if (
          !root ||
          !followsRoot(scan, root) ||
          !pending(scan) ||
          inFlight.current.has(root)
        )
          continue;
        const previous = tracked.current.get(root);
        // The follower owns active snapshots. Ignore roots that changed while
        // discovery was in flight, but adopt work admitted elsewhere since a
        // locally tracked scan finished (including a retry of the same ID).
        if (before.get(root) !== previous || pending(previous)) continue;
        if (!isOperationSnapshotNewer(previous, scan)) continue;
        acceptAdmission(root, scan);
        setConnectionErrors((current) => ({ ...current, [root]: false }));
        setErrors((current) => ({ ...current, [root]: null }));
      }
      discoveryReady.current = true;
    } catch (reason) {
      if (!request.signal.aborted) setDiscoveryError(message(reason));
    } finally {
      if (!request.signal.aborted) {
        for (const root of reconcileRoots.current) {
          if (!pending(tracked.current.get(root))) refreshRoot(root);
        }
        reconcileRoots.current.clear();
        setChecking(false);
      }
    }
  }, [acceptAdmission, refreshRoot]);

  useEffect(() => {
    const session = new AbortController();
    lifetime.current = session;
    const subscriptions = followers.current;
    void discover();
    return () => {
      session.abort();
      lifetime.current = null;
      discoveryReady.current = false;
      discovery.current?.abort();
      for (const { stop } of subscriptions.values()) stop();
      subscriptions.clear();
    };
  }, [discover]);

  const onSnapshot = useCallback(
    (root: string, scan: OperationResponse) => {
      const previous = tracked.current.get(root);
      if (
        previous?.id !== scan.id ||
        !followsRoot(scan, root) ||
        !isOperationSnapshotNewer(previous, scan)
      )
        return false;
      // A retry can reuse the same operation ID. Ignore the previous attempt's
      // terminal snapshot until the server shows progress past that snapshot.
      const rearmed = rearmedFrom.current.get(root);
      const pastPreviousAttempt =
        rearmed &&
        isOperationSnapshotNewer(rearmed, {
          ...rearmed,
          updated_at: scan.updated_at,
        });
      if (rearmed?.state === scan.state && !pastPreviousAttempt) return false;
      if (rearmed && (!pending(scan) || pastPreviousAttempt)) {
        rearmedFrom.current.delete(root);
      }
      publish(new Map(tracked.current).set(root, scan));
      if (pending(previous) && !pending(scan)) refreshRoot(root);
      return true;
    },
    [publish, refreshRoot],
  );

  const onConnection = useCallback(
    (root: string, id: string, failed: boolean) => {
      const scan = tracked.current.get(root);
      if (scan?.id !== id || (failed && !pending(scan))) return;
      setConnectionErrors((current) =>
        current[root] === failed ? current : { ...current, [root]: failed },
      );
    },
    [],
  );

  useEffect(() => {
    const subscriptions = followers.current;
    for (const [root, { id, stop }] of subscriptions) {
      const scan = operations.get(root);
      if (scan?.id !== id || !pending(scan)) {
        stop();
        subscriptions.delete(root);
      }
    }
    for (const [root, scan] of operations) {
      if (!pending(scan) || subscriptions.has(root)) continue;
      const stop = followScan(
        scan.id,
        (snapshot) => snapshot.id === scan.id && onSnapshot(root, snapshot),
        (failed) => onConnection(root, scan.id, failed),
      );
      subscriptions.set(root, { id: scan.id, stop });
    }
  }, [operations, onSnapshot, onConnection]);

  async function act(root: string, retry: boolean) {
    const session = lifetime.current;
    const requests = inFlight.current;
    const previous = tracked.current.get(root);
    if (
      !session ||
      !discoveryReady.current ||
      pending(previous) ||
      requests.has(root)
    )
      return;
    if (retry && previous?.state !== "failed") return;
    requests.add(root);
    setActions(new Set(requests));
    setErrors((current) => ({ ...current, [root]: null }));
    try {
      const response =
        retry && previous
          ? await retryOperation(previous.id)
          : await startSourceScan(root);
      if (session.signal.aborted) return;
      if (response.status !== 200) throw scanFailure(response);
      const scan = response.data;
      if (!followsRoot(scan, root) || (retry && scan.id !== previous?.id)) {
        throw sourceMessageFailure("scanRejected");
      }
      acceptAdmission(root, scan);
      if (!pending(scan)) refreshRoot(root);
      setConnectionErrors((current) => ({ ...current, [root]: false }));
    } catch (reason) {
      if (session.signal.aborted) return;
      setErrors((current) => ({ ...current, [root]: message(reason) }));
      // Follow an admitted scan if it is still active. Otherwise reread the
      // root after discovery so a fast scan with a lost reply isn't missed.
      reconcileRoots.current.add(root);
      requests.delete(root);
      void discover();
    } finally {
      requests.delete(root);
      if (!session.signal.aborted) setActions(new Set(requests));
    }
  }

  return {
    checking,
    discoveryError,
    revision,
    rootRevision: (root) => revisions[root] ?? 0,
    operation: (root) => operations.get(root),
    busy: (root) => actions.has(root),
    scanning: (root) => actions.has(root) || pending(operations.get(root)),
    error: (root) => errors[root] ?? null,
    streamError: (root) => connectionErrors[root] ?? false,
    start: (root) => act(root, false),
    retry: (root) => act(root, true),
    discover,
  };
}
