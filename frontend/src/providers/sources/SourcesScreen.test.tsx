import "@testing-library/jest-dom/vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { HttpResponse, http } from "msw";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { getGetSourceQueryKey } from "../../api/generated/client";
import type {
  SourceLocationResponse,
  SourceRootResponse,
} from "../../api/generated/client.schemas";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { selectDirectoryPath } from "../../test/selectDirectoryPath";
import { server } from "../../test/server";
import { SourcesScreen } from "../../test/sourcesScreen";

function LocaleFixture({ children }: { children: ReactNode }) {
  const { setPreference } = useI18n();
  return (
    <>
      <button type="button" onClick={() => setPreference("en")}>
        Switch to English
      </button>
      {children}
    </>
  );
}

function root(overrides: Partial<SourceRootResponse> = {}): SourceRootResponse {
  return {
    id: "root-1",
    display_name: "Входящие",
    configured_path: "/srv/inbox",
    processing_mode: "in_place",
    status: "available",
    stale: false,
    scan_generation: 4,
    location_count: 12,
    inventory_path: "/srv/inbox",
    last_successful_scan_at: "2026-09-26T10:20:00Z",
    created_at: "2026-09-01T00:00:00Z",
    updated_at: "2026-09-26T10:20:00Z",
    ...overrides,
  };
}

const json = (roots: SourceRootResponse[]) =>
  HttpResponse.json({ sources: roots });

// The detail page lists the published inventory below the root metadata, so
// every detail fixture answers the locations request as well.
function locationsHandler(published: SourceLocationResponse[]) {
  return http.get("/api/sources/:sourceId/locations", () =>
    HttpResponse.json({ locations: published }),
  );
}

beforeEach(() => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
  window.location.hash = "";
  server.use(
    http.get("/api/operations", () => HttpResponse.json({ operations: [] })),
  );
  Object.defineProperty(HTMLDialogElement.prototype, "showModal", {
    configurable: true,
    value(this: HTMLDialogElement) {
      this.setAttribute("open", "");
      this.querySelector<HTMLElement>(
        "button:not(:disabled), input:not(:disabled)",
      )?.focus();
    },
  });
  Object.defineProperty(HTMLDialogElement.prototype, "close", {
    configurable: true,
    value(this: HTMLDialogElement) {
      this.removeAttribute("open");
      this.dispatchEvent(new Event("close"));
    },
  });
});
afterEach(() => {
  cleanup();
  window.location.hash = "";
  vi.unstubAllGlobals();
});

it("autosaves each source choice without submitting the name draft", async () => {
  localStorage.setItem("melotrove-language", "en");
  window.location.hash = "/sources/root-1";
  const path = "/srv/new inbox ";
  const newName = "Renamed source";
  const writes: unknown[] = [];
  let current = root();
  let rejectPath = true;
  let scans = 0;
  server.use(
    http.get("/api/sources/root-1", () => HttpResponse.json(current)),
    locationsHandler([]),
    http.patch("/api/sources/root-1", async ({ request }) => {
      const patch = (await request.json()) as Partial<SourceRootResponse>;
      writes.push(patch);
      if (patch.configured_path && rejectPath) {
        rejectPath = false;
        return HttpResponse.json({}, { status: 409 });
      }
      current = { ...current, ...patch };
      current.stale = current.inventory_path !== current.configured_path;
      return HttpResponse.json(current);
    }),
    http.post("/api/sources/root-1/scan", () => {
      scans += 1;
      return HttpResponse.json({}, { status: 409 });
    }),
  );
  render(
    <QueryClientProvider client={new QueryClient()}>
      <I18nProvider>
        <SourcesScreen />
      </I18nProvider>
    </QueryClientProvider>,
  );

  const settings = within(
    await screen.findByRole("region", { name: "Source settings" }),
  );
  const name = settings.getByRole("textbox", { name: "Source name" });
  const save = () => settings.getByRole("button", { name: "Save" });
  const directory = settings.getByRole("textbox", { name: "Server directory" });
  expect(
    settings.queryByRole("button", { name: "Save" }),
  ).not.toBeInTheDocument();
  fireEvent.change(name, { target: { value: ` ${newName} ` } });
  fireEvent.blur(name);
  expect(save()).toBeEnabled();
  fireEvent.click(settings.getByRole("radio", { name: "Using a work copy" }));
  const overview = within(screen.getByRole("region", { name: "Source" }));
  expect(await overview.findByText("Using a work copy")).toBeInTheDocument();
  expect(writes).toEqual([{ processing_mode: "staged" }]);

  await selectDirectoryPath("Server directory", path);
  expect(await settings.findByRole("alert")).toHaveTextContent(
    "The source is busy",
  );
  expect(directory).toHaveValue("/srv/inbox");
  expect(name).toHaveValue(` ${newName} `);
  await selectDirectoryPath("Server directory", path);
  expect(
    await overview.findByText(/This is the previous path/),
  ).toBeInTheDocument();
  expect(directory).toHaveValue(path);
  expect(name).toHaveValue(` ${newName} `);

  fireEvent.click(save());
  expect(
    await screen.findByRole("heading", { level: 1, name: newName }),
  ).toBeInTheDocument();
  expect(
    settings.queryByRole("button", { name: "Save" }),
  ).not.toBeInTheDocument();
  expect(writes).toEqual([
    { processing_mode: "staged" },
    { configured_path: path },
    { configured_path: path },
    { display_name: newName },
  ]);
  expect(scans).toBe(0);
});

it("distinguishes audio checks and preserves inventory while retrying a page", async () => {
  const file = {
    size_bytes: 42,
    mtime: "2026-09-26T10:20:00Z",
    has_result: false,
  };
  const firstPage: SourceLocationResponse[] = [
    {
      ...file,
      id: "waiting",
      relative_path: "Album/waiting.mp3",
      probe_status: "not_analyzed",
    },
    {
      ...file,
      id: "failed",
      relative_path: "Album/failed.mp3",
      probe_status: "probe_error",
      safe_error: "Could not read audio.",
    },
  ];
  const cursors: string[] = [];
  server.use(
    http.get("/api/sources/root-1", () => HttpResponse.json(root())),
    http.get("/api/sources/root-1/locations", ({ request }) => {
      const cursor = new URL(request.url).searchParams.get("cursor");
      if (!cursor)
        return HttpResponse.json({ locations: firstPage, next_cursor: "next" });
      cursors.push(cursor);
      if (cursors.length === 1) {
        return HttpResponse.json(
          { detail: "Could not read the next page." },
          { status: 503 },
        );
      }
      return HttpResponse.json({
        locations: [
          {
            ...file,
            id: "extra",
            relative_path: "Album/extra.mp3",
            probe_status: "audio",
          },
        ],
      });
    }),
  );
  window.location.hash = "/sources/root-1";
  render(
    <QueryClientProvider client={new QueryClient()}>
      <I18nProvider>
        <SourcesScreen />
      </I18nProvider>
    </QueryClientProvider>,
  );

  const waiting = await screen.findByRole("row", { name: /Album\/waiting/ });
  const failed = screen.getByRole("row", { name: /Album\/failed/ });
  expect(waiting).toHaveTextContent("Не проверено");
  expect(waiting).not.toHaveTextContent("Ошибка проверки");
  expect(failed).toHaveTextContent("Ошибка проверки");
  expect(failed).toHaveTextContent("Could not read audio.");

  const inventory = within(
    screen.getByRole("region", { name: "Файлы инвентаря" }),
  );
  fireEvent.click(inventory.getByRole("button", { name: "Показать ещё" }));
  const pageError = await inventory.findByRole("alert");
  expect(pageError).toHaveTextContent("Could not read the next page.");
  await waitFor(() => expect(pageError).toHaveFocus());
  expect(waiting).toBeVisible();
  expect(failed).toBeVisible();
  fireEvent.click(
    inventory.getByRole("button", { name: "Повторить загрузку" }),
  );
  expect(
    await inventory.findByRole("row", { name: /Album\/extra/ }),
  ).toBeVisible();
  expect(
    inventory.getAllByRole("row", { name: /Album\/waiting/ }),
  ).toHaveLength(1);
  expect(cursors).toEqual(["next", "next"]);
});

it("reads inventory only after its root resolves and cleanup only after the list resolves", async () => {
  let releaseRoot = () => {};
  const rootPending = new Promise<void>((resolve) => {
    releaseRoot = resolve;
  });
  let releaseList = () => {};
  const listPending = new Promise<void>((resolve) => {
    releaseList = resolve;
  });
  const inventoryRead = vi.fn();
  const cleanupRead = vi.fn();
  server.use(
    http.get("/api/sources", async () => {
      await listPending;
      return json([root()]);
    }),
    http.get("/api/sources/root-1", async () => {
      await rootPending;
      return HttpResponse.json(root());
    }),
    http.get("/api/sources/root-1/locations", () => {
      inventoryRead();
      return HttpResponse.json({ locations: [] });
    }),
    http.get("/api/source-analysis/artifacts/cleanup", () => {
      cleanupRead();
      return HttpResponse.json({ candidates: [], count: 0 });
    }),
  );
  window.location.hash = "/sources/root-1";
  render(
    <QueryClientProvider client={new QueryClient()}>
      <I18nProvider>
        <SourcesScreen />
      </I18nProvider>
    </QueryClientProvider>,
  );

  await screen.findByRole("heading", { level: 1 });
  expect(inventoryRead).not.toHaveBeenCalled();
  expect(cleanupRead).not.toHaveBeenCalled();
  releaseRoot();
  await waitFor(() => expect(inventoryRead).toHaveBeenCalledOnce());
  expect(cleanupRead).not.toHaveBeenCalled();

  act(() => {
    window.history.pushState(null, "", "/#/sources");
    window.dispatchEvent(new HashChangeEvent("hashchange"));
  });
  await screen.findByText("Подключённые каталоги");
  expect(cleanupRead).not.toHaveBeenCalled();
  releaseList();
  await waitFor(() => expect(cleanupRead).toHaveBeenCalledOnce());
  expect(inventoryRead).toHaveBeenCalledOnce();
});

it("confirms a batch of source paths and shows per-copy cleanup results", async () => {
  vi.stubGlobal(
    "EventSource",
    class extends EventTarget {
      close() {}
    },
  );
  const sourcePath = "music/Альбом/01. Песня.mp3";
  const artifactId = "ecb4e7c4-1d4d-481f-9cc3-3295325db30d";
  const retryPath = "other/Album/02.flac";
  const retryId = "e9094fd2-eef2-4011-b820-3124b44f51ca";
  const submitted: unknown[] = [];
  const queued = {
    id: "copy-cleanup-op",
    kind: "cleanup_source_analysis_artifacts",
    state: "queued",
    stage: "queued",
    bytes_completed: 0,
    updated_at: "2026-11-23T17:00:00Z",
    created_at: "2026-11-23T17:00:00Z",
  };
  server.use(
    http.get("/api/sources", () => json([])),
    http.get("/api/source-analysis/artifacts/cleanup", () =>
      HttpResponse.json({
        count: 2,
        candidates: [
          {
            artifact_id: artifactId,
            source_relative_path: sourcePath,
            state: "cleanup_eligible",
          },
          {
            artifact_id: retryId,
            source_relative_path: retryPath,
            state: "cleanup_failed",
          },
        ],
      }),
    ),
    http.post("/api/source-analysis/artifacts/cleanup", async ({ request }) => {
      submitted.push(await request.json());
      return HttpResponse.json(queued, { status: 202 });
    }),
    http.get("/api/operations/copy-cleanup-op", () =>
      HttpResponse.json({
        ...queued,
        state: "failed",
        stage: "finished",
        updated_at: "2026-11-23T17:00:01Z",
        cleanup_results: [{ artifact_id: artifactId, state: "succeeded" }],
      }),
    ),
  );
  window.location.hash = "/sources";
  render(
    <QueryClientProvider client={new QueryClient()}>
      <I18nProvider>
        <SourcesScreen />
      </I18nProvider>
    </QueryClientProvider>,
  );

  fireEvent.click(
    await screen.findByRole("checkbox", {
      name: `${sourcePath} — Ожидает очистки`,
    }),
  );
  fireEvent.click(
    screen.getByRole("checkbox", {
      name: `${retryPath} — Предыдущая очистка не удалась`,
    }),
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Очистить выбранные (2)" }),
  );
  const dialog = await screen.findByRole("dialog", {
    name: "Очистить выбранные копии?",
  });
  expect(dialog).toHaveTextContent(sourcePath);
  expect(dialog).toHaveTextContent(retryPath);
  expect(dialog).not.toHaveTextContent(artifactId);
  expect(submitted).toHaveLength(0);
  fireEvent.click(
    within(dialog).getByRole("button", { name: "Подтвердить очистку" }),
  );
  const outcomes = await screen.findByRole("list", {
    name: "Результаты очистки",
  });
  expect(within(outcomes).getByText(/Очищена/)).toHaveTextContent(artifactId);
  expect(
    within(outcomes).getByText(/Результат очистки не получен/),
  ).toHaveTextContent(retryId);
  expect(submitted).toEqual([{ artifact_ids: [artifactId, retryId] }]);
});

it("confirms the path and inventory count shown in the source removal dialog", async () => {
  const deletes: unknown[] = [];
  const queryClient = new QueryClient();
  server.use(
    http.get("/api/sources/root-1", () =>
      HttpResponse.json(root({ location_count: 1 })),
    ),
    locationsHandler([
      {
        id: "first-location",
        relative_path: "01.flac",
        size_bytes: 42,
        mtime: "2026-09-26T10:20:00Z",
        has_result: false,
        probe_status: "not_analyzed",
      },
    ]),
    http.delete("/api/sources/root-1", async ({ request }) => {
      deletes.push(await request.json());
      return HttpResponse.json(
        {
          status: 400,
          detail: "deletion confirmation does not match the source root",
        },
        { status: 400 },
      );
    }),
  );
  window.location.hash = "/sources/root-1";
  render(
    <QueryClientProvider client={queryClient}>
      <I18nProvider>
        <SourcesScreen />
      </I18nProvider>
    </QueryClientProvider>,
  );

  const trigger = await screen.findByRole("button", {
    name: "Удалить источник Входящие",
  });
  trigger.focus();
  fireEvent.click(trigger);
  const dialog = await screen.findByRole("dialog", {
    name: "Подтверждение удаления источника",
  });
  expect(dialog).toHaveTextContent("/srv/inbox");
  expect(dialog).toHaveTextContent("Записей о файлах в инвентаре: 1.");
  act(() => {
    queryClient.setQueryData(
      getGetSourceQueryKey("root-1"),
      root({ configured_path: "/srv/new-inbox", location_count: 7 }),
    );
  });
  expect(dialog).not.toHaveTextContent("/srv/new-inbox");
  expect(deletes).toHaveLength(0);
  fireEvent.click(
    within(dialog).getByRole("button", { name: "Подтвердить удаление" }),
  );
  const error = await within(dialog).findByRole("alert");
  expect(error).toHaveTextContent("Подтверждение удаления не совпало");
  expect(error).toHaveFocus();
  expect(deletes).toEqual([
    { confirmed_path: "/srv/inbox", confirmed_location_count: 1 },
  ]);
  fireEvent.click(within(dialog).getByRole("button", { name: "Отмена" }));
  await waitFor(() => expect(dialog).not.toBeInTheDocument());
  await waitFor(() => expect(trigger).toHaveFocus());
});

it.each([
  false,
  true,
])("evicts the removed root once accepted (leave before acceptance: %s)", async (leave) => {
  const queryClient = new QueryClient();
  let accept = () => {};
  const pending = new Promise<void>((resolve) => {
    accept = resolve;
  });
  const remove = vi.fn();
  server.use(
    http.get("/api/sources", () => json([])),
    http.get("/api/source-analysis/artifacts/cleanup", () =>
      HttpResponse.json({ candidates: [], count: 0 }),
    ),
    http.get("/api/sources/root-1", () => HttpResponse.json(root())),
    http.get("/api/sources/root-2", () =>
      HttpResponse.json(root({ id: "root-2", display_name: "Архив" })),
    ),
    locationsHandler([]),
    http.delete("/api/sources/root-1", async () => {
      remove();
      await pending;
      return new HttpResponse(null, { status: 204 });
    }),
  );
  window.location.hash = "/sources/root-1";
  render(
    <QueryClientProvider client={queryClient}>
      <I18nProvider>
        <SourcesScreen />
      </I18nProvider>
    </QueryClientProvider>,
  );
  fireEvent.click(
    await screen.findByRole("button", { name: "Удалить источник Входящие" }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Подтвердить удаление" }));
  await waitFor(() => expect(remove).toHaveBeenCalledOnce());
  expect(window.location.hash).toBe("#/sources/root-1");

  if (leave) {
    act(() => {
      window.history.pushState(null, "", "/#/sources/root-2");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    await screen.findByRole("heading", { name: "Архив", level: 1 });
  }

  await act(async () => accept());
  await waitFor(() => {
    expect(
      queryClient.getQueryData(getGetSourceQueryKey("root-1")),
    ).toBeUndefined();
    expect(window.location.hash).toBe(leave ? "#/sources/root-2" : "#/sources");
  });
});

it("discards a root's pending removal when switching to another detail reader", async () => {
  server.use(
    http.get("/api/sources/root-1", () => HttpResponse.json(root())),
    http.get("/api/sources/root-2", () =>
      HttpResponse.json(root({ id: "root-2", display_name: "Архив" })),
    ),
    locationsHandler([]),
  );
  window.location.hash = "/sources/root-1";
  render(
    <QueryClientProvider client={new QueryClient()}>
      <I18nProvider>
        <SourcesScreen />
      </I18nProvider>
    </QueryClientProvider>,
  );
  fireEvent.click(
    await screen.findByRole("button", { name: "Удалить источник Входящие" }),
  );
  const removal = await screen.findByRole("dialog", {
    name: "Подтверждение удаления источника",
  });

  act(() => {
    window.history.pushState(null, "", "/#/sources/root-2");
    window.dispatchEvent(new HashChangeEvent("hashchange"));
  });
  expect(
    await screen.findByRole("heading", { name: "Архив", level: 1 }),
  ).toBeInTheDocument();
  expect(removal).not.toBeInTheDocument();
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});

describe("source root creation", () => {
  it("registers a server path without scanning and reloads the list", async () => {
    const registered = root({
      id: "root-disk",
      display_name: "Диск",
      configured_path: "/srv/disk ",
      processing_mode: "staged",
      status: "unknown",
      scan_generation: 0,
      location_count: 0,
      inventory_path: undefined,
      last_successful_scan_at: undefined,
    });
    const created: SourceRootResponse[] = [];
    let sourceListRequests = 0;
    let createRequests = 0;
    let scanRequests = 0;
    server.use(
      http.get("/api/sources", () => {
        sourceListRequests += 1;
        return json(created);
      }),
      http.get("/api/sources/root-disk", () => HttpResponse.json(registered)),
      locationsHandler([]),
      http.post("/api/sources/root-disk/scan", () => {
        scanRequests += 1;
        return new HttpResponse(null, { status: 500 });
      }),
      http.get("/api/source-analysis/artifacts/cleanup", () =>
        HttpResponse.json({ candidates: [], count: 0 }),
      ),
      http.post("/api/sources", async ({ request }) => {
        expect(await request.json()).toEqual({
          display_name: "Диск",
          configured_path: "/srv/disk ",
          processing_mode: "staged",
        });
        createRequests += 1;
        if (createRequests === 1)
          return HttpResponse.json(
            { detail: "Server path validation failed" },
            { status: 400 },
          );
        created.push(registered);
        return HttpResponse.json(registered);
      }),
    );
    window.location.hash = "/sources";
    render(
      <QueryClientProvider client={new QueryClient()}>
        <I18nProvider>
          <LocaleFixture>
            <SourcesScreen />
          </LocaleFixture>
        </I18nProvider>
      </QueryClientProvider>,
    );

    expect(
      await screen.findByText("Ни один каталог не зарегистрирован."),
    ).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Добавить источник" }));
    expect(screen.getByLabelText("Имя источника")).toHaveFocus();
    fireEvent.change(screen.getByLabelText("Имя источника"), {
      target: { value: "  Диск  " },
    });
    await selectDirectoryPath("Каталог на сервере", "/srv/disk ");
    const staged = screen.getByRole("radio", { name: "Через рабочую копию" });
    expect(staged).not.toBeChecked();
    expect(screen.getByRole("radio", { name: "На месте" })).not.toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "Добавить источник" }));
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Явно выберите режим обработки",
    );
    expect(created).toHaveLength(0);
    expect(createRequests).toBe(0);
    fireEvent.click(staged);
    fireEvent.click(screen.getByRole("button", { name: "Добавить источник" }));
    const rejection = await screen.findByText(/Сервер отклонил каталог/);
    expect(rejection).toHaveFocus();
    expect(window.location.hash).toBe("#/sources");
    expect(screen.getByLabelText("Имя источника")).toHaveValue("  Диск  ");
    expect(screen.getByLabelText("Каталог на сервере")).toHaveValue(
      "/srv/disk ",
    );
    expect(staged).toBeChecked();
    expect(created).toHaveLength(0);

    fireEvent.click(screen.getByRole("button", { name: "Добавить источник" }));

    expect(
      await screen.findByRole("heading", { level: 1, name: "Диск" }),
    ).toHaveFocus();
    expect(
      screen.getByRole("button", { name: "Сканировать каталог" }),
    ).toBeVisible();
    expect(scanRequests).toBe(0);
    expect(window.location.hash).toBe("#/sources/root-disk");
    expect(
      screen.getByRole("link", { name: "К списку источников" }),
    ).toHaveAttribute("href", "#/sources");
    window.location.hash = "/sources";
    expect(
      await screen.findByRole("heading", { level: 1, name: "Источники" }),
    ).toHaveFocus();
    fireEvent.click(
      await screen.findByRole("button", { name: "Добавить источник" }),
    );
    expect(
      screen.getByRole("radio", { name: "Через рабочую копию" }),
    ).not.toBeChecked();
    fireEvent.change(screen.getByLabelText("Имя источника"), {
      target: { value: "Unsaved source draft" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Добавить источник" }));
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Выберите каталог на сервере.",
    );
    const requestsBeforeLocaleChange = sourceListRequests;
    fireEvent.click(screen.getByRole("button", { name: "Switch to English" }));
    expect(
      await screen.findByRole("button", { name: "Add source" }),
    ).toBeVisible();
    expect(screen.getByLabelText("Source name")).toHaveValue(
      "Unsaved source draft",
    );
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Choose a server directory.",
    );
    expect(sourceListRequests).toBe(requestsBeforeLocaleChange);
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(screen.getByRole("button", { name: "Add source" })).toHaveFocus();
  });
});

it("shares a pending row scan with the detail card without starting it twice", async () => {
  const source = root();
  const scan = {
    id: "scan-list",
    kind: "scan_source",
    state: "queued",
    stage: "queued",
    target_source_root_id: source.id,
    bytes_completed: 0,
    created_at: "2026-09-30T00:00:00Z",
    updated_at: "2026-09-30T00:00:00Z",
  };
  let releaseAdmission = () => {};
  const admission = new Promise<void>((resolve) => {
    releaseAdmission = resolve;
  });
  let scans = 0;
  let discoveries = 0;
  vi.stubGlobal(
    "EventSource",
    class extends EventTarget {
      close() {}
    },
  );
  server.use(
    http.get("/api/sources", () => json([source])),
    http.get("/api/source-analysis/artifacts/cleanup", () =>
      HttpResponse.json({ candidates: [], count: 0 }),
    ),
    http.get("/api/sources/root-1", () => HttpResponse.json(source)),
    locationsHandler([]),
    http.get("/api/operations", () => {
      discoveries += 1;
      return HttpResponse.json({ operations: [] });
    }),
    http.get("/api/operations/scan-list", () => HttpResponse.json(scan)),
    http.post("/api/sources/root-1/scan", async () => {
      scans += 1;
      await admission;
      return HttpResponse.json(scan);
    }),
  );
  window.location.hash = "/sources";
  render(
    <QueryClientProvider client={new QueryClient()}>
      <I18nProvider>
        <SourcesScreen />
      </I18nProvider>
    </QueryClientProvider>,
  );

  const grid = within(
    await screen.findByRole("grid", { name: "Подключённые каталоги" }),
  );
  const start = await grid.findByRole("button", {
    name: "Сканировать: Входящие",
  });
  await waitFor(() => expect(start).toBeEnabled());
  fireEvent.click(start);
  expect(
    grid.getByRole("button", { name: "Сканируется…: Входящие" }),
  ).toBeDisabled();
  expect(window.location.hash).toBe("#/sources");
  act(() => {
    window.history.pushState(null, "", "/#/sources/root-1");
    window.dispatchEvent(new HashChangeEvent("hashchange"));
  });
  const detailStart = await screen.findByRole("button", {
    name: "Сканировать каталог",
  });
  expect(detailStart).toBeDisabled();
  fireEvent.click(detailStart);
  releaseAdmission();
  expect(
    await screen.findByText("Сканирование поставлено в очередь."),
  ).toBeVisible();
  expect(scans).toBe(1);
  expect(discoveries).toBe(1);
});

it("keeps scans idle outside the Sources family and rediscovers on reentry", async () => {
  const discover = vi.fn();
  server.use(
    http.get("/api/operations", () => {
      discover();
      return HttpResponse.json({ operations: [] });
    }),
    http.get("/api/sources", () => json([])),
  );
  const client = new QueryClient();
  const scope = (active: boolean) => (
    <QueryClientProvider client={client}>
      <I18nProvider>
        <button type="button">Application</button>
        {active && <SourcesScreen />}
      </I18nProvider>
    </QueryClientProvider>
  );
  const { rerender } = render(scope(false));
  const application = screen.getByRole("button", { name: "Application" });
  expect(discover).not.toHaveBeenCalled();

  rerender(scope(true));
  await waitFor(() => expect(discover).toHaveBeenCalledOnce());
  rerender(scope(false));
  expect(screen.getByRole("button", { name: "Application" })).toBe(application);
  rerender(scope(true));
  await waitFor(() => expect(discover).toHaveBeenCalledTimes(2));
  expect(screen.getByRole("button", { name: "Application" })).toBe(application);
});
