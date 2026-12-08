import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { afterEach, expect, it, vi } from "vitest";
import { getListCurrentOperationsQueryKey } from "../../api/generated/client";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { server } from "../../test/server";
import { OperationsScreenView } from "../../ui/features/operations/OperationsScreenView";
import { useOperationsModel } from "./OperationsScreen";

const releaseId = "123e4567-e89b-42d3-a456-426614174000";
const positionId = "223e4567-e89b-42d3-a456-426614174000";

function deferred() {
  let resolve = () => {};
  const promise = new Promise<void>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

function LocaleSwitcher() {
  const { locale, setPreference } = useI18n();
  return (
    <button
      type="button"
      onClick={() => setPreference(locale === "en" ? "ru" : "en")}
    >
      Switch language
    </button>
  );
}

function renderScreen(
  withLocaleSwitcher = false,
  client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  }),
) {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  return render(
    <QueryClientProvider client={client}>
      <I18nProvider>
        {withLocaleSwitcher && <LocaleSwitcher />}
        <OperationsScreenView useModel={useOperationsModel} />
      </I18nProvider>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  window.location.hash = "";
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it.each([
  "pipeline",
  "current",
] as const)("recovers a busy %s read after the last SSE wake without retrying the other route", async (busyRoute) => {
  const streams: EventTarget[] = [];
  vi.spyOn(Math, "random").mockReturnValue(0);
  vi.stubGlobal(
    "EventSource",
    class extends EventTarget {
      constructor() {
        super();
        streams.push(this);
      }
      close() {}
    },
  );
  let currentReads = 0;
  let pipelineReads = 0;
  let wake = false;
  server.use(
    http.get("/api/operations/current", () => {
      currentReads += 1;
      if (wake && busyRoute === "current" && currentReads === 2) {
        return HttpResponse.json(
          {},
          { status: 503, headers: { "Retry-After": "1" } },
        );
      }
      return HttpResponse.json({
        operations: [
          {
            id: "running-id",
            kind: "scan_source",
            state: "running",
            stage: "scan_files",
            bytes_completed: 0,
            target_label: wake ? "Fresh source" : "Initial source",
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:01:00Z",
          },
        ],
        total: 1,
      });
    }),
    http.get("/api/operations/pipeline", () => {
      pipelineReads += 1;
      if (wake && busyRoute === "pipeline" && pipelineReads === 2) {
        return HttpResponse.json(
          {},
          { status: 503, headers: { "Retry-After": "1" } },
        );
      }
      return HttpResponse.json({
        pools: [
          {
            name: "provider-musicbrainz",
            busy: 1,
            limit: 1,
            ready: 0,
            running: [
              {
                kind: "provider_release_lookup",
                provider_state: wake ? "waiting_response" : "waiting_limit",
              },
            ],
          },
        ],
        subprocesses: { busy: 0, limit: 1 },
        runs: [],
      });
    }),
  );
  renderScreen();
  expect(await screen.findByText("Initial source")).toBeInTheDocument();
  expect(await screen.findByText("Waiting for limit")).toBeInTheDocument();
  const stream = streams[0];
  if (!stream) throw new Error("Missing operations SSE connection.");
  wake = true;
  act(() =>
    stream.dispatchEvent(
      new Event(
        busyRoute === "pipeline" ? "pipeline-changed" : "operation-changed",
      ),
    ),
  );
  await waitFor(
    () => {
      expect(
        screen.getByText(
          busyRoute === "pipeline" ? "Waiting for response" : "Fresh source",
        ),
      ).toBeInTheDocument();
    },
    { timeout: 3500 },
  );
  expect(busyRoute === "pipeline" ? pipelineReads : currentReads).toBe(3);
  expect(busyRoute === "pipeline" ? currentReads : pipelineReads).toBe(1);
});

it("cancels a pending admission retry on unmount", async () => {
  vi.spyOn(Math, "random").mockReturnValue(0);
  let pipelineReads = 0;
  server.use(
    http.get("/api/operations/pipeline", () => {
      pipelineReads += 1;
      return HttpResponse.json(
        {},
        { status: 503, headers: { "Retry-After": "1" } },
      );
    }),
  );
  const view = renderScreen();
  await waitFor(() => expect(pipelineReads).toBe(1));
  view.unmount();
  await new Promise((resolve) => setTimeout(resolve, 1200));
  expect(pipelineReads).toBe(1);
});

it.each([
  { retryAfter: "1", expectedReads: 3 },
  { retryAfter: undefined, expectedReads: 1 },
])("bounds busy retries and does not retry other 503 responses ($retryAfter)", async ({
  retryAfter,
  expectedReads,
}) => {
  vi.spyOn(Math, "random").mockReturnValue(0);
  let reads = 0;
  server.use(
    http.get("/api/operations/pipeline", () => {
      reads += 1;
      return HttpResponse.json(
        {},
        {
          status: 503,
          headers: retryAfter ? { "Retry-After": retryAfter } : {},
        },
      );
    }),
  );
  renderScreen();
  await waitFor(
    () =>
      expect(
        screen.getByText("Could not load pipeline state."),
      ).toBeInTheDocument(),
    { timeout: 3500 },
  );
  expect(reads).toBe(expectedReads);
});

it("refreshes only the affected snapshot in batches and reconciles both on reconnect", async () => {
  const streams: EventTarget[] = [];
  vi.stubGlobal(
    "EventSource",
    class extends EventTarget {
      constructor(readonly url: string) {
        super();
        streams.push(this);
      }

      close() {}
    },
  );
  const visiblePages: URL[] = [];
  let pipelineReads = 0;
  let pipelineUnavailable = false;
  let providerState = "waiting_limit";
  let target = "Initial source";
  server.use(
    http.get("/api/operations/current", ({ request }) => {
      visiblePages.push(new URL(request.url));
      return HttpResponse.json({
        operations: [
          {
            id: "running-id",
            kind: "scan_source",
            state: "running",
            stage: "scan_files",
            bytes_completed: 0,
            target_label: target,
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:01:00Z",
          },
        ],
        total: 1,
      });
    }),
    http.get("/api/operations/pipeline", () => {
      pipelineReads += 1;
      if (pipelineUnavailable) return HttpResponse.error();
      return HttpResponse.json({
        pools: [
          {
            name: "provider-musicbrainz",
            busy: 1,
            limit: 1,
            ready: 3,
            running: [
              {
                kind: "provider_release_lookup",
                operation_id: "lookup-id",
                provider_state: providerState,
              },
            ],
          },
        ],
        subprocesses: { busy: 2, limit: 4 },
        runs: [
          {
            scan_id: "running-id",
            attempt: 1,
            target: "Music folder",
            stages: [{ name: "matching", pending: 1, errors: 0, manual: 2 }],
          },
        ],
      });
    }),
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const historicalPage = getListCurrentOperationsQueryKey({ offset: 50 });
  const cachedPage = { status: 200, data: { operations: [], total: 100 } };
  client.setQueryData(historicalPage, cachedPage);
  const view = renderScreen(false, client);
  expect(await screen.findByText("Initial source")).toBeInTheDocument();
  const pipeline = within(
    screen.getByRole("region", { name: "Background pipeline" }),
  );
  expect(await pipeline.findByText("Waiting for limit")).toBeInTheDocument();
  expect(pipeline.getByText("2 / 4 in use")).toBeInTheDocument();
  expect(pipeline.getByText("Music folder")).toBeInTheDocument();
  expect(pipeline.getByText("2 manual")).toBeInTheDocument();
  expect(pipelineReads).toBe(1);
  expect(visiblePages).toHaveLength(1);

  const [stream] = streams;
  if (!stream) throw new Error("Missing operations SSE connection.");
  act(() => stream.dispatchEvent(new Event("open")));
  await waitFor(() => {
    expect(visiblePages).toHaveLength(2);
    expect(pipelineReads).toBe(2);
  });

  providerState = "waiting_response";
  act(() => {
    for (let i = 0; i < 10; i += 1) {
      stream.dispatchEvent(new Event("pipeline-changed"));
    }
  });
  expect(await pipeline.findByText("Waiting for response")).toBeInTheDocument();
  expect(pipelineReads).toBe(3);
  expect(visiblePages).toHaveLength(2);

  const query = screen.getByRole("searchbox", { name: "Search operations" });
  fireEvent.change(query, { target: { value: "source" } });
  await waitFor(() => expect(visiblePages).toHaveLength(3));
  target = "Changed source";
  act(() => {
    for (let i = 0; i < 10; i += 1) {
      stream.dispatchEvent(new Event("operation-changed"));
    }
  });
  expect(await screen.findByText("Changed source")).toBeInTheDocument();
  expect(visiblePages).toHaveLength(4);
  expect(pipelineReads).toBe(3);

  pipelineUnavailable = true;
  act(() => stream.dispatchEvent(new Event("pipeline-changed")));
  expect(
    await pipeline.findByText("Could not load pipeline state."),
  ).toBeInTheDocument();
  expect(pipeline.queryByText("Waiting for response")).not.toBeInTheDocument();
  expect(pipelineReads).toBe(4);
  expect(visiblePages).toHaveLength(4);

  act(() => stream.dispatchEvent(new Event("error")));
  target = "Reconnected source";
  pipelineUnavailable = false;
  act(() => stream.dispatchEvent(new Event("open")));
  expect(await screen.findByText("Reconnected source")).toBeInTheDocument();
  expect(await pipeline.findByText("Waiting for response")).toBeInTheDocument();
  expect(pipelineReads).toBe(5);
  expect(visiblePages).toHaveLength(5);
  expect(
    visiblePages.slice(2).map((page) => page.searchParams.get("q")),
  ).toEqual(["source", "source", "source"]);
  expect(query).toHaveValue("source");
  expect(client.getQueryData(historicalPage)).toBe(cachedPage);
  expect(streams).toHaveLength(1);
  view.unmount();
});

it("shows loading then current operations with target links, diagnostics and failed retry", async () => {
  let refused = false;
  let retried = false;
  server.use(
    http.get("/api/operations/current", ({ request }) => {
      const url = new URL(request.url);
      expect(url.searchParams.get("status")).toBe("attention");
      expect(url.searchParams.get("offset")).toBe("0");
      expect(url.searchParams.get("kind")).toBeNull();
      expect(url.searchParams.get("q")).toBeNull();
      if (retried) {
        return HttpResponse.json(
          { detail: "List temporarily unavailable" },
          { status: 503 },
        );
      }
      return HttpResponse.json({
        operations: [
          {
            id: "failed-id",
            kind: "scan_source",
            state: "failed",
            stage: "scan_files",
            bytes_completed: 12,
            bytes_total: 30,
            target_identity: "/music",
            target_label: "Music library",
            target_ref: { kind: "source_root", root_id: "root-1" },
            safe_error: "Permission denied",
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:01:00Z",
          },
          {
            id: "other-failure",
            kind: "scan_source",
            state: "failed",
            stage: "scan_files",
            bytes_completed: 0,
            target_label: "Archive",
            safe_error: "Disk not available",
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:01:00Z",
          },
        ],
        total: 2,
      });
    }),
    http.post("/api/operations/failed-id/retry", () => {
      if (!refused) {
        refused = true;
        return HttpResponse.json(
          { detail: "The operation changed; retry again." },
          { status: 409 },
        );
      }
      retried = true;
      return HttpResponse.json({
        id: "failed-id",
        kind: "scan_source",
        state: "queued",
        stage: "queued",
        bytes_completed: 0,
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:02:00Z",
      });
    }),
  );

  renderScreen();
  expect(screen.getByRole("status")).toHaveTextContent("Loading");
  const target = await screen.findByRole("link", { name: "Music library" });
  const row = screen.getByRole("row", { name: /Music library/ });
  expect(target).toHaveAttribute("href", "#/sources/root-1");
  expect(within(row).getByText("Source scan")).toBeInTheDocument();
  expect(screen.queryByText("Permission denied")).not.toBeInTheDocument();
  expect(
    screen.queryByRole("columnheader", { name: /progress|error/i }),
  ).not.toBeInTheDocument();

  fireEvent.click(within(row).getByRole("button", { name: "Details" }));
  const dialog = screen.getByRole("dialog");
  expect(dialog).toHaveTextContent("Permission denied");
  expect(within(dialog).queryByText("Progress")).not.toBeInTheDocument();
  fireEvent.click(within(dialog).getByRole("button", { name: "Retry" }));
  expect(await within(dialog).findByRole("alert")).toHaveTextContent(
    "The operation changed; retry again.",
  );
  fireEvent.click(screen.getByRole("button", { name: "Close" }));

  fireEvent.click(within(row).getByRole("button", { name: "Retry" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "List temporarily unavailable",
  );
  expect(
    screen.queryByRole("link", { name: "Music library" }),
  ).not.toBeInTheDocument();
  expect(screen.getByText("Archive")).toBeInTheDocument();
  expect(
    screen.queryByRole("button", { name: "Retry" }),
  ).not.toBeInTheDocument();
});

it("delegates the sort across pages and keeps the server order", async () => {
  window.location.hash = "#/operations?offset=50";
  const sortedReads: URL[] = [];
  const created = "2026-01-01T00:00:00Z";
  const operation = {
    kind: "scan_source",
    state: "running",
    stage: "traversing",
    bytes_completed: 0,
    created_at: created,
    updated_at: created,
  };
  server.use(
    http.get("/api/operations/current", ({ request }) => {
      const url = new URL(request.url);
      if (url.searchParams.get("sort") === "target") {
        sortedReads.push(url);
        return HttpResponse.json({
          operations: [
            { ...operation, id: "test-zebra", target_label: "Zebra" },
            { ...operation, id: "test-archive", target_label: "Archive" },
          ],
          total: 2,
        });
      }
      return HttpResponse.json({
        operations: [
          { ...operation, id: "test-start", target_label: "Second page" },
        ],
        total: 51,
      });
    }),
  );
  renderScreen();
  await screen.findByText("Second page");
  fireEvent.click(screen.getByRole("columnheader", { name: "Target" }));
  const zebra = await screen.findByText("Zebra");
  expect(
    within(screen.getByRole("grid")).getAllByRole("row")[1],
  ).toContainElement(zebra);
  expect(sortedReads[0]?.searchParams.get("direction")).toBe("asc");
  expect(sortedReads[0]?.searchParams.get("offset")).toBe("0");
  expect(sortedReads[0]?.searchParams.get("locale")).toBe("en");
  expect(screen.getByRole("columnheader", { name: "Target" })).toHaveAttribute(
    "aria-sort",
    "ascending",
  );
  expect(
    new URLSearchParams(window.location.hash.split("?")[1]).get("sort"),
  ).toBe("target");
});

it("localizes a pending action and its HTTP fallback without disturbing other rows", async () => {
  const finish = deferred();
  server.use(
    http.get("/api/operations/current", () =>
      HttpResponse.json({
        operations: [
          {
            id: "failed-tool",
            kind: "install",
            state: "failed",
            stage: "failed",
            bytes_completed: 0,
            target_identity: "ffmpeg:platform:7.1:archive:flavor",
          },
          {
            id: "failed-source",
            kind: "scan_source",
            state: "failed",
            stage: "failed",
            bytes_completed: 0,
            target_label: "Music library",
          },
        ],
        total: 2,
      }),
    ),
    http.post("/api/operations/failed-tool/retry", async () => {
      await finish.promise;
      return HttpResponse.json({}, { status: 409 });
    }),
  );
  renderScreen(true);
  try {
    const tool = await screen.findByRole("row", {
      name: /FFmpeg, version 7\.1/,
    });
    fireEvent.click(within(tool).getByRole("button", { name: "Retry" }));
    expect(
      await within(tool).findByRole("button", { name: "Retrying…" }),
    ).toBeDisabled();
    const source = screen.getByRole("row", { name: /Music library/ });
    expect(
      within(source).getByRole("button", { name: "Retry" }),
    ).toBeDisabled();

    fireEvent.click(screen.getByRole("button", { name: "Switch language" }));
    expect(await within(tool).findByText("FFmpeg, версия 7.1")).toBeVisible();
    expect(
      within(tool).getByRole("button", { name: "Повтор…" }),
    ).toBeDisabled();
    finish.resolve();
    expect(
      await screen.findByText("Не удалось повторить операцию (HTTP 409)."),
    ).toBeInTheDocument();
    expect(
      within(source).getByRole("button", { name: "Повторить" }),
    ).toBeEnabled();
  } finally {
    finish.resolve();
  }
});

it("shows a measured copy percentage only in operation details", async () => {
  server.use(
    http.get("/api/operations/current", () =>
      HttpResponse.json({
        operations: [
          {
            id: "moving-tools",
            kind: "move_tools_root",
            state: "running",
            stage: "copy",
            bytes_completed: 20,
            bytes_total: 50,
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:01:00Z",
          },
        ],
        total: 1,
      }),
    ),
  );
  renderScreen();
  const details = await screen.findByRole("button", { name: "Details" });
  expect(screen.queryByText(/40\s*%/)).not.toBeInTheDocument();
  fireEvent.click(details);
  expect(screen.getByRole("dialog")).toHaveTextContent(/40\s*%/);
});

it.each([
  { state: "running", completed: 0, total: 80, percent: /0\s*%/ },
  { state: "running", completed: 20, total: 80, percent: /25\s*%/ },
  { state: "running", completed: 20, total: undefined, percent: null },
  { state: "failed", completed: 20, total: 80, percent: null },
])("shows tool download progress only when measured ($state, $completed/$total)", async ({
  state,
  completed,
  total,
  percent,
}) => {
  server.use(
    http.get("/api/operations/current", () =>
      HttpResponse.json({
        operations: [
          {
            id: "installing-tool",
            kind: "install",
            state,
            stage: "download",
            bytes_completed: completed,
            bytes_total: total,
            target_label: "FFmpeg 9.0",
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:01:00Z",
          },
        ],
        total: 1,
      }),
    ),
  );
  renderScreen();
  fireEvent.click(await screen.findByRole("button", { name: "Details" }));
  const details = screen.getByRole("dialog");
  expect(details).toHaveTextContent("Downloading files");
  expect(details).not.toHaveTextContent(/bytes/i);
  if (percent) expect(details).toHaveTextContent(percent);
  else expect(details).not.toHaveTextContent(/%/);
});

it("refreshes the active filter after a retry completes across navigation", async () => {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const retry = deferred();
  const firstRead = deferred();
  const staleRead = deferred();
  const operation = {
    id: "failed-id",
    kind: "scan_source",
    state: "failed",
    stage: "scan_files",
    bytes_completed: 0,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:01:00Z",
  };
  let queuedReads = 0;
  server.use(
    http.get("/api/operations/current", async ({ request }) => {
      const status = new URL(request.url).searchParams.get("status");
      if (status !== "queued") {
        return HttpResponse.json({ operations: [operation], total: 1 });
      }
      if (++queuedReads === 1) {
        firstRead.resolve();
        await staleRead.promise;
        return HttpResponse.json({ operations: [], total: 0 });
      }
      return HttpResponse.json({
        operations: [
          { ...operation, state: "queued", target_label: "Retried source" },
        ],
        total: 1,
      });
    }),
    http.post("/api/operations/failed-id/retry", async () => {
      await retry.promise;
      return HttpResponse.json({ ...operation, state: "queued" });
    }),
  );

  const first = renderScreen(false, client);
  fireEvent.click(await screen.findByRole("button", { name: "Retry" }));
  first.unmount();
  window.location.hash = "#/operations?status=queued";
  renderScreen(false, client);
  try {
    await firstRead.promise;
    retry.resolve();
    expect(await screen.findByText("Retried source")).toBeInTheDocument();
  } finally {
    retry.resolve();
    staleRead.resolve();
  }
});

it.each([
  "install",
  "move_tools_root",
])("dismisses a failed %s operation and restores heading focus", async (kind) => {
  let dismissed = false;
  server.use(
    http.get("/api/operations/current", () =>
      HttpResponse.json(
        dismissed
          ? { operations: [], total: 0 }
          : {
              operations: [
                {
                  id: "failed-tool",
                  kind,
                  state: "failed",
                  stage: "download",
                  bytes_completed: 0,
                  target_label: "FFmpeg 7.1",
                  safe_error: "Download failed",
                  created_at: "2026-01-01T00:00:00Z",
                  updated_at: "2026-01-01T00:00:00Z",
                },
              ],
              total: 1,
            },
      ),
    ),
    http.delete("/api/operations/failed-tool", () => {
      dismissed = true;
      return new HttpResponse(null, { status: 204 });
    }),
  );

  renderScreen();
  fireEvent.click(
    await screen.findByRole("button", { name: "Actions: FFmpeg 7.1" }),
  );
  const dismiss = await screen.findByRole("menuitem", { name: "Dismiss" });
  dismiss.focus();
  fireEvent.click(dismiss);

  expect(
    await screen.findByRole("heading", { name: "No current operations" }),
  ).toBeInTheDocument();
  expect(screen.getByText("Operation dismissed.")).toBeInTheDocument();
  await waitFor(() =>
    expect(document.activeElement).toBe(
      screen.getByRole("heading", { level: 1, name: "Current operations" }),
    ),
  );
});

it.each([
  204, 409,
])("confirms the exact abandonment preview and preserves focus semantics on HTTP %i", async (status) => {
  const preview = deferred();
  const refresh = deferred();
  const finishConfirmation = deferred();
  const path = "/api/operations/recheck/matching-recheck-abandonment";
  const confirmationBodies: unknown[] = [];
  let confirmed = false;
  server.use(
    http.get("/api/operations/current", async () => {
      if (confirmed) await refresh.promise;
      const operations =
        confirmed && status === 204
          ? []
          : [
              {
                id: "recheck",
                kind: "publish_track_v1",
                state: "failed",
                stage: "failed",
                bytes_completed: 0,
                target_label: "Failed recheck",
                matching_recheck_member: true,
              },
            ];
      return HttpResponse.json({ operations, total: operations.length });
    }),
    http.get(path, async () => {
      await preview.promise;
      return HttpResponse.json({
        revision: "preview-revision",
        positions: [
          {
            operation_id: "member",
            relative_path: "Artist/Album/track.flac",
            committed: false,
          },
        ],
      });
    }),
    http.post(path, async ({ request }) => {
      confirmationBodies.push(await request.json());
      await finishConfirmation.promise;
      confirmed = true;
      return status === 204
        ? new HttpResponse(null, { status })
        : HttpResponse.json({ detail: "Preview changed" }, { status });
    }),
  );

  renderScreen();
  try {
    const overflow = await screen.findByRole("button", {
      name: "Actions: Failed recheck",
    });
    fireEvent.click(overflow);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Abandon…" }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    preview.resolve();
    const dialog = await screen.findByRole("dialog", {
      name: "Abandon unfinished republications?",
    });
    expect(dialog).toHaveTextContent("Artist/Album/track.flac");
    fireEvent.click(
      within(dialog).getByRole("button", { name: "Abandon republications" }),
    );
    await waitFor(() =>
      expect(confirmationBodies).toEqual([{ revision: "preview-revision" }]),
    );
    expect(
      within(dialog).getByRole("button", { name: "Cancel" }),
    ).toBeDisabled();
    finishConfirmation.resolve();

    if (status === 204) {
      expect(
        await screen.findByText("Unfinished republications abandoned."),
      ).toBeInTheDocument();
      await waitFor(() =>
        expect(
          screen.getByRole("heading", { name: "Current operations", level: 1 }),
        ).toHaveFocus(),
      );
    } else {
      expect(await screen.findByText("Preview changed")).toBeInTheDocument();
      expect(screen.getByText("Failed recheck")).toBeInTheDocument();
      await waitFor(() =>
        expect(overflow.closest("tr")?.contains(document.activeElement)).toBe(
          true,
        ),
      );
    }
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  } finally {
    preview.resolve();
    finishConfirmation.resolve();
    refresh.resolve();
  }
});

it("keeps the current rows and language while a running operation is pending", async () => {
  let operationReads = 0;
  server.use(
    http.get("/api/operations/current", () => {
      operationReads += 1;
      return HttpResponse.json({
        operations: [
          {
            id: "pending-id",
            kind: "scan_source",
            state: "running",
            stage: "traversing",
            bytes_completed: 12,
            bytes_total: 30,
            target_identity: "/music",
            target_label: "Music library",
            target_ref: { kind: "source_root", root_id: "root-1" },
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:01:00Z",
          },
        ],
        total: 1,
      });
    }),
  );

  renderScreen(true);
  expect(await screen.findByText("Source scan")).toBeInTheDocument();
  expect(
    screen.getByRole("heading", { name: "Current operations" }),
  ).toBeInTheDocument();

  fireEvent.click(screen.getByRole("button", { name: "Switch language" }));

  expect(
    screen.getByRole("heading", { name: "Текущие операции" }),
  ).toBeInTheDocument();
  expect(screen.getByText("Сканирование источника")).toBeInTheDocument();
  expect(
    within(screen.getByRole("grid")).getByText("Выполняется"),
  ).toBeInTheDocument();
  expect(operationReads).toBe(1);
});

it("uses URL filters, clamps a page after the list shrinks and keeps position links", async () => {
  window.location.hash =
    "#/operations?status=failed&kind=publication&offset=100";
  let reads = 0;
  server.use(
    http.get("/api/operations/current", ({ request }) => {
      const url = new URL(request.url);
      reads += 1;
      expect(url.searchParams.get("status")).toBe("failed");
      expect(url.searchParams.get("kind")).toBe("publication");
      expect(url.searchParams.get("offset")).toBe(
        reads === 1 ? "100" : reads === 2 ? "50" : "0",
      );
      return HttpResponse.json({
        operations:
          reads === 1
            ? []
            : [
                {
                  id: "failed-publication",
                  kind: "publish_track_v1",
                  state: "failed",
                  stage: "write_tags",
                  bytes_completed: 0,
                  target_label: "Northern Lines · position 01",
                  target_ref: {
                    kind: "position",
                    release_id: releaseId,
                    position_id: positionId,
                  },
                  safe_error: "Write failed",
                  created_at: "2026-01-01T00:00:00Z",
                  updated_at: "2026-01-01T00:01:00Z",
                },
              ],
        total: 60,
      });
    }),
  );

  renderScreen();
  expect(
    await screen.findByRole("link", { name: "Northern Lines · position 01" }),
  ).toHaveAttribute(
    "href",
    `#/library/releases/${releaseId}/positions/${positionId}`,
  );
  expect(await screen.findByText("51–60 of 60")).toBeInTheDocument();
  await waitFor(() =>
    expect(window.location.hash).toBe(
      "#/operations?status=failed&kind=publication&offset=50",
    ),
  );

  fireEvent.click(screen.getByRole("button", { name: "Previous" }));
  await waitFor(() => expect(reads).toBe(3));
  expect(window.location.hash).toBe(
    "#/operations?status=failed&kind=publication",
  );
});

it("resets all active filters and the page offset in one navigation while keeping sort", async () => {
  window.location.hash =
    "#/operations?status=failed&kind=publication&sort=target&direction=asc&offset=100";
  const reads: URL[] = [];
  server.use(
    http.get("/api/operations/current", ({ request }) => {
      reads.push(new URL(request.url));
      return HttpResponse.json({ operations: [], total: 150 });
    }),
  );

  renderScreen();
  const search = screen.getByRole("searchbox", { name: "Search operations" });
  await waitFor(() => expect(reads).toHaveLength(1));
  expect(reads[0]?.searchParams.get("status")).toBe("failed");
  expect(reads[0]?.searchParams.get("kind")).toBe("publication");
  expect(reads[0]?.searchParams.get("offset")).toBe("100");

  fireEvent.change(search, { target: { value: "north" } });
  await waitFor(() =>
    expect(window.location.hash).toBe(
      "#/operations?status=failed&kind=publication&sort=target&direction=asc",
    ),
  );
  await waitFor(() =>
    expect(
      reads.some(
        (url) =>
          url.searchParams.get("q") === "north" &&
          url.searchParams.get("offset") === "0",
      ),
    ).toBe(true),
  );

  fireEvent.click(screen.getByRole("button", { name: "Reset all" }));

  await waitFor(() =>
    expect(window.location.hash).toBe("#/operations?sort=target&direction=asc"),
  );
  await waitFor(() => {
    const reset = reads.find(
      (url) =>
        url.searchParams.get("status") === "attention" &&
        url.searchParams.get("offset") === "0",
    );
    expect(reset).toBeDefined();
    expect(reset?.searchParams.get("kind")).toBeNull();
    expect(reset?.searchParams.get("q")).toBeNull();
    expect(reset?.searchParams.get("sort")).toBe("target");
    expect(reset?.searchParams.get("direction")).toBe("asc");
  });
  expect(search).toHaveValue("");
  expect(
    screen.queryByRole("button", { name: "Reset all" }),
  ).not.toBeInTheDocument();
});
