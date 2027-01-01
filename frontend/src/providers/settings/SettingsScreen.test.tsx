import "@testing-library/jest-dom/vitest";
import {
  act,
  cleanup,
  fireEvent,
  render as renderDom,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { HttpResponse, http } from "msw";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { server } from "../../test/server";
import { SettingsScreenView } from "../../ui/features/settings/SettingsScreenView";
import { useProductionSettingsModel } from "./SettingsScreen";
import { readSettingsDraft, writeSettingsDraft } from "./settingsDraft";

let setTestLanguage: ((language: "en" | "ru") => void) | undefined;
function TestLanguageBridge() {
  setTestLanguage = useI18n().setPreference;
  return null;
}
function render(ui: ReactNode) {
  return renderDom(
    <I18nProvider>
      <TestLanguageBridge />
      {ui}
    </I18nProvider>,
  );
}
function SettingsScreen() {
  const model = useProductionSettingsModel();
  return <SettingsScreenView {...model} />;
}
function renderSettings() {
  return render(<SettingsScreen />);
}
async function selectSettingsTab(name: string) {
  fireEvent.click(await screen.findByRole("tab", { name }));
}

const backgroundLoad = {
  queue_workers: {
    "source-scan": 4,
    "matching-local": 4,
    "publication-preparation": 4,
  },
  subprocess_limit: 4,
  musicbrainz_self_hosted_concurrency: 4,
};
const settings = {
  completed: true,
  configuration_health: { healthy: true, problems: [] as string[] },
  platform: {
    diagnostic: false,
    goos: "linux",
    goarch: "amd64",
    supported: true,
  },
  settings: {
    tools_directory: "/srv/tools",
    output_directory: "/srv/music",
    publication_format: "mka",
    publication_path_template:
      '{ALBUM_PRIMARY_ARTIST} [{ALBUM_PRIMARY_ARTIST_MBID_PART | ALBUM_PRIMARY_ARTIST_ID}]/{ALBUM_TYPE | "Unclassified"}/{ALBUM_YEAR | "Unknown year"} - {ALBUM_NAME} [{ALBUM_MBID_PART | ALBUM_ID}]/{DISC_NUMBER:02}-{TRACK_NUMBER:02} - {TRACK_NAME}.{EXT}',
    publication_remove_sources: false,
    publication_auto_complete_albums: false,
    source_file_concurrency: 4,
    matching_pair_threshold: 0.7,
    musicbrainz_mode: "public",
    musicbrainz_base_url: "",
    musicbrainz_self_hosted_throttle: false,
    musicbrainz_self_hosted_delay_seconds: 0.5,
    musicbrainz_metadata_ttl_hours: 336,
    musicbrainz_verified_at: "2026-09-01T00:00:00Z",
    lrclib_enabled: true,
    log_level: "info",
    active_ffmpeg_installation_id: "ff-active",
    active_fpcalc_installation_id: "fp-active",
    output_case_sensitive: true,
    output_unicode_normalization: "none",
    has_acoustid_application_key: false,
    has_acoustid_user_key: false,
    has_github_token: false,
  },
};
const activeFF = {
  id: "ff-active",
  package_kind: "ffmpeg",
  version: "ffmpeg 8.0 + ffprobe 8.0",
  source_name: "fixture",
  state: "ready",
  active: true,
  created_at: "2026-01-01T00:00:00Z",
};
const inactiveFF = {
  ...activeFF,
  id: "ff-old",
  version: "ffmpeg 7.0 + ffprobe 7.0",
  active: false,
};
const activeFP = {
  ...activeFF,
  id: "fp-active",
  package_kind: "fpcalc",
  version: "1.6.0",
};
const operation = {
  id: "op-1",
  kind: "move",
  state: "queued",
  stage: "copy",
  bytes_completed: 0,
  bytes_total: 10,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
};
const json = (body: unknown) => HttpResponse.json(body as never);
function nextResponseFor(path: string, method?: string) {
  return new Promise<void>((resolve) => {
    const listener = ({ request }: { request: Request }) => {
      if (
        new URL(request.url).pathname !== path ||
        (method && request.method !== method)
      )
        return;
      server.events.removeListener("response:mocked", listener);
      resolve();
    };
    server.events.on("response:mocked", listener);
  });
}
class TestEventSource extends EventTarget {
  static instances: TestEventSource[] = [];
  close = vi.fn();
  constructor(public url: string) {
    super();
    TestEventSource.instances.push(this);
  }
}
it("checks an inline tools move and confirms only the latest frozen preflight", async () => {
  let finishOldCheck = () => {};
  const oldCheck = new Promise<void>((resolve) => {
    finishOldCheck = resolve;
  });
  const preflights = vi.fn();
  const move = vi.fn();
  const queuedMove = { ...operation, kind: "move_tools_root" };
  let finished = false;
  server.use(
    http.get("/api/settings", () =>
      json({
        ...settings,
        settings: {
          ...settings.settings,
          tools_directory: finished ? "/srv/current-tools" : "/srv/tools",
        },
      }),
    ),
    http.get(`/api/operations/${queuedMove.id}`, () =>
      json(
        finished
          ? {
              ...queuedMove,
              state: "succeeded",
              updated_at: "2026-01-01T00:02:00Z",
            }
          : queuedMove,
      ),
    ),
    http.post("/api/tools/move/preflight", async ({ request }) => {
      const body = await request.json();
      preflights(body);
      if (preflights.mock.calls.length === 1) {
        await oldCheck;
        return json({
          preflight_token: "old",
          managed_file_count: 1,
          conflicts: [],
        });
      }
      return json({
        preflight_token: "current",
        managed_file_count: 1,
        conflicts: ["/srv/current-tools/ffmpeg"],
      });
    }),
    http.post("/api/tools/move", async ({ request }) => {
      move(await request.json());
      return json(queuedMove);
    }),
  );
  renderSettings();
  await selectSettingsTab("Инструменты");
  const destination = screen.getByRole("textbox", {
    name: "Новый каталог инструментов",
  });
  const check = screen.getByRole("button", { name: "Проверить перенос" });
  fireEvent.change(destination, { target: { value: "/srv/old-tools" } });
  fireEvent.click(check);
  try {
    await waitFor(() => expect(preflights).toHaveBeenCalledTimes(1));
    fireEvent.change(destination, { target: { value: "/srv/current-tools" } });
    fireEvent.click(check);
    const review = await screen.findByRole("dialog", {
      name: "Перенести каталог инструментов",
    });
    expect(within(review).queryByRole("textbox")).toBeNull();
    expect(within(review).getByText("/srv/current-tools/ffmpeg")).toBeVisible();
    expect(preflights).toHaveBeenLastCalledWith({
      expected_tools_directory: "/srv/tools",
      new_tools_directory: "/srv/current-tools",
      remove_old_files: false,
    });
    expect(move).not.toHaveBeenCalled();
    const staleResponse = nextResponseFor("/api/tools/move/preflight", "POST");
    await act(async () => {
      finishOldCheck();
      await staleResponse;
    });
    const firstMoveSnapshot = nextResponseFor(
      `/api/operations/${queuedMove.id}`,
    );
    fireEvent.click(
      within(review).getByRole("button", { name: "Подтвердить перенос" }),
    );
    await waitFor(() =>
      expect(move).toHaveBeenCalledExactlyOnceWith({
        preflight_token: "current",
        confirmed_conflicts: ["/srv/current-tools/ffmpeg"],
      }),
    );
    await firstMoveSnapshot;
    expect(
      readSettingsDraft(sessionStorage)?.toolsDirectoryCandidate?.value,
    ).toBe("/srv/current-tools");
    const stream = TestEventSource.instances[0];
    expect(stream).toBeDefined();
    finished = true;
    act(() => stream.dispatchEvent(new Event("operation-changed")));
    await waitFor(() => expect(readSettingsDraft(sessionStorage)).toBeNull());
  } finally {
    finishOldCheck();
  }
});

it("abandons a cancelled install receipt and admits only the next confirmed preflight", async () => {
  const firstConflict = "/srv/tools/ffmpeg/first";
  const secondConflict = "/srv/tools/ffmpeg/second";
  const preflight = vi
    .fn()
    .mockReturnValueOnce({
      preflight_token: "first",
      targets: [firstConflict],
      conflicts: [firstConflict],
    })
    .mockReturnValueOnce({
      preflight_token: "second",
      targets: [secondConflict],
      conflicts: [secondConflict],
    });
  const start = vi.fn(async ({ request }: { request: Request }) => {
    expect(await request.json()).toEqual({
      preflight_token: "second",
      confirmed_conflicts: [secondConflict],
    });
    return json({ ...operation, kind: "install" });
  });
  server.use(
    http.post("/api/tools/installations/preflight", () => json(preflight())),
    http.post("/api/tools/installations", start),
  );
  renderSettings();
  await selectSettingsTab("Инструменты");
  await screen.findByRole("option", { name: /^ffmpeg-release/ });
  fireEvent.change(screen.getByRole("combobox", { name: "Версия ffmpeg" }), {
    target: { value: "ffmpeg-release" },
  });
  const card = within(
    screen.getByRole("region", { name: "FFmpeg · ffmpeg + ffprobe" }),
  );
  const download = card.getByRole("button", {
    name: "Скачать и проверить без активации",
  });
  fireEvent.click(download);
  const first = await screen.findByRole("dialog", {
    name: "Скачать и проверить ffmpeg-release",
  });
  expect(first).toHaveTextContent(firstConflict);
  fireEvent.click(within(first).getByRole("button", { name: "Отмена" }));
  expect(download).toHaveFocus();
  expect(start).not.toHaveBeenCalled();

  fireEvent.click(download);
  const second = await screen.findByRole("dialog", {
    name: "Скачать и проверить ffmpeg-release",
  });
  expect(second).toHaveTextContent(secondConflict);
  fireEvent.click(
    within(second).getByRole("button", {
      name: "Подтвердить перечисленные конфликты",
    }),
  );
  await waitFor(() => expect(start).toHaveBeenCalledOnce());
  await waitFor(() => expect(second).not.toBeInTheDocument());
});

function operationsHandler(operations: (typeof operation)[]) {
  return http.get("/api/operations", ({ request }) => {
    const url = new URL(request.url);
    if (url.searchParams.get("tool_discovery") !== "install_and_move")
      return json({ operations });
    const tools = operations.filter(
      (item) =>
        (item.kind === "install" || item.kind === "move_tools_root") &&
        (item.state === "queued" ||
          item.state === "running" ||
          item.state === "failed"),
    );
    return json({ operations: tools });
  });
}

function common() {
  const installed = [activeFF, inactiveFF, activeFP];
  server.use(
    http.get("/api/settings", () => json(settings)),
    http.get("/api/tools/installations", ({ request }) => {
      const kind = new URL(request.url).searchParams.get("package_kind");
      return json({
        installations: installed.filter((item) => item.package_kind === kind),
      });
    }),
    operationsHandler([]),
    http.get("/api/genres/catalog", () =>
      json({
        count: 0,
        items: [],
        last_attempt_at: null,
        last_error: null,
        refresh_status: "idle",
        active_operation_id: null,
        updated_at: null,
      }),
    ),
    http.get("/api/tools/catalog", ({ request }) => {
      const kind = new URL(request.url).searchParams.get("package_kind");
      return json({
        package_kind: kind,
        releases: [
          { identity: `${kind}-release`, source: "fixture", artifacts: [] },
        ],
      });
    }),
    http.get("/api/operations/:id", () => json(operation)),
  );
}

beforeEach(() => {
  Object.defineProperty(window.HTMLDialogElement.prototype, "showModal", {
    configurable: true,
    value(this: HTMLDialogElement) {
      this.setAttribute("open", "");
      this.querySelector<HTMLElement>(
        "button:not(:disabled), input:not(:disabled), select:not(:disabled), textarea:not(:disabled)",
      )?.focus();
    },
  });
  Object.defineProperty(window.HTMLDialogElement.prototype, "close", {
    configurable: true,
    value(this: HTMLDialogElement) {
      this.removeAttribute("open");
      this.dispatchEvent(new Event("close"));
    },
  });
  vi.stubGlobal("localStorage", createMemoryStorage());
  localStorage.setItem("melotrove-language", "ru");
  vi.stubGlobal("sessionStorage", createMemoryStorage());
  writeSettingsDraft(sessionStorage, null);
  TestEventSource.instances = [];
  setTestLanguage = undefined;
  vi.stubGlobal("EventSource", TestEventSource);
  common();
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

async function applyDebugLogLevel() {
  fireEvent.click(screen.getByRole("button", { name: /Уровень журнала/ }));
  fireEvent.click(await screen.findByRole("option", { name: "debug" }));
  expect(
    await screen.findByText("Уровень журнала применён."),
  ).toBeInTheDocument();
}

describe("SettingsScreen", () => {
  it("keeps rejected provider drafts and clears an accepted AcoustID key even if refresh fails", async () => {
    let acceptKey = false;
    const write = vi.fn(async ({ request }: { request: Request }) => {
      expect(await request.json()).toEqual({
        application_key: " write-only-key ",
        user_key: " personal-key ",
      });
      return acceptKey
        ? new HttpResponse(null, { status: 204 })
        : new HttpResponse(null, { status: 500 });
    });
    const rejectLyrics = vi.fn(() => new HttpResponse(null, { status: 500 }));
    server.use(
      http.get("/api/settings/catalogs", () =>
        HttpResponse.json({}, { status: 503 }),
      ),
      http.put("/api/settings/lrclib", rejectLyrics),
      http.put("/api/settings/acoustid/keys", write),
    );

    renderSettings();
    await selectSettingsTab("Провайдеры");
    await screen.findByText("Не удалось загрузить порядок поиска.");
    const lyrics = screen.getByRole("switch", { name: "LRCLIB включён" });
    expect(lyrics).toBeChecked();
    fireEvent.click(lyrics);
    await waitFor(() => {
      expect(rejectLyrics).toHaveBeenCalledOnce();
      expect(lyrics).toBeEnabled();
    });
    expect(lyrics).not.toBeChecked();
    expect(lyrics).toHaveAccessibleDescription(
      "Есть несохранённые изменения LRCLIB.",
    );
    const key = screen.getByLabelText("Ключ приложения AcoustID");
    const save = screen.getByRole("button", {
      name: "Сохранить ключи AcoustID",
    });
    const user = screen.getByLabelText("Личный ключ AcoustID");
    fireEvent.change(key, { target: { value: " write-only-key " } });
    expect(save).toBeDisabled();
    fireEvent.keyDown(key, { key: "Enter" });
    fireEvent.change(user, { target: { value: " personal-key " } });
    fireEvent.click(save);
    await waitFor(() => {
      expect(write).toHaveBeenCalledTimes(1);
      expect(save).toBeEnabled();
    });
    expect(key).toHaveValue(" write-only-key ");
    expect(user).toHaveValue(" personal-key ");

    acceptKey = true;
    const refresh = vi.fn(() => new HttpResponse(null, { status: 500 }));
    server.use(http.get("/api/settings", refresh));
    fireEvent.click(save);
    await waitFor(() => {
      expect(key).toHaveValue("");
      expect(user).toHaveValue("");
      expect(refresh).toHaveBeenCalledTimes(1);
    });
    const verified = "Ключи AcoustID проверены.";
    const editAndClear = () => {
      fireEvent.change(key, { target: { value: "temporary" } });
      fireEvent.change(key, { target: { value: "" } });
    };
    editAndClear();
    expect(screen.getByText(verified)).toBeInTheDocument();
    expect(user.getAttribute("placeholder")).toMatch(/^•+$/);

    const remove = vi.fn(() => new HttpResponse(null, { status: 204 }));
    server.use(http.delete("/api/settings/acoustid/application-key", remove));
    fireEvent.change(key, { target: { value: "unsaved replacement" } });
    const deleteLabel = "Удалить ключ приложения AcoustID";
    fireEvent.click(screen.getByRole("button", { name: deleteLabel }));
    await screen.findByText(
      "Изменение принято. Обновите страницу для проверки.",
    );
    expect(remove).toHaveBeenCalledOnce();
    expect(refresh).toHaveBeenCalledTimes(2);
    expect(key).toHaveValue("");
    editAndClear();
    expect(screen.queryByText(verified)).toBeNull();
    expect(screen.queryByRole("button", { name: deleteLabel })).toBeNull();
    expect(key).not.toHaveAttribute("placeholder");
    expect(user.getAttribute("placeholder")).toMatch(/^•+$/);
    expect(save).toBeDisabled();
  });

  it("does not duplicate tool or source operations in Settings", async () => {
    server.use(
      operationsHandler([
        { ...operation, id: "tool", kind: "install", state: "failed" },
        { ...operation, id: "source", kind: "scan_source", state: "running" },
      ]),
    );
    renderSettings();
    await screen.findByRole("heading", { name: "Состояние конфигурации" });

    expect(
      screen.queryByRole("heading", { name: "Текущие операции" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("group", { name: /^Операция (tool|source)$/ }),
    ).not.toBeInTheDocument();
    expect(TestEventSource.instances).toHaveLength(0);
    await selectSettingsTab("Инструменты");
    expect(
      screen.getByRole("link", { name: "Открыть операции" }),
    ).toHaveAttribute("href", "#/operations");
  });

  it("refreshes the tools and settings when a download finishes on another tab", async () => {
    const queued = { ...operation, id: "tool", kind: "install" };
    const settingsReads = vi.fn(() => json(settings));
    const toolsReads = vi.fn(() => json({ installations: [] }));
    const discoveryScopes: (string | null)[] = [];
    let finished = false;
    server.use(
      http.get("/api/settings", settingsReads),
      http.get("/api/tools/installations", toolsReads),
      http.get("/api/operations", ({ request }) => {
        discoveryScopes.push(
          new URL(request.url).searchParams.get("tool_discovery"),
        );
        return json({ operations: finished ? [] : [queued] });
      }),
      http.get("/api/operations/tool", () =>
        json(
          finished
            ? {
                ...queued,
                state: "succeeded",
                updated_at: "2026-01-01T00:02:00Z",
              }
            : queued,
        ),
      ),
    );
    const firstRead = nextResponseFor("/api/operations/tool");
    renderSettings();
    await selectSettingsTab("Общие");
    await firstRead;
    expect(discoveryScopes).toContain("install_and_move");
    const stream = TestEventSource.instances[0];
    expect(stream).toBeDefined();

    finished = true;
    act(() => stream.dispatchEvent(new Event("operation-changed")));

    await waitFor(() => {
      expect(settingsReads).toHaveBeenCalledTimes(2);
      expect(toolsReads).toHaveBeenCalledTimes(4);
      expect(stream.close).toHaveBeenCalledOnce();
    });
  });

  it("retains an unsaved draft across tab and locale switches without rereading settings", async () => {
    const settingsReads = vi.fn(() => json(settings));
    server.use(http.get("/api/settings", settingsReads));
    renderSettings();
    await selectSettingsTab("Общие");
    const concurrency = await screen.findByLabelText("Одновременные файлы");
    fireEvent.change(concurrency, { target: { value: "8" } });
    const subprocesses = screen.getByRole("textbox", {
      name: /Тяжёлые подпроцессы/,
    });
    fireEvent.change(subprocesses, { target: { value: "7" } });
    await waitFor(() =>
      expect(
        readSettingsDraft(sessionStorage)?.sourceFileConcurrency?.value,
      ).toBe("8"),
    );
    await waitFor(() =>
      expect(
        readSettingsDraft(sessionStorage)?.backgroundSubprocessLimit?.value,
      ).toBe("7"),
    );

    await selectSettingsTab("Провайдеры");
    act(() => setTestLanguage?.("en"));
    await selectSettingsTab("General");

    expect(await screen.findByLabelText("Concurrent files")).toBe(concurrency);
    expect(concurrency).toHaveValue("8");
    expect(
      screen.getByRole("textbox", { name: /Heavy subprocesses/ }),
    ).toHaveValue("7");
    expect(
      readSettingsDraft(sessionStorage)?.sourceFileConcurrency?.value,
    ).toBe("8");
    expect(
      readSettingsDraft(sessionStorage)?.backgroundSubprocessLimit?.value,
    ).toBe("7");
    expect(settingsReads).toHaveBeenCalledTimes(1);
  });

  it("restores an invalid concurrency draft but rebases a pristine template", async () => {
    writeSettingsDraft(sessionStorage, {
      sourceFileConcurrency: {
        value: "not-a-number",
        baseline: "4",
        revision: 3,
      },
      publicationPathTemplate: {
        value: "old template",
        baseline: "old template",
        revision: 0,
      },
    });
    const checked = vi.fn(() => json({ success: true, error: "" }));
    const settingsWrites = vi.fn(() => new HttpResponse(null, { status: 204 }));
    server.use(
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: { ...settings.settings, source_file_concurrency: 6 },
        }),
      ),
      http.post("/api/settings/musicbrainz/check", checked),
      http.put("/api/settings/runtime", settingsWrites),
      http.put("/api/settings/musicbrainz", settingsWrites),
    );

    renderSettings();
    await selectSettingsTab("Общие");

    const concurrency = await screen.findByLabelText("Одновременные файлы");
    await waitFor(() => expect(concurrency).toHaveValue("not-a-number"));
    expect(
      screen.getByText("Есть несохранённое изменение параллельности анализа."),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "Сохранить параллельность анализа" }),
    ).toBeDisabled();
    await selectSettingsTab("Папки");
    expect(await screen.findByLabelText("Шаблон пути публикации")).toHaveValue(
      settings.settings.publication_path_template,
    );
    await selectSettingsTab("Провайдеры");
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    await waitFor(() => expect(checked).toHaveBeenCalledTimes(1));
    expect(settingsWrites).not.toHaveBeenCalled();
    expect(
      await screen.findByText("MusicBrainz проверен."),
    ).toBeInTheDocument();
    expect(readSettingsDraft(sessionStorage)).toMatchObject({
      sourceFileConcurrency: {
        value: "not-a-number",
        baseline: "4",
        revision: 3,
      },
      publicationPathTemplate: {
        value: settings.settings.publication_path_template,
        baseline: settings.settings.publication_path_template,
        revision: 0,
      },
    });
  });

  describe("catalog search intervals", () => {
    const catalogs = "/api/settings/catalogs";
    const localLabel = "Local — интервал поиска (часы)";
    const mbLabel = "MusicBrainz — интервал поиска (часы)";
    const save = (name: string) =>
      screen.getByRole("button", { name: `Сохранить интервал ${name}` });

    it("validates hours and saves only the selected catalog, leaving TTL and Local dirty", async () => {
      const writes = vi.fn();
      server.use(
        http.put("/api/settings/*", async ({ request }) => {
          writes(new URL(request.url).pathname, await request.json());
          return new HttpResponse(null, { status: 204 });
        }),
      );
      renderSettings();
      await selectSettingsTab("Провайдеры");
      const mb = await screen.findByLabelText(mbLabel);
      const local = screen.getByLabelText(localLabel);
      const ttl = screen.getByLabelText(
        "Интервал обновления метаданных (часы)",
      );
      const submit = save("MusicBrainz");
      expect(mb).toHaveValue("720");
      expect(local).toHaveValue("720");
      for (const value of ["0", "1.5", "2562048"]) {
        fireEvent.change(mb, { target: { value } });
        expect(mb).toBeInvalid();
        expect(submit).toBeDisabled();
      }
      fireEvent.change(ttl, { target: { value: "480" } });
      fireEvent.change(local, { target: { value: "2562047" } });
      fireEvent.change(mb, { target: { value: "1" } });
      expect(submit).toBeEnabled();
      fireEvent.click(submit);
      await waitFor(() =>
        expect(writes).toHaveBeenCalledExactlyOnceWith(
          `${catalogs}/musicbrainz/search-interval`,
          { search_interval_hours: 1, expected_search_interval_hours: 720 },
        ),
      );
      await waitFor(() => expect(save("Local")).toBeEnabled());
      expect(submit).toBeDisabled();
      expect(mb).toHaveValue("1");
      expect(local).toHaveValue("2562047");
      expect(ttl).toHaveValue(480);
    });

    it("keeps edits made during a Local PUT against the newly saved baseline", async () => {
      let finish!: () => void;
      const pending = new Promise<void>((resolve) => {
        finish = resolve;
      });
      const write = vi.fn();
      server.use(
        http.put(`${catalogs}/local/search-interval`, async ({ request }) => {
          write(await request.json());
          await pending;
          return new HttpResponse(null, { status: 204 });
        }),
      );
      renderSettings();
      await selectSettingsTab("Провайдеры");
      const local = await screen.findByLabelText(localLabel);
      fireEvent.change(local, { target: { value: "24" } });
      fireEvent.click(save("Local"));
      try {
        await waitFor(() =>
          expect(write).toHaveBeenCalledExactlyOnceWith({
            search_interval_hours: 24,
            expected_search_interval_hours: 720,
          }),
        );
        fireEvent.change(local, { target: { value: "48" } });
      } finally {
        finish();
      }
      await waitFor(() =>
        expect(
          readSettingsDraft(sessionStorage)?.localSearchInterval,
        ).toMatchObject({
          baseline: "24",
          value: "48",
        }),
      );
      expect(local).toHaveValue("48");
      expect(save("Local")).toBeEnabled();
    });

    it("rechecks a confirmed replacement and keeps the other catalog draft", async () => {
      let saved = 720;
      const writes = vi.fn();
      server.use(
        http.get(`${catalogs}/search-intervals`, () =>
          json([
            { code: "local", search_interval_hours: saved },
            { code: "musicbrainz", search_interval_hours: 720 },
          ]),
        ),
        http.put(`${catalogs}/local/search-interval`, async ({ request }) => {
          writes(await request.json());
          saved += 24;
          return HttpResponse.json({ detail: "changed" }, { status: 409 });
        }),
      );
      renderSettings();
      await selectSettingsTab("Провайдеры");
      fireEvent.change(await screen.findByLabelText(mbLabel), {
        target: { value: "72" },
      });
      fireEvent.change(screen.getByLabelText(localLabel), {
        target: { value: "48" },
      });
      fireEvent.click(save("Local"));
      const conflict = () =>
        screen.findByRole("status", {
          name: "Конфликт настроек: интервал поиска Local",
        });
      const first = await conflict();
      expect(first).toHaveTextContent("744");
      fireEvent.click(
        within(first).getByRole("button", {
          name: "Продолжить редактирование: интервал поиска Local",
        }),
      );
      fireEvent.change(screen.getByLabelText(localLabel), {
        target: { value: "720" },
      });
      await waitFor(() =>
        expect(
          readSettingsDraft(sessionStorage)?.localSearchInterval,
        ).toMatchObject({
          baseline: "744",
          value: "720",
          expectedHours: "720",
        }),
      );
      fireEvent.click(save("Local"));
      const confirmation = await screen.findByRole("dialog", {
        name: "Заменить сохранённое значение?",
      });
      expect(confirmation).toHaveTextContent("744");
      expect(writes).toHaveBeenCalledOnce();
      fireEvent.click(
        within(confirmation).getByRole("button", {
          name: "Заменить сохранённое значение",
        }),
      );
      const second = await conflict();
      expect(second).toHaveTextContent("768");
      expect(writes.mock.calls).toEqual([
        [{ search_interval_hours: 48, expected_search_interval_hours: 720 }],
        [{ search_interval_hours: 720, expected_search_interval_hours: 744 }],
      ]);
      expect(screen.getByLabelText(localLabel)).toHaveValue("720");
      fireEvent.click(
        within(second).getByRole("button", {
          name: "Взять сохранённое: интервал поиска Local",
        }),
      );
      expect(screen.getByLabelText(localLabel)).toHaveValue("768");
      expect(screen.getByLabelText(mbLabel)).toHaveValue("72");
      expect(save("MusicBrainz")).toBeEnabled();
    });

    it("confirms a restored draft against the latest interval before leaving", async () => {
      writeSettingsDraft(sessionStorage, {
        localSearchInterval: { baseline: "720", value: "30", revision: 1 },
      });
      const write = vi.fn();
      server.use(
        http.get(`${catalogs}/search-intervals`, () =>
          json([
            { code: "local", search_interval_hours: 96 },
            { code: "musicbrainz", search_interval_hours: 720 },
          ]),
        ),
        http.put(`${catalogs}/local/search-interval`, async ({ request }) => {
          write(await request.json());
          return new HttpResponse(null, { status: 204 });
        }),
      );
      renderSettings();
      await selectSettingsTab("Провайдеры");
      expect(await screen.findByLabelText(localLabel)).toHaveValue("30");
      await screen.findByRole("status", {
        name: "Конфликт настроек: интервал поиска Local",
      });
      act(() => {
        window.history.pushState(null, "", "#/library");
        window.dispatchEvent(new HashChangeEvent("hashchange"));
      });
      const leave = await screen.findByRole("dialog", {
        name: "Несохранённые настройки",
      });
      fireEvent.click(
        within(leave).getByRole("button", { name: "Сохранить и уйти" }),
      );
      const confirmation = await screen.findByRole("dialog", {
        name: "Заменить сохранённое значение?",
      });
      expect(confirmation).toHaveTextContent("96");
      expect(write).not.toHaveBeenCalled();
      fireEvent.click(
        within(confirmation).getByRole("button", {
          name: "Заменить сохранённое значение",
        }),
      );
      await waitFor(() =>
        expect(write).toHaveBeenCalledExactlyOnceWith({
          search_interval_hours: 30,
          expected_search_interval_hours: 96,
        }),
      );
      await waitFor(() => expect(window.location.hash).toBe("#/library"));
      expect(
        screen.queryByRole("dialog", { name: "Несохранённые настройки" }),
      ).toBeNull();
    });

    it("restores a rejected draft after remount and a failed interval read", async () => {
      const reject = vi.fn(() => new HttpResponse(null, { status: 500 }));
      server.use(http.put(`${catalogs}/musicbrainz/search-interval`, reject));
      const view = renderSettings();
      await selectSettingsTab("Провайдеры");
      const mb = await screen.findByLabelText(mbLabel);
      fireEvent.change(mb, { target: { value: "96" } });
      fireEvent.click(save("MusicBrainz"));
      await waitFor(() => {
        expect(reject).toHaveBeenCalledOnce();
        expect(save("MusicBrainz")).toBeEnabled();
      });
      expect(mb).toHaveValue("96");
      view.unmount();

      server.use(
        http.get(
          `${catalogs}/search-intervals`,
          () => new HttpResponse(null, { status: 500 }),
          { once: true },
        ),
      );
      renderSettings();
      await selectSettingsTab("Провайдеры");
      await screen.findByText("Не удалось загрузить интервалы поиска.");
      expect(
        readSettingsDraft(sessionStorage)?.musicBrainzSearchInterval,
      ).toMatchObject({
        baseline: "720",
        value: "96",
      });
      fireEvent.click(screen.getByRole("button", { name: "Повторить" }));
      expect(await screen.findByLabelText(mbLabel)).toHaveValue("96");
      expect(save("MusicBrainz")).toBeEnabled();
      expect(reject).toHaveBeenCalledOnce();
    });
  });

  it("saves the MusicBrainz metadata interval with its expected value", async () => {
    let hours = 336;
    const writes = vi.fn();
    server.use(
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: {
            ...settings.settings,
            musicbrainz_metadata_ttl_hours: hours,
          },
        }),
      ),
      http.put("/api/settings/musicbrainz", async ({ request }) => {
        const body = (await request.json()) as { metadata_ttl_hours: number };
        writes(body);
        hours = body.metadata_ttl_hours;
        return new HttpResponse(null, {
          status: 204,
          headers: { "X-MusicBrainz-Configuration-Identity": "identity" },
        });
      }),
      http.post("/api/settings/musicbrainz/check", () =>
        json({ success: true, error: "" }),
      ),
    );
    renderSettings();
    await selectSettingsTab("Провайдеры");
    const input = screen.getByLabelText(
      "Интервал обновления метаданных (часы)",
    );
    expect(input).toHaveValue(336);
    fireEvent.change(input, { target: { value: "12" } });
    expect(input).toHaveAttribute("aria-invalid", "true");
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    expect(writes).not.toHaveBeenCalled();
    fireEvent.change(input, { target: { value: "480" } });
    await waitFor(() =>
      expect(
        readSettingsDraft(sessionStorage)?.musicBrainzMetadataInterval?.value,
      ).toBe("480"),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    await waitFor(() =>
      expect(writes).toHaveBeenCalledWith({
        metadata_ttl_hours: 480,
        expected: { metadata_ttl_hours: 336 },
      }),
    );
    await waitFor(() => expect(input).toHaveValue(480));
  });

  it("keeps the interval draft visible when the server reports a conflict", async () => {
    let hours = 336;
    server.use(
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: {
            ...settings.settings,
            musicbrainz_metadata_ttl_hours: hours,
          },
        }),
      ),
      http.put("/api/settings/musicbrainz", () => {
        hours = 720;
        return HttpResponse.json({ error: "conflict" }, { status: 409 });
      }),
    );
    renderSettings();
    await selectSettingsTab("Провайдеры");
    const input = screen.getByLabelText(
      "Интервал обновления метаданных (часы)",
    );
    fireEvent.change(input, { target: { value: "480" } });
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    await waitFor(() => expect(input).toHaveValue(480));
    await waitFor(() =>
      expect(
        screen.getByText(/Настройки изменились на сервере/),
      ).toBeInTheDocument(),
    );
  });

  it("rejects an API path in a self-hosted MusicBrainz website address", async () => {
    server.use(
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: {
            ...settings.settings,
            musicbrainz_mode: "self-hosted",
            musicbrainz_base_url: "https://saved.musicbrainz.test",
          },
        }),
      ),
    );

    renderSettings();
    await selectSettingsTab("Провайдеры");
    const field = await screen.findByRole("textbox", {
      name: "Базовый URL MusicBrainz",
    });
    fireEvent.change(field, {
      target: { value: "https://saved.musicbrainz.test/music/ws/2" },
    });
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    expect(
      await screen.findByText(
        "Сначала задайте корректный базовый URL MusicBrainz.",
      ),
    ).toBeInTheDocument();
  });

  it("writes Basic Auth explicitly with the saved identity and never stores its draft", async () => {
    let current = {
      ...settings,
      settings: {
        ...settings.settings,
        musicbrainz_mode: "self-hosted",
        musicbrainz_base_url: "https://saved.musicbrainz.test",
        musicbrainz_basic_auth_configured: false,
        musicbrainz_config_identity: "identity-1",
      },
    };
    const writes = vi.fn();
    const identities: Array<string | null> = [];
    const checks = vi.fn(({ request }: { request: Request }) => {
      identities.push(
        new URL(request.url).searchParams.get("configuration_identity"),
      );
      return json({ success: true, error: "" });
    });
    server.use(
      http.get("/api/settings", () => json(current)),
      http.put("/api/settings/musicbrainz", async ({ request }) => {
        const body = (await request.json()) as {
          basic_auth?: { clear?: boolean };
          base_url?: string;
        };
        writes(body);
        current = {
          ...current,
          settings: {
            ...current.settings,
            musicbrainz_base_url:
              body.base_url ?? current.settings.musicbrainz_base_url,
            musicbrainz_basic_auth_configured: body.basic_auth
              ? !body.basic_auth.clear
              : current.settings.musicbrainz_basic_auth_configured,
            musicbrainz_config_identity: `identity-${writes.mock.calls.length + 1}`,
          },
        };
        return new HttpResponse(null, {
          status: 204,
          headers: {
            "X-MusicBrainz-Configuration-Identity":
              current.settings.musicbrainz_config_identity,
          },
        });
      }),
      http.post("/api/settings/musicbrainz/check", checks),
    );
    renderSettings();
    await selectSettingsTab("Провайдеры");
    fireEvent.click(
      await screen.findByLabelText("Использовать HTTP Basic Auth"),
    );
    fireEvent.change(screen.getByLabelText("Имя пользователя"), {
      target: { value: "listener" },
    });
    const save = screen.getByRole("button", {
      name: "Сохранить и проверить MusicBrainz",
    });
    expect(save).toBeDisabled();
    fireEvent.change(screen.getByLabelText("Пароль"), {
      target: { value: "settings-secret-test" },
    });
    fireEvent.blur(screen.getByLabelText("Пароль"));
    expect(writes).not.toHaveBeenCalled();
    expect(JSON.stringify(localStorage)).not.toContain("settings-secret-test");
    expect(JSON.stringify(sessionStorage)).not.toContain(
      "settings-secret-test",
    );
    fireEvent.click(save);
    await waitFor(() => expect(checks).toHaveBeenCalledTimes(1));
    expect(writes).toHaveBeenNthCalledWith(1, {
      expected: { configuration_identity: "identity-1" },
      basic_auth: { username: "listener", password: "settings-secret-test" },
    });
    await waitFor(() =>
      expect(screen.getByLabelText("Пароль")).toHaveValue(""),
    );
    fireEvent.click(screen.getByLabelText("Использовать HTTP Basic Auth"));
    fireEvent.click(save);
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(2));
    expect(writes.mock.calls[1][0]).toEqual({
      expected: { configuration_identity: "identity-2" },
      basic_auth: { clear: true },
    });
    await waitFor(() => expect(checks).toHaveBeenCalledTimes(2));
    expect(identities.slice(0, 2)).toEqual(["identity-2", "identity-3"]);
    await waitFor(() => expect(save).toBeEnabled());
    fireEvent.click(save);
    await waitFor(() => expect(checks).toHaveBeenCalledTimes(3));
    expect(writes).toHaveBeenCalledTimes(2);
    fireEvent.change(screen.getByLabelText("Базовый URL MusicBrainz"), {
      target: { value: "https://new.musicbrainz.test" },
    });
    fireEvent.click(save);
    await waitFor(() => expect(checks).toHaveBeenCalledTimes(4));
    await waitFor(() => expect(save).toBeEnabled());
    fireEvent.click(screen.getByLabelText("Использовать HTTP Basic Auth"));
    fireEvent.change(screen.getByLabelText("Имя пользователя"), {
      target: { value: "new-user" },
    });
    fireEvent.change(screen.getByLabelText("Пароль"), {
      target: { value: "new-secret" },
    });
    fireEvent.click(save);
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(4));
    expect(writes.mock.calls[3][0]).toEqual({
      expected: { configuration_identity: "identity-4" },
      basic_auth: { username: "new-user", password: "new-secret" },
    });
    await waitFor(() => expect(checks).toHaveBeenCalledTimes(5));
    expect(identities[4]).toBe("identity-5");
  });

  it("does not check an auth save if the accepted identity header is missing", async () => {
    let current = {
      ...settings,
      settings: {
        ...settings.settings,
        musicbrainz_mode: "self-hosted",
        musicbrainz_base_url: "https://saved.musicbrainz.test",
        musicbrainz_basic_auth_configured: false,
        musicbrainz_config_identity: "one",
      },
    };
    const checks = vi.fn(() => json({ success: true }));
    server.use(
      http.get("/api/settings", () => json(current)),
      http.put("/api/settings/musicbrainz", () => {
        current = {
          ...current,
          settings: {
            ...current.settings,
            musicbrainz_basic_auth_configured: true,
            musicbrainz_config_identity: "two",
          },
        };
        return new HttpResponse(null, { status: 204 });
      }),
      http.post("/api/settings/musicbrainz/check", checks),
    );
    renderSettings();
    await selectSettingsTab("Провайдеры");
    fireEvent.click(
      await screen.findByLabelText("Использовать HTTP Basic Auth"),
    );
    fireEvent.change(screen.getByLabelText("Имя пользователя"), {
      target: { value: "listener" },
    });
    fireEvent.change(screen.getByLabelText("Пароль"), {
      target: { value: "secret" },
    });
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    expect(
      await screen.findByText(/сервер не вернул идентификатор конфигурации/i),
    ).toBeVisible();
    expect(checks).not.toHaveBeenCalled();
  });

  it("discards credentials after a conflict and requires re-entry against the refreshed identity", async () => {
    let current = {
      ...settings,
      settings: {
        ...settings.settings,
        musicbrainz_mode: "self-hosted",
        musicbrainz_base_url: "https://saved.musicbrainz.test",
        musicbrainz_basic_auth_configured: false,
        musicbrainz_config_identity: "one",
      },
    };
    const writes = vi.fn();
    server.use(
      http.get("/api/settings", () => json(current)),
      http.put("/api/settings/musicbrainz", async ({ request }) => {
        writes(await request.json());
        if (writes.mock.calls.length === 1) {
          current = {
            ...current,
            settings: {
              ...current.settings,
              musicbrainz_config_identity: "two",
            },
          };
          return HttpResponse.json(
            { status: 409, title: "Conflict" },
            { status: 409 },
          );
        }
        return new HttpResponse(null, {
          status: 204,
          headers: { "X-MusicBrainz-Configuration-Identity": "three" },
        });
      }),
      http.post("/api/settings/musicbrainz/check", () =>
        json({ success: true }),
      ),
    );
    renderSettings();
    await selectSettingsTab("Провайдеры");
    fireEvent.click(
      await screen.findByLabelText("Использовать HTTP Basic Auth"),
    );
    fireEvent.change(screen.getByLabelText("Имя пользователя"), {
      target: { value: "old-user" },
    });
    fireEvent.change(screen.getByLabelText("Пароль"), {
      target: { value: "old-secret" },
    });
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    expect(
      (await screen.findAllByText(/повторно введите учётные данные/i)).length,
    ).toBeGreaterThan(0);
    expect(screen.queryByLabelText("Пароль")).not.toBeInTheDocument();
    fireEvent.click(screen.getByLabelText("Использовать HTTP Basic Auth"));
    fireEvent.change(screen.getByLabelText("Имя пользователя"), {
      target: { value: "new-user" },
    });
    fireEvent.change(screen.getByLabelText("Пароль"), {
      target: { value: "new-secret" },
    });
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(2));
    expect(writes.mock.calls[1][0]).toEqual({
      expected: { configuration_identity: "two" },
      basic_auth: { username: "new-user", password: "new-secret" },
    });
  });

  it("confirms an address replacement when only the saved identity changed", async () => {
    let current = {
      ...settings,
      settings: {
        ...settings.settings,
        musicbrainz_mode: "self-hosted",
        musicbrainz_base_url: "https://old.musicbrainz.test",
        musicbrainz_basic_auth_configured: true,
        musicbrainz_config_identity: "one",
      },
    };
    const writes = vi.fn();
    server.use(
      http.get("/api/settings", () => json(current)),
      http.put("/api/settings/musicbrainz", async ({ request }) => {
        writes(await request.json());
        current = {
          ...current,
          settings: {
            ...current.settings,
            musicbrainz_base_url: "https://draft.musicbrainz.test",
            musicbrainz_config_identity: "three",
            musicbrainz_basic_auth_configured: false,
          },
        };
        return new HttpResponse(null, {
          status: 204,
          headers: { "X-MusicBrainz-Configuration-Identity": "three" },
        });
      }),
      http.post("/api/settings/musicbrainz/check", () =>
        json({ success: true }),
      ),
    );
    renderSettings();
    await selectSettingsTab("Провайдеры");
    fireEvent.change(await screen.findByLabelText("Базовый URL MusicBrainz"), {
      target: { value: "https://draft.musicbrainz.test" },
    });
    current = {
      ...current,
      settings: {
        ...current.settings,
        musicbrainz_base_url: "https://old.musicbrainz.test",
        musicbrainz_config_identity: "two",
      },
    };
    fireEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: "Обновить состояние" }),
      ).toBeEnabled(),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    const dialog = await screen.findByRole("dialog", {
      name: "Заменить сохранённое значение?",
    });
    fireEvent.click(
      within(dialog).getByRole("button", {
        name: "Заменить сохранённое значение",
      }),
    );
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(1));
    expect(writes.mock.calls[0][0]).toMatchObject({
      base_url: "https://draft.musicbrainz.test",
      expected: {
        configuration_identity: "two",
        base_url: "https://old.musicbrainz.test",
      },
    });
    expect(writes.mock.calls[0][0]).not.toHaveProperty("basic_auth");
  });

  it("discards a stale clear intent even if another tab already cleared credentials", async () => {
    let current = {
      ...settings,
      settings: {
        ...settings.settings,
        musicbrainz_mode: "self-hosted",
        musicbrainz_base_url: "https://saved.musicbrainz.test",
        musicbrainz_basic_auth_configured: true,
        musicbrainz_config_identity: "one",
      },
    };
    const writes = vi.fn(() => new HttpResponse(null, { status: 204 }));
    const checks = vi.fn(() => json({ success: true }));
    server.use(
      http.get("/api/settings", () => json(current)),
      http.put("/api/settings/musicbrainz", writes),
      http.post("/api/settings/musicbrainz/check", checks),
    );
    renderSettings();
    await selectSettingsTab("Провайдеры");
    fireEvent.click(
      await screen.findByLabelText("Использовать HTTP Basic Auth"),
    );
    current = {
      ...current,
      settings: {
        ...current.settings,
        musicbrainz_basic_auth_configured: false,
        musicbrainz_config_identity: "two",
      },
    };
    fireEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: "Обновить состояние" }),
      ).toBeEnabled(),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    expect(
      await screen.findByText(/повторно введите учётные данные/i),
    ).toBeInTheDocument();
    expect(writes).not.toHaveBeenCalled();
    expect(checks).not.toHaveBeenCalled();
  });

  it("restores the address draft identity and asks before replacing rotated credentials", async () => {
    let current = {
      ...settings,
      settings: {
        ...settings.settings,
        musicbrainz_mode: "self-hosted",
        musicbrainz_base_url: "https://old.musicbrainz.test",
        musicbrainz_basic_auth_configured: true,
        musicbrainz_config_identity: "one",
      },
    };
    const writes = vi.fn(() => new HttpResponse(null, { status: 204 }));
    server.use(
      http.get("/api/settings", () => json(current)),
      http.put("/api/settings/musicbrainz", writes),
    );
    const view = renderSettings();
    await selectSettingsTab("Провайдеры");
    fireEvent.change(await screen.findByLabelText("Базовый URL MusicBrainz"), {
      target: { value: "https://draft.musicbrainz.test" },
    });
    await waitFor(() =>
      expect(
        readSettingsDraft(sessionStorage)?.musicBrainzURL
          ?.configurationIdentity,
      ).toBe("one"),
    );
    act(() => {
      window.history.pushState(null, "", "#/library");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    const leave = await screen.findByRole("dialog", {
      name: "Несохранённые настройки",
    });
    fireEvent.click(
      within(leave).getByRole("button", { name: "Уйти, сохранив черновик" }),
    );
    await waitFor(() => expect(window.location.hash).toBe("#/library"));
    view.unmount();
    current = {
      ...current,
      settings: { ...current.settings, musicbrainz_config_identity: "two" },
    };
    // Reload the host modules while retaining sessionStorage, as after a page reload.
    vi.resetModules();
    const [
      { I18nProvider: ReloadedI18nProvider },
      { useProductionSettingsModel: useReloadedModel },
      { SettingsScreenView: ReloadedView },
    ] = await Promise.all([
      import("../../app/i18n/host"),
      import("./SettingsScreen"),
      import("../../ui/features/settings/SettingsScreenView"),
    ]);
    function ReloadedSettings() {
      const model = useReloadedModel();
      return <ReloadedView {...model} />;
    }
    renderDom(
      <ReloadedI18nProvider>
        <ReloadedSettings />
      </ReloadedI18nProvider>,
    );
    await selectSettingsTab("Провайдеры");
    expect(await screen.findByLabelText("Базовый URL MusicBrainz")).toHaveValue(
      "https://draft.musicbrainz.test",
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    expect(
      await screen.findByRole("dialog", {
        name: "Заменить сохранённое значение?",
      }),
    ).toBeVisible();
    expect(writes).not.toHaveBeenCalled();
  });

  it("retains the address identity after discarding conflicting credential drafts", async () => {
    let current = {
      ...settings,
      settings: {
        ...settings.settings,
        musicbrainz_mode: "self-hosted",
        musicbrainz_base_url: "https://old.musicbrainz.test",
        musicbrainz_basic_auth_configured: true,
        musicbrainz_config_identity: "one",
      },
    };
    const writes = vi.fn(() => new HttpResponse(null, { status: 204 }));
    server.use(
      http.get("/api/settings", () => json(current)),
      http.put("/api/settings/musicbrainz", writes),
    );
    renderSettings();
    await selectSettingsTab("Провайдеры");
    fireEvent.change(await screen.findByLabelText("Базовый URL MusicBrainz"), {
      target: { value: "https://draft.musicbrainz.test" },
    });
    fireEvent.click(screen.getByLabelText("Использовать HTTP Basic Auth"));
    fireEvent.change(screen.getByLabelText("Имя пользователя"), {
      target: { value: "user" },
    });
    fireEvent.change(screen.getByLabelText("Пароль"), {
      target: { value: "secret" },
    });
    current = {
      ...current,
      settings: { ...current.settings, musicbrainz_config_identity: "two" },
    };
    fireEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: "Обновить состояние" }),
      ).toBeEnabled(),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    expect(
      await screen.findByText(/повторно введите учётные данные/i),
    ).toBeInTheDocument();
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    expect(
      await screen.findByRole("dialog", {
        name: "Заменить сохранённое значение?",
      }),
    ).toBeVisible();
    expect(writes).not.toHaveBeenCalled();
  });

  it.each([
    "superseded",
    "unverified",
  ])("does not report success when the checked configuration is %s", async (result) => {
    let current = {
      ...settings,
      settings: {
        ...settings.settings,
        musicbrainz_mode: "self-hosted",
        musicbrainz_base_url: "https://old.musicbrainz.test",
        musicbrainz_basic_auth_configured: false,
        musicbrainz_config_identity: "one",
      },
    };
    server.use(
      http.get("/api/settings", () => json(current)),
      http.put("/api/settings/musicbrainz", () => {
        current = {
          ...current,
          settings: {
            ...current.settings,
            musicbrainz_basic_auth_configured: true,
            musicbrainz_config_identity: "two",
          },
        };
        return new HttpResponse(null, {
          status: 204,
          headers: { "X-MusicBrainz-Configuration-Identity": "two" },
        });
      }),
      http.post("/api/settings/musicbrainz/check", () => {
        current = {
          ...current,
          settings: {
            ...current.settings,
            musicbrainz_config_identity:
              result === "superseded" ? "three" : "two",
            musicbrainz_verified_at:
              result === "unverified"
                ? ""
                : current.settings.musicbrainz_verified_at,
          },
        };
        return json({ success: true });
      }),
    );
    renderSettings();
    await selectSettingsTab("Провайдеры");
    fireEvent.click(
      await screen.findByLabelText("Использовать HTTP Basic Auth"),
    );
    fireEvent.change(screen.getByLabelText("Имя пользователя"), {
      target: { value: "user" },
    });
    fireEvent.change(screen.getByLabelText("Пароль"), {
      target: { value: "secret" },
    });
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить и проверить MusicBrainz" }),
    );
    expect(
      await screen.findByText(/не удалось подтвердить состояние чтением/i),
    ).toBeInTheDocument();
    expect(screen.queryByText("MusicBrainz проверен.")).not.toBeInTheDocument();
  });

  it("loads the staged work directory independently of the output directory", async () => {
    const workDirectory = "/srv/staging-work";
    server.use(
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: { ...settings.settings, work_directory: workDirectory },
        }),
      ),
    );

    renderSettings();
    await selectSettingsTab("Папки");

    expect(
      await screen.findByRole("textbox", {
        name: "Рабочая папка для подготовленных копий",
      }),
    ).toHaveValue(workDirectory);
    expect(
      screen.getByRole("textbox", { name: "Каталог публикации" }),
    ).toHaveValue("/srv/music");
  });

  it("autosaves publication format and log level without saving an unrelated concurrency draft", async () => {
    let publicationFormat = "mka";
    let publicationRemoveSources = false;
    let publicationAutoCompleteAlbums = false;
    let lrclibEnabled = true;
    let logLevel = "info";
    let releaseFirstFormatWrite!: () => void;
    const firstFormatWrite = new Promise<void>((resolve) => {
      releaseFirstFormatWrite = resolve;
    });
    const musicBrainz = {
      mode: "self-hosted",
      baseURL: "https://saved.musicbrainz.test",
      throttle: false,
      delay: 0.5,
    };
    const runtimeWrites = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as {
        publication_format?: string;
        publication_remove_sources?: boolean;
        publication_auto_complete_albums?: boolean;
        expected: {
          publication_format?: string;
          publication_remove_sources?: boolean;
          publication_auto_complete_albums?: boolean;
        };
      };
      if (body.publication_format !== undefined) {
        if (body.publication_format === "m4a") {
          expect(body).toEqual({
            publication_format: "m4a",
            expected: { publication_format: "source" },
          });
          await firstFormatWrite;
        } else {
          expect(body).toEqual({
            publication_format: "source",
            expected: { publication_format: "m4a" },
          });
        }
        publicationFormat = body.publication_format;
      } else if (body.publication_remove_sources !== undefined) {
        expect(body).toEqual({
          publication_remove_sources: true,
          expected: { publication_remove_sources: false },
        });
        publicationRemoveSources = body.publication_remove_sources ?? false;
      } else {
        expect(body).toEqual({
          publication_auto_complete_albums: true,
          expected: { publication_auto_complete_albums: false },
        });
        publicationAutoCompleteAlbums =
          body.publication_auto_complete_albums ?? false;
      }
      return new HttpResponse(null, { status: 204 });
    });
    const logWrites = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as { level: string };
      expect(body).toEqual({ level: "debug" });
      logLevel = body.level;
      return new HttpResponse(null, { status: 204 });
    });
    const lrclibWrites = vi.fn(async ({ request }: { request: Request }) => {
      expect(await request.json()).toEqual({ enabled: false });
      lrclibEnabled = false;
      return new HttpResponse(null, { status: 204 });
    });
    const musicBrainzWrites = vi.fn(
      async ({ request }: { request: Request }) => {
        const body = (await request.json()) as Record<string, unknown>;
        if ("self_hosted_throttle" in body) {
          expect(body).toEqual({
            self_hosted_throttle: true,
            expected: { self_hosted_throttle: false },
          });
          musicBrainz.throttle = true;
        } else {
          expect(body).toEqual({
            mode: "public",
            base_url: "",
            expected: {
              mode: "self-hosted",
              base_url: "https://saved.musicbrainz.test",
            },
          });
          musicBrainz.mode = "public";
          musicBrainz.baseURL = "";
        }
        return new HttpResponse(null, { status: 204 });
      },
    );
    server.use(
      http.put("/api/settings/runtime", runtimeWrites),
      http.put("/api/settings/log-level", logWrites),
      http.put("/api/settings/lrclib", lrclibWrites),
      http.put("/api/settings/musicbrainz", musicBrainzWrites),
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: {
            ...settings.settings,
            publication_format: publicationFormat,
            publication_remove_sources: publicationRemoveSources,
            publication_auto_complete_albums: publicationAutoCompleteAlbums,
            lrclib_enabled: lrclibEnabled,
            log_level: logLevel,
            musicbrainz_mode: musicBrainz.mode,
            musicbrainz_base_url: musicBrainz.baseURL,
            musicbrainz_self_hosted_throttle: musicBrainz.throttle,
            musicbrainz_self_hosted_delay_seconds: musicBrainz.delay,
          },
        }),
      ),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    const concurrency = await screen.findByLabelText("Одновременные файлы");
    fireEvent.change(concurrency, { target: { value: "8 invalid" } });
    publicationFormat = "source";
    fireEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: /Формат публикации/ }),
      ).toHaveTextContent("Исходный формат"),
    );

    fireEvent.click(
      await screen.findByRole("button", { name: /Формат публикации/ }),
    );
    fireEvent.click(await screen.findByRole("option", { name: "M4A" }));
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(1));
    expect(
      screen.getByText(/M4A сохраняет AAC и ALAC без перекодирования/),
    ).toHaveAttribute("role", "note");
    fireEvent.click(
      await screen.findByRole("button", { name: /Формат публикации/ }),
    );
    fireEvent.click(
      await screen.findByRole("option", { name: "Исходный формат" }),
    );
    expect(runtimeWrites).toHaveBeenCalledTimes(1);
    releaseFirstFormatWrite();
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(publicationFormat).toBe("source"));
    expect(
      await screen.findByText("Формат публикации сохранён."),
    ).toBeInTheDocument();
    expect(concurrency).toHaveValue("8 invalid");
    expect(screen.queryByLabelText(/SHA-256/i)).not.toBeInTheDocument();
    expect(
      screen.queryByText(
        /SHA-256|Настройка применяется к последующим анализам/i,
      ),
    ).not.toBeInTheDocument();
    const concurrencyDescriptionIds =
      concurrency.getAttribute("aria-describedby")?.split(/\s+/) ?? [];
    expect(concurrencyDescriptionIds).toEqual(
      expect.arrayContaining([
        "source-file-concurrency-help",
        "settings-concurrency-error",
      ]),
    );
    expect(screen.getByText("Введите целое число от 1 до 32.")).toHaveAttribute(
      "id",
      "settings-concurrency-error",
    );
    expect(screen.getByText(/Целое число от 1 до 32/)).toBeInTheDocument();
    expect(
      screen.getByText("Есть несохранённое изменение параллельности анализа."),
    ).toBeInTheDocument();

    await selectSettingsTab("Провайдеры");
    fireEvent.change(
      screen.getByRole("textbox", { name: "Базовый URL MusicBrainz" }),
      {
        target: { value: "https://unsaved.musicbrainz.test" },
      },
    );
    fireEvent.change(
      screen.getByRole("textbox", { name: "Интервал запросов (секунды)" }),
      {
        target: { value: "invalid delay" },
      },
    );
    fireEvent.click(
      screen.getByLabelText(
        "Ограничивать частоту запросов к собственному MusicBrainz",
      ),
    );
    await waitFor(() => expect(musicBrainzWrites).toHaveBeenCalledTimes(1));
    fireEvent.change(screen.getByLabelText("Режим MusicBrainz"), {
      target: { value: "public" },
    });
    await waitFor(() => expect(musicBrainzWrites).toHaveBeenCalledTimes(2));

    await selectSettingsTab("Общие");
    fireEvent.click(
      screen.getByLabelText("Разрешить удаление исходников после публикации"),
    );
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(3));
    expect(
      await screen.findByText("Настройка удаления исходников сохранена."),
    ).toBeInTheDocument();
    fireEvent.click(
      screen.getByLabelText("Автоматически публиковать сопоставленные треки"),
    );
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(4));
    expect(
      await screen.findByText("Настройка автопубликации сохранена."),
    ).toBeInTheDocument();
    expect(screen.getByText(/даже если издание неполное/)).toHaveAttribute(
      "id",
      "album-completion-help",
    );
    await selectSettingsTab("Провайдеры");
    const lyrics = within(screen.getByRole("region", { name: "Тексты" }));
    const lrclib = lyrics.getByRole("switch", { name: "LRCLIB включён" });
    expect(lrclib).toBeChecked();
    fireEvent.click(lrclib);
    expect(lrclib).toBeDisabled();
    await waitFor(() => expect(lrclibWrites).toHaveBeenCalledTimes(1));
    expect(
      await screen.findByText("Настройка LRCLIB сохранена."),
    ).toBeInTheDocument();
    expect(lrclib).not.toBeChecked();
    expect(lrclib).toBeEnabled();
    expect(lyrics.queryByText(/несохранённые изменения LRCLIB/)).toBeNull();

    await selectSettingsTab("Общие");
    fireEvent.click(screen.getByRole("button", { name: /Уровень журнала/ }));
    fireEvent.click(await screen.findByRole("option", { name: "debug" }));
    await waitFor(() => expect(logWrites).toHaveBeenCalledTimes(1));
    expect(runtimeWrites).toHaveBeenCalledTimes(4);
    expect(logWrites).toHaveBeenCalledTimes(1);
    expect(musicBrainzWrites).toHaveBeenCalledTimes(2);
    await waitFor(() =>
      expect(
        readSettingsDraft(sessionStorage)?.sourceFileConcurrency?.value,
      ).toBe("8 invalid"),
    );
    expect(readSettingsDraft(sessionStorage)?.musicBrainzURL?.value).toBe(
      "https://unsaved.musicbrainz.test",
    );
    expect(readSettingsDraft(sessionStorage)?.musicBrainzDelay?.value).toBe(
      "invalid delay",
    );
  }, 15_000);

  it("offers a retry for a failed publication-format write using the captured value", async () => {
    let fail = true;
    let format = "mka";
    const bodies: unknown[] = [];
    const writes = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as { publication_format: string };
      bodies.push(body);
      if (fail)
        return HttpResponse.json({ message: "write failed" }, { status: 500 });
      format = body.publication_format;
      return new HttpResponse(null, { status: 204 });
    });
    server.use(
      http.put("/api/settings/runtime", writes),
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: { ...settings.settings, publication_format: format },
        }),
      ),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    await screen.findByLabelText("Одновременные файлы");
    fireEvent.click(screen.getByRole("button", { name: /Формат публикации/ }));
    fireEvent.click(await screen.findByRole("option", { name: "M4A" }));
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(1));
    const retry = await screen.findByRole("button", {
      name: "Повторить сохранение: формат публикации (M4A)",
    });
    expect(retry).toBeInTheDocument();

    fail = false;
    fireEvent.click(retry);
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(2));
    expect(bodies).toEqual([
      {
        publication_format: "m4a",
        expected: { publication_format: "mka" },
      },
      {
        publication_format: "m4a",
        expected: { publication_format: "mka" },
      },
    ]);
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: /Формат публикации/ }),
      ).toHaveTextContent("M4A"),
    );
  });

  it("does not expose a retry for an older failed selection after a newer choice succeeds", async () => {
    const failFirst = true;
    let releaseFirst!: () => void;
    const firstReady = new Promise<void>((resolve) => {
      releaseFirst = resolve;
    });
    let format = "mka";
    const bodies: unknown[] = [];
    const writes = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as { publication_format: string };
      bodies.push(body);
      if (bodies.length === 1) {
        await firstReady;
        if (failFirst)
          return HttpResponse.json(
            { message: "stale write failed" },
            { status: 500 },
          );
      }
      format = body.publication_format;
      return new HttpResponse(null, { status: 204 });
    });
    server.use(
      http.put("/api/settings/runtime", writes),
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: { ...settings.settings, publication_format: format },
        }),
      ),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    await screen.findByLabelText("Одновременные файлы");
    const formatButton = screen.getByRole("button", {
      name: /Формат публикации/,
    });
    fireEvent.click(formatButton);
    fireEvent.click(await screen.findByRole("option", { name: "M4A" }));
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(1));

    fireEvent.click(formatButton);
    fireEvent.click(
      await screen.findByRole("option", { name: "Исходный формат" }),
    );
    releaseFirst();
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(2));
    expect(bodies).toEqual([
      {
        publication_format: "m4a",
        expected: { publication_format: "mka" },
      },
      {
        publication_format: "source",
        expected: { publication_format: "mka" },
      },
    ]);
    await waitFor(() =>
      expect(formatButton).toHaveTextContent("Исходный формат"),
    );
    expect(
      screen.queryByRole("button", {
        name: "Повторить сохранение: формат публикации (M4A)",
      }),
    ).not.toBeInTheDocument();
  });

  it("retries a failed log-level confirmation read without repeating its accepted PUT", async () => {
    let reads = 0;
    const logWrites = vi.fn(async ({ request }: { request: Request }) => {
      expect(await request.json()).toEqual({ level: "debug" });
      return new HttpResponse(null, { status: 204 });
    });
    server.use(
      http.put("/api/settings/log-level", logWrites),
      http.get("/api/settings", () => {
        reads += 1;
        if (reads === 2)
          return HttpResponse.json({ message: "read failed" }, { status: 500 });
        return json({
          ...settings,
          settings: {
            ...settings.settings,
            log_level: reads > 2 ? "debug" : "info",
          },
        });
      }),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    await screen.findByLabelText("Одновременные файлы");
    fireEvent.click(screen.getByRole("button", { name: /Уровень журнала/ }));
    fireEvent.click(await screen.findByRole("option", { name: "debug" }));
    await waitFor(() => expect(reads).toBe(2));
    expect(logWrites).toHaveBeenCalledTimes(1);
    const retry = screen.getByRole("button", {
      name: "Повторить подтверждение: уровень журнала (debug)",
    });
    expect(retry).toBeInTheDocument();

    fireEvent.click(retry);
    await waitFor(() => expect(reads).toBe(3));
    expect(logWrites).toHaveBeenCalledTimes(1);
    expect(
      screen.queryByRole("button", {
        name: "Повторить подтверждение: уровень журнала (debug)",
      }),
    ).not.toBeInTheDocument();
  });

  it("keeps numeric saves gated until concurrent general autosaves and their reads finish", async () => {
    let sourceConcurrency = 4;
    let logLevel = "info";
    let releaseFirstSave!: () => void;
    const firstSaveReady = new Promise<void>((resolve) => {
      releaseFirstSave = resolve;
    });
    const runtimeBodies: unknown[] = [];
    const runtimeWrites = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as {
        source_file_concurrency?: number;
      };
      runtimeBodies.push(body);
      if (runtimeBodies.length === 1) await firstSaveReady;
      if (body.source_file_concurrency !== undefined)
        sourceConcurrency = body.source_file_concurrency;
      return new HttpResponse(null, { status: 204 });
    });
    const logWrites = () => {
      logLevel = "debug";
      return new HttpResponse(null, { status: 204 });
    };
    server.use(
      http.put("/api/settings/runtime", runtimeWrites),
      http.put("/api/settings/log-level", logWrites),
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: {
            ...settings.settings,
            source_file_concurrency: sourceConcurrency,
            log_level: logLevel,
          },
        }),
      ),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    const concurrency = await screen.findByLabelText("Одновременные файлы");
    fireEvent.change(concurrency, { target: { value: "5" } });
    const saveConcurrency = screen.getByRole("button", {
      name: "Сохранить параллельность анализа",
    });
    fireEvent.click(saveConcurrency);
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(1));

    await applyDebugLogLevel();
    expect(saveConcurrency).toBeDisabled();
    fireEvent.click(saveConcurrency);
    expect(runtimeWrites).toHaveBeenCalledTimes(1);

    releaseFirstSave();
    await waitFor(() => expect(saveConcurrency).toBeEnabled());
    fireEvent.change(concurrency, { target: { value: "6" } });
    fireEvent.click(saveConcurrency);
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(2));
    expect(runtimeBodies).toEqual([
      {
        source_file_concurrency: 5,
        expected: { source_file_concurrency: 4 },
      },
      {
        source_file_concurrency: 6,
        expected: { source_file_concurrency: 5 },
      },
    ]);
  });

  it("serializes accepted autosaves across remount and lets a fresh choice win", async () => {
    let format = "mka";
    let level = "info";
    let failNextFormatConfirmation = false;
    let releaseFormat!: () => void;
    const formatReady = new Promise<void>((resolve) => {
      releaseFormat = resolve;
    });
    const runtimeBodies: unknown[] = [];
    const runtimeWrites = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as {
        publication_format: string;
        expected: { publication_format: string };
      };
      runtimeBodies.push(body);
      if (runtimeBodies.length === 1) await formatReady;
      format = body.publication_format;
      if (runtimeBodies.length === 3) failNextFormatConfirmation = true;
      return new HttpResponse(null, { status: 204 });
    });
    const logWrites = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as { level: string };
      level = body.level;
      return new HttpResponse(null, { status: 204 });
    });
    const settingsReads = vi.fn(() => {
      if (failNextFormatConfirmation) {
        failNextFormatConfirmation = false;
        return HttpResponse.json(
          { detail: "confirmation read failed" },
          { status: 500 },
        );
      }
      return json({
        ...settings,
        settings: {
          ...settings.settings,
          publication_format: format,
          log_level: level,
        },
      });
    });
    const installationReads = vi.fn(({ request }: { request: Request }) => {
      const kind = new URL(request.url).searchParams.get("package_kind");
      return json({
        installations: [activeFF, activeFP].filter(
          (item) => item.package_kind === kind,
        ),
      });
    });
    server.use(
      http.get("/api/settings", settingsReads),
      http.get("/api/tools/installations", installationReads),
      http.put("/api/settings/runtime", runtimeWrites),
      http.put("/api/settings/log-level", logWrites),
    );

    const oldView = renderSettings();
    await selectSettingsTab("Общие");
    await screen.findByLabelText("Одновременные файлы");
    fireEvent.click(screen.getByRole("button", { name: /Формат публикации/ }));
    fireEvent.click(await screen.findByRole("option", { name: "M4A" }));
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(1));
    fireEvent.click(screen.getByRole("button", { name: /Уровень журнала/ }));
    fireEvent.click(await screen.findByRole("option", { name: "debug" }));
    expect(
      screen.getByRole("button", { name: /Уровень журнала/ }),
    ).toHaveTextContent("debug");
    expect(logWrites).not.toHaveBeenCalled();

    oldView.unmount();
    renderSettings();
    await waitFor(() => expect(installationReads).toHaveBeenCalledTimes(4));
    expect(settingsReads).toHaveBeenCalledTimes(1);

    releaseFormat();
    await waitFor(() => expect(logWrites).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(settingsReads).toHaveBeenCalledTimes(4));
    const formatButton = await screen.findByRole("button", {
      name: /Формат публикации/,
    });
    expect(formatButton).toHaveTextContent("M4A");
    expect(
      screen.getByRole("button", { name: /Уровень журнала/ }),
    ).toHaveTextContent("debug");

    fireEvent.click(formatButton);
    fireEvent.click(
      await screen.findByRole("option", { name: "Исходный формат" }),
    );
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(settingsReads).toHaveBeenCalledTimes(5));
    expect(runtimeBodies).toEqual([
      {
        publication_format: "m4a",
        expected: { publication_format: "mka" },
      },
      {
        publication_format: "source",
        expected: { publication_format: "m4a" },
      },
    ]);
    expect(
      screen.getByRole("button", { name: /Формат публикации/ }),
    ).toHaveTextContent("Исходный формат");

    fireEvent.click(
      await screen.findByRole("button", { name: /Формат публикации/ }),
    );
    fireEvent.click(await screen.findByRole("option", { name: "M4A" }));
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(3));
    const retryConfirmation = await screen.findByRole("button", {
      name: "Повторить подтверждение: формат публикации (M4A)",
    });
    fireEvent.click(retryConfirmation);
    expect(
      await screen.findByText("Настройка подтверждена сервером."),
    ).toBeInTheDocument();

    const publicationFormatAfterConfirmation = await screen.findByRole(
      "button",
      { name: /Формат публикации/ },
    );
    fireEvent.click(publicationFormatAfterConfirmation);
    fireEvent.click(
      await screen.findByRole("option", { name: "Исходный формат" }),
    );
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(4));
    expect(runtimeBodies.slice(2)).toEqual([
      {
        publication_format: "m4a",
        expected: { publication_format: "source" },
      },
      {
        publication_format: "source",
        expected: { publication_format: "m4a" },
      },
    ]);
  });

  it("saves background load limits with a full queue map and preserves its draft", async () => {
    let saved = structuredClone(backgroundLoad);
    const writes = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as {
        values: typeof backgroundLoad;
        expected: typeof backgroundLoad;
      };
      expect(body).toEqual({
        values: {
          ...backgroundLoad,
          queue_workers: {
            ...backgroundLoad.queue_workers,
            "source-scan": 3,
          },
        },
        expected: backgroundLoad,
      });
      saved = body.values;
      return json(saved);
    });
    server.use(
      http.get("/api/settings/background-load", () => json(saved)),
      http.put("/api/settings/background-load", writes),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    expect(
      await screen.findByRole("heading", { name: "Фоновая нагрузка" }),
    ).toBeInTheDocument();
    const sourceScan = screen.getByRole("textbox", {
      name: /Сканирование источников/,
    });
    expect(sourceScan).toHaveValue("4");
    expect(
      screen.queryByRole("textbox", { name: /Фотографии артистов/ }),
    ).not.toBeInTheDocument();
    expect(
      screen.getByRole("textbox", { name: /Тяжёлые подпроцессы/ }),
    ).toHaveValue("4");
    expect(
      screen.getByRole("textbox", {
        name: /Параллельные фоновые задачи для собственного MusicBrainz/,
      }),
    ).toHaveValue("4");

    fireEvent.change(sourceScan, { target: { value: "3" } });
    await waitFor(() =>
      expect(
        readSettingsDraft(sessionStorage)?.backgroundQueueSourceScan?.value,
      ).toBe("3"),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить фоновую нагрузку" }),
    );
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(1));
    expect(
      await screen.findByText("Настройки фоновой нагрузки сохранены."),
    ).toBeInTheDocument();
    await waitFor(() => expect(sourceScan).toHaveValue("3"));
  });

  it("keeps a background load draft and reports a range error", async () => {
    const writes = vi.fn();
    server.use(http.put("/api/settings/background-load", writes));
    renderSettings();
    await selectSettingsTab("Общие");
    const sourceScan = await screen.findByRole("textbox", {
      name: /Сканирование источников/,
    });
    fireEvent.change(sourceScan, { target: { value: "33" } });
    expect(screen.getByText("Введите целое число от 1 до 32.")).toHaveAttribute(
      "role",
      "alert",
    );
    expect(sourceScan).toHaveAttribute("aria-invalid", "true");
    const save = screen.getByRole("button", {
      name: "Сохранить фоновую нагрузку",
    });
    expect(save).toBeEnabled();
    fireEvent.click(save);
    expect(sourceScan).toHaveFocus();
    expect(writes).not.toHaveBeenCalled();
    expect(sourceScan).toHaveValue("33");
  });

  it("adopts server changes to untouched background queues while another limit is dirty", async () => {
    let saved = structuredClone(backgroundLoad);
    server.use(http.get("/api/settings/background-load", () => json(saved)));
    renderSettings();
    await selectSettingsTab("Общие");
    const subprocesses = await screen.findByRole("textbox", {
      name: /Тяжёлые подпроцессы/,
    });
    fireEvent.change(subprocesses, { target: { value: "6" } });
    saved = {
      ...saved,
      queue_workers: { ...saved.queue_workers, "source-scan": 3 },
    };
    const refreshRead = nextResponseFor("/api/settings/background-load", "GET");
    fireEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    await refreshRead;
    await waitFor(() =>
      expect(
        screen.getByRole("textbox", { name: /Сканирование источников/ }),
      ).toHaveValue("3"),
    );
    expect(
      screen.getByRole("textbox", { name: /Тяжёлые подпроцессы/ }),
    ).toHaveValue("6");
    expect(
      screen.queryByRole("status", {
        name: "Конфликт настроек: фоновая нагрузка",
      }),
    ).toBeNull();
  });

  it("isolates a background load read failure and retries the section", async () => {
    let backgroundUnavailable = true;
    let logLevel = "info";
    const logWrites = () => {
      logLevel = "debug";
      return new HttpResponse(null, { status: 204 });
    };
    server.use(
      http.get("/api/settings/background-load", () =>
        backgroundUnavailable
          ? HttpResponse.json({ detail: "unavailable" }, { status: 503 })
          : json(backgroundLoad),
      ),
      http.put("/api/settings/log-level", logWrites),
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: { ...settings.settings, log_level: logLevel },
        }),
      ),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    const sectionError = await screen.findByText(
      /Не удалось загрузить лимиты фоновой нагрузки:/,
    );
    expect(sectionError).toHaveAttribute("role", "alert");
    expect(
      screen.queryByText(/Не удалось загрузить настройки и состояние сервера:/),
    ).toBeNull();

    await applyDebugLogLevel();

    backgroundUnavailable = false;
    fireEvent.click(screen.getByRole("button", { name: "Повторить загрузку" }));
    expect(
      await screen.findByRole("textbox", {
        name: /Сканирование источников/,
      }),
    ).toHaveValue("4");
  });

  it("focuses an invalid background field after closing the leave prompt", async () => {
    renderSettings();
    await selectSettingsTab("Общие");
    const sourceScan = await screen.findByRole("textbox", {
      name: /Сканирование источников/,
    });
    fireEvent.change(sourceScan, { target: { value: "33" } });
    await act(async () => {
      const tabChanged = new Promise<void>((resolve) => {
        window.addEventListener("hashchange", () => resolve(), { once: true });
      });
      await selectSettingsTab("Папки");
      await tabChanged;
    });
    act(() => {
      window.history.pushState(null, "", "#/library");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    const leave = await screen.findByRole("dialog", {
      name: "Несохранённые настройки",
    });
    fireEvent.click(
      within(leave).getByRole("button", { name: "Сохранить и уйти" }),
    );
    await waitFor(() =>
      expect(leave).toHaveTextContent(
        "Лимиты фоновой нагрузки должны быть целыми числами от 1 до 32.",
      ),
    );
    fireEvent.click(within(leave).getByRole("button", { name: "Остаться" }));
    await waitFor(() =>
      expect(
        screen.getByRole("textbox", { name: /Сканирование источников/ }),
      ).toHaveFocus(),
    );
    expect(window.location.hash).toBe("#/settings");
  });

  it("returns Stay focus to the clicked link before the invalid draft field", async () => {
    render(
      <>
        <a href="#/library">Library</a>
        <SettingsScreen />
      </>,
    );
    await selectSettingsTab("Общие");
    const sourceScan = await screen.findByRole("textbox", {
      name: /Сканирование источников/,
    });
    fireEvent.change(sourceScan, { target: { value: "33" } });
    const link = screen.getByRole("link", { name: "Library" });
    fireEvent.click(link);
    const leave = await screen.findByRole("dialog", {
      name: "Несохранённые настройки",
    });
    fireEvent.click(
      within(leave).getByRole("button", { name: "Сохранить и уйти" }),
    );
    await waitFor(() =>
      expect(leave).toHaveTextContent(
        "Лимиты фоновой нагрузки должны быть целыми числами от 1 до 32.",
      ),
    );
    fireEvent.click(within(leave).getByRole("button", { name: "Остаться" }));
    expect(link).toHaveFocus();
    expect(sourceScan).toHaveValue("33");
    expect(window.location.hash).toBe("#/settings");
  });

  it("holds the accepted Settings tab on browser Back and keeps the draft on leave", async () => {
    window.history.replaceState(null, "", "#/library");
    window.history.pushState(null, "", "#/settings?tab=tools");
    renderSettings();
    const tools = await screen.findByRole("tab", { name: "Инструменты" });
    expect(tools).toHaveAttribute("aria-selected", "true");
    const directory = screen.getByRole("textbox", {
      name: "Новый каталог инструментов",
    });
    act(() => directory.focus());
    fireEvent.change(directory, { target: { value: "/srv/draft-tools" } });

    act(() => window.history.back());
    const first = await screen.findByRole("dialog", {
      name: "Несохранённые настройки",
    });
    expect(tools).toHaveAttribute("aria-selected", "true");
    expect(window.location.hash).toBe("#/library");
    fireEvent.click(within(first).getByRole("button", { name: "Остаться" }));
    await waitFor(() => expect(directory).toHaveFocus());
    expect(window.location.hash).toBe("#/settings?tab=tools");

    act(() => window.history.back());
    const second = await screen.findByRole("dialog", {
      name: "Несохранённые настройки",
    });
    fireEvent.click(
      within(second).getByRole("button", { name: "Уйти, сохранив черновик" }),
    );
    expect(window.location.hash).toBe("#/library");
    expect(
      readSettingsDraft(sessionStorage)?.toolsDirectoryCandidate?.value,
    ).toBe("/srv/draft-tools");
    expect(second).not.toBeInTheDocument();
  });

  it("completes navigation after confirming a background load replacement during save and leave", async () => {
    let saved = structuredClone(backgroundLoad);
    const writes = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as { values: typeof backgroundLoad };
      saved = body.values;
      return json(saved);
    });
    server.use(
      http.get("/api/settings/background-load", () => json(saved)),
      http.put("/api/settings/background-load", writes),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    const sourceScan = await screen.findByRole("textbox", {
      name: /Сканирование источников/,
    });
    fireEvent.change(sourceScan, { target: { value: "3" } });
    saved = {
      ...saved,
      queue_workers: { ...saved.queue_workers, "source-scan": 5 },
    };
    fireEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    await screen.findByRole("status", {
      name: "Конфликт настроек: фоновая нагрузка",
    });

    act(() => {
      window.history.pushState(null, "", "#/library");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    const leave = await screen.findByRole("dialog", {
      name: "Несохранённые настройки",
    });
    fireEvent.click(
      within(leave).getByRole("button", { name: "Сохранить и уйти" }),
    );
    const confirmation = await screen.findByRole("dialog", {
      name: "Заменить сохранённое значение?",
    });
    fireEvent.click(
      within(confirmation).getByRole("button", {
        name: "Заменить сохранённое значение",
      }),
    );
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(window.location.hash).toBe("#/library"));
    expect(
      screen.queryByRole("dialog", { name: "Несохранённые настройки" }),
    ).toBeNull();
  });

  it("does not resolve a newer leave prompt when an old background load confirmation succeeds", async () => {
    let saved = structuredClone(backgroundLoad);
    let finishWrite: (() => void) | undefined;
    const pending = new Promise<void>((resolve) => {
      finishWrite = resolve;
    });
    const write = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as { values: typeof backgroundLoad };
      await pending;
      saved = body.values;
      return json(saved);
    });
    server.use(
      http.get("/api/settings/background-load", () => json(saved)),
      http.put("/api/settings/background-load", write),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    fireEvent.change(
      await screen.findByRole("textbox", { name: /Сканирование источников/ }),
      { target: { value: "3" } },
    );
    saved = {
      ...saved,
      queue_workers: { ...saved.queue_workers, "source-scan": 5 },
    };
    fireEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    await screen.findByRole("status", {
      name: "Конфликт настроек: фоновая нагрузка",
    });

    act(() => {
      window.history.pushState(null, "", "#/library");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    const leaveName = "Несохранённые настройки";
    fireEvent.click(
      within(await screen.findByRole("dialog", { name: leaveName })).getByRole(
        "button",
        { name: "Сохранить и уйти" },
      ),
    );
    const confirmation = await screen.findByRole("dialog", {
      name: "Заменить сохранённое значение?",
    });
    fireEvent.click(
      within(confirmation).getByRole("button", {
        name: "Заменить сохранённое значение",
      }),
    );
    await waitFor(() => expect(write).toHaveBeenCalledTimes(1));
    act(() => {
      window.history.pushState(null, "", "#/operations");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    finishWrite?.();

    await screen.findByText("Настройки фоновой нагрузки сохранены.");
    const newerPrompt = screen.getByRole("dialog", { name: leaveName });
    expect(window.location.hash).toBe("#/operations");
    fireEvent.click(
      within(newerPrompt).getByRole("button", { name: "Остаться" }),
    );
    expect(window.location.hash).toBe("#/settings");
  });

  it("keeps a background load draft on 409 and can take the saved limits", async () => {
    let saved = structuredClone(backgroundLoad);
    let conflict = true;
    const writes = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as { values: typeof backgroundLoad };
      if (conflict) {
        conflict = false;
        saved = {
          ...saved,
          queue_workers: { ...saved.queue_workers, "source-scan": 5 },
        };
        return HttpResponse.json(
          { detail: "background load changed" },
          { status: 409 },
        );
      }
      saved = body.values;
      return json(saved);
    });
    server.use(
      http.get("/api/settings/background-load", () => json(saved)),
      http.put("/api/settings/background-load", writes),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    const sourceScan = await screen.findByRole("textbox", {
      name: /Сканирование источников/,
    });
    fireEvent.change(sourceScan, { target: { value: "3" } });
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить фоновую нагрузку" }),
    );
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(1));
    const notice = await screen.findByRole("status", {
      name: "Конфликт настроек: фоновая нагрузка",
    });
    expect(sourceScan).toHaveValue("3");
    fireEvent.click(
      within(notice).getByRole("button", {
        name: "Взять сохранённое: фоновая нагрузка",
      }),
    );
    await waitFor(() => expect(sourceScan).toHaveValue("5"));
  });

  it("keeps a dirty group through refresh and 409 until explicitly replaced or taken saved", async () => {
    let sourceConcurrency = 4;
    const template = settings.settings.publication_path_template;
    let firstConflictAttempt = true;
    const writes = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as {
        source_file_concurrency: number;
        expected: { source_file_concurrency: number };
      };
      if (firstConflictAttempt) {
        firstConflictAttempt = false;
        expect(body).toEqual({
          source_file_concurrency: 8,
          expected: { source_file_concurrency: 6 },
        });
        sourceConcurrency = 7;
        return HttpResponse.json(
          { detail: "settings changed" },
          { status: 409 },
        );
      }
      return new HttpResponse(null, { status: 204 });
    });
    server.use(
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: {
            ...settings.settings,
            source_file_concurrency: sourceConcurrency,
            publication_path_template: template,
          },
        }),
      ),
      http.put("/api/settings/runtime", writes),
    );
    renderSettings();
    await selectSettingsTab("Общие");
    const concurrency = await screen.findByLabelText("Одновременные файлы");
    await selectSettingsTab("Папки");
    const templateInput = screen.getByLabelText("Шаблон пути публикации");
    fireEvent.change(templateInput, {
      target: { value: "{ALBUM_NAME}/draft" },
    });
    await selectSettingsTab("Общие");
    fireEvent.change(concurrency, { target: { value: "8" } });

    sourceConcurrency = 6;
    fireEvent.click(screen.getByRole("button", { name: "Обновить состояние" }));
    const conflict = await screen.findByRole("status", {
      name: "Конфликт настроек: параллельность анализа",
    });
    fireEvent.click(
      within(conflict).getByRole("button", {
        name: "Продолжить редактирование: параллельность анализа",
      }),
    );
    await selectSettingsTab("Общие");
    fireEvent.click(
      screen.getByRole("button", { name: "Сохранить параллельность анализа" }),
    );
    const confirmation = await screen.findByRole("dialog", {
      name: "Заменить сохранённое значение?",
    });
    expect(confirmation).toHaveTextContent("6");
    fireEvent.click(
      screen.getByRole("button", { name: "Заменить сохранённое значение" }),
    );
    await waitFor(() => expect(writes).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(concurrency).toHaveValue("8"));
    expect(templateInput).toHaveValue("{ALBUM_NAME}/draft");

    const renewedConflict = await screen.findByRole("status", {
      name: "Конфликт настроек: параллельность анализа",
    });
    expect(renewedConflict).toHaveTextContent("7");
    const takeSaved = within(renewedConflict).getByRole("button", {
      name: "Взять сохранённое: параллельность анализа",
    });
    await waitFor(() => expect(takeSaved).toBeEnabled());
    fireEvent.click(takeSaved);
    await waitFor(() =>
      expect(screen.getByLabelText("Одновременные файлы")).toHaveValue("7"),
    );
    expect(templateInput).toHaveValue("{ALBUM_NAME}/draft");
    expect(template).toBe(settings.settings.publication_path_template);
  });

  it("keeps the picked output directory as a draft until confirmation confirms no work is running", async () => {
    let running = true;
    let savedOutput = settings.settings.output_directory;
    const runningReads = vi.fn();
    const writes = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as {
        output_directory: string;
        expected: { output_directory: string };
      };
      expect(body).toEqual({
        output_directory: "/srv/music/candidate",
        expected: { output_directory: "/srv/music" },
      });
      savedOutput = body.output_directory;
      return new HttpResponse(null, { status: 204 });
    });
    server.use(
      http.get("/api/setup/directories", ({ request }) => {
        const url = new URL(request.url);
        expect(url.searchParams.get("offset")).toBe("0");
        const path = url.searchParams.get("path") ?? "";
        if (path === "/srv/music/candidate")
          return json({
            current_path: path,
            parent_path: "/srv/music",
            directories: [],
            roots: [],
            offset: 0,
          });
        return json({
          current_path: "/srv/music",
          parent_path: "/srv",
          directories: ["/srv/music/candidate"],
          roots: [],
          offset: 0,
        });
      }),
      http.get("/api/operations", ({ request }) => {
        const url = new URL(request.url);
        if (url.searchParams.get("state") !== "running")
          return json({ operations: [] });
        runningReads();
        return json({
          operations: running ? [{ ...operation, state: "running" }] : [],
        });
      }),
      http.get("/api/settings", () =>
        json({
          ...settings,
          settings: { ...settings.settings, output_directory: savedOutput },
        }),
      ),
      http.put("/api/settings/runtime", writes),
    );
    renderSettings();
    await selectSettingsTab("Папки");
    const outputInput = await screen.findByLabelText("Каталог публикации");
    fireEvent.click(
      within(outputInput.parentElement as HTMLElement).getByRole("button", {
        name: "Выбрать папку",
      }),
    );
    const picker = await screen.findByRole("dialog", {
      name: "Папка на сервере",
    });
    fireEvent.click(
      await within(picker).findByRole("button", { name: "candidate" }),
    );
    const choose = within(picker).getByRole("button", {
      name: "Выбрать папку",
    });
    await waitFor(() => expect(choose).toBeEnabled());
    fireEvent.click(choose);
    expect(outputInput).toHaveValue("/srv/music/candidate");
    expect(writes).not.toHaveBeenCalled();

    fireEvent.click(
      screen.getByRole("button", { name: "Сменить каталог публикации" }),
    );
    const confirmation = await screen.findByRole("dialog", {
      name: "Сменить каталог публикации?",
    });
    const confirm = within(confirmation).getByRole("button", {
      name: "Подтвердить смену каталога публикации",
    });
    fireEvent.click(confirm);
    expect(await within(confirmation).findByRole("alert")).toHaveTextContent(
      "Дождитесь завершения выполняющихся операций, прежде чем менять каталог публикации.",
    );
    expect(runningReads).toHaveBeenCalledOnce();
    expect(writes).not.toHaveBeenCalled();

    running = false;
    await waitFor(() => expect(confirm).toBeEnabled());
    fireEvent.click(confirm);
    await waitFor(() => expect(writes).toHaveBeenCalledOnce());
    await waitFor(() =>
      expect(
        screen.queryByRole("dialog", {
          name: "Сменить каталог публикации?",
        }),
      ).not.toBeInTheDocument(),
    );
    expect(screen.getByText("Каталог публикации изменён.")).toBeInTheDocument();
    expect(outputInput).toHaveValue("/srv/music/candidate");
  });

  it("continues queued autosaves and initial loading after an earlier write fails", async () => {
    let level = "info";
    let releaseFormat!: () => void;
    const formatReady = new Promise<void>((resolve) => {
      releaseFormat = resolve;
    });
    const runtimeWrites = vi.fn(async () => {
      await formatReady;
      return HttpResponse.json(
        { message: "format write failed" },
        { status: 500 },
      );
    });
    const logWrites = vi.fn(async ({ request }: { request: Request }) => {
      const body = (await request.json()) as { level: string };
      level = body.level;
      return new HttpResponse(null, { status: 204 });
    });
    const settingsReads = vi.fn(() => {
      return json({
        ...settings,
        settings: { ...settings.settings, log_level: level },
      });
    });
    const installationReads = vi.fn(({ request }: { request: Request }) => {
      const kind = new URL(request.url).searchParams.get("package_kind");
      return json({
        installations: [activeFF, activeFP].filter(
          (item) => item.package_kind === kind,
        ),
      });
    });
    server.use(
      http.get("/api/settings", settingsReads),
      http.get("/api/tools/installations", installationReads),
      http.put("/api/settings/runtime", runtimeWrites),
      http.put("/api/settings/log-level", logWrites),
    );

    const oldView = renderSettings();
    await selectSettingsTab("Общие");
    await screen.findByLabelText("Одновременные файлы");
    fireEvent.click(screen.getByRole("button", { name: /Формат публикации/ }));
    fireEvent.click(await screen.findByRole("option", { name: "M4A" }));
    await waitFor(() => expect(runtimeWrites).toHaveBeenCalledTimes(1));
    fireEvent.click(screen.getByRole("button", { name: /Уровень журнала/ }));
    fireEvent.click(await screen.findByRole("option", { name: "debug" }));
    oldView.unmount();
    renderSettings();
    await waitFor(() => expect(installationReads).toHaveBeenCalledTimes(4));
    expect(settingsReads).toHaveBeenCalledTimes(1);

    releaseFormat();
    await waitFor(() => expect(logWrites).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(settingsReads).toHaveBeenCalledTimes(3));
    await screen.findByLabelText("Одновременные файлы");
    expect(
      screen.getByRole("button", { name: /Уровень журнала/ }),
    ).toHaveTextContent("debug");
    expect(
      screen.queryByRole("button", {
        name: "Повторить сохранение: формат публикации (M4A)",
      }),
    ).not.toBeInTheDocument();
  });
});
