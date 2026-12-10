import { getOperation } from "../generated/client";
import type { OperationResponse } from "../generated/client.schemas";

type OperationSubscriber = {
  refetch: () => void;
  disconnected: () => void;
};

type DashboardSubscriber = {
  connected: () => void;
  operationsChanged: () => void;
  pipelineChanged: () => void;
  releaseChanged?: () => void;
};

/**
 * A committed local read-model change. An omitted ID means every active object
 * in the scope; `all` asks every local screen to revalidate after the
 * PostgreSQL listener reconnects or drops a change.
 */
export type DataChangeScope =
  | "library-list"
  | "library-artist"
  | "library-release"
  | "incoming-list"
  | "incoming-group"
  | "incoming-count"
  | "all";

export type DataChange = {
  scope: DataChangeScope;
  id?: string;
};

type DataChangeSubscriber = {
  /**
   * Called on every open. `reconnected` distinguishes a dropped connection
   * from the first open, but both can hide committed changes.
   */
  connected: (reconnected: boolean) => void;
  changed: (change: DataChange) => void;
};

const subscribers = new Set<OperationSubscriber>();
const dashboardSubscribers = new Set<DashboardSubscriber>();
const dataChangeSubscribers = new Set<DataChangeSubscriber>();
let events: EventSource | undefined;
let eventsOpen = false;
let eventsEverOpened = false;

const dataChangeScopes = new Set<DataChangeScope>([
  "library-list",
  "library-artist",
  "library-release",
  "incoming-list",
  "incoming-group",
  "incoming-count",
  "all",
]);

function operationsChanged() {
  for (const subscriber of subscribers) subscriber.refetch();
  for (const subscriber of dashboardSubscribers) subscriber.operationsChanged();
}

function pipelineChanged() {
  for (const subscriber of dashboardSubscribers) subscriber.pipelineChanged();
}

function connected() {
  const reconnected = eventsEverOpened;
  eventsOpen = true;
  eventsEverOpened = true;
  for (const subscriber of subscribers) subscriber.refetch();
  for (const subscriber of dashboardSubscribers) subscriber.connected();
  for (const subscriber of dataChangeSubscribers)
    subscriber.connected(reconnected);
}

function disconnectedAll() {
  eventsOpen = false;
  for (const subscriber of subscribers) subscriber.disconnected();
}

function isDataChange(value: unknown): value is DataChange {
  if (typeof value !== "object" || value === null) return false;
  const candidate = value as { scope?: unknown; id?: unknown };
  if (
    typeof candidate.scope !== "string" ||
    !dataChangeScopes.has(candidate.scope as DataChangeScope)
  )
    return false;
  return candidate.id === undefined || typeof candidate.id === "string";
}

function dataChanged(event: Event) {
  const data = (event as MessageEvent).data;
  if (typeof data !== "string") return;
  let parsed: unknown;
  try {
    parsed = JSON.parse(data);
  } catch {
    return;
  }
  if (!isDataChange(parsed)) return;
  const change: DataChange =
    parsed.id === "" ? { scope: parsed.scope } : parsed;
  for (const subscriber of dataChangeSubscribers) subscriber.changed(change);
  if (change.scope === "library-release" || change.scope === "all") {
    for (const subscriber of dashboardSubscribers)
      subscriber.releaseChanged?.();
  }
}

function startEvents() {
  if (events) return;
  events = new EventSource("/api/operations/events");
  events.addEventListener("open", connected);
  events.addEventListener("operation-changed", operationsChanged);
  events.addEventListener("pipeline-changed", pipelineChanged);
  events.addEventListener("data-changed", dataChanged);
  events.addEventListener("error", disconnectedAll);
}

function releaseEvents() {
  if (
    !events ||
    subscribers.size > 0 ||
    dashboardSubscribers.size > 0 ||
    dataChangeSubscribers.size > 0
  )
    return;
  events.removeEventListener("open", connected);
  events.removeEventListener("operation-changed", operationsChanged);
  events.removeEventListener("pipeline-changed", pipelineChanged);
  events.removeEventListener("data-changed", dataChanged);
  events.removeEventListener("error", disconnectedAll);
  events.close();
  events = undefined;
  eventsOpen = false;
  eventsEverOpened = false;
}

// The dashboard reads its initial snapshots over HTTP, independently of SSE.
// An open event (including a reconnect) closes the gap in that initial read.
export function subscribeToOperationsDashboard(
  subscription: DashboardSubscriber,
) {
  if (typeof EventSource === "undefined") return () => {};
  dashboardSubscribers.add(subscription);
  const alreadyOpen = eventsOpen;
  startEvents();
  if (alreadyOpen) subscription.connected();
  return () => {
    dashboardSubscribers.delete(subscription);
    releaseEvents();
  };
}

/**
 * Receives committed local read-model changes over the same stream as
 * operations. Screens revalidate only their active reads; the event carries no
 * snapshot of its own.
 */
export function subscribeToDataChanges(subscription: DataChangeSubscriber) {
  if (typeof EventSource === "undefined") return () => {};
  dataChangeSubscribers.add(subscription);
  const alreadyOpen = eventsOpen;
  startEvents();
  // A late subscriber still revalidates: a commit can land between its first
  // read and the already-open stream. The caller coalesces this with any
  // in-flight reads.
  if (alreadyOpen) subscription.connected(false);
  return () => {
    dataChangeSubscribers.delete(subscription);
    releaseEvents();
  };
}

export function subscribeToOperation(
  operationId: string,
  onSnapshot: (snapshot: OperationResponse) => void,
  onError: (error: Error) => void,
  onMissing?: (error: Error) => void,
) {
  let request: AbortController | undefined;
  let dirty = false;
  let subscribed = true;

  function refetch() {
    if (!subscribed) return;
    if (request) {
      dirty = true;
      return;
    }

    const current = new AbortController();
    request = current;
    void (async () => {
      try {
        const response = await getOperation(operationId, {
          signal: current.signal,
          cache: "no-store",
        });
        if (!subscribed || current.signal.aborted) return;
        if (response.status !== 200) {
          const error = new Error(
            `Operation snapshot request failed (${response.status}).`,
          );
          if (response.status === 404 && onMissing) {
            onMissing(error);
            stop();
          } else {
            onError(error);
          }
          return;
        }
        onSnapshot(response.data);
      } catch (reason) {
        if (subscribed && !current.signal.aborted) {
          onError(
            reason instanceof Error
              ? reason
              : new Error("Operation snapshot request failed."),
          );
        }
      } finally {
        if (request === current) request = undefined;
        if (subscribed && dirty) {
          dirty = false;
          refetch();
        }
      }
    })();
  }

  function disconnected() {
    if (!subscribed) return;
    dirty = false;
    request?.abort();
    onError(new Error("Operation event stream disconnected."));
  }

  function stop() {
    if (!subscribed) return;
    subscribed = false;
    dirty = false;
    subscribers.delete(subscription);
    request?.abort();
    releaseEvents();
  }

  const subscription = { refetch, disconnected };
  subscribers.add(subscription);
  startEvents();
  // Initial followers get their snapshot on stream open. A late joiner cannot
  // rely on another open event, so read immediately only once transport is open.
  if (eventsOpen) refetch();

  return stop;
}
