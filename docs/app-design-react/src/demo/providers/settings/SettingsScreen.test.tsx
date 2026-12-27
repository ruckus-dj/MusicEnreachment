import {
  act,
  fireEvent,
  render,
  renderHook,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { SettingsScreenView } from "../../../ui/features/settings/SettingsScreenView";
import { I18nProvider } from "../demoPreferences";
import { originalReleases } from "../library/catalogData";
import { enabledCatalogs, useDemoPriorities } from "./providerOrder";
import {
  type DemoSettings,
  initialDemoSettings,
  type SettingsScreenProps,
  useDemoSettingsModel,
} from "./SettingsScreen";
import { readSettingsDraft, writeSettingsDraft } from "./settingsDraft";

beforeEach(() => {
  window.sessionStorage.clear();
  writeSettingsDraft(window.sessionStorage, null);
  window.location.hash = "";
});
afterEach(() => vi.restoreAllMocks());

function SettingsScreen(props: SettingsScreenProps) {
  const model = useDemoSettingsModel(props);
  return <SettingsScreenView {...model} />;
}

it("follows Back between Settings tabs without prompting or losing a dirty draft", async () => {
  localStorage.setItem("music-design-v2-language", "en");
  window.history.replaceState(null, "", "#/settings?tab=tools");
  render(
    <I18nProvider>
      <SettingsScreen settings={initialDemoSettings} onSettings={vi.fn()} />
    </I18nProvider>,
  );
  expect(screen.getByRole("heading", { name: "Settings" })).toHaveFocus();
  const tools = screen.getByRole("tab", { name: "Tools" });
  expect(tools).toHaveAttribute("aria-selected", "true");
  fireEvent.change(screen.getByLabelText("New tools directory"), {
    target: { value: "/var/lib/melotrove/tools-next" },
  });
  fireEvent.click(screen.getByRole("tab", { name: "General" }));
  expect(window.location.hash).toBe("#/settings");

  window.history.back();
  await waitFor(() => expect(tools).toHaveAttribute("aria-selected", "true"));
  expect(window.location.hash).toBe("#/settings?tab=tools");
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  expect(screen.getByLabelText("New tools directory")).toHaveValue(
    "/var/lib/melotrove/tools-next",
  );
});

it("guards a dirty draft at unload and discards it only after confirming leave", async () => {
  localStorage.setItem("music-design-v2-language", "en");
  window.history.replaceState(null, "", "#/settings");
  const onSettings = vi.fn();
  render(
    <I18nProvider>
      <a href="#/library">Library</a>
      <SettingsScreen settings={initialDemoSettings} onSettings={onSettings} />
    </I18nProvider>,
  );
  const beforeUnload = () => {
    const event = new Event("beforeunload", { cancelable: true });
    fireEvent(window, event);
    return event.defaultPrevented;
  };
  expect(beforeUnload()).toBe(false);
  fireEvent.change(screen.getByLabelText(/concurrent files/i), {
    target: { value: "12" },
  });
  expect(beforeUnload()).toBe(true);
  fireEvent.click(screen.getByRole("link", { name: "Library" }));
  expect(window.location.hash).toBe("#/settings");
  const prompt = screen.getByRole("dialog", { name: "Unsaved settings" });
  expect(readSettingsDraft(window.sessionStorage)?.value.concurrency).toBe(
    "12",
  );
  fireEvent.click(
    within(prompt).getByRole("button", { name: "Discard draft and leave" }),
  );
  await waitFor(() => expect(window.location.hash).toBe("#/library"));
  expect(readSettingsDraft(window.sessionStorage)).toBeNull();
  expect(onSettings).not.toHaveBeenCalled();
  expect(beforeUnload()).toBe(false);
});

it("focuses a failed move preflight and returns focus to the review opener", () => {
  localStorage.setItem("music-design-v2-language", "en");
  window.history.replaceState(null, "", "#/settings?tab=tools");
  const start = vi.fn();
  render(
    <I18nProvider>
      <SettingsScreen
        settings={initialDemoSettings}
        onSettings={vi.fn()}
        toolMoves={{ active: false, visible: false, start }}
      />
    </I18nProvider>,
  );
  const destination = screen.getByLabelText("New tools directory");
  const check = screen.getByRole("button", { name: "Check move" });
  fireEvent.change(destination, { target: { value: "relative/tools" } });
  fireEvent.click(check);
  expect(screen.getByRole("alert")).toHaveFocus();

  fireEvent.change(destination, { target: { value: "/var/lib/new-tools" } });
  fireEvent.click(check);
  const review = screen.getByRole("dialog", { name: "Move tools directory" });
  fireEvent.click(within(review).getByRole("button", { name: "Cancel" }));
  expect(review).not.toBeInTheDocument();
  expect(check).toHaveFocus();
  expect(start).not.toHaveBeenCalled();
});

it("rechecks the saved tools directory when confirming an open move review", () => {
  localStorage.setItem("music-design-v2-language", "en");
  window.history.replaceState(null, "", "#/settings?tab=tools");
  const start = vi.fn();
  const element = (toolsPath: string) => (
    <I18nProvider>
      <SettingsScreen
        settings={{ ...initialDemoSettings, toolsPath }}
        onSettings={vi.fn()}
        toolMoves={{ active: false, visible: false, start }}
      />
    </I18nProvider>
  );
  const view = render(element(initialDemoSettings.toolsPath));
  fireEvent.change(screen.getByLabelText("New tools directory"), {
    target: { value: "/var/lib/new-tools" },
  });
  const check = screen.getByRole("button", { name: "Check move" });
  fireEvent.click(check);
  const review = screen.getByRole("dialog", { name: "Move tools directory" });
  view.rerender(element("/var/lib/tools-changed"));
  expect(review).toHaveTextContent(initialDemoSettings.toolsPath);
  fireEvent.click(within(review).getByRole("button", { name: "Confirm move" }));
  expect(start).not.toHaveBeenCalled();
  expect(review).not.toBeInTheDocument();
  expect(screen.getByText("Move settings changed. Check again.")).toBeVisible();
  expect(check).toHaveFocus();
});

it("rechecks install conflicts against the current inventory, not the displayed snapshot", () => {
  localStorage.setItem("music-design-v2-language", "en");
  window.history.replaceState(null, "", "#/settings?tab=tools");
  const start = vi.fn();
  const element = (unmanagedToolFiles: readonly string[] | undefined) => (
    <I18nProvider>
      <SettingsScreen
        settings={{
          ...initialDemoSettings,
          unmanagedToolFiles,
          selectedRelease: { ffmpeg: "8.0.1" },
        }}
        onSettings={vi.fn()}
        toolActivity={{ start }}
      />
    </I18nProvider>
  );
  const view = render(element(initialDemoSettings.unmanagedToolFiles));
  const download = within(
    screen.getByRole("region", { name: "FFmpeg · ffmpeg + ffprobe" }),
  ).getByRole("button", { name: "Download and verify without activation" });
  fireEvent.click(download);
  const review = screen.getByRole("dialog", {
    name: "Download and verify 8.0.1",
  });
  expect(review).toHaveTextContent("/ffmpeg/8.0.1/ffmpeg");
  view.rerender(element([]));
  fireEvent.click(
    within(review).getByRole("button", { name: "Confirm listed conflicts" }),
  );
  expect(start).not.toHaveBeenCalled();
  expect(review).not.toBeInTheDocument();
  expect(
    screen.getByText("Install settings changed. Check this version again."),
  ).toBeVisible();
  expect(download).toHaveFocus();
});

it("keeps a blocked output review open and rechecks the saved path before applying", async () => {
  localStorage.setItem("music-design-v2-language", "en");
  window.history.replaceState(null, "", "#/settings?tab=folders");
  const onSettings = vi.fn();
  const onOutputReset = vi.fn();
  const element = (currentOutput: string, running = false) => (
    <I18nProvider>
      <SettingsScreen
        settings={{
          ...initialDemoSettings,
          currentOutput,
          outputDemoExecution: running ? "running" : "idle",
        }}
        onSettings={onSettings}
        onOutputReset={onOutputReset}
        browseDirectory={async () => ({
          currentPath: "/srv/new-music",
          parentPath: "/srv",
          directories: [],
          offset: 0,
        })}
      />
    </I18nProvider>
  );
  const view = render(element("/srv/music", true));
  fireEvent.click(
    within(screen.getByRole("region", { name: "Publication" })).getByRole(
      "button",
      { name: "Choose folder" },
    ),
  );
  const picker = screen.getByRole("dialog", { name: "Server folder" });
  const choose = within(picker).getByRole("button", { name: "Choose folder" });
  await waitFor(() => expect(choose).toBeEnabled());
  fireEvent.click(choose);
  expect(screen.getByLabelText("Output directory")).toHaveValue(
    "/srv/new-music",
  );
  const open = screen.getByRole("button", { name: "Change output directory" });
  fireEvent.click(open);
  const review = screen.getByRole("dialog", {
    name: "Change publication directory?",
  });
  const confirm = within(review).getByRole("button", {
    name: "Confirm output directory change",
  });
  fireEvent.click(confirm);
  expect(within(review).getByRole("alert")).toHaveTextContent(
    /wait for running operations/i,
  );
  expect(onOutputReset).not.toHaveBeenCalled();

  view.rerender(element("/srv/server-edited"));
  fireEvent.click(confirm);
  expect(within(review).getByRole("alert")).toHaveTextContent(
    "Settings changed. Check the directory again.",
  );
  expect(onOutputReset).not.toHaveBeenCalled();
  expect(onSettings).not.toHaveBeenCalled();
  fireEvent.click(within(review).getByRole("button", { name: "Cancel" }));
  expect(review).not.toBeInTheDocument();
  expect(open).toHaveFocus();
});

it("edits and saves the default metadata interval in the demo", async () => {
  localStorage.setItem("music-design-v2-language", "en");
  let current: DemoSettings = {
    ...initialDemoSettings,
    musicBrainzMode: "public",
  };
  const element = () => (
    <I18nProvider>
      <SettingsScreen
        settings={current}
        onSettings={(next) => {
          current = next;
          view.rerender(element());
        }}
      />
    </I18nProvider>
  );
  const view = render(element());
  fireEvent.click(screen.getByRole("tab", { name: "Providers" }));
  const input = screen.getByLabelText("Metadata refresh interval (hours)");
  expect(input).toHaveValue(336);
  fireEvent.change(input, { target: { value: "500" } });
  fireEvent.click(
    screen.getByRole("button", { name: "Save and check MusicBrainz" }),
  );
  await waitFor(() => expect(current.musicBrainzMetadataInterval).toBe("500"));
});

it("keeps a saved provider target unverified until its check succeeds", async () => {
  localStorage.setItem("music-design-v2-language", "en");
  let current: typeof initialDemoSettings = {
    ...initialDemoSettings,
    musicBrainzMode: "self-hosted",
    musicBrainzURL: "https://old.example",
    musicBrainzDelay: "1",
  };
  let finishCheck: ((result: { ok: boolean }) => void) | undefined;
  const checkMusicBrainz = vi.fn(
    () =>
      new Promise<{ ok: boolean }>((resolve) => {
        finishCheck = resolve;
      }),
  );
  const element = () => (
    <I18nProvider>
      <SettingsScreen
        settings={current}
        onSettings={(next) => {
          current = next;
          view.rerender(element());
        }}
        checkMusicBrainz={checkMusicBrainz}
      />
    </I18nProvider>
  );
  const view = render(element());
  fireEvent.click(screen.getByRole("tab", { name: "Providers" }));
  const url = document.getElementById("settings-musicBrainzURL");
  if (!url) throw new Error("Missing provider URL field");
  fireEvent.change(url, { target: { value: "https://provider.example" } });
  const check = screen.getByRole("button", {
    name: "Save and check MusicBrainz",
  });
  fireEvent.click(check);
  await waitFor(() => expect(checkMusicBrainz).toHaveBeenCalledTimes(1));
  expect(check).toBeDisabled();
  expect(current).toMatchObject({
    musicBrainzURL: "https://provider.example",
    musicBrainzVerified: false,
  });

  await act(async () => finishCheck?.({ ok: false }));
  const alert = screen.getByRole("alert");
  expect(alert).toHaveTextContent(/MusicBrainz/i);
  expect(alert).toHaveFocus();
  expect(current.musicBrainzVerified).toBe(false);

  fireEvent.click(check);
  await waitFor(() => expect(checkMusicBrainz).toHaveBeenCalledTimes(2));
  current = { ...current, concurrency: "7" };
  view.rerender(element());
  await act(async () => finishCheck?.({ ok: true }));
  expect(current).toMatchObject({
    musicBrainzURL: "https://provider.example",
    musicBrainzVerified: true,
    concurrency: "7",
  });
  expect(screen.queryByRole("alert")).toBeNull();
});

it("keeps conflict actions scoped to one setting and rechecks replacement", async () => {
  localStorage.setItem("music-design-v2-language", "en");
  let current: typeof initialDemoSettings = {
    ...initialDemoSettings,
    concurrency: "4",
    musicBrainzMode: "self-hosted",
    musicBrainzURL: "https://old.example",
    musicBrainzDelay: "1",
  };
  let view: ReturnType<typeof render>;
  const onSettings = vi.fn((next: typeof initialDemoSettings) => {
    current = next;
    view.rerender(element());
  });
  const element = () => (
    <I18nProvider>
      <SettingsScreen settings={current} onSettings={onSettings} />
    </I18nProvider>
  );
  view = render(element());
  fireEvent.change(screen.getByLabelText(/concurrent files/i), {
    target: { value: "9" },
  });
  fireEvent.click(screen.getByRole("tab", { name: "Providers" }));
  const url = document.getElementById("settings-musicBrainzURL");
  if (!url) throw new Error("Missing provider URL field");
  fireEvent.change(url, { target: { value: "https://draft.example" } });
  fireEvent.click(screen.getByRole("tab", { name: "General" }));
  current = {
    ...current,
    concurrency: "8",
    musicBrainzURL: "https://remote.example",
  };
  view.rerender(element());
  fireEvent.click(
    screen.getByRole("button", {
      name: "Continue editing: analysis concurrency",
    }),
  );
  expect(
    screen.queryByRole("status", {
      name: "Settings conflict: analysis concurrency",
    }),
  ).toBeNull();
  expect(
    screen.getByRole("status", {
      name: "Settings conflict: MusicBrainz settings",
    }),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("tab", { name: "Providers" }));
  const openProviderReplacement = async () => {
    fireEvent.click(
      screen.getByRole("button", { name: "Save and check MusicBrainz" }),
    );
    return screen.findByRole("dialog", { name: "Replace saved value?" });
  };
  const firstDialog = await openProviderReplacement();
  expect(onSettings).not.toHaveBeenCalled();
  current = {
    ...current,
    musicBrainzURL: "https://newer.example",
    concurrency: "7",
  };
  view.rerender(element());
  fireEvent.click(
    within(firstDialog).getByRole("button", { name: "Replace saved value" }),
  );
  expect(onSettings).not.toHaveBeenCalled();
  expect(screen.queryByRole("dialog")).toBeNull();

  fireEvent.click(
    screen.getByRole("button", {
      name: "Use saved value: analysis concurrency",
    }),
  );
  expect(readSettingsDraft(window.sessionStorage)).toMatchObject({
    value: { concurrency: "7", musicBrainzURL: "https://draft.example" },
    baseline: { concurrency: "7", musicBrainzURL: "https://old.example" },
  });
  expect(onSettings).not.toHaveBeenCalled();

  const draftDialog = await openProviderReplacement();
  const updatedURL = document.getElementById("settings-musicBrainzURL");
  if (!updatedURL) throw new Error("Missing provider URL field");
  fireEvent.change(updatedURL, {
    target: { value: "https://draft-v2.example" },
  });
  fireEvent.click(
    within(draftDialog).getByRole("button", { name: "Replace saved value" }),
  );
  expect(onSettings).not.toHaveBeenCalled();

  const nextDialog = await openProviderReplacement();
  current = { ...current, concurrency: "6" };
  view.rerender(element());
  fireEvent.click(
    within(nextDialog).getByRole("button", { name: "Replace saved value" }),
  );
  expect(onSettings).toHaveBeenCalledTimes(1);
  expect(current).toEqual(
    expect.objectContaining({
      concurrency: "6",
      musicBrainzURL: "https://draft-v2.example",
    }),
  );
});

it("keeps the GitHub token draft across Settings tabs in memory", () => {
  localStorage.setItem("music-design-v2-language", "en");
  const onSettings = vi.fn();
  render(
    <I18nProvider>
      <SettingsScreen settings={initialDemoSettings} onSettings={onSettings} />
    </I18nProvider>,
  );
  fireEvent.click(screen.getByRole("tab", { name: "Tools" }));
  fireEvent.change(screen.getByLabelText("Personal access token"), {
    target: { value: "demo draft, not a token" },
  });
  fireEvent.click(screen.getByRole("tab", { name: "General" }));
  fireEvent.click(screen.getByRole("tab", { name: "Tools" }));
  expect(screen.getByLabelText("Personal access token")).toHaveValue(
    "demo draft, not a token",
  );
  expect(onSettings).not.toHaveBeenCalled();
});

it("preserves AcoustID verification across independent provider edits until key deletion", () => {
  localStorage.setItem("music-design-v2-language", "en");
  let current = { ...initialDemoSettings };
  const onSettings = vi.fn((next: typeof initialDemoSettings) => {
    current = next;
    view.rerender(element());
  });
  const element = () => (
    <I18nProvider>
      <SettingsScreen settings={current} onSettings={onSettings} />
    </I18nProvider>
  );
  const view = render(element());
  fireEvent.click(screen.getByRole("tab", { name: "Providers" }));
  const key = screen.getByLabelText("AcoustID application key");
  fireEvent.change(key, { target: { value: "write-only-demo-key" } });
  fireEvent.click(screen.getByRole("button", { name: "Save AcoustID key" }));

  expect(onSettings).toHaveBeenLastCalledWith(
    expect.objectContaining({
      hasAcoustIDApplicationKey: true,
      acoustIDVerified: true,
    }),
  );
  expect(key).toHaveValue("");
  expect(
    screen.getByText(
      "The key is saved. Its value cannot be read from settings.",
    ),
  ).toBeInTheDocument();

  const priorities = renderHook(() =>
    useDemoPriorities(
      originalReleases,
      enabledCatalogs(current),
      current.preferences?.catalogRevision,
    ),
  );
  const north = originalReleases.find((r) => r.id === "north");
  if (!north) throw new Error("Missing release");
  const { album, tracks } = priorities.result.current.forRelease(north);
  expect(tracks[8].choices.find((c) => c.id === "Orbit")?.unavailable).toBe(
    true,
  );
  expect(tracks[7].choices.find((c) => c.id === "Orbit")?.unavailable).toBe(
    false,
  );
  expect(album.choices.find((c) => c.id === "Orbit")?.edition).toMatchObject({
    catalog: "OR-101",
    year: "2025",
    trackCount: 8,
  });
  expect(album.choices.find((c) => c.id === "Orbit")).toMatchObject({
    covered: 8,
    unavailable: false,
  });
  const double = {
    ...north,
    tracks: north.tracks.map((t, i) => ({
      ...t,
      medium: i + 1,
      displayedNumber: "01",
    })),
  };
  expect(priorities.result.current.forRelease(double).tracks[1].position).toBe(
    "2.01",
  );
  act(() =>
    priorities.result.current.forRelease(north).tracks[0].choose("Orbit"),
  );
  act(() => priorities.result.current.library.calculate());
  const providers = screen.getByRole("region", {
    name: "Metadata providers",
  });
  fireEvent.click(
    within(providers).getByRole("switch", { name: "LRCLIB is enabled" }),
  );
  expect(current.lrclibEnabled).toBe(false);
  const move = (name: string, index: number) =>
    fireEvent.change(
      within(providers).getByRole("combobox", { name: "Position · " + name }),
      { target: { value: String(index) } },
    );
  move("Local", 0);
  move("Local", 2);
  expect(current.preferences?.order?.catalogs).toEqual([
    "MusicBrainz",
    "Orbit",
    "Local",
  ]);
  move("Local", 0);
  move("Sleeve", 0);
  priorities.rerender();
  expect(priorities.result.current.library.preview?.stale).toBe(true);
  act(() => priorities.result.current.library.apply());
  expect(
    priorities.result.current.forRelease(north).album.current?.provider,
  ).toBe("MusicBrainz");
  act(() => priorities.result.current.library.calculate());
  expect(
    priorities.result.current.library.preview?.rows.find(
      (r) => r.id === "signals",
    ),
  ).toMatchObject({
    reason: "partial",
    coverage: { covered: 5, total: 6 },
    current: { provider: "MusicBrainz" },
    proposed: { provider: "Local" },
  });
  act(() => priorities.result.current.library.apply());
  expect(
    priorities.result.current.forRelease(north).album.current?.provider,
  ).toBe("Local");
  expect(priorities.result.current.forRelease(north).tracks[0].pinned).toBe(
    "Orbit",
  );
  expect(current.preferences?.order?.catalogs?.[0]).toBe("Local");
  expect(current.preferences?.order?.covers?.[0]).toBe("Sleeve");
  expect(current.lrclibEnabled).toBe(false);
  expect(current.hasAcoustIDApplicationKey).toBe(true);
  expect(current.acoustIDVerified).toBe(true);

  fireEvent.click(screen.getByRole("button", { name: "Delete AcoustID key" }));
  expect(onSettings).toHaveBeenLastCalledWith(
    expect.objectContaining({
      hasAcoustIDApplicationKey: false,
      acoustIDVerified: false,
    }),
  );
});

describe.each(["ru", "en"] as const)("SettingsScreen (%s)", (locale) => {
  it("keeps cleanup off by default and autosaves its changed value across tabs", () => {
    localStorage.setItem("music-design-v2-language", locale);
    let current = { ...initialDemoSettings };
    const onSettings = vi.fn((next) => {
      current = next;
      renderScreen.rerender(
        <I18nProvider>
          <SettingsScreen settings={current} onSettings={onSettings} />
        </I18nProvider>,
      );
    });
    const renderScreen = render(
      <I18nProvider>
        <SettingsScreen settings={current} onSettings={onSettings} />
      </I18nProvider>,
    );
    const section = screen.getByRole("region", {
      name: /source deletion|удаление исходников/i,
    });
    const cleanup = within(section).getByRole("checkbox");
    expect(cleanup).not.toBeChecked();
    expect(
      within(section).getByText(/off by default|выключено по умолчанию/i),
    ).toBeInTheDocument();
    fireEvent.click(cleanup);
    expect(cleanup).toBeChecked();
    fireEvent.click(screen.getByRole("tab", { name: /folders|папки/i }));
    expect(window.location.hash).toBe("#/settings?tab=folders");
    fireEvent.click(screen.getByRole("tab", { name: /general|общие/i }));
    expect(window.location.hash).toBe("#/settings");
    expect(
      within(
        screen.getByRole("region", {
          name: /source deletion|удаление исходников/i,
        }),
      ).getByRole("checkbox"),
    ).toBeChecked();
    expect(onSettings).toHaveBeenCalledWith(
      expect.objectContaining({
        sourceCleanupEnabled: true,
      }),
    );
  });

  it("keeps manual text edits out of effective settings until explicit save", () => {
    localStorage.setItem("music-design-v2-language", locale);
    const onSettings = vi.fn();
    render(
      <I18nProvider>
        <SettingsScreen
          settings={initialDemoSettings}
          onSettings={onSettings}
        />
      </I18nProvider>,
    );
    const input = screen.getByLabelText(
      /concurrent files|одновременные файлы/i,
    );
    fireEvent.change(input, { target: { value: "7" } });
    expect(onSettings).not.toHaveBeenCalled();
    fireEvent.click(
      screen.getByRole("button", {
        name: /save .*concurrency|сохранить .*параллельность/i,
      }),
    );
    expect(onSettings).toHaveBeenCalledWith(
      expect.objectContaining({ concurrency: "7" }),
    );
  });

  it("rejects invalid concurrency, exposes the error and focuses the field", () => {
    localStorage.setItem("music-design-v2-language", locale);
    const onSettings = vi.fn();
    render(
      <I18nProvider>
        <SettingsScreen
          settings={initialDemoSettings}
          onSettings={onSettings}
        />
      </I18nProvider>,
    );
    const input = screen.getByLabelText(
      /concurrent files|одновременные файлы/i,
    );
    fireEvent.change(input, { target: { value: "0" } });
    fireEvent.click(
      screen.getByRole("button", {
        name: /save .*concurrency|сохранить .*параллельность/i,
      }),
    );
    expect(input).toHaveFocus();
    expect(screen.getByRole("alert")).toHaveTextContent(
      /whole number|целое число/i,
    );
    expect(onSettings).not.toHaveBeenCalled();
  });

  it("saves background load, focuses an invalid field, and keeps it on remount", () => {
    localStorage.setItem("music-design-v2-language", locale);
    let current = { ...initialDemoSettings };
    const onSettings = vi.fn((next: typeof initialDemoSettings) => {
      current = next;
    });
    const element = () => (
      <I18nProvider>
        <SettingsScreen settings={current} onSettings={onSettings} />
      </I18nProvider>
    );
    let view = render(element());
    const input = screen.getByLabelText(
      /heavy subprocesses|тяжёлые подпроцессы/i,
    );
    fireEvent.change(input, { target: { value: "0" } });
    fireEvent.click(
      screen.getByRole("button", {
        name: /save background load|сохранить фоновую нагрузку/i,
      }),
    );
    expect(input).toHaveFocus();
    expect(screen.getByRole("alert")).toHaveTextContent(
      /whole number from 1 to 32|целое число от 1 до 32/i,
    );
    expect(onSettings).not.toHaveBeenCalled();

    fireEvent.change(input, { target: { value: "5" } });
    fireEvent.click(
      screen.getByRole("button", {
        name: /save background load|сохранить фоновую нагрузку/i,
      }),
    );
    expect(onSettings).toHaveBeenCalledWith(
      expect.objectContaining({
        backgroundLoad: expect.objectContaining({ subprocess_limit: 5 }),
      }),
    );
    expect(current.backgroundLoad?.subprocess_limit).toBe(5);
    expect(Object.keys(current.backgroundLoad?.queue_workers ?? {})).toEqual([
      "source-scan",
      "matching-local",
      "publication-preparation",
    ]);

    view.unmount();
    view = render(element());
    expect(
      screen.getByLabelText(/heavy subprocesses|тяжёлые подпроцессы/i),
    ).toHaveValue("5");
  });

  it("applies a confirmed background load replacement", () => {
    localStorage.setItem("music-design-v2-language", locale);
    let current: DemoSettings = {
      ...initialDemoSettings,
      backgroundLoad: structuredClone(initialDemoSettings.backgroundLoad!),
    };
    const onSettings = vi.fn((next: DemoSettings) => {
      current = next;
    });
    const element = () => (
      <I18nProvider>
        <SettingsScreen settings={current} onSettings={onSettings} />
      </I18nProvider>
    );
    const view = render(element());
    const sourceScan = screen.getByRole("textbox", {
      name: /source scan|сканирование источников/i,
    });
    fireEvent.change(sourceScan, { target: { value: "3" } });
    current = {
      ...current,
      backgroundLoad: {
        ...current.backgroundLoad!,
        queue_workers: {
          ...current.backgroundLoad!.queue_workers,
          "source-scan": 5,
        },
      },
    };
    view.rerender(element());
    fireEvent.click(
      screen.getByRole("button", {
        name: /save background load|сохранить фоновую нагрузку/i,
      }),
    );
    const confirmation = screen.getByRole("dialog", {
      name: /replace saved value|заменить сохранённое значение/i,
    });
    fireEvent.click(
      within(confirmation).getByRole("button", {
        name: /replace saved value|заменить сохранённое значение/i,
      }),
    );
    expect(onSettings).toHaveBeenCalledWith(
      expect.objectContaining({
        backgroundLoad: expect.objectContaining({
          queue_workers: expect.objectContaining({ "source-scan": 3 }),
        }),
      }),
    );
    expect(current.backgroundLoad?.queue_workers["source-scan"]).toBe(3);
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("focuses an invalid background load field after the leave prompt closes", async () => {
    localStorage.setItem("music-design-v2-language", locale);
    window.location.hash = "#/settings";
    const view = render(
      <I18nProvider>
        <SettingsScreen settings={initialDemoSettings} onSettings={vi.fn()} />
      </I18nProvider>,
    );
    const input = screen.getByLabelText(
      /heavy subprocesses|тяжёлые подпроцессы/i,
    );
    fireEvent.change(input, { target: { value: "0" } });
    window.history.pushState(null, "", "#/library");
    fireEvent(window, new PopStateEvent("popstate"));
    const dialog = await screen.findByRole("dialog", {
      name: /unsaved settings|несохранённые настройки/i,
    });
    fireEvent.click(
      within(dialog).getByRole("button", {
        name: /save and leave|сохранить и уйти/i,
      }),
    );
    expect(within(dialog).getByRole("alert")).toHaveTextContent(
      /1 to 32|от 1 до 32/i,
    );
    fireEvent.click(
      within(dialog).getByRole("button", {
        name: /stay|остаться/i,
      }),
    );
    await waitFor(() =>
      expect(
        screen.getByLabelText(/heavy subprocesses|тяжёлые подпроцессы/i),
      ).toHaveFocus(),
    );
    expect(window.location.hash).toBe("#/settings");
    view.unmount();
  });

  it("guards browser hash/back navigation and keeps an invalid draft when leaving", async () => {
    localStorage.setItem("music-design-v2-language", locale);
    window.location.hash = "#/settings";
    const view = render(
      <I18nProvider>
        <SettingsScreen settings={initialDemoSettings} onSettings={vi.fn()} />
      </I18nProvider>,
    );
    const input = screen.getByLabelText(
      /concurrent files|одновременные файлы/i,
    );
    fireEvent.change(input, { target: { value: "" } });
    window.history.pushState(
      null,
      "",
      "#/library?view=artists&publication=all&availability=all",
    );
    fireEvent(window, new PopStateEvent("popstate"));
    const dialog = await screen.findByRole("dialog");
    expect(window.location.hash).toBe("#/settings");
    fireEvent.click(
      within(dialog).getByRole("button", {
        name: /save and leave|сохранить и уйти/i,
      }),
    );
    expect(within(dialog).getByRole("alert")).toHaveTextContent(
      /whole number|целым числом/i,
    );
    expect(input).toHaveValue("");
    expect(window.location.hash).toBe("#/settings");
    fireEvent.click(
      within(dialog).getByRole("button", {
        name: /leave and keep draft|уйти, сохранив черновик/i,
      }),
    );
    await waitFor(() =>
      expect(window.location.hash).toBe(
        "#/library?view=artists&publication=all&availability=all",
      ),
    );
    expect(readSettingsDraft(window.sessionStorage)?.value.concurrency).toBe(
      "",
    );
    view.unmount();
  });

  it("retains a manual tools-directory candidate without applying it", () => {
    localStorage.setItem("music-design-v2-language", locale);
    const onSettings = vi.fn();
    render(
      <I18nProvider>
        <SettingsScreen
          settings={initialDemoSettings}
          onSettings={onSettings}
        />
      </I18nProvider>,
    );
    fireEvent.click(screen.getByRole("tab", { name: /tools|инструменты/i }));
    fireEvent.change(
      screen.getByLabelText(/new tools directory|новый каталог инструментов/i),
      {
        target: { value: "/var/lib/melotrove/tools-next" },
      },
    );
    expect(onSettings).not.toHaveBeenCalled();
    expect(
      readSettingsDraft(window.sessionStorage)?.value.toolsPathCandidate,
    ).toBe("/var/lib/melotrove/tools-next");
  });

  it("records a manual tool catalog check without changing demo installations", () => {
    localStorage.setItem("music-design-v2-language", locale);
    vi.useFakeTimers();
    try {
      const onSettings = vi.fn();
      render(
        <I18nProvider>
          <SettingsScreen
            settings={initialDemoSettings}
            onSettings={onSettings}
          />
        </I18nProvider>,
      );
      fireEvent.click(screen.getByRole("tab", { name: /tools|инструменты/i }));
      const summary = screen.getByRole("region", {
        name: /managed tools|управляемые инструменты/i,
      });
      expect(
        within(summary).getByText(
          /catalog has not been checked yet|каталог ещё не проверялся/i,
        ),
      ).toBeInTheDocument();
      fireEvent.click(
        within(summary).getByRole("button", {
          name: /refresh catalog|обновить каталог/i,
        }),
      );
      expect(
        within(summary).getByRole("button", {
          name: /refreshing catalog|обновление каталога/i,
        }),
      ).toBeDisabled();
      act(() => {
        vi.runOnlyPendingTimers();
      });
      expect(
        within(summary).getByText(
          /last successful catalog check|последняя успешная проверка каталога/i,
        ),
      ).toBeInTheDocument();
      expect(
        within(summary).queryByRole("button", {
          name: /refreshing catalog|обновление каталога/i,
        }),
      ).not.toBeInTheDocument();
      expect(onSettings).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
    }
  });

  it("shows a field-level MusicBrainz error and focuses the invalid URL", async () => {
    localStorage.setItem("music-design-v2-language", locale);
    const onSettings = vi.fn();
    render(
      <I18nProvider>
        <SettingsScreen
          settings={initialDemoSettings}
          onSettings={onSettings}
        />
      </I18nProvider>,
    );
    fireEvent.click(screen.getByRole("tab", { name: /providers|провайдеры/i }));
    fireEvent.change(
      screen.getByRole("combobox", {
        name: /MusicBrainz mode|режим MusicBrainz/i,
      }),
      { target: { value: "self-hosted" } },
    );
    const input = screen.getByLabelText(
      /MusicBrainz base URL|базовый URL MusicBrainz/i,
    );
    fireEvent.change(input, { target: { value: "not-a-url" } });
    fireEvent.click(
      screen.getByRole("button", {
        name: /save and check MusicBrainz|сохранить и проверить MusicBrainz/i,
      }),
    );
    expect(input).toHaveFocus();
    expect(
      screen.getByText(/valid HTTP\(S\) URL|корректный URL HTTP\(S\)/i),
    ).toBeInTheDocument();
    expect(onSettings).not.toHaveBeenCalled();
  });

  it("does not submit unsaved MusicBrainz URL or delay when a mode selector autosaves", async () => {
    localStorage.setItem("music-design-v2-language", locale);
    const onSettings = vi.fn();
    render(
      <I18nProvider>
        <SettingsScreen
          settings={initialDemoSettings}
          onSettings={onSettings}
        />
      </I18nProvider>,
    );
    fireEvent.click(screen.getByRole("tab", { name: /providers|провайдеры/i }));
    const chooseMode = (value: "public" | "self-hosted") => {
      fireEvent.change(
        screen.getByRole("combobox", {
          name: /MusicBrainz mode|режим MusicBrainz/i,
        }),
        { target: { value } },
      );
    };
    chooseMode("self-hosted");
    fireEvent.change(
      screen.getByLabelText(/MusicBrainz base URL|базовый URL MusicBrainz/i),
      { target: { value: "https://mb.example.org" } },
    );
    fireEvent.change(
      screen.getByLabelText(/request interval|интервал запросов/i),
      {
        target: { value: "3" },
      },
    );
    chooseMode("public");
    expect(onSettings).toHaveBeenLastCalledWith(
      expect.objectContaining({
        musicBrainzMode: "public",
        musicBrainzURL: "",
        musicBrainzDelay: "",
      }),
    );
    expect(readSettingsDraft(window.sessionStorage)?.value).toEqual(
      expect.objectContaining({
        musicBrainzURL: "https://mb.example.org",
        musicBrainzDelay: "3",
      }),
    );
  });

  it("rebases untouched provider props before saving while concurrency is dirty", () => {
    localStorage.setItem("music-design-v2-language", locale);
    const onSettings = vi.fn();
    const view = render(
      <I18nProvider>
        <SettingsScreen
          settings={initialDemoSettings}
          onSettings={onSettings}
        />
      </I18nProvider>,
    );
    fireEvent.change(
      screen.getByLabelText(/concurrent files|одновременные файлы/i),
      { target: { value: "9" } },
    );
    const current = {
      ...initialDemoSettings,
      musicBrainzMode: "self-hosted" as const,
      musicBrainzURL: "https://saved.example.org",
      musicBrainzDelay: "2",
      musicBrainzThrottle: true,
    };
    view.rerender(
      <I18nProvider>
        <SettingsScreen settings={current} onSettings={onSettings} />
      </I18nProvider>,
    );
    fireEvent.click(screen.getByRole("tab", { name: /providers|провайдеры/i }));
    fireEvent.click(
      screen.getByRole("button", {
        name: /save and check MusicBrainz|сохранить и проверить MusicBrainz/i,
      }),
    );
    expect(onSettings).toHaveBeenLastCalledWith(
      expect.objectContaining({
        concurrency: "4",
        musicBrainzMode: "self-hosted",
        musicBrainzURL: "https://saved.example.org",
        musicBrainzDelay: "2",
        musicBrainzThrottle: true,
      }),
    );
  });

  it("saves a concurrency edit on leave without overwriting newer provider values", async () => {
    localStorage.setItem("music-design-v2-language", locale);
    window.location.hash = "#/settings";
    const onSettings = vi.fn();
    const view = render(
      <I18nProvider>
        <SettingsScreen
          settings={initialDemoSettings}
          onSettings={onSettings}
        />
      </I18nProvider>,
    );
    fireEvent.change(
      screen.getByLabelText(/concurrent files|одновременные файлы/i),
      { target: { value: "9" } },
    );
    const latest = {
      ...initialDemoSettings,
      musicBrainzMode: "self-hosted" as const,
      musicBrainzURL: "https://latest.example.org",
      musicBrainzDelay: "6",
      musicBrainzThrottle: true,
    };
    view.rerender(
      <I18nProvider>
        <SettingsScreen settings={latest} onSettings={onSettings} />
      </I18nProvider>,
    );
    window.location.hash =
      "#/library?view=artists&publication=all&availability=all";
    await screen.findByRole("dialog");
    fireEvent.click(
      screen.getByRole("button", {
        name: /save and leave|сохранить и уйти/i,
      }),
    );
    expect(onSettings).toHaveBeenLastCalledWith(
      expect.objectContaining({
        concurrency: "9",
        musicBrainzMode: "self-hosted",
        musicBrainzURL: "https://latest.example.org",
        musicBrainzDelay: "6",
        musicBrainzThrottle: true,
      }),
    );
  });

  it("rebases toolsPath before a clean manual candidate starts", () => {
    localStorage.setItem("music-design-v2-language", locale);
    const view = render(
      <I18nProvider>
        <SettingsScreen settings={initialDemoSettings} onSettings={vi.fn()} />
      </I18nProvider>,
    );
    const current = { ...initialDemoSettings, toolsPath: "/var/lib/new-tools" };
    view.rerender(
      <I18nProvider>
        <SettingsScreen settings={current} onSettings={vi.fn()} />
      </I18nProvider>,
    );
    fireEvent.click(screen.getByRole("tab", { name: /tools|инструменты/i }));
    fireEvent.change(
      screen.getByLabelText(/new tools directory|новый каталог инструментов/i),
      { target: { value: "/var/lib/candidate" } },
    );
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("keeps an invalid draft across route unmount when session storage fails", async () => {
    localStorage.setItem("music-design-v2-language", locale);
    window.location.hash = "#/settings";
    const baseline = {
      concurrency: "4",
      matchingPairThreshold: "0.70",
      toolsPath: initialDemoSettings.toolsPath,
      toolsPathCandidate: "",
      publicationTemplate: initialDemoSettings.publicationTemplate ?? "",
      workDirectory: initialDemoSettings.workDirectory,
      outputDirectory: initialDemoSettings.currentOutput ?? "/srv/music",
      musicBrainzMode: "" as const,
      musicBrainzURL: "",
      musicBrainzDelay: "",
    };
    const stored = JSON.stringify({
      baseline,
      value: { ...baseline, concurrency: "5" },
    });
    const failingStorage = {
      getItem: () => stored,
      setItem: () => {
        throw new DOMException("full", "QuotaExceededError");
      },
      removeItem: () => {
        throw new DOMException("denied", "SecurityError");
      },
    } as unknown as Storage;
    vi.spyOn(window, "sessionStorage", "get").mockReturnValue(failingStorage);
    const props = { settings: initialDemoSettings, onSettings: vi.fn() };
    const first = render(
      <I18nProvider>
        <SettingsScreen {...props} />
      </I18nProvider>,
    );
    const input = screen.getByLabelText(
      /concurrent files|одновременные файлы/i,
    );
    fireEvent.change(input, { target: { value: "0" } });
    await screen.findByText(
      /browser storage is unavailable|хранилище браузера недоступно/i,
    );
    window.location.hash =
      "#/library?view=artists&publication=all&availability=all";
    await screen.findByRole("dialog");
    fireEvent.click(
      screen.getByRole("button", {
        name: /leave and keep draft|уйти, сохранив черновик/i,
      }),
    );
    first.unmount();
    window.history.replaceState(window.history.state, "", "#/settings");
    const second = render(
      <I18nProvider>
        <SettingsScreen {...props} />
      </I18nProvider>,
    );
    expect(
      screen.getByLabelText(/concurrent files|одновременные файлы/i),
    ).toHaveValue("0");
    expect(
      screen.getByText(
        /browser storage is unavailable|хранилище браузера недоступно/i,
      ),
    ).toBeInTheDocument();
    second.unmount();
  });
});
