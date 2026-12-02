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
};

const subscribers = new Set<OperationSubscriber>();
const dashboardSubscribers = new Set<DashboardSubscriber>();
let events: EventSource | undefined;
let eventsOpen = false;

function operationsChanged() {
  for (const subscriber of subscribers) subscriber.refetch();
  for (const subscriber of dashboardSubscribers) subscriber.operationsChanged();
}

function pipelineChanged() {
  for (const subscriber of dashboardSubscribers) subscriber.pipelineChanged();
}

function connected() {
  eventsOpen = true;
  for (const subscriber of subscribers) subscriber.refetch();
  for (const subscriber of dashboardSubscribers) subscriber.connected();
}

function disconnectedAll() {
  eventsOpen = false;
  for (const subscriber of subscribers) subscriber.disconnected();
}

function startEvents() {
  if (events) return;
  events = new EventSource("/api/operations/events");
  events.addEventListener("open", connected);
  events.addEventListener("operation-changed", operationsChanged);
  events.addEventListener("pipeline-changed", pipelineChanged);
  events.addEventListener("error", disconnectedAll);
}

function releaseEvents() {
  if (!events || subscribers.size > 0 || dashboardSubscribers.size > 0) return;
  events.removeEventListener("open", connected);
  events.removeEventListener("operation-changed", operationsChanged);
  events.removeEventListener("pipeline-changed", pipelineChanged);
  events.removeEventListener("error", disconnectedAll);
  events.close();
  events = undefined;
  eventsOpen = false;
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
