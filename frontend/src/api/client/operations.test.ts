import { HttpResponse, http } from "msw";
import {
  afterEach,
  beforeEach,
  describe,
  expect,
  it,
  onTestFinished,
  vi,
} from "vitest";
import { server } from "../../test/server";
import type { OperationResponse } from "../generated/client.schemas";
import {
  subscribeToDataChanges,
  subscribeToOperation,
  subscribeToOperationsDashboard,
} from "./operations";

const operationId = "76092c63-0e0f-4dc1-af39-674dc1ce037c";
const snapshot: OperationResponse = {
  id: operationId,
  kind: "install",
  state: "running",
  stage: "download",
  bytes_completed: 12,
  bytes_total: 100,
  created_at: "2026-09-28T00:00:00Z",
  updated_at: "2026-09-28T00:00:01Z",
};

// Only the browser event source is controlled; snapshots use the real Orval
// client and HTTP interception. Each test has Vitest's bounded async timeout.
class TestEventSource extends EventTarget {
  static instances: TestEventSource[] = [];
  readonly url: string;
  close = vi.fn();

  constructor(url: string) {
    super();
    this.url = url;
    TestEventSource.instances.push(this);
  }
}

beforeEach(() => {
  TestEventSource.instances = [];
  vi.stubGlobal("EventSource", TestEventSource);
});
afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function watch(withMissingHandler = false) {
  const onSnapshot = vi.fn<(value: OperationResponse) => void>();
  const onError = vi.fn<(error: Error) => void>();
  const onMissing = vi.fn<(error: Error) => void>();
  const ready = new Promise<OperationResponse>((resolve) => {
    onSnapshot.mockImplementation(resolve);
  });
  const close = subscribeToOperation(
    operationId,
    onSnapshot,
    onError,
    withMissingHandler ? onMissing : undefined,
  );
  onTestFinished(close);
  const source = TestEventSource.instances[0];
  if (!source) throw new Error("EventSource was not created");
  return { source, onSnapshot, onError, onMissing, close, ready };
}

function snapshotAfter(watcher: ReturnType<typeof watch>, event: Event) {
  const received = new Promise<OperationResponse>((resolve) => {
    watcher.onSnapshot.mockImplementationOnce(resolve);
  });
  watcher.source.dispatchEvent(event);
  return received;
}

describe("operation SSE snapshots", () => {
  it("shares the stream with the dashboard and separates pipeline wakeups", () => {
    const watcher = watch();
    const dashboard = {
      connected: vi.fn(),
      operationsChanged: vi.fn(),
      pipelineChanged: vi.fn(),
    };
    const closeDashboard = subscribeToOperationsDashboard(dashboard);
    onTestFinished(closeDashboard);
    const source = watcher.source;

    expect(TestEventSource.instances).toHaveLength(1);
    source.dispatchEvent(new Event("pipeline-changed"));
    expect(dashboard.pipelineChanged).toHaveBeenCalledTimes(1);
    expect(dashboard.operationsChanged).not.toHaveBeenCalled();

    watcher.close();
    expect(source.close).not.toHaveBeenCalled();
    source.dispatchEvent(new Event("open"));
    source.dispatchEvent(new Event("operation-changed"));
    expect(dashboard.connected).toHaveBeenCalledTimes(1);
    expect(dashboard.operationsChanged).toHaveBeenCalledTimes(1);

    closeDashboard();
    expect(source.close).toHaveBeenCalledTimes(1);
    source.dispatchEvent(new Event("open"));
    source.dispatchEvent(new Event("pipeline-changed"));
    expect(dashboard.connected).toHaveBeenCalledTimes(1);
    expect(dashboard.pipelineChanged).toHaveBeenCalledTimes(1);
  });

  it("multiplexes data-changed messages without waking operation readers", () => {
    const dashboard = {
      connected: vi.fn(),
      operationsChanged: vi.fn(),
      pipelineChanged: vi.fn(),
    };
    const connected = vi.fn();
    const changed = vi.fn();
    const closeDashboard = subscribeToOperationsDashboard(dashboard);
    const closeData = subscribeToDataChanges({ connected, changed });
    onTestFinished(closeDashboard);
    onTestFinished(closeData);
    const source = TestEventSource.instances[0];
    if (!source) throw new Error("Shared EventSource was not created");

    source.dispatchEvent(new Event("open"));
    expect(connected).toHaveBeenLastCalledWith(false);
    expect(dashboard.connected).toHaveBeenCalledTimes(1);

    source.dispatchEvent(
      new MessageEvent("data-changed", { data: '{"scope":"library-list"}' }),
    );
    source.dispatchEvent(
      new MessageEvent("data-changed", {
        data: '{"scope":"library-release","id":"release-1"}',
      }),
    );
    expect(changed).toHaveBeenNthCalledWith(1, { scope: "library-list" });
    expect(changed).toHaveBeenNthCalledWith(2, {
      scope: "library-release",
      id: "release-1",
    });
    expect(dashboard.operationsChanged).not.toHaveBeenCalled();
    expect(dashboard.pipelineChanged).not.toHaveBeenCalled();

    source.dispatchEvent(
      new MessageEvent("data-changed", { data: "not json" }),
    );
    source.dispatchEvent(
      new MessageEvent("data-changed", { data: '{"scope":"unknown"}' }),
    );
    source.dispatchEvent(
      new MessageEvent("data-changed", {
        data: '{"scope":"incoming-group","id":7}',
      }),
    );
    expect(changed).toHaveBeenCalledTimes(2);

    source.dispatchEvent(new Event("error"));
    source.dispatchEvent(new Event("open"));
    expect(connected).toHaveBeenLastCalledWith(true);
    expect(TestEventSource.instances).toHaveLength(1);
  });

  it("keeps the shared stream while any data subscriber remains", () => {
    const first = { connected: vi.fn(), changed: vi.fn() };
    const second = { connected: vi.fn(), changed: vi.fn() };
    const closeFirst = subscribeToDataChanges(first);
    const closeSecond = subscribeToDataChanges(second);
    const source = TestEventSource.instances[0];
    if (!source) throw new Error("Shared EventSource was not created");

    closeFirst();
    expect(source.close).not.toHaveBeenCalled();
    closeSecond();
    expect(source.close).toHaveBeenCalledTimes(1);
  });

  it("reads REST on initial open, reconnect, and named wake-ups", async () => {
    let current = snapshot;
    const requests: Request[] = [];
    server.use(
      http.get(`/api/operations/${operationId}`, ({ request }) => {
        requests.push(request);
        return HttpResponse.json(current);
      }),
    );
    const watcher = watch();
    watcher.source.dispatchEvent(new Event("open"));

    await expect(watcher.ready).resolves.toEqual(snapshot);
    expect(watcher.source.url).toBe("/api/operations/events");
    expect(await snapshotAfter(watcher, new Event("open"))).toEqual(snapshot);
    watcher.source.dispatchEvent(new Event("error"));
    current = { ...snapshot, bytes_completed: 70 };
    expect(await snapshotAfter(watcher, new Event("open"))).toEqual(current);
    current = { ...snapshot, state: "succeeded", bytes_completed: 100 };
    expect(
      await snapshotAfter(
        watcher,
        new MessageEvent("operation-changed", { data: '{"state":"failed"}' }),
      ),
    ).toEqual(current);

    expect(TestEventSource.instances).toHaveLength(1);
    expect(watcher.source.close).not.toHaveBeenCalled();
    expect(watcher.onError).toHaveBeenCalledTimes(1);
    expect(requests.map((request) => request.cache)).toEqual([
      "no-store",
      "no-store",
      "no-store",
      "no-store",
    ]);
  });

  it.each([
    "http",
    "network",
  ])("reports %s snapshot failure and recovers on reconnect", async (failure) => {
    server.use(
      http.get(`/api/operations/${operationId}`, () =>
        failure === "http"
          ? HttpResponse.json({ status: 503 }, { status: 503 })
          : HttpResponse.error(),
      ),
    );
    const watcher = watch();
    const failed = new Promise<Error>((resolve) => {
      watcher.onError.mockImplementationOnce(resolve);
    });

    watcher.source.dispatchEvent(new Event("open"));
    expect(await failed).toBeInstanceOf(Error);
    expect(watcher.onSnapshot).not.toHaveBeenCalled();
    watcher.source.dispatchEvent(new Event("error"));
    server.use(
      http.get(`/api/operations/${operationId}`, () =>
        HttpResponse.json(snapshot),
      ),
    );

    expect(await snapshotAfter(watcher, new Event("open"))).toEqual(snapshot);
  });

  it("reports a missing snapshot separately when a missing handler is supplied", async () => {
    server.use(
      http.get(`/api/operations/${operationId}`, () =>
        HttpResponse.json({ status: 404 }, { status: 404 }),
      ),
    );
    const watcher = watch(true);
    const missing = new Promise<Error>((resolve) => {
      watcher.onMissing.mockImplementationOnce(resolve);
    });

    watcher.source.dispatchEvent(new Event("open"));

    expect(await missing).toMatchObject({
      message: "Operation snapshot request failed (404).",
    });
    expect(watcher.onError).not.toHaveBeenCalled();
    expect(watcher.onSnapshot).not.toHaveBeenCalled();
  });

  it("preserves the existing error callback behavior for 404 without a missing handler", async () => {
    server.use(
      http.get(`/api/operations/${operationId}`, () =>
        HttpResponse.json({ status: 404 }, { status: 404 }),
      ),
    );
    const watcher = watch();
    const failed = new Promise<Error>((resolve) => {
      watcher.onError.mockImplementationOnce(resolve);
    });

    watcher.source.dispatchEvent(new Event("open"));

    expect(await failed).toMatchObject({
      message: "Operation snapshot request failed (404).",
    });
    expect(watcher.onMissing).not.toHaveBeenCalled();
  });

  it("coalesces wake-ups received while a snapshot is in flight", async () => {
    let release = () => {};
    let count = 0;
    const started = new Promise<Request>((resolve) => {
      server.use(
        http.get(`/api/operations/${operationId}`, ({ request }) => {
          count += 1;
          if (count > 1)
            return HttpResponse.json({ ...snapshot, bytes_completed: 90 });
          return new Promise<Response>((respond) => {
            release = () => respond(HttpResponse.json(snapshot));
            resolve(request);
          });
        }),
      );
    });
    onTestFinished(() => release());
    const watcher = watch();
    watcher.source.dispatchEvent(new Event("open"));
    const oldRequest = await started;

    watcher.source.dispatchEvent(new Event("operation-changed"));
    watcher.source.dispatchEvent(new Event("operation-changed"));
    expect(count).toBe(1);
    expect(oldRequest.signal.aborted).toBe(false);

    const snapshots: OperationResponse[] = [];
    const latest = new Promise<OperationResponse>((resolve) => {
      watcher.onSnapshot.mockImplementation((value) => {
        snapshots.push(value);
        if (snapshots.length === 2) resolve(value);
      });
    });
    release();

    expect((await latest).bytes_completed).toBe(90);
    expect(oldRequest.signal.aborted).toBe(false);
    expect(count).toBe(2);
    expect(watcher.onSnapshot).toHaveBeenCalledTimes(2);
    expect(watcher.onError).not.toHaveBeenCalled();
  });

  it("closes the stream, aborts pending REST, and removes event listeners", async () => {
    let release = () => {};
    const started = new Promise<Request>((resolve) => {
      server.use(
        http.get(
          `/api/operations/${operationId}`,
          ({ request }) =>
            new Promise<Response>((respond) => {
              release = () => respond(HttpResponse.json(snapshot));
              resolve(request);
            }),
        ),
      );
    });
    onTestFinished(() => release());
    const watcher = watch();
    watcher.source.dispatchEvent(new Event("open"));
    const request = await started;
    const aborted = new Promise<void>((resolve) => {
      request.signal.addEventListener("abort", () => resolve(), { once: true });
    });

    watcher.close();
    await aborted;
    const fetchSpy = vi.spyOn(globalThis, "fetch");
    watcher.source.dispatchEvent(new Event("open"));
    watcher.source.dispatchEvent(new Event("operation-changed"));
    watcher.source.dispatchEvent(new Event("error"));

    expect(fetchSpy).not.toHaveBeenCalled();
    expect(watcher.source.close).toHaveBeenCalled();
    expect(watcher.onSnapshot).not.toHaveBeenCalled();
    expect(watcher.onError).not.toHaveBeenCalled();
  });

  it("shares one stream across many operations, wakes all, and closes after the last unsubscribe", async () => {
    const ids = Array.from({ length: 24 }, (_, index) => `operation-${index}`);
    const reads = new Map<string, number>();
    server.use(
      http.get("/api/operations/:id", ({ params }) => {
        const id = String(params.id);
        reads.set(id, (reads.get(id) ?? 0) + 1);
        return HttpResponse.json({ ...snapshot, id });
      }),
    );

    const watchers = ids.map((id) => {
      const onSnapshot = vi.fn<(value: OperationResponse) => void>();
      const ready = new Promise<OperationResponse>((resolve) => {
        onSnapshot.mockImplementationOnce(resolve);
      });
      const close = subscribeToOperation(id, onSnapshot, vi.fn());
      onTestFinished(close);
      return { id, onSnapshot, ready, close };
    });
    const source = TestEventSource.instances[0];
    if (!source) throw new Error("Shared EventSource was not created");
    source.dispatchEvent(new Event("open"));
    await Promise.all(watchers.map(({ ready }) => ready));
    expect(TestEventSource.instances).toHaveLength(1);
    expect(source.url).toBe("/api/operations/events");

    const lateID = "late-subscriber";
    const lateOnSnapshot = vi.fn<(value: OperationResponse) => void>();
    const lateReady = new Promise<OperationResponse>((resolve) => {
      lateOnSnapshot.mockImplementationOnce(resolve);
    });
    const closeLate = subscribeToOperation(lateID, lateOnSnapshot, vi.fn());
    onTestFinished(closeLate);
    expect(await lateReady).toMatchObject({ id: lateID });
    expect(TestEventSource.instances).toHaveLength(1);

    const afterWake = watchers.map(({ id, onSnapshot }) => {
      let resolve!: (value: OperationResponse) => void;
      const ready = new Promise<OperationResponse>((done) => {
        resolve = done;
      });
      onSnapshot.mockImplementationOnce(resolve);
      return { id, ready };
    });
    let resolveLateWake!: (value: OperationResponse) => void;
    const lateWake = new Promise<OperationResponse>((resolve) => {
      resolveLateWake = resolve;
    });
    lateOnSnapshot.mockImplementationOnce(resolveLateWake);
    source.dispatchEvent(new Event("operation-changed"));
    const snapshots = await Promise.all([
      ...afterWake.map(({ ready }) => ready),
      lateWake,
    ]);
    expect(snapshots).toHaveLength(25);
    expect(snapshots.map(({ id }) => id).sort()).toEqual(
      [...ids, lateID].sort(),
    );

    watchers[0]?.close();
    expect(source.close).not.toHaveBeenCalled();
    for (const watcher of watchers.slice(1)) watcher.close();
    expect(source.close).not.toHaveBeenCalled();
    closeLate();
    expect(source.close).toHaveBeenCalledTimes(1);
  });
});
