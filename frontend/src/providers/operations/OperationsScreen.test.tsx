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

it("shows only confirmed provider stages reported by the pipeline API", async () => {
  const stages = [
    ["reading_cache", "Reading cache"],
    ["waiting_http_slot", "Waiting for an HTTP slot"],
    ["waiting_rate_limit", "Waiting for rate limit"],
    ["http_request", "HTTP request in progress"],
    ["processing_response", "Processing response"],
    ["saving_result", "Saving result"],
    ["deferred_retry", "Retry scheduled"],
  ] as const;
  const kind = "provider_release_lookup";
  const running = [
    ...stages.map(([stage]) => ({
      kind,
      operation_id: `lookup-${stage}`,
      provider_state: stage,
    })),
    { kind, provider_state: "future_stage" },
    { kind },
  ];
  server.use(
    http.get("/api/operations/pipeline", () =>
      HttpResponse.json({
        pools: [
          {
            name: "provider-musicbrainz",
            busy: running.length,
            limit: running.length,
            ready: 0,
            running,
          },
          {
            name: "publication",
            busy: 1,
            limit: 1,
            ready: 0,
            running: [
              { kind: "publish_track_v1", execution_stage: "installing_file" },
            ],
          },
        ],
        subprocesses: { busy: 0, limit: 1 },
        runs: [],
        scheduled_retries: [
          {
            job_id: 8,
            kind: "library_edition_artwork_v1",
            attempt: 2,
            delivery_reason: "http_status",
            delivery_http_status: 503,
            retry_scheduled_at: "2026-12-08T12:15:00Z",
          },
        ],
      }),
    ),
  );
  renderScreen();
  const pool = await screen.findByRole("row", {
    name: /^MusicBrainz requests/,
  });
  for (const [, label] of stages) {
    expect(within(pool).getByText(label)).toBeVisible();
  }
  const jobs = within(pool).getAllByRole("listitem");
  expect(jobs).toHaveLength(stages.length + 1);
  expect(within(pool).queryByText("future_stage")).not.toBeInTheDocument();
  const unknown = within(pool).getByText("2 running").closest("li");
  expect(unknown).toHaveTextContent(/^Release lookup\s*2 running$/);
  const retries = screen.getByText("Scheduled retries (1)").closest("details");
  expect(retries).toHaveTextContent("Edition artwork");
  expect(retries).toHaveTextContent("Provider returned HTTP 503");
  expect(pool).not.toHaveTextContent("HTTP 503");
  expect(screen.getByRole("row", { name: /^Publication / })).toHaveTextContent(
    "Installing file",
  );
});

it("shows a localized scheduled retry instead of active preparation in the row and details", async () => {
  const retryAt = "2026-12-08T12:15:00Z";
  server.use(
    http.get("/api/operations/current", () =>
      HttpResponse.json({
        operations: [
          {
            id: "retrying-publication",
            kind: "publish_track_v1",
            state: "running",
            stage: "preparing",
            display_state: "waiting_retry",
            bytes_completed: 0,
            target_label: "Waiting track",
            created_at: "2026-12-08T12:00:00Z",
            updated_at: "2026-12-08T12:01:00Z",
            retry_scheduled_at: retryAt,
            delivery_reason: "database_error",
            safe_error: "Publication could not prepare the source file.",
          },
          {
            id: "active-publication",
            kind: "publish_track_v1",
            state: "running",
            stage: "preparing",
            display_state: "running",
            bytes_completed: 0,
            target_label: "Active track",
            created_at: "2026-12-08T12:00:00Z",
            updated_at: "2026-12-08T12:01:00Z",
            retry_scheduled_at: null,
          },
          {
            id: "retrying-lookup",
            kind: "provider_release_lookup",
            state: "queued",
            stage: "fetching_provider",
            display_state: "waiting_retry",
            bytes_completed: 0,
            target_label: "Waiting release lookup",
            created_at: "2026-12-08T12:00:00Z",
            updated_at: "2026-12-08T12:01:00Z",
            retry_scheduled_at: retryAt,
            delivery_reason: "http_status",
            delivery_http_status: 503,
          },
        ],
        total: 3,
      }),
    ),
  );
  renderScreen(true);
  const waiting = await screen.findByRole("row", { name: /Waiting track/ });
  const active = screen.getByRole("row", { name: /Active track/ });
  const englishSchedule = `Retry scheduled for ${new Date(retryAt).toLocaleString("en")}`;
  expect(waiting).toHaveTextContent("Waiting for retry");
  expect(waiting).toHaveTextContent("Database error");
  expect(waiting).toHaveTextContent(
    "Publication could not prepare the source file.",
  );
  expect(waiting).toHaveTextContent(englishSchedule);
  expect(waiting).not.toHaveTextContent("Preparing publication");
  expect(
    screen.getByRole("row", { name: /Waiting release lookup/ }),
  ).toHaveTextContent("Provider returned HTTP 503");
  expect(active).toHaveTextContent("Running");
  expect(active).toHaveTextContent("Preparing publication");
  expect(active).not.toHaveTextContent("Waiting for retry");
  fireEvent.click(within(waiting).getByRole("button", { name: "Details" }));
  const dialog = screen.getByRole("dialog");
  expect(dialog).toHaveTextContent(englishSchedule);
  expect(dialog).toHaveTextContent("Database error");
  expect(dialog).toHaveTextContent(
    "Publication could not prepare the source file.",
  );
  expect(within(dialog).queryByRole("button", { name: "Retry" })).toBeNull();
  fireEvent.click(within(dialog).getByRole("button", { name: "Close" }));

  fireEvent.click(screen.getByRole("button", { name: "Switch language" }));
  const translated = await screen.findByRole("row", { name: /Waiting track/ });
  await within(translated).findByText("Ожидает повтора");
  expect(translated).toHaveTextContent("Ошибка базы данных");
  expect(
    screen.getByRole("row", { name: /Waiting release lookup/ }),
  ).toHaveTextContent("Провайдер вернул HTTP 503");
  expect(translated).toHaveTextContent(
    `Повтор запланирован на ${new Date(retryAt).toLocaleString("ru")}`,
  );
});

it("reads exact stage retry details from the pipeline response", async () => {
  const operationId = "9d1e7b42-8a3c-4f60-b7d1-5e2c9a0b9905";
  const jobId = "9007199254740993";
  const reference = "d1_124f6ad549cb1a87488ebcfae58b7030";
  server.use(
    http.get("/api/operations/pipeline", () =>
      HttpResponse.json({
        runs: [
          {
            scan_id: "5f1c2b7a-9d34-4c8e-8f0a-6b2d1e3c4a55",
            attempt: 2,
            stages: [
              {
                name: "publication",
                pending: 5,
                errors: 0,
                manual: 0,
                retry: {
                  positions: 5,
                  partial: true,
                  scheduled_at: "2026-12-08T12:15:00Z",
                  job_kind: "publish_track_v1",
                  river_job_id: jobId,
                  operation_id: operationId,
                  river_attempt: 2,
                  delivery_reason: "http_status",
                  delivery_http_status: 503,
                  delivery_diagnostic: {
                    reference,
                    action: "provider_request",
                  },
                },
              },
            ],
          },
        ],
      }),
    ),
  );
  renderScreen();
  const pipeline = within(
    screen.getByRole("region", { name: "Background pipeline" }),
  );
  expect(await pipeline.findByText("Waiting for retry")).toBeVisible();
  expect(pipeline.getByText("Known affected positions: 5")).toBeVisible();
  expect(pipeline.getByText("Earliest known retry:")).toBeVisible();
  expect(pipeline.getByText(/12:15:00 UTC/)).toBeVisible();
  const summary = pipeline.getByText(`Details for River job ${jobId}`);
  const details = summary.closest("details");
  if (!details) throw new Error("Missing task disclosure");
  fireEvent.click(summary);
  for (const value of [
    jobId,
    operationId,
    "River attempt",
    "Provider returned HTTP 503",
    "Request provider data",
    reference,
  ]) {
    expect(within(details).getByText(value)).toBeVisible();
  }
});

it("renders a confirmed EACCES and secondary cleanup without exposing raw error data", async () => {
  const reference = "d1_124f6ad549cb1a87488ebcfae58b7030";
  const secret = "/private/publication/temporary-marker";
  server.use(
    http.get("/api/operations/current", () =>
      HttpResponse.json({
        operations: [
          {
            id: "publication-permissions",
            target_label: "Failed acoustic publication",
            kind: "publish_track_v1",
            state: "failed",
            stage: "preparing",
            bytes_completed: 0,
            created_at: "2026-12-08T12:00:00Z",
            updated_at: "2026-12-08T12:01:00Z",
            safe_error: "The previous publication was not replaced.",
            delivery_reason: "permission_denied",
            delivery_diagnostic: {
              action: "create_writer_marker",
              stage: "preparing_file",
              role: "writer_marker",
              impact: "failed",
              next_step: "check_permissions",
              os_code: 13,
              reference,
              cleanup: {
                reason: "database_contention",
                sqlstate: "55P03",
                raw_error: secret,
              },
              raw_error: secret,
            },
          },
        ],
        total: 1,
        issue_count: 1,
      }),
    ),
  );

  renderScreen(true);
  const row = await screen.findByRole("row", {
    name: /Failed acoustic publication/,
  });
  expect(row).toHaveTextContent(/could not create the writer marker/i);
  fireEvent.click(within(row).getByRole("button", { name: "Details" }));
  const dialog = screen.getByRole("dialog");
  fireEvent.click(within(dialog).getByText("Execution details"));
  expect(dialog).toHaveTextContent("EACCES");
  expect(dialog).toHaveTextContent(/writer marker/i);
  expect(dialog).toHaveTextContent(
    "The previous publication was not replaced.",
  );
  expect(dialog).toHaveTextContent("55P03");
  expect(dialog).toHaveTextContent(reference);
  expect(dialog).not.toHaveTextContent(secret);
  expect(
    within(dialog).getByRole("link", { name: /settings/i }),
  ).toHaveAttribute("href", "#/settings");
  expect(within(dialog).getByRole("button", { name: "Retry" })).toBeVisible();
  fireEvent.click(within(dialog).getByRole("button", { name: "Close" }));

  fireEvent.click(screen.getByRole("button", { name: "Switch language" }));
  fireEvent.click(
    await within(row).findByRole("button", { name: "Подробности" }),
  );
  const translated = screen.getByRole("dialog");
  expect(translated).toHaveTextContent("Не удалось создать маркер записи");
  expect(translated).toHaveTextContent("EACCES");
  expect(translated).toHaveTextContent("55P03");
});

it("keeps an exact MusicBrainz child separate from its matching parent and clears only resolved diagnostics", async () => {
  const now = "2026-12-08T12:15:00Z";
  const retryAt = "2026-12-08T12:15:05Z";
  const parentReference = "d1_00000000000000000000000000000002";
  const childReference = "d1_00000000000000000000000000000001";
  const childId = "064329d2-e593-4aea-adf7-b562b2b9676d";
  const childJobId = "9007199254740993";
  const base = {
    stage: "failed",
    bytes_completed: 0,
    created_at: now,
    updated_at: now,
  };
  const retryingArtistSearch = {
    ...base,
    id: "retrying-artist-search",
    kind: "provider_artist_search",
    target_label: "Kultur Shock (USA)",
    state: "running",
    display_state: "waiting_retry",
    stage: "fetching_provider",
    safe_error: "Required MusicBrainz artist search timed out.",
    delivery_reason: "http_deadline",
    retry_scheduled_at: retryAt,
    mandatory_artist_search: { reserved_attempts: 1, max_attempts: 3 },
    operation_attempt: 1,
    river_attempt: 2,
  };
  const failedMatching = {
    ...base,
    id: "failed-matching",
    kind: "matching_evaluation_v1",
    target_label: "Matching damaged recording",
    state: "failed",
    safe_error: "Matching could not finish.",
    operation_attempt: 5,
    river_attempt: 7,
    delivery_reason: "dependency_pending",
    delivery_diagnostic: { reference: parentReference },
    provider_failure: "A required MusicBrainz request failed.",
    provider_failure_diagnostic: {
      operation_id: childId,
      river_job_id: childJobId,
      operation_attempt: 2,
      river_attempt: 4,
      mandatory_artist_search: { reserved_attempts: 3, max_attempts: 3 },
      delivery_reason: "http_deadline",
      delivery_diagnostic: {
        reference: childReference,
        action: "provider_request",
        stage: "http_request",
        role: "provider_response",
        impact: "failed",
        retry_condition: "provider_available",
        next_step: "inspect_logs",
      },
    },
  };
  let operations = [failedMatching, retryingArtistSearch];
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  server.use(
    http.get("/api/operations/current", () =>
      HttpResponse.json({
        operations,
        total: operations.length,
        issue_count: operations.includes(failedMatching) ? 1 : 0,
      }),
    ),
  );
  renderScreen(false, client);

  const matching = await screen.findByRole("row", {
    name: /Matching damaged recording/,
  });
  expect(screen.getByText(/Unresolved issues: 1/)).toBeVisible();
  fireEvent.click(within(matching).getByRole("button", { name: "Details" }));
  const matchingDetails = screen.getByRole("dialog");
  fireEvent.click(within(matchingDetails).getByText("Execution details"));
  for (const fact of [
    parentReference,
    childReference,
    childId,
    childJobId,
    "Matching could not finish.",
  ]) {
    expect(matchingDetails).toHaveTextContent(fact);
  }
  for (const attempt of ["2", "4", "5", "7"]) {
    expect(within(matchingDetails).getByText(attempt)).toBeVisible();
  }
  for (const fact of [
    "Provider response",
    "Effect on this execution",
    "Provider becomes available",
    "Check the logs",
  ]) {
    expect(within(matchingDetails).getByText(fact)).toBeVisible();
  }
  expect(matchingDetails).toHaveTextContent(/(?:3\s*\/\s*3|3 of 3)/i);
  expect(matchingDetails).not.toHaveTextContent("9007199254740992");
  expect(matchingDetails).not.toHaveTextContent(
    /retry scheduled for|HTTP \d{3}/i,
  );
  fireEvent.click(
    within(matchingDetails).getByRole("button", { name: "Close" }),
  );

  const lookup = screen.getByRole("row", { name: /Kultur Shock/ });
  expect(lookup).toHaveTextContent("Waiting for retry");
  expect(lookup).toHaveTextContent(/MusicBrainz artist search timed out/i);
  fireEvent.click(within(lookup).getByRole("button", { name: "Details" }));
  const lookupDetails = screen.getByRole("dialog");
  fireEvent.click(within(lookupDetails).getByText("Execution details"));
  expect(lookupDetails).toHaveTextContent(
    "Required MusicBrainz artist search timed out.",
  );
  expect(lookupDetails).toHaveTextContent(/(?:1\s*\/\s*3|1 of 3)/i);
  expect(lookupDetails).toHaveTextContent(
    `Retry scheduled for ${new Date(retryAt).toLocaleString("en")}`,
  );
  expect(lookupDetails).not.toHaveTextContent(/HTTP \d{3}|60\s*s(ec)?\b/i);
  expect(
    within(lookupDetails).queryByRole("button", { name: "Retry" }),
  ).toBeNull();
  fireEvent.click(within(lookupDetails).getByRole("button", { name: "Close" }));

  await act(async () => {
    operations = [retryingArtistSearch];
    await client.invalidateQueries({
      queryKey: getListCurrentOperationsQueryKey(),
    });
  });
  await waitFor(() => expect(matching).not.toBeInTheDocument());
  expect(lookup).toBeVisible();
  await act(async () => {
    operations = [];
    await client.invalidateQueries({
      queryKey: getListCurrentOperationsQueryKey(),
    });
  });
  await waitFor(() => expect(lookup).not.toBeInTheDocument());
});

it("maps bounded unknown diagnostics for the current list and both detached delivery lists", async () => {
  const secret = "secret://token@example.com/private";
  const reference = "d1_124f6ad549cb1a87488ebcfae58b7030";
  const now = "2026-12-08T12:15:00Z";
  const failure = {
    delivery_reason: secret,
    delivery_http_status: 503,
    delivery_diagnostic: {
      reference,
      action: "persist_result",
      stage: "saving_result",
      os_code: 13,
      sqlstate: "55P03",
      database_action: "lock_publication_binding_rows",
      duration_ms: 412,
      duration_basis: "http_exchange",
      raw_error: secret,
    },
  };
  const job = {
    job_id: 8,
    kind: "library_edition_artwork_v1",
    queue: "library-artwork",
    attempt: 2,
    ...failure,
  };
  server.use(
    http.get("/api/operations/current", () =>
      HttpResponse.json({
        operations: [
          {
            id: "failed-publication",
            kind: "publish_track_v1",
            state: "failed",
            stage: "failed",
            bytes_completed: 0,
            created_at: now,
            updated_at: now,
            target_label: "Failed track",
            safe_error: "Publication needs attention.",
            ...failure,
          },
        ],
        total: 1,
      }),
    ),
    http.get("/api/operations/pipeline", () =>
      HttpResponse.json({
        pools: [],
        subprocesses: { busy: 0, limit: 1 },
        runs: [],
        scheduled_retries: [{ ...job, retry_scheduled_at: now }],
        recent_delivery_failures: [
          { ...job, job_id: 9, river_attempt: 7, finished_at: now },
        ],
      }),
    ),
  );
  renderScreen(true);

  const row = await screen.findByRole("row", { name: /Failed track/ });
  fireEvent.click(within(row).getByRole("button", { name: "Details" }));
  const dialog = await screen.findByRole("dialog");
  fireEvent.click(within(dialog).getByText("Execution details"));
  expect(within(dialog).getByText("Reason not established")).toBeVisible();
  expect(
    within(dialog).getByText("Publication needs attention."),
  ).toBeVisible();
  for (const fact of [
    "Save result",
    "Saving result",
    "503",
    "13",
    "55P03",
    "Lock publication bindings",
    "HTTP exchange duration",
    "412 ms",
    reference,
    "Search the logs for this ID.",
  ]) {
    expect(within(dialog).getByText(fact)).toBeVisible();
  }
  expect(dialog).not.toHaveTextContent(secret);
  fireEvent.click(within(dialog).getByRole("button", { name: "Close" }));

  for (const title of [
    "Scheduled retries (1)",
    "Recent background failures (1)",
  ]) {
    const heading = await screen.findByText(title);
    const deliveryList = heading.closest("details");
    expect(deliveryList).toHaveTextContent("Reason not established");
    expect(deliveryList).toHaveTextContent("HTTP exchange duration");
    expect(deliveryList).toHaveTextContent("412 ms");
    expect(deliveryList).toHaveTextContent(reference);
    expect(deliveryList).not.toHaveTextContent(secret);
    if (title.startsWith("Recent")) {
      expect(deliveryList).toHaveTextContent("River attempt 7");
    } else {
      expect(deliveryList).not.toHaveTextContent(/river attempt/i);
    }
  }

  fireEvent.click(screen.getByRole("button", { name: "Switch language" }));
  fireEvent.click(
    await within(row).findByRole("button", { name: "Подробности" }),
  );
  const translatedDialog = await screen.findByRole("dialog");
  const disclosure = within(translatedDialog).getByText(
    "Подробности выполнения",
  );
  if (!disclosure.closest("details")?.open) fireEvent.click(disclosure);
  expect(
    within(translatedDialog).getByText("Причина не установлена"),
  ).toBeVisible();
  expect(within(translatedDialog).getByText("ID диагностики")).toBeVisible();
  expect(
    within(translatedDialog).getByText("Длительность HTTP-обмена"),
  ).toBeVisible();
  expect(within(translatedDialog).getByText("412 мс")).toBeVisible();
  expect(within(translatedDialog).getByText(reference)).toBeVisible();
  expect(
    within(translatedDialog).getByText("Найдите этот ID в журнале."),
  ).toBeVisible();
  expect(translatedDialog).not.toHaveTextContent(secret);
});

it("renders server-projected handoffs and provider waits as non-running work", async () => {
  window.location.hash = "#/operations?status=queued";
  server.use(
    http.get("/api/operations/current", ({ request }) => {
      expect(new URL(request.url).searchParams.get("status")).toBe("queued");
      const base = {
        state: "running",
        bytes_completed: 0,
        created_at: "2026-12-08T12:00:00Z",
        updated_at: "2026-12-08T12:01:00Z",
      };
      return HttpResponse.json({
        operations: [
          {
            ...base,
            id: "publication",
            kind: "publish_track_v1",
            stage: "preparing",
            display_state: "queued",
            target_label: "Track awaiting installation",
          },
          {
            ...base,
            id: "matching",
            kind: "matching_evaluation_v1",
            stage: "waiting_provider",
            display_state: "waiting_dependency",
            target_label: "Waiting group",
          },
          {
            ...base,
            id: "waiting-search",
            kind: "provider_artist_search",
            stage: "fetching_provider",
            display_state: "queued",
            target_label: "First artist search",
            mandatory_artist_search: { reserved_attempts: 0, max_attempts: 3 },
          },
        ],
        total: 3,
      });
    }),
  );
  renderScreen();
  const handoff = await screen.findByRole("row", { name: /Track awaiting/ });
  expect(handoff).toHaveTextContent("Queued");
  expect(handoff).toHaveTextContent("Waiting to start");
  expect(handoff).not.toHaveTextContent("Preparing publication");
  const matching = screen.getByRole("row", { name: /Waiting group/ });
  expect(matching).toHaveTextContent("Waiting for provider data");
  expect(handoff).not.toHaveTextContent("Running");
  expect(matching).not.toHaveTextContent("Running");
  const search = screen.getByRole("row", { name: /First artist search/ });
  fireEvent.click(within(search).getByRole("button", { name: "Details" }));
  const searchDetails = screen.getByRole("dialog");
  fireEvent.click(within(searchDetails).getByText("Execution details"));
  expect(within(searchDetails).getByText("0 / 3")).toBeVisible();
  expect(searchDetails).not.toHaveTextContent(
    /River attempt|retry scheduled for/i,
  );
});

it("follows River retry transitions after operation wakes without a durable operation change", async () => {
  const stream = new EventTarget();
  vi.stubGlobal(
    "EventSource",
    class {
      addEventListener = stream.addEventListener.bind(stream);
      removeEventListener = stream.removeEventListener.bind(stream);
      close() {}
    },
  );
  let retryScheduledAt: string | null = null;
  server.use(
    http.get("/api/operations/current", () =>
      HttpResponse.json({
        operations: [
          {
            id: "publication",
            kind: "publish_track_v1",
            state: "running",
            stage: "preparing",
            display_state: retryScheduledAt ? "waiting_retry" : "running",
            bytes_completed: 0,
            created_at: "2026-12-08T12:00:00Z",
            updated_at: "2026-12-08T12:01:00Z",
            retry_scheduled_at: retryScheduledAt,
          },
        ],
        total: 1,
      }),
    ),
  );
  renderScreen();
  expect(await screen.findByText("Preparing publication")).toBeInTheDocument();

  retryScheduledAt = "2026-12-08T12:15:00Z";
  act(() => stream.dispatchEvent(new Event("operation-changed")));
  expect(await screen.findByText("Waiting for retry")).toBeInTheDocument();
  expect(screen.queryByText("Preparing publication")).not.toBeInTheDocument();

  retryScheduledAt = null;
  act(() => stream.dispatchEvent(new Event("operation-changed")));
  expect(await screen.findByText("Preparing publication")).toBeInTheDocument();
  expect(screen.queryByText("Waiting for retry")).not.toBeInTheDocument();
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
                provider_state: wake ? "http_request" : "waiting_rate_limit",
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
  expect(await screen.findByText("Waiting for rate limit")).toBeInTheDocument();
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
          busyRoute === "pipeline"
            ? "HTTP request in progress"
            : "Fresh source",
        ),
      ).toBeInTheDocument();
    },
    { timeout: 3500 },
  );
  expect(busyRoute === "pipeline" ? pipelineReads : currentReads).toBe(3);
  expect(busyRoute === "pipeline" ? currentReads : pipelineReads).toBe(2);
});

it("shows automatic publication blockers and one cover warning per release", async () => {
  const releaseId = "1a7d9e42-3b8c-4f6a-9c1d-2e5b7f8a0c33";
  const retryCover = vi.fn();
  const outcome = {
    apply_operation_id: "5f1c2b7a-9d34-4c8e-8f0a-6b2d1e3c4a55",
    release_id: releaseId,
    release_title: "Edition without provider artwork",
    warning: "cover_provider_unavailable",
    recorded_at: "2026-01-01T00:00:00Z",
  };
  server.use(
    http.get("/api/operations/pipeline", () =>
      HttpResponse.json({
        pools: [],
        subprocesses: { busy: 0, limit: 1 },
        runs: [],
        automatic_publication_outcomes: [
          {
            ...outcome,
            position_id: "2f8b5d70-4c1a-49e3-8b25-6d0a7c3f8804",
            track_title: "Interrupted track",
            warning: undefined,
            state: "blocked",
            reason: "automatic_publication_delivery_interrupted",
          },
          {
            ...outcome,
            position_id: "7c2d9f80-1a4b-4e6c-bd35-9a0f8e7d6602",
            state: "admitted",
          },
          {
            ...outcome,
            position_id: "ca39528f-9f4d-4920-9080-45403f4bbb59",
            state: "admitted",
          },
          {
            ...outcome,
            position_id: "e34a6c19-2b7f-4d58-8a06-1c9d5e4b7703",
            track_title: "Track needing an artist",
            warning: undefined,
            state: "blocked",
            reason: "primary_artist_required",
          },
        ],
      }),
    ),
    http.post(
      `/api/library/releases/${releaseId}/cover/provider-front/retry`,
      () => {
        retryCover();
        return new HttpResponse(null, { status: 202 });
      },
    ),
  );
  renderScreen();
  const issues = await screen.findByRole("region", {
    name: "Automatic publication: attention needed",
  });
  expect(within(issues).getByText(/Preparation was interrupted/)).toBeVisible();
  expect(within(issues).getByText("Interrupted track")).toBeVisible();
  expect(within(issues).getByText(/Choose the primary artist/)).toBeVisible();
  expect(within(issues).getByText(outcome.release_title)).toBeVisible();
  expect(
    within(issues).getByRole("link", { name: "Review publication" }),
  ).toHaveAttribute("href", expect.stringContaining(releaseId));
  expect(within(issues).getAllByText(/fallback or proceed/)).toHaveLength(1);
  expect(within(issues).queryByText(/^published$/i)).not.toBeInTheDocument();
  expect(issues).not.toHaveTextContent(/continue download|gallery progress/i);
  fireEvent.click(
    within(issues).getByRole("button", { name: "Retry cover download" }),
  );
  expect(
    await within(issues).findByText("Cover download requested."),
  ).toBeVisible();
  expect(retryCover).toHaveBeenCalledOnce();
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

it("batches bursts into a refresh of both views, and reconciles both on reconnect", async () => {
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
  let coverRecovered = false;
  let providerState = "waiting_http_slot";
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
            stages: [
              {
                name: "matching",
                pending: 1,
                errors: 1,
                current_errors: 1,
                manual: 2,
                current_manual: 2,
                workload: {
                  active: 3,
                  ready: 4,
                  waiting_dependency: 5,
                  delayed: 0,
                  blocked: 2,
                  failed: 2,
                  partial: true,
                },
              },
              {
                name: "grouping",
                pending: 0,
                errors: 0,
                current_errors: 1,
                manual: 0,
                workload: {
                  active: 6,
                  ready: 0,
                  waiting_dependency: 0,
                  delayed: 0,
                  blocked: 0,
                  failed: 0,
                },
              },
              {
                name: "publication",
                pending: 8,
                errors: 1,
                ...(coverRecovered
                  ? { current_errors: 0, current_manual: 1 }
                  : {}),
                manual: 2,
                artwork_failures: [
                  {
                    reason: "automatic_album_cover_unavailable",
                    release_id: "25713319-c3de-4890-927a-61a7ecf52971",
                  },
                ],
                lyrics_failures: [
                  {
                    reason: "automatic_album_lyrics_unavailable",
                    release_id: "b5a61a37-9cfd-4c12-9955-a4a0b69999ad",
                  },
                ],
                lyrics_failures_truncated: true,
                manual_failures: [
                  {
                    reason: "automatic_album_manual_source_required",
                    release_id: "b5a61a37-9cfd-4c12-9955-a4a0b69999ad",
                    position_id: "849b68e1-cb3f-4f20-8787-364a9e31edda",
                  },
                  {
                    reason: "automatic_album_manual_lyrics_required",
                    release_id: "b5a61a37-9cfd-4c12-9955-a4a0b69999ad",
                    position_id: "94297c19-8754-48cc-8b5a-b28e15ed6ae7",
                  },
                ],
                manual_failures_truncated: true,
              },
            ],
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
  expect(
    await pipeline.findByText("Waiting for an HTTP slot"),
  ).toBeInTheDocument();
  expect(pipeline.getByText("2 / 4 in use")).toBeInTheDocument();
  expect(pipeline.getByText("Music folder")).toBeInTheDocument();
  for (const label of [
    "3 active",
    "4 ready",
    "5 waiting for dependencies",
    "2 blocked",
    "2 failed",
    "Partial counts",
  ]) {
    expect(pipeline.getByText(label)).toBeVisible();
  }
  expect(pipeline.queryByText("Recorded pending: 1")).not.toBeInTheDocument();
  const matchingStage = pipeline.getByText("2 failed").closest("li");
  expect(matchingStage).not.toHaveTextContent(/1 error|0 delayed/);
  expect(matchingStage).toHaveTextContent("Unresolved errors: 1");
  const groupingStage = pipeline.getByText("0 delayed").closest("li");
  expect(groupingStage).toHaveTextContent("6 active");
  expect(groupingStage).toHaveTextContent("0 failed");
  expect(groupingStage).toHaveTextContent("Unresolved errors: 1");
  expect(groupingStage).not.toHaveTextContent("Partial counts");
  const publicationStage = pipeline
    .getByText("Current workload unknown")
    .closest("li");
  expect(publicationStage).toHaveTextContent("Recorded pending: 8");
  expect(publicationStage).not.toHaveTextContent("0 active");
  expect(matchingStage).toHaveTextContent("Manual decisions needed: 2");
  expect(publicationStage).toHaveTextContent("Unresolved error count unknown");
  expect(publicationStage).toHaveTextContent("Recorded errors: 1");
  expect(publicationStage).toHaveTextContent("Manual decision count unknown");
  expect(publicationStage).toHaveTextContent("Recorded manual decisions: 2");
  expect(
    pipeline.getByText(
      "Automatic publication could not prepare the album cover.",
    ),
  ).toBeInTheDocument();
  expect(
    pipeline.getByText("Update its artwork, then publish manually."),
  ).toBeInTheDocument();
  expect(
    pipeline.getByRole("link", { name: "Open release 25713319…" }),
  ).toHaveAttribute(
    "href",
    "#/library/releases/25713319-c3de-4890-927a-61a7ecf52971",
  );
  expect(
    pipeline.getByText(
      "Automatic publication could not load synced lyrics from LRCLIB.",
    ),
  ).toBeInTheDocument();
  expect(
    pipeline.getByText(
      "Open the release, review the affected tracks’ lyrics, then publish manually.",
    ),
  ).toBeInTheDocument();
  expect(
    pipeline.getByRole("link", { name: "Open release b5a61a37…" }),
  ).toHaveAttribute(
    "href",
    "#/library/releases/b5a61a37-9cfd-4c12-9955-a4a0b69999ad",
  );
  expect(
    pipeline.getByText("Additional releases had lyrics failures."),
  ).toBeInTheDocument();
  expect(
    pipeline.getByText("A usable source or audio stream had to be selected."),
  ).toBeInTheDocument();
  expect(pipeline.getByText("The lyrics needed review.")).toBeInTheDocument();
  expect(pipeline.getByText("Track 849b68e1…")).toHaveAttribute(
    "title",
    "849b68e1-cb3f-4f20-8787-364a9e31edda",
  );
  expect(pipeline.getByText("Track 94297c19…")).toHaveAttribute(
    "title",
    "94297c19-8754-48cc-8b5a-b28e15ed6ae7",
  );
  expect(pipeline.queryByRole("link", { name: /track/i })).toBeNull();
  expect(pipeline.getByText("More tracks were recorded.")).toBeVisible();
  expect(pipelineReads).toBe(1);
  expect(visiblePages).toHaveLength(1);

  const [stream] = streams;
  if (!stream) throw new Error("Missing operations SSE connection.");
  act(() => stream.dispatchEvent(new Event("open")));
  await waitFor(() => {
    expect(visiblePages).toHaveLength(2);
    expect(pipelineReads).toBe(2);
  });

  providerState = "processing_response";
  act(() => {
    for (let i = 0; i < 10; i += 1) {
      stream.dispatchEvent(new Event("pipeline-changed"));
    }
  });
  expect(await pipeline.findByText("Processing response")).toBeInTheDocument();
  expect(pipelineReads).toBe(3);
  await waitFor(() => expect(visiblePages).toHaveLength(3));

  const query = screen.getByRole("searchbox", { name: "Search operations" });
  fireEvent.change(query, { target: { value: "source" } });
  await waitFor(() => expect(visiblePages).toHaveLength(4));
  target = "Changed source";
  act(() => {
    for (let i = 0; i < 10; i += 1) {
      stream.dispatchEvent(new Event("operation-changed"));
    }
  });
  expect(await screen.findByText("Changed source")).toBeInTheDocument();
  expect(visiblePages).toHaveLength(5);
  await waitFor(() => expect(pipelineReads).toBe(4));

  pipelineUnavailable = true;
  act(() => stream.dispatchEvent(new Event("pipeline-changed")));
  expect(
    await pipeline.findByText("Could not load pipeline state."),
  ).toBeInTheDocument();
  expect(pipeline.queryByText("Processing response")).not.toBeInTheDocument();
  expect(pipelineReads).toBe(5);
  await waitFor(() => expect(visiblePages).toHaveLength(6));

  act(() => stream.dispatchEvent(new Event("error")));
  target = "Reconnected source";
  pipelineUnavailable = false;
  act(() => stream.dispatchEvent(new Event("open")));
  expect(await screen.findByText("Reconnected source")).toBeInTheDocument();
  expect(await pipeline.findByText("Processing response")).toBeInTheDocument();
  expect(pipelineReads).toBe(6);
  expect(visiblePages).toHaveLength(7);
  expect(
    visiblePages.slice(3).map((page) => page.searchParams.get("q")),
  ).toEqual(["source", "source", "source", "source"]);
  expect(query).toHaveValue("source");
  expect(client.getQueryData(historicalPage)).toBe(cachedPage);
  expect(streams).toHaveLength(1);
  coverRecovered = true;
  act(() =>
    stream.dispatchEvent(
      new MessageEvent("data-changed", {
        data: JSON.stringify({ scope: "library-release" }),
      }),
    ),
  );
  await waitFor(() => {
    expect(
      pipeline.queryByRole("link", { name: "Open release 25713319…" }),
    ).not.toBeInTheDocument();
    expect(visiblePages).toHaveLength(8);
  });
  const updatedPublication = pipeline
    .getByText("Manual decisions needed: 1")
    .closest("li");
  expect(updatedPublication).toHaveTextContent(
    "Recorded manual decisions (not current status)",
  );
  expect(updatedPublication).toHaveTextContent("Track 849b68e1…");
  expect(updatedPublication).toHaveTextContent("Track 94297c19…");
  expect(pipeline.queryByRole("link", { name: /track/i })).toBeNull();
  view.unmount();
});

it("refreshes proven completion of the same attempt from an SSE wake and matches a fresh load", async () => {
  const stream = new EventTarget();
  vi.stubGlobal(
    "EventSource",
    class {
      addEventListener = stream.addEventListener.bind(stream);
      removeEventListener = stream.removeEventListener.bind(stream);
      close() {}
    },
  );
  const output = "2026-12-08T14:10:30+02:00";
  const completion = "2026-12-08T12:15:00Z";
  let published = false;
  let completed = false;
  server.use(
    http.get("/api/operations/pipeline", () =>
      HttpResponse.json({
        pools: [
          {
            name: "provider-cover-art-archive",
            busy: 1,
            limit: 1,
            ready: 0,
            running: [{ kind: "library_edition_artwork_v1" }],
          },
        ],
        subprocesses: { busy: 0, limit: 1 },
        runs: [
          {
            scan_id: "same-scan",
            target: "Music folder",
            attempt: 2,
            finished_at: "2026-12-08T12:05:00Z",
            automatic_completed_at: completed ? completion : undefined,
            last_output_generated_at: published ? output : undefined,
            stages: [
              {
                name: "matching",
                pending: 0,
                errors: 9,
                current_errors: 2,
                manual: 8,
                current_manual: 3,
                workload: {
                  active: 0,
                  ready: 0,
                  blocked: 0,
                  delayed: 0,
                  failed: 0,
                  waiting_dependency: 0,
                },
              },
              { name: "publication", pending: 0, errors: 5, manual: 1 },
            ],
          },
        ],
      }),
    ),
  );

  const view = renderScreen();
  const runList = () => screen.getByRole("list", { name: "Scan runs" });
  const runs = within(await screen.findByRole("list", { name: "Scan runs" }));
  expect(runs.getByText("Automatic completion not confirmed")).toBeVisible();
  expect(runs.queryByText(/Last confirmed new file generation/)).toBeNull();

  published = true;
  act(() => stream.dispatchEvent(new Event("pipeline-changed")));
  expect(
    await runs.findByText(/Last confirmed new file generation/),
  ).toBeVisible();
  expect(runs.getByText("12:10:30 UTC", { exact: false })).toHaveAttribute(
    "dateTime",
    output,
  );
  expect(runs.getByText("Automatic completion not confirmed")).toBeVisible();

  completed = true;
  act(() => stream.dispatchEvent(new Event("pipeline-changed")));
  expect(await runs.findByText(/Automatic processing finished/)).toBeVisible();
  expect(runs.getByText("12:15:00 UTC", { exact: false })).toHaveAttribute(
    "dateTime",
    completion,
  );
  expect(runs.getByText("Attempt 2", { exact: false })).toBeVisible();
  expect(runs.getByText("Unresolved errors: 2")).toBeVisible();
  expect(runs.getByText("Manual decisions needed: 3")).toBeVisible();
  expect(runs.getByText("Unresolved error count unknown")).toBeVisible();
  expect(runs.getByText("Recorded errors: 5")).toBeVisible();
  expect(runs.getByText("Recorded manual decisions: 1")).toBeVisible();
  expect(runs.queryByText(/^[1-9]\d* active$/)).toBeNull();
  expect(
    screen.getByRole("row", { name: /^Cover Art Archive requests/ }),
  ).toHaveTextContent("Edition artwork");
  expect(runList()).not.toHaveTextContent("Edition artwork");

  const liveRun = runList().textContent;
  view.unmount();
  renderScreen();
  expect(
    (await screen.findByRole("list", { name: "Scan runs" })).textContent,
  ).toBe(liveRun);
});

it("does not copy completion or the last file generation to a retried attempt or restore a stale response", async () => {
  const stream = new EventTarget();
  vi.stubGlobal(
    "EventSource",
    class {
      addEventListener = stream.addEventListener.bind(stream);
      removeEventListener = stream.removeEventListener.bind(stream);
      close() {}
    },
  );
  const staleStarted = deferred();
  const staleResponse = deferred();
  const completedRun = {
    scan_id: "retry-scan",
    attempt: 1,
    target: "Music folder",
    automatic_completed_at: "2026-12-08T12:15:00Z",
    last_output_generated_at: "2026-12-08T12:10:00Z",
    stages: [],
  };
  const failedScan = {
    id: completedRun.scan_id,
    kind: "scan_source",
    state: "failed",
    stage: "scan_files",
    target_label: "Music folder",
    bytes_completed: 0,
    created_at: "2026-12-08T12:00:00Z",
    updated_at: "2026-12-08T12:15:00Z",
  };
  let retried = false;
  let holdNextRead = false;
  let staleSignal: AbortSignal | undefined;
  server.use(
    http.get("/api/operations/current", () =>
      HttpResponse.json({
        operations: retried ? [] : [failedScan],
        total: retried ? 0 : 1,
      }),
    ),
    http.get("/api/operations/pipeline", async ({ request }) => {
      if (holdNextRead) {
        holdNextRead = false;
        staleSignal = request.signal;
        staleStarted.resolve();
        await staleResponse.promise;
        return HttpResponse.json({ runs: [completedRun] });
      }
      return HttpResponse.json({
        runs: retried
          ? [
              { scan_id: completedRun.scan_id, attempt: 2, stages: [] },
              completedRun,
            ]
          : [completedRun],
      });
    }),
    http.post("/api/operations/retry-scan/retry", () => {
      retried = true;
      return HttpResponse.json({
        ...failedScan,
        state: "queued",
        stage: "queued",
      });
    }),
  );
  renderScreen();
  const runs = within(await screen.findByRole("list", { name: "Scan runs" }));
  expect(runs.getByText(/Last confirmed new file generation/)).toBeVisible();

  holdNextRead = true;
  act(() => stream.dispatchEvent(new Event("pipeline-changed")));
  await staleStarted.promise;
  try {
    fireEvent.click(await screen.findByRole("button", { name: "Retry" }));
    const newAttempt = (await runs.findByText(/Attempt 2/)).closest("li");
    const oldAttempt = runs.getByText(/Attempt 1/).closest("li");
    expect(newAttempt).toHaveTextContent("Automatic completion not confirmed");
    expect(newAttempt).not.toHaveTextContent(
      /Automatic processing finished|Last confirmed new file generation/,
    );
    expect(oldAttempt).toHaveTextContent("Automatic processing finished");
    expect(oldAttempt).toHaveTextContent("Last confirmed new file generation");
    expect(staleSignal?.aborted).toBe(true);
  } finally {
    staleResponse.resolve();
  }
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
        issue_count: 2,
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
  expect(screen.getByText(/Unresolved issues: 2/)).toBeInTheDocument();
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
  expect(screen.getByText(/Unresolved issues: 2/)).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Close" }));

  fireEvent.click(within(row).getByRole("button", { name: "Retry" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "List temporarily unavailable",
  );
  expect(
    screen.queryByRole("link", { name: "Music library" }),
  ).not.toBeInTheDocument();
  expect(screen.getByText("Archive")).toBeInTheDocument();
  expect(screen.getByText(/Unresolved issues: 1/)).toBeInTheDocument();
  expect(screen.getByText(/Retry accepted/)).toBeInTheDocument();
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

it("keeps an unprojected running retry unconfirmed until the authoritative refresh", async () => {
  const refreshed = deferred();
  let reads = 0;
  const operation = {
    id: "failed-id",
    kind: "scan_source",
    state: "failed",
    stage: "scan_files",
    bytes_completed: 0,
    target_label: "Music library",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:01:00Z",
  };
  server.use(
    http.get("/api/operations/current", async () => {
      reads += 1;
      if (reads === 1) {
        return HttpResponse.json({
          operations: [
            {
              ...operation,
              safe_error: "Previous scan could not access the source.",
              delivery_reason: "permission_denied",
              river_attempt: 5,
              delivery_diagnostic: {
                reference: "d1_124f6ad549cb1a87488ebcfae58b7030",
                os_code: 13,
              },
            },
          ],
          total: 1,
        });
      }
      await refreshed.promise;
      return HttpResponse.json({
        operations: [
          { ...operation, state: "running", display_state: "running" },
        ],
        total: 1,
      });
    }),
    http.post("/api/operations/failed-id/retry", () =>
      HttpResponse.json({
        ...operation,
        state: "running",
        updated_at: "2026-01-01T00:02:00Z",
      }),
    ),
  );

  renderScreen();
  fireEvent.click(await screen.findByRole("button", { name: "Retry" }));
  await waitFor(() =>
    expect(
      screen.getByRole("row", { name: /Music library/ }),
    ).toHaveTextContent("Execution unconfirmed"),
  );
  expect(
    screen.getByRole("row", { name: /Music library/ }),
  ).not.toHaveTextContent("Running");
  fireEvent.click(screen.getByRole("button", { name: "Details" }));
  const details = screen.getByRole("dialog");
  expect(details).not.toHaveTextContent(/Previous scan|River attempt|EACCES/i);
  fireEvent.click(within(details).getByRole("button", { name: "Close" }));

  refreshed.resolve();
  await waitFor(() =>
    expect(
      screen.getByRole("row", { name: /Music library/ }),
    ).toHaveTextContent("Running"),
  );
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

it("does not resurrect a dismissed diagnostic from a list that failed during dismissal", async () => {
  const finishDismissal = deferred();
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  let dismissing = false;
  const failedTool = {
    id: "dismissed-tool",
    kind: "install",
    state: "failed",
    stage: "download",
    bytes_completed: 0,
    target_label: "FFmpeg 7.1",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:01:00Z",
    delivery_reason: "http_status",
    delivery_http_status: 503,
    operation_attempt: 2,
    river_attempt: 3,
  };
  server.use(
    http.get("/api/operations/current", () =>
      dismissing
        ? HttpResponse.json({ detail: "List unavailable" }, { status: 500 })
        : HttpResponse.json({
            operations: [
              failedTool,
              {
                ...failedTool,
                id: "other-tool",
                target_label: "fpcalc 1.5",
                delivery_http_status: 429,
              },
            ],
            issue_count: 2,
            total: 2,
          }),
    ),
    http.delete("/api/operations/dismissed-tool", async () => {
      dismissing = true;
      await finishDismissal.promise;
      return new HttpResponse(null, { status: 204 });
    }),
  );
  renderScreen(false, client);
  try {
    const row = await screen.findByRole("row", { name: /FFmpeg 7\.1/i });
    fireEvent.click(
      within(row).getByRole("button", { name: "Actions: FFmpeg 7.1" }),
    );
    fireEvent.click(await screen.findByRole("menuitem", { name: "Dismiss" }));
    await waitFor(() => expect(dismissing).toBe(true));
    await act(async () => {
      await client.invalidateQueries({
        queryKey: getListCurrentOperationsQueryKey(),
      });
    });
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "List unavailable",
    );
    expect(row).toBeVisible();
    finishDismissal.resolve();
    expect(await screen.findByText("Operation dismissed.")).toBeVisible();
    expect(row).not.toBeInTheDocument();
    expect(screen.getByText(/Unresolved issues: 1/)).toBeVisible();
    expect(screen.getByRole("row", { name: /fpcalc 1\.5/i })).toBeVisible();
  } finally {
    finishDismissal.resolve();
  }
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
