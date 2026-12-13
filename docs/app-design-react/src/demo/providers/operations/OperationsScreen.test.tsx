import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { libraryPositionHref } from "../../../ui/features/library/libraryDetailRoute";
import {
  type OperationsReadRequest,
  OperationsScreenView,
} from "../../../ui/features/operations/OperationsScreenView";
import { queuedOperationFixtures } from "../../fixtures/operationsQueueFixtures";
import { I18nProvider } from "../demoPreferences";
import { originalReleases } from "../library/catalogData";
import type { DeletionOperation } from "../library/DeletionRequest";
import type { SetupToolMove } from "../setup/useSetupToolDownloadsDemoProvider";
import { useDemoOperationsModel } from "./OperationsScreen";
import { useOperationsDemoProvider } from "./useOperationsDemoProvider";

// Fixture clock intervals: test each visible stage, not a provider export.
const demoOperationStartDelayMs = 400;
const demoOperationSettleDelayMs = 800;
const demoPipelineLoadingDelayMs = 250;
const demoPipelineStepDelayMs = 1200;

beforeEach(() => {
  window.localStorage.setItem("music-design-v2-language", "en");
  window.location.hash = "#/operations";
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
  window.location.hash = "";
});

function fixturePositionHref(positionId: string) {
  const release = originalReleases.find((item) =>
    item.tracks.some((track) => track.id === positionId),
  );
  return release ? libraryPositionHref(release.id, positionId) : undefined;
}

function OperationsHarness({
  queue,
  toolMoves,
  positionHrefForTrack = fixturePositionHref,
  ...props
}: Parameters<typeof useOperationsDemoProvider>[0] & {
  queue?: typeof queuedOperationFixtures;
  toolMoves?: SetupToolMove[];
  positionHrefForTrack?: (positionId: string) => string | undefined;
}) {
  const provider = useOperationsDemoProvider(props);
  function useModel(request: OperationsReadRequest) {
    return useDemoOperationsModel(
      {
        deletions: props.deletions,
        positionHrefForTrack,
        provider,
        queue,
        toolMoves,
      },
      request,
    );
  }
  return <OperationsScreenView useModel={useModel} />;
}

function advance(delay: number) {
  act(() => {
    vi.advanceTimersByTime(delay);
  });
}

function syncLocation() {
  act(() => window.dispatchEvent(new HashChangeEvent("hashchange")));
}

it("shows permission evidence only for the failed execution, then removes the successful retry", () => {
  window.location.hash = "#/operations?status=all";
  render(
    <I18nProvider>
      <OperationsHarness
        deletions={[]}
        queue={[]}
        settleDeletion={() => "completed"}
        recover={() => false}
        initialState={{ signals: "failed", recovery: "succeeded" }}
      />
    </I18nProvider>,
  );
  const row = screen.getByRole("row", { name: /Signals/ });
  fireEvent.click(within(row).getByRole("button", { name: "Details" }));
  const failureDetails = screen.getByRole("dialog");
  fireEvent.click(within(failureDetails).getByText("Execution details"));
  expect(failureDetails).toHaveTextContent("EACCES");
  expect(failureDetails).toHaveTextContent(/writer marker/i);
  expect(failureDetails).toHaveTextContent("55P03");
  expect(failureDetails).not.toHaveTextContent(/previous publication/i);
  expect(failureDetails).toHaveTextContent(/check write permissions/i);
  expect(
    within(failureDetails).getByRole("link", { name: /settings/i }),
  ).toHaveAttribute("href", "#/settings");
  fireEvent.click(
    within(failureDetails).getByRole("button", { name: "Retry" }),
  );
  expect(screen.queryByText(/EACCES/)).not.toBeInTheDocument();
  expect(screen.queryByText(/55P03/)).not.toBeInTheDocument();
  advance(demoOperationStartDelayMs);
  expect(row).toHaveTextContent("Running");
  advance(demoOperationSettleDelayMs);
  expect(row).not.toBeInTheDocument();
});

it("shows the demonstrated mandatory search retry without a made-up HTTP status or duration", () => {
  render(
    <I18nProvider>
      <OperationsHarness
        deletions={[]}
        queue={[]}
        settleDeletion={() => "completed"}
        recover={() => false}
        initialState={{ signals: "succeeded", recovery: "succeeded" }}
      />
    </I18nProvider>,
  );
  advance(demoPipelineLoadingDelayMs);
  advance(demoPipelineStepDelayMs);
  advance(demoPipelineStepDelayMs);
  const row = screen.getByRole("row", { name: /Kultur Shock/ });
  expect(row).toHaveTextContent("Waiting for retry");
  fireEvent.click(within(row).getByRole("button", { name: "Details" }));
  const dialog = screen.getByRole("dialog");
  fireEvent.click(within(dialog).getByText("Execution details"));
  expect(dialog).toHaveTextContent(
    /MusicBrainz artist search required for matching timed out/i,
  );
  expect(dialog).toHaveTextContent(/(?:1\s*\/\s*3|1 of 3)/i);
  expect(dialog).toHaveTextContent(/retry scheduled for/i);
  expect(dialog).not.toHaveTextContent(/HTTP \d{3}|60\s*s(ec)?\b/i);
  expect(within(dialog).queryByRole("button", { name: "Retry" })).toBeNull();
  advance(demoPipelineStepDelayMs);
  expect(row).not.toBeInTheDocument();
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});

it("settles removal automatically and keeps failed attempts retryable until completion", () => {
  const track = originalReleases
    .flatMap((release) => release.tracks)
    .find((item) => item.published);
  if (!track?.published) throw new Error("Missing publication fixture");
  const operation: DeletionOperation = {
    kind: "publication",
    target: track.title,
    scope: "confirmed publication",
    publications: 1,
    paths: [track.published.path],
    libraryTrackIds: [track.id],
  };
  const settleDeletion = vi
    .fn()
    .mockReturnValueOnce("retry")
    .mockReturnValueOnce("conflict")
    .mockReturnValueOnce("completed");
  const dismissDeletion = vi.fn();
  render(
    <I18nProvider>
      <OperationsHarness
        deletions={[operation]}
        queue={[]}
        settleDeletion={settleDeletion}
        dismissDeletion={dismissDeletion}
        recover={() => false}
        initialState={{ signals: "succeeded", recovery: "succeeded" }}
      />
    </I18nProvider>,
  );

  expect(screen.queryByText(track.title)).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: /status/i }));
  fireEvent.click(screen.getByRole("option", { name: /^All$/ }));
  syncLocation();
  fireEvent.click(screen.getByRole("button", { name: /kind/i }));
  fireEvent.click(screen.getByRole("option", { name: "Removal" }));
  syncLocation();
  expect(screen.getByText(track.title)).toBeVisible();
  expect(screen.queryByRole("button", { name: "Complete removal" })).toBeNull();

  advance(demoOperationStartDelayMs);
  expect(
    within(screen.getByRole("grid", { name: "Current operations" })).getByText(
      "Running",
    ),
  ).toBeVisible();
  expect(screen.queryByRole("button", { name: "Complete removal" })).toBeNull();
  expect(settleDeletion).not.toHaveBeenCalled();

  advance(demoOperationSettleDelayMs);
  expect(settleDeletion).toHaveBeenCalledTimes(1);
  expect(settleDeletion).toHaveBeenNthCalledWith(1, operation);
  const removalError =
    "Removal is incomplete. Retry to verify the managed path and finish removal; an unavailable path is not treated as an absent file.";
  expect(screen.getByRole("status")).toHaveTextContent(removalError);
  const grid = screen.getByRole("grid", { name: "Current operations" });
  const failedRow = within(grid)
    .getByRole("link", { name: track.title })
    .closest("tr");
  if (!failedRow) throw new Error("Missing failed operation row");
  expect(within(failedRow).getByText("Removal is still pending")).toBeVisible();
  expect(within(failedRow).queryByText(removalError)).toBeNull();

  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(screen.getByText(track.title)).toBeVisible();
  expect(screen.queryByRole("button", { name: "Complete removal" })).toBeNull();
  advance(demoOperationStartDelayMs);
  expect(
    within(screen.getByRole("grid", { name: "Current operations" })).getByText(
      "Running",
    ),
  ).toBeVisible();
  advance(demoOperationSettleDelayMs);
  expect(settleDeletion).toHaveBeenCalledTimes(2);
  expect(settleDeletion).toHaveBeenNthCalledWith(2, operation);
  expect(screen.getByText("Path conflict · review required")).toBeVisible();
  expect(screen.getByRole("status")).toHaveTextContent(
    "The file changed or the managed path is occupied by another file or publication. It was not touched; review the publication before retrying.",
  );

  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  advance(demoOperationStartDelayMs);
  advance(demoOperationSettleDelayMs);
  expect(settleDeletion).toHaveBeenCalledTimes(3);
  expect(settleDeletion).toHaveBeenNthCalledWith(3, operation);
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  expect(
    screen.getByText("The confirmed removal scope was completed."),
  ).toBeVisible();
  expect(dismissDeletion).not.toHaveBeenCalled();
});

it("links a runtime publication target by its own release and position", () => {
  render(
    <I18nProvider>
      <OperationsHarness
        deletions={[]}
        publicationJobs={[
          {
            id: "runtime-job",
            releaseId: "runtime-release",
            positionId: "runtime-position",
            title: "Runtime target",
            createdAt: 0,
          },
        ]}
        queue={[]}
        settleDeletion={() => "completed"}
        recover={() => false}
        initialState={{ signals: "succeeded", recovery: "succeeded" }}
      />
    </I18nProvider>,
  );
  fireEvent.click(screen.getByRole("button", { name: /status/i }));
  fireEvent.click(screen.getByRole("option", { name: "Queued" }));
  syncLocation();
  expect(screen.getByRole("link", { name: "Runtime target" })).toHaveAttribute(
    "href",
    "#/library/releases/runtime-release/positions/runtime-position",
  );
});

it("sorts the whole filtered queue before pagination and returns to page one", () => {
  render(
    <I18nProvider>
      <OperationsHarness
        deletions={[]}
        settleDeletion={() => "completed"}
        dismissDeletion={vi.fn()}
        recover={() => false}
        initialState={{ signals: "succeeded", recovery: "succeeded" }}
      />
    </I18nProvider>,
  );
  fireEvent.click(screen.getByRole("button", { name: /status/i }));
  fireEvent.click(screen.getByRole("option", { name: "Queued" }));
  syncLocation();
  const grid = screen.getByRole("grid", { name: "Current operations" });
  const created = within(grid).getByRole("columnheader", { name: "Created" });
  expect(created).toHaveAttribute("aria-sort", "descending");
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  syncLocation();
  expect(window.location.hash).toBe("#/operations?status=queued&offset=50");
  expect(screen.getByText("51–100 of 2,400")).toBeVisible();
  fireEvent.click(created);
  syncLocation();
  expect(created).toHaveAttribute("aria-sort", "ascending");
  expect(screen.getByText("1–50 of 2,400")).toBeVisible();
  const oldest = queuedOperationFixtures.at(-1);
  if (!oldest) throw new Error("Missing queue fixture");
  const first = within(grid).getAllByRole("row")[1];
  expect(first).toHaveTextContent(oldest.target);
  expect(first).toHaveTextContent(
    new Date(oldest.createdAt).toLocaleString("en"),
  );
});

it("sorts by the translated operation name before selecting a page", () => {
  window.localStorage.setItem("music-design-v2-language", "ru");
  window.history.replaceState(
    null,
    "",
    "#/operations?status=queued&sort=operation&direction=asc",
  );
  const queue = [
    ...Array.from({ length: 50 }, (_, index) => ({
      id: `removed-${index}`,
      kind: "removal" as const,
      operation: "removeLibrary" as const,
      target: `Удаление ${index}`,
      createdAt: index + 1,
    })),
    {
      id: "publication",
      kind: "publication" as const,
      operation: "publishTrack" as const,
      target: "Дальний трек",
      createdAt: 0,
    },
  ];
  render(
    <I18nProvider>
      <OperationsHarness
        deletions={[]}
        queue={queue}
        settleDeletion={() => "completed"}
        recover={() => false}
        initialState={{ signals: "succeeded", recovery: "succeeded" }}
      />
    </I18nProvider>,
  );
  const grid = screen.getByRole("grid", { name: "Текущие операции" });
  const first = within(grid).getAllByRole("row")[1];
  // «Публикация трека» sorts before «Удаление медиатеки», even though the
  // publication is outside the first page by date and input order.
  expect(first).toHaveTextContent("Дальний трек");
  expect(first).toHaveTextContent("Публикация трека");
});

it("searches the localized fallback target even when it is off the current page", () => {
  window.localStorage.setItem("music-design-v2-language", "ru");
  window.history.replaceState(null, "", "#/operations?status=queued");
  render(
    <I18nProvider>
      <OperationsHarness
        deletions={[]}
        queue={queuedOperationFixtures.slice(0, 51)}
        toolMoves={[
          {
            id: "move",
            status: "queued",
            createdAt: 0,
            plan: {
              sourceDirectory: "/tools",
              path: "/new-tools",
              removeOld: false,
              token: "move",
            },
          },
        ]}
        settleDeletion={() => "completed"}
        recover={() => false}
        initialState={{ signals: "succeeded", recovery: "succeeded" }}
      />
    </I18nProvider>,
  );

  expect(screen.queryByText("Папка инструментов")).not.toBeInTheDocument();
  fireEvent.change(screen.getByRole("searchbox", { name: "Поиск операций" }), {
    target: { value: " ПАПКА ИНСТРУМЕНТОВ " },
  });
  expect(screen.getByText("Папка инструментов")).toBeVisible();
  expect(screen.getByText("1–1 из 1")).toBeVisible();
});

it("clamps an out-of-range hash and resets search and filters without changing sort", () => {
  window.history.replaceState(
    null,
    "",
    "#/operations?status=queued&kind=publication&sort=target&direction=asc&offset=100",
  );
  const fixture = queuedOperationFixtures.find(
    (row) => row.kind === "publication",
  );
  if (!fixture) throw new Error("Missing publication fixture");
  render(
    <I18nProvider>
      <OperationsHarness
        deletions={[]}
        queue={[fixture]}
        settleDeletion={() => "completed"}
        recover={() => false}
        initialState={{ signals: "succeeded", recovery: "succeeded" }}
      />
    </I18nProvider>,
  );

  expect(screen.getByText("1–1 of 1")).toBeVisible();
  const filtered =
    "#/operations?status=queued&kind=publication&sort=target&direction=asc";
  expect(window.location.hash).toBe(filtered);
  syncLocation();

  const query = screen.getByRole("searchbox", { name: "Search operations" });
  fireEvent.change(query, {
    target: { value: ` ${fixture.target.toUpperCase()} ` },
  });
  expect(screen.getByText("1–1 of 1")).toBeVisible();
  expect(window.location.hash).toBe(filtered);
  fireEvent.click(screen.getByRole("button", { name: "Reset all" }));
  syncLocation();
  expect(query).toHaveValue("");
  expect(window.location.hash).toBe("#/operations?sort=target&direction=asc");
});

it("keeps a requested page until the host can report an authoritative total", () => {
  const requested = "#/operations?offset=100";
  window.history.replaceState(null, "", requested);

  const read = ({ location }: OperationsReadRequest, canClamp: boolean) => ({
    locale: "en" as const,
    rows: [],
    page: { offset: location.offset, total: canClamp ? 72 : 0, canClamp },
  });
  const { rerender } = render(
    <OperationsScreenView useModel={(request) => read(request, false)} />,
  );
  expect(window.location.hash).toBe(requested);

  rerender(
    <OperationsScreenView useModel={(request) => read(request, true)} />,
  );
  expect(window.location.hash).toBe("#/operations?offset=50");
});

it("keeps a committed dismissal's focus result through the semantic screen model", async () => {
  vi.useRealTimers();
  let settle!: (result: "removed") => void;
  const dismiss = vi.fn(
    () =>
      new Promise<"removed">((resolve) => {
        settle = resolve;
      }),
  );
  render(
    <OperationsScreenView
      useModel={() => ({
        locale: "en",
        rows: [
          {
            id: "move",
            kind: "move_tools_root",
            state: "failed",
            actions: [{ kind: "dismiss", onPress: dismiss }],
          },
        ],
        page: { offset: 0, total: 1, canClamp: true },
      })}
    />,
  );

  const trigger = screen.getByRole("button", { name: "Actions: Tools folder" });
  fireEvent.click(trigger);
  fireEvent.click(screen.getByRole("menuitem", { name: "Dismiss" }));
  await waitFor(() => expect(dismiss).toHaveBeenCalledOnce());
  expect(trigger).toHaveFocus();

  await act(async () => settle("removed"));
  expect(
    screen.getByRole("heading", { name: "Current operations", level: 1 }),
  ).toHaveFocus();
});

it("shows the background pipeline loading and advancing through live queue and run states", () => {
  render(
    <I18nProvider>
      <OperationsHarness
        deletions={[]}
        queue={[]}
        settleDeletion={() => "completed"}
        recover={() => false}
        initialState={{ signals: "succeeded", recovery: "succeeded" }}
      />
    </I18nProvider>,
  );

  const region = screen.getByRole("region", {
    name: "Background pipeline",
  });
  expect(within(region).getByText("Loading pipeline state…")).toBeVisible();

  advance(demoPipelineLoadingDelayMs);
  const queues = within(region).getByRole("table", { name: "Queues" });
  const scanPool = within(queues).getByRole("row", { name: /^Source scan/ });
  expect(scanPool).toHaveTextContent("1 / 4 busy");
  expect(scanPool).toHaveTextContent("2 ready");
  expect(scanPool).toHaveTextContent("5f1c2b7a…");

  const musicBrainzPool = within(queues).getByRole("row", {
    name: /^MusicBrainz requests/,
  });
  expect(musicBrainzPool).toHaveTextContent("Waiting for an HTTP slot");
  expect(musicBrainzPool).toHaveTextContent("6a3c8e15…");
  expect(region).toHaveTextContent("Reading cache");

  expect(region).toHaveTextContent("2 / 4 in use");
  const runs = within(region).getByRole("list", { name: "Scan runs" });
  const activeRun = within(runs).getByText("Входящие").closest("li");
  if (!activeRun) throw new Error("Missing active pipeline run");
  expect(activeRun).toHaveTextContent("Attempt 2");
  expect(activeRun).toHaveTextContent("Recorded pending: 18");
  expect(activeRun).toHaveTextContent("Current workload unknown");
  expect(activeRun).toHaveTextContent("Partial counts");
  expect(activeRun).toHaveTextContent("Automatic completion not confirmed");
  const finishedRun = within(runs)
    .getByText("Музыкальная библиотека")
    .closest("li");
  if (!finishedRun) throw new Error("Missing finished pipeline run");
  expect(finishedRun).toHaveTextContent("Automatic processing finished");
  expect(finishedRun).toHaveTextContent("Last confirmed new file generation");
  expect(finishedRun).toHaveTextContent("Unresolved errors: 1");

  advance(demoPipelineStepDelayMs);
  expect(musicBrainzPool).toHaveTextContent("HTTP request in progress");
  expect(region).toHaveTextContent("Processing response");
  expect(region).toHaveTextContent("3 / 4 in use");
  const nextActiveRun = within(runs).getByText("Входящие").closest("li");
  if (!nextActiveRun) throw new Error("Missing next pipeline run");
  expect(nextActiveRun).toHaveTextContent("Recorded pending: 9");
  expect(nextActiveRun).toHaveTextContent("Recorded errors: 1");
  expect(nextActiveRun).toHaveTextContent("1 active");
  expect(nextActiveRun).toHaveTextContent("1 blocked");
  expect(nextActiveRun).toHaveTextContent("1 failed");
  expect(nextActiveRun).toHaveTextContent("Unresolved errors: 1");
  expect(nextActiveRun).toHaveTextContent("Automatic completion not confirmed");

  advance(demoPipelineStepDelayMs);
  expect(musicBrainzPool).toHaveTextContent("Saving result");
  expect(region).toHaveTextContent("Waiting for rate limit");
  expect(region).toHaveTextContent("Retry scheduled");
  advance(demoPipelineStepDelayMs);
  const settledRun = within(runs).getByText("Входящие").closest("li");
  if (!settledRun) throw new Error("Missing settled pipeline run");
  expect(settledRun).toHaveTextContent("Automatic processing finished");
  expect(settledRun).toHaveTextContent("Manual decisions needed: 1");
  expect(settledRun).toHaveTextContent("0 active");
  expect(settledRun).not.toHaveTextContent(
    "Automatic completion not confirmed",
  );
  expect(region).toHaveTextContent("0 / 4 in use");
});

it("localizes pipeline headings, queue and stage copy and provider steps", () => {
  window.localStorage.setItem("music-design-v2-language", "ru");
  render(
    <I18nProvider>
      <OperationsHarness
        deletions={[]}
        queue={[]}
        settleDeletion={() => "completed"}
        recover={() => false}
        initialState={{ signals: "succeeded", recovery: "succeeded" }}
      />
    </I18nProvider>,
  );

  const region = screen.getByRole("region", { name: "Фоновая обработка" });
  advance(demoPipelineLoadingDelayMs);
  expect(within(region).getByText("Очереди")).toBeVisible();
  expect(within(region).getByText("Тяжёлые подпроцессы")).toBeVisible();
  expect(within(region).getByText("2 / 4 используется")).toBeVisible();
  expect(within(region).getByText("Ожидание слота HTTP")).toBeVisible();
  expect(within(region).getByText("Чтение кеша")).toBeVisible();
  expect(within(region).getByText("Прогоны сканирования")).toBeVisible();
  expect(
    within(region).getByText(/^Автоматическая обработка завершена/),
  ).toBeVisible();

  advance(demoPipelineStepDelayMs);
  expect(within(region).getByText("Выполняется HTTP-запрос")).toBeVisible();
  expect(within(region).getByText("Обработка ответа")).toBeVisible();

  advance(demoPipelineStepDelayMs);
  expect(within(region).getByText("Сохранение результата")).toBeVisible();
  expect(
    within(region).getByText("Ожидание из-за лимита частоты"),
  ).toBeVisible();
  expect(within(region).getByText("Повтор запланирован")).toBeVisible();
});
