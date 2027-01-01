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
import { createUUID } from "../../../ui/createUUID";
import { CommandReceipt } from "../../../ui/features/library/CommandReceipt";
import { completeIdentity } from "../../../ui/features/library/RecordingIdentity";
import { SettingsScreenView } from "../../../ui/features/settings/SettingsScreenView";
import { I18nProvider } from "../demoPreferences";
import {
  applyPlan,
  createIncomingState,
  getDraft,
  type IncomingPlan,
  runAutomaticMatching,
} from "../incoming/incomingModel";
import {
  effectivePublicationTags,
  type OriginalRelease,
  originalArtists,
  originalFiles,
  originalProviders,
  originalReleases,
} from "../library/catalogData";
import { usePublishedMatching } from "../library/publishedMatching";
import { identityChoices, identityId } from "../library/recordingIdentity";
import {
  compareRecording,
  providerRecording,
  sourceReference,
} from "../library/sourceMaps";
import { tagsComparisonModel } from "../library/TagsComparison";
import { useDemoLibraryProviderRefresh } from "../library/useDemoLibraryProviderRefresh";
import {
  createLocalProviderState,
  localProviderReleases,
} from "../local-catalog/localProviderModel";
import { saveMatchingLinks } from "../matching/matchingLinks";
import {
  applyMatchingReceiptPublication,
  prepareMatchingReceiptPublication,
} from "../matching/matchingReceiptPublication";
import {
  planDemoPublication,
  settleDemoPublication,
} from "../publication/libraryPublicationDemo";
import { fixturePublicationDestination } from "../publication/publicationOutput";
import {
  enabledCatalogs,
  enabledLyricsProviders,
  useDemoPriorities,
} from "./providerOrder";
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
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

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

it("keeps AcoustID verification, source pins and published matches independent across provider edits", async () => {
  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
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
  fireEvent.change(screen.getByLabelText("AcoustID user key"), {
    target: { value: "personal-demo-key" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Save AcoustID keys" }));

  expect(onSettings).toHaveBeenLastCalledWith(
    expect.objectContaining({
      hasAcoustIDApplicationKey: true,
      hasAcoustIDUserKey: true,
      acoustIDKeysVerified: true,
    }),
  );
  expect(key).toHaveValue("");
  expect(screen.getByText("AcoustID keys verified.")).toBeInTheDocument();

  const publish = vi.fn<(release: OriginalRelease) => boolean>(() => true);
  let artists = originalArtists;
  const priorities = renderHook(() =>
    useDemoPriorities(
      originalReleases,
      enabledCatalogs(current),
      current.preferences?.catalogRevision,
      artists,
      undefined,
      publish,
      false,
      undefined,
      current.preferences?.mode,
      enabledLyricsProviders(current),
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
  const source = () => priorities.result.current.forRelease(north);
  act(() => source().album.choose("MusicBrainz"));
  expect(source().album.pinned).toBeUndefined();
  expect(source().preview?.rows.every((r) => !r.path && !r.tags.length)).toBe(
    true,
  );
  act(() => source().preview?.confirm());
  expect(source().album.pinned).toBe("MusicBrainz");
  const receipt = source().receipt;
  if (receipt?.status !== "unknown") throw new Error("Missing source receipt");
  act(() => receipt.read("wrong"));
  expect(source().receipt?.status).toBe("unknown");
  act(() => receipt.read(receipt.id));
  expect(source().receipt).toMatchObject({
    status: "saved",
    queued: 0,
    request_id: receipt.id,
  });
  expect(source().receipt).not.toHaveProperty("updated");
  act(() => source().album.choose("MusicBrainz"));
  expect(source().preview?.token).toMatch(/^[a-f0-9]{64}$/);
  act(() => source().preview?.cancel());
  expect(source().review?.status).toBe("clear");
  act(() => source().album.choose(""));
  act(() => source().preview?.confirm());
  expect(source().album.pinned).toBeUndefined();
  expect(publish).not.toHaveBeenCalled();
  act(() => source().album.choose("Local"));
  expect(source().preview?.rows[0].reason).toBe("occupied");
  expect(source().preview?.rows[1].reason).toBe("protected");
  act(() => source().preview?.confirm());
  expect(source().album.pinned).toBeUndefined();
  act(() => source().preview?.cancel());
  expect(source().preview).toBeUndefined();
  expect(publish).not.toHaveBeenCalled();
  act(() =>
    priorities.result.current.forRelease(north).tracks[0].choose("Orbit"),
  );
  const pin = source().preview;
  expect(pin?.rows[0].change.before.saved).toBeNull();
  expect(pin?.rows[0].change.after.saved?.provider).toBe("orbit");
  expect(pin?.rows[0].path?.after).toContain("/2025 - Northern Lines/");
  expect(source().tracks[0].pinned).toBeUndefined();
  act(() => pin?.confirm());
  act(() => pin?.confirm());
  expect(publish).toHaveBeenCalledOnce();
  const accepted = publish.mock.calls[0][0];
  const first = accepted.tracks[0];
  expect(first.published?.sourceReference).toMatchObject({
    map: { provider: "Orbit" },
    generation: 1,
    epoch: 4,
  });
  expect(north.tracks[0].published?.sourceReference).toBeUndefined();
  expect(first.published?.sourceId).toBe(north.tracks[0].published?.sourceId);
  expect(first.published?.path).toBe(pin?.rows[0].path?.after);
  expect(first.published?.tags.DATE).toEqual(["2020"]);
  expect(first.metadataBaseline?.DATE).toEqual(["2020"]);
  expect(effectivePublicationTags(accepted, first).DATE).toEqual(["2020"]);
  expect(first.published?.tags.RELEASEDATE).toEqual(["2025"]);
  expect(first.metadataBaseline?.RELEASEDATE).toEqual(["2025"]);
  expect(effectivePublicationTags(accepted, first).RELEASEDATE).toEqual([
    "2025",
  ]);
  expect(pin?.rows[0].tags.map((tag) => tag.name)).toEqual(["RELEASEDATE"]);
  expect(accepted.tracks[1]).toBe(north.tracks[1]);
  act(() => source().tracks[0].choose(""));
  expect(source().preview?.target.provider).toBe("MusicBrainz");
  act(() => source().preview?.cancel());
  act(() => source().album.choose("Local"));
  expect(source().preview?.rows[0].reason).toBe("pinned");
  const hidden = source().preview?.hidden_album_changes[0];
  const pinned = source().preview?.rows.find(
    (row) => row.id === "north-t1",
  )?.change;
  expect(hidden?.position_id).toBe(pinned?.position_id);
  expect(hidden?.before.effective).not.toEqual(hidden?.after.effective);
  expect(pinned?.before.effective).toEqual(pinned?.after.effective);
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
  expect(source().preview?.stale).toBe(true);
  act(() => source().preview?.confirm());
  expect(publish).toHaveBeenCalledOnce();
  act(() => source().preview?.close());
  expect(source().preview).toBeUndefined();
  act(() => source().resume?.());
  expect(source().preview?.stale).toBe(true);
  act(() => source().preview?.cancel());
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
  // Only CURRENT still depends on MusicBrainz after the priority change.
  expect(priorities.result.current.protection.uses(north, "MusicBrainz")).toBe(
    true,
  );
  act(() => source().tracks[3].choose("Local"));
  expect(source().preview?.rows[0]).toMatchObject({
    originUnknown: true,
    incomplete: true,
  });
  expect(source().preview?.blocked).toBe(true);
  act(() => source().preview?.cancel());
  vi.useFakeTimers();
  try {
    act(() => source().tracks[2].choose("Local"));
    expect(source().preview?.rows[0].lyrics).toEqual({
      state: "needsPreparation",
      effect: "pending",
    });
    expect(source().preview?.rows[0].incomplete).toBeUndefined();
    act(() => source().preview?.fullReplacement?.change(true));
    expect(source().preview?.fullReplacement?.accepted).toBe(false);
    act(() => source().preview?.confirm());
    act(() => source().preview?.prepareLyrics?.());
    expect(source().preview?.rows[0].lyrics?.state).toBe("preparing");
    act(() => source().preview?.cancel());
    act(() => {
      vi.advanceTimersByTime(350);
    });
    act(() => source().tracks[2].choose("Local"));
    expect(source().preview?.rows[0].lyrics?.state).toBe("needsPreparation");
    act(() => source().preview?.prepareLyrics?.());
    artists = [...originalArtists];
    priorities.rerender();
    expect(source().preview?.stale).toBe(true);
    act(() => {
      vi.advanceTimersByTime(350);
    });
    act(() => source().preview?.refresh());
    expect(source().preview?.rows[0].lyrics?.state).toBe("needsPreparation");
    act(() => source().preview?.prepareLyrics?.());
    act(() => {
      vi.advanceTimersByTime(350);
    });
    expect(source().preview?.rows[0].lyrics).toEqual({
      state: "failed",
      effect: "keep",
      retryable: true,
    });
    expect(
      source().preview?.rows[0].tags.some((tag) => tag.name === "LYRICS"),
    ).toBe(false);
    act(() => source().preview?.fullReplacement?.change(true));
    const expired = source().preview;
    expect(expired?.fullReplacement?.accepted).toBe(true);
    act(() => {
      vi.advanceTimersByTime(300_000);
    });
    expect(source().preview?.rows[0].lyrics?.state).toBe("needsPreparation");
    expect(source().preview?.fullReplacement?.accepted).toBe(false);
    act(() => expired?.confirm());
    act(() => source().preview?.prepareLyrics?.());
    act(() => {
      vi.advanceTimersByTime(350);
    });
    act(() => source().preview?.fullReplacement?.change(true));
    const closedPlan = source().preview;
    expect(closedPlan?.fullReplacement?.accepted).toBe(true);
    act(() => closedPlan?.close());
    const resumeClosed = source().resume;
    act(() => {
      vi.advanceTimersByTime(300_000);
    });
    act(() => resumeClosed?.());
    expect(source().preview?.token).not.toBe(closedPlan?.token);
    expect(source().preview?.fullReplacement?.accepted).toBe(false);
    expect(source().preview?.rows[0].lyrics?.state).toBe("needsPreparation");
    const resumedPlan = source().preview;
    act(() => source().tracks[2].choose("Local"));
    const replacementToken = source().preview?.token;
    expect(replacementToken).not.toBe(resumedPlan?.token);
    act(() => resumedPlan?.close());
    act(() => resumedPlan?.cancel());
    act(() => resumedPlan?.refresh());
    expect(source().preview?.token).toBe(replacementToken);
    act(() => source().preview?.close());
    act(() => resumeClosed?.());
    expect(source().preview).toBeUndefined();
    act(() => source().resume?.());
    expect(source().preview?.token).toBe(replacementToken);
    act(() => source().preview?.prepareLyrics?.());
    act(() => {
      vi.advanceTimersByTime(350);
    });
    act(() => source().preview?.fullReplacement?.change(true));
    const previous = source().preview;
    act(() => previous?.prepareLyrics?.());
    expect(source().preview?.fullReplacement?.accepted).toBe(false);
    act(() => {
      vi.advanceTimersByTime(350);
    });
    act(() => previous?.confirm());
    expect(source().preview?.fullReplacement?.accepted).toBe(false);
    expect(source().preview?.rows[0].lyrics).toMatchObject({
      state: "absent",
      effect: "remove",
    });
    expect(source().tracks[2].pinned).toBeUndefined();
    expect(publish).toHaveBeenCalledOnce();
    act(() => source().preview?.cancel());
  } finally {
    vi.useRealTimers();
  }
  act(() => source().tracks[2].choose("Local"));
  expect(source().preview?.prepareLyrics).toBeUndefined();
  expect(source().preview?.rows[0].tags).toContainEqual({
    name: "LYRICS",
    before: [north.tracks[2].published?.lyrics],
    after: null,
    removed: true,
  });
  expect(enabledLyricsProviders(current)).toEqual(["Verse"]);
  act(() => source().preview?.fullReplacement?.change(true));
  const cachedAbsence = source().preview;
  fireEvent.click(
    within(providers).getByRole("switch", { name: "Verse is enabled" }),
  );
  priorities.rerender();
  expect(enabledLyricsProviders(current)).toEqual([]);
  expect(source().preview?.stale).toBe(true);
  act(() => cachedAbsence?.confirm());
  expect(publish).toHaveBeenCalledOnce();
  // Restore the exact same provider list without refreshing in between.
  fireEvent.click(
    within(providers).getByRole("switch", { name: "Verse is enabled" }),
  );
  priorities.rerender();
  expect(enabledLyricsProviders(current)).toEqual(["Verse"]);
  expect(source().preview?.stale).toBe(true);
  expect(source().preview?.fullReplacement?.accepted).toBe(false);
  act(() => cachedAbsence?.confirm());
  act(() => source().preview?.confirm());
  expect(publish).toHaveBeenCalledOnce();
  act(() => source().preview?.refresh());
  expect(source().preview?.stale).toBe(false);
  expect(source().preview?.rows[0].lyrics?.state).toBe("absent");
  expect(source().preview?.prepareLyrics).toBeUndefined();
  expect(source().preview?.fullReplacement?.accepted).toBe(false);
  act(() => source().preview?.confirm());
  expect(publish).toHaveBeenCalledOnce();
  fireEvent.click(
    within(providers).getByRole("switch", { name: "Verse is enabled" }),
  );
  priorities.rerender();
  act(() => source().preview?.refresh());
  expect(source().preview?.fullReplacement?.accepted).toBe(false);
  expect(source().preview?.prepareLyrics).toBeUndefined();
  expect(source().preview?.blocked).toBe(false);
  expect(source().preview?.rows[0].lyrics).toEqual({
    state: "disabled",
    effect: "keep",
    retryable: false,
  });
  expect(
    source().preview?.rows[0].tags.some((tag) => tag.name === "LYRICS"),
  ).toBe(false);
  fireEvent.click(
    within(providers).getByRole("switch", { name: "Verse is enabled" }),
  );
  priorities.rerender();
  expect(source().preview?.stale).toBe(true);
  act(() => source().preview?.refresh());
  expect(source().preview?.rows[0].lyrics?.state).toBe("absent");
  expect(source().preview?.rows[0].path?.after).toContain(
    "/2022 - Northern Lines/",
  );
  expect(source().preview?.rows[0].tags).toContainEqual(
    expect.objectContaining({ name: "RELEASESTATUS", removed: true }),
  );
  expect(source().preview?.fullReplacement?.accepted).toBe(false);
  act(() => source().preview?.confirm());
  expect(publish).toHaveBeenCalledOnce();
  act(() => source().preview?.fullReplacement?.change(true));
  act(() => source().preview?.close());
  act(() => source().resume?.());
  expect(source().preview?.fullReplacement?.accepted).toBe(false);
  act(() => source().preview?.fullReplacement?.change(true));
  const beforeArtistEdit = source().preview;
  artists = originalArtists.map((artist) =>
    artist.id === "mira"
      ? { ...artist, sortName: "Vale, Mira (edited)" }
      : artist,
  );
  priorities.rerender();
  expect(source().preview?.stale).toBe(true);
  act(() => beforeArtistEdit?.confirm());
  expect(publish).toHaveBeenCalledOnce();
  act(() => source().preview?.refresh());
  expect(source().preview?.fullReplacement?.accepted).toBe(false);
  expect(source().preview?.rows[0].tags).toContainEqual(
    expect.objectContaining({
      name: "ARTISTSORT",
      after: ["Vale, Mira (edited)"],
    }),
  );
  act(() => source().preview?.fullReplacement?.change(true));
  vi.useFakeTimers();
  try {
    act(() => source().preview?.confirm());
    expect(source().receipt?.status).toBe("saved");
    expect(source().tracks[2].pinned).toBe("Local");
    expect(source().review?.status).toBe("loading");
    expect(priorities.result.current.albumReview(north)).toBeUndefined();
    act(() => {
      vi.advanceTimersByTime(250);
    });
    const failed = source().review;
    if (failed?.status !== "error") throw new Error("Missing read failure");
    expect(priorities.result.current.albumReview(north)).toBeUndefined();
    act(() => failed.retry());
    act(() => {
      vi.advanceTimersByTime(250);
    });
    const oldReview = priorities.result.current.albumReview(north);
    if (!oldReview) throw new Error("Missing matching review");
    expect(source().review?.status).toBe("waiting");
    expect(oldReview.positions.map((row) => row.id)).toEqual(["north-t3"]);
    act(() => source().tracks[2].choose("Orbit"));
    expect(source().preview).toBeUndefined();
    expect(await oldReview.onConfirm("Orbit")).toBe("conflict");
    await act(async () => {
      await oldReview.onRefresh();
    });
    expect(source().review?.status).toBe("loading");
    expect(await oldReview.onConfirm()).toBe("conflict");
    act(() => {
      vi.advanceTimersByTime(250);
    });
    const fresh = priorities.result.current.albumReview(north);
    if (!fresh) throw new Error("Missing refreshed assignment");
    expect(fresh.revision).not.toBe(oldReview.revision);
    expect(await oldReview.onConfirm()).toBe("conflict");
    expect(publish).toHaveBeenCalledOnce();
    expect(north.tracks[2].published?.tags.RELEASESTATUS).toEqual([
      "Promotion",
    ]);
    await act(async () => {
      expect(await fresh.onConfirm()).toBe("confirmed");
      await fresh.onRefresh();
    });
    expect(await fresh.onConfirm()).toBe("conflict");
    act(() => {
      vi.advanceTimersByTime(250);
    });
    expect(source().review?.status).toBe("clear");
    expect(source().tracks[2].pinned).toBe("Local");
    expect(priorities.result.current.albumReview(north)).toBeUndefined();
    expect(publish).toHaveBeenCalledTimes(2);
  } finally {
    vi.useRealTimers();
  }
  const replaced = publish.mock.calls[1][0].tracks[2].published;
  expect(replaced?.tags.LYRICS).toBeUndefined();
  expect(replaced?.lyrics).toBeNull();
  expect(replaced?.automaticLyrics?.key).not.toBe(
    north.tracks[2].published?.automaticLyrics?.key,
  );
  expect(replaced?.tags.ARTISTSORT).toEqual(["Vale, Mira (edited)"]);
  expect(replaced?.tags.RELEASESTATUS).toBeUndefined();
  expect(replaced?.tags.COMMENT).toEqual(["Original rip"]);
  expect(replaced?.tags.DATE).toEqual(["2020"]);
  expect(replaced?.tags.RELEASEDATE).toEqual(["2022"]);
  const delayed = vi.fn<(release: OriginalRelease) => boolean>(() => true);
  vi.useFakeTimers();
  let latest = originalReleases;
  let owners = originalArtists;
  let settingsRevision = 0;
  const recovery = renderHook(() =>
    useDemoPriorities(
      latest,
      ["MusicBrainz", "Local"],
      settingsRevision,
      owners,
      undefined,
      delayed,
      false,
      undefined,
      "synced",
      [],
    ),
  );
  const recoveredSource = () =>
    recovery.result.current.forRelease(
      latest.find((r) => r.id === north.id) ?? north,
    );
  // Capture an ordinary plan and the callback before the review exists.
  const catalog = {
    releases: originalReleases,
    artists: originalArtists,
    files: originalFiles,
    destination: fixturePublicationDestination,
    inventoryVersion: 1,
    publicationHeld: recovery.result.current.publicationHeld,
  };
  const positions = [
    { release_id: north.id, position_id: "north-t3" },
    { release_id: north.id, position_id: "north-t1" },
  ];
  const [prepared, unaffected] = planDemoPublication(catalog, positions);
  expect(settleDemoPublication(catalog, prepared)).not.toBeNull();
  act(() => recoveredSource().tracks[2].choose("Local"));
  expect(recoveredSource().preview?.active_review).toBe(true);
  act(() => recoveredSource().preview?.cancel());
  expect(recoveredSource().review).toBeUndefined();
  expect(recoveredSource().tracks[2].pinned).toBeUndefined();
  act(() => recoveredSource().tracks[2].choose("Local"));
  act(() => recoveredSource().preview?.fullReplacement?.change(true));
  act(() => recoveredSource().preview?.confirm());
  const lost = recoveredSource().receipt;
  if (lost?.status !== "unknown") throw new Error("Missing lost pin response");
  expect(planDemoPublication(catalog, positions)[0].disposition).toBe(
    "blocked",
  );
  expect(planDemoPublication(catalog, positions)[1]).toEqual(unaffected);
  expect(settleDemoPublication(catalog, prepared)).toBeNull();
  expect(recovery.result.current.albumReview(north)).toBeUndefined();
  expect(recoveredSource().review).toBeUndefined();
  act(() => lost.read(lost.id));
  expect(recoveredSource().receipt?.status).toBe("saved");
  expect(recoveredSource().receipt).not.toHaveProperty("updated");
  expect(recoveredSource().receipt).toMatchObject({ queued: 1 });
  expect(recoveredSource().review?.status).toBe("loading");
  const heldSave = vi.fn(() => true);
  const heldMatch = renderHook(
    () =>
      usePublishedMatching(
        latest,
        ["Local"],
        0.7,
        0,
        "ru",
        heldSave,
        recovery.result.current.protection,
      )(north)?.rematch,
  );
  const heldModel = () => heldMatch.result.current;
  const heldEdition = heldModel()?.editions?.[0];
  if (!heldEdition) throw new Error("Missing held edition");
  act(() => heldModel()?.onCandidateChange(heldEdition.id));
  act(() => heldModel()?.onLoad());
  const firstHeld = heldModel()?.positions?.[0];
  if (!firstHeld) throw new Error("Missing held row");
  act(() => heldModel()?.onSelect(firstHeld.id, firstHeld.choices[0].id));
  act(() => heldModel()?.onPreview());
  expect(heldModel()?.preview?.blockers).toContainEqual({
    position_id: "north-t3",
    code: "pending_unverified",
  });
  expect(
    heldModel()?.preview?.pairs?.find((row) => row.id === "north-t3"),
  ).toMatchObject({
    pin: expect.stringContaining("Local"),
    pending: true,
    pending_proven: false,
    after: null,
    effects: { tags: "blocked", path: "blocked", file: "blocked" },
  });
  act(() => heldModel()?.onConfirm());
  expect(heldSave).not.toHaveBeenCalled();
  act(() => {
    vi.advanceTimersByTime(250);
  });
  const retry = recoveredSource().review;
  if (retry?.status !== "error") throw new Error("Missing recovery retry");
  act(() => retry.retry());
  act(() => {
    vi.advanceTimersByTime(250);
  });
  expect(recoveredSource().review?.status).toBe("waiting");
  const restored = recovery.result.current.albumReview(north);
  if (!restored) throw new Error("Missing recovered review");
  act(() => lost.read(lost.id));
  expect(recovery.result.current.albumReview(north)?.revision).toBe(
    restored.revision,
  );
  expect(delayed).not.toHaveBeenCalled();
  const deleted = {
    ...north,
    tracks: north.tracks.map((track) =>
      track.id === "north-t3" ? { ...track, published: null } : track,
    ),
  };
  latest = originalReleases.map((r) => (r === north ? deleted : r));
  recovery.rerender();
  act(() => {
    vi.advanceTimersByTime(250);
  });
  const withoutCurrent = recovery.result.current.albumReview(deleted);
  if (!withoutCurrent) throw new Error("Missing unresolved review");
  expect(await withoutCurrent.onConfirm()).toBe("conflict");
  expect(recoveredSource().review?.status).toBe("waiting");
  expect(delayed).not.toHaveBeenCalled();
  const edited = {
    ...north,
    tracks: north.tracks.map((track, i) =>
      i === 0 ? { ...track, title: "Keep this edit" } : track,
    ),
  };
  latest = originalReleases.map((r) => (r === north ? edited : r));
  owners = artists;
  settingsRevision++;
  recovery.rerender();
  expect(await restored.onConfirm()).toBe("conflict");
  expect(recovery.result.current.albumReview(north)).toBeUndefined();
  act(() => {
    vi.advanceTimersByTime(250);
  });
  expect(recoveredSource().review?.status).toBe("waiting");
  const reread = recovery.result.current.albumReview(edited);
  if (!reread) throw new Error("Missing current revision");
  expect(reread.revision).not.toBe(restored.revision);
  await act(async () => {
    expect(await reread.onConfirm()).toBe("confirmed");
    await reread.onRefresh();
  });
  act(() => {
    vi.advanceTimersByTime(250);
  });
  expect(recoveredSource().review?.status).toBe("clear");
  vi.useRealTimers();
  expect(delayed).not.toHaveBeenCalled();
  const savedChoice = recoveredSource().receipt;
  const oldInstallation = recoveredSource().installation;
  expect(settleDemoPublication(catalog, prepared)).toBeNull();
  const available = latest;
  const removed = {
    ...edited,
    tracks: edited.tracks.filter((track) => track.id !== "north-t3"),
  };
  for (const missing of [deleted, removed]) {
    latest = available.map((r) => (r === edited ? missing : r));
    recovery.rerender();
    expect(recoveredSource().installation?.preview).toBeUndefined();
    expect(recoveredSource().installation?.dismiss).toBeDefined();
    act(() => oldInstallation?.preview?.());
    expect(recoveredSource().preview).toBeUndefined();
    expect(delayed).not.toHaveBeenCalled();
  }
  const staleDismiss = recoveredSource().installation?.dismiss;
  latest = available;
  recovery.rerender();
  act(() => staleDismiss?.());
  act(() => recoveredSource().installation?.preview?.());
  expect(recoveredSource().preview?.fullReplacement?.accepted).toBe(false);
  act(() => recoveredSource().preview?.cancel());
  expect(recoveredSource().tracks[2].pinned).toBe("Local");
  act(() => recoveredSource().installation?.preview?.());
  act(() => recoveredSource().preview?.confirm());
  expect(delayed).not.toHaveBeenCalled();
  act(() => recoveredSource().preview?.fullReplacement?.change(true));
  act(() => recoveredSource().preview?.confirm());
  expect(recoveredSource().receipt).toBe(savedChoice);
  expect(recoveredSource().installation).toBeUndefined();
  expect(catalog.publicationHeld(north.id, "north-t3")).toBe(false);
  expect(delayed).toHaveBeenCalledOnce();
  expect(delayed.mock.calls[0][0].tracks[0]).toBe(edited.tracks[0]);
  expect(delayed.mock.calls[0][0].tracks[2].published?.tags.ARTISTSORT).toEqual(
    ["Vale, Mira (edited)"],
  );
  expect(delayed.mock.calls[0][0].tracks[2].published?.automaticLyrics).toEqual(
    north.tracks[2].published?.automaticLyrics,
  );
  expect(current.preferences?.order?.catalogs?.[0]).toBe("Local");
  expect(current.preferences?.order?.covers?.[0]).toBe("Sleeve");
  expect(current.lrclibEnabled).toBe(false);
  expect(current.hasAcoustIDApplicationKey).toBe(true);
  expect(current.acoustIDKeysVerified).toBe(true);

  const save = vi.fn<
    (before: OriginalRelease[], next: OriginalRelease[]) => boolean
  >(() => true);
  let library = originalReleases;
  let graphRevision = 0;
  let readRefresh: Parameters<typeof usePublishedMatching>[8];
  let busyRefresh = false;
  let changedGrant = false;
  const startCatalog = vi.fn<
    NonNullable<Parameters<typeof usePublishedMatching>[6]["startCatalog"]>
  >(() => ({ operation_id: createUUID() }));
  const startRefresh = vi.fn<
    NonNullable<Parameters<typeof usePublishedMatching>[6]["startRefresh"]>
  >(() =>
    busyRefresh
      ? ({ status: 409, detail: "catalog_match_busy" } as const)
      : { operation_id: createUUID() },
  );
  let catalogFailure = false;
  let refreshStage: boolean | "ready" = false;
  const actionReads: string[] = [];
  let standardAvailable = true;
  let useDefaults = false;
  let localEnabled = true;
  let mbEnabled = true;
  const standardRead = vi.fn(async () => ({ state: "succeeded" as const }));
  const matching = renderHook(
    (threshold: number) => {
      const catalogs = [
        ...(localEnabled ? ["Local"] : []),
        ...(mbEnabled ? ["MusicBrainz"] : []),
      ];
      const sources = useDemoPriorities(library, ["MusicBrainz", "Local"]);
      const standard = useDemoLibraryProviderRefresh(
        useDefaults
          ? undefined
          : standardAvailable
            ? { signals: standardRead, "north-japan-local": standardRead }
            : {},
        "en",
        library,
        catalogs,
        graphRevision,
        sources.protection,
      );
      const forAlbum = usePublishedMatching(
        library,
        catalogs,
        threshold,
        graphRevision,
        "en",
        save,
        {
          ...sources.protection,
          startRefresh,
          startCatalog,
          readRefreshAction: (_, id, action) => {
            actionReads.push(id);
            return changedGrant ? { ...action, refresh_token: "" } : action;
          },
          readCatalogOperation:
            catalogFailure || refreshStage
              ? () => ({
                  state: catalogFailure ? "failed" : "succeeded",
                  stage:
                    refreshStage === "ready" ? undefined : "refresh_required",
                })
              : undefined,
        },
        standard,
        readRefresh,
      );
      return { forAlbum, sources, standard };
    },
    { initialProps: 0.7 },
  );
  const model = () => matching.result.current.forAlbum(north)?.rematch;
  const finder = () => model()?.search;
  expect(finder()?.catalog).toBe("");
  expect(finder()?.limit).toBe("10");
  act(() => finder()?.onCatalogChange?.("Local"));
  act(() => finder()?.onLimitChange("2"));
  act(() => finder()?.onQueryChange(north.title));
  act(() => finder()?.onSearch());
  expect(finder()?.results?.count).toBeGreaterThan(2);
  const localHit = finder()?.results?.items[0];
  if (!localHit) throw new Error("Missing Local result");
  const oldPage = finder();
  act(() => finder()?.onNext());
  expect(finder()?.offset).toBe(2);
  act(() => oldPage?.onSelectItem(localHit));
  expect(model()?.candidate).toBe("");
  act(() => finder()?.onPrevious());
  act(() => finder()?.onSelectItem(localHit));
  expect(model()?.candidate).toBe(model()?.editions?.[0].id);
  act(() => finder()?.onCatalogChange?.("MusicBrainz"));
  act(() => finder()?.onSearch());
  const abandoned = finder()?.operation;
  if (!abandoned) throw new Error("Missing search operation");
  act(() => finder()?.onQueryChange("Northern"));
  act(() => abandoned.read(abandoned.operation_id));
  expect(finder()?.operation).toBeUndefined();
  const finishCatalog = (search = finder) => {
    const queued = search()?.operation;
    if (!queued) throw new Error("Missing queued operation");
    act(() => queued.read("other"));
    expect(search()?.operation?.state).toBe("queued");
    act(() => queued.read(queued.operation_id));
    expect(search()?.operation).toMatchObject({
      operation_id: queued.operation_id,
      state: "running",
    });
    act(() => search()?.operation?.read(queued.operation_id));
    expect(search()?.operation).toBeUndefined();
    return queued.operation_id;
  };
  act(() => finder()?.onSearch());
  const singleId = finishCatalog();
  const single = finder()?.results?.items[0];
  if (!single) throw new Error("Missing single-catalog result");
  act(() => finder()?.onSelectItem(single));
  expect(startCatalog).toHaveBeenLastCalledWith({
    provider: "musicbrainz",
    selected: single.id,
    search_operation_id: singleId,
  });
  expect(finishCatalog()).not.toBe(singleId);

  act(() => finder()?.onCatalogChange?.("Local"));
  act(() => finder()?.onSearch());
  const localCount = finder()?.results?.count;
  if (!localCount) throw new Error("Missing Local editions");
  act(() => finder()?.onCatalogChange?.(""));
  act(() => finder()?.onLimitChange(String(localCount + 1)));
  act(() => finder()?.onSearch());
  const firstId = finishCatalog();
  catalogFailure = true;
  matching.rerender(0.7);
  act(() => finder()?.onNext());
  const offline = finder()?.operation;
  if (!offline) throw new Error("Missing second page operation");
  act(() => offline.read(offline.operation_id));
  expect(finder()?.offset).toBe(localCount + 1);
  expect(finder()?.errors).toHaveLength(1);
  catalogFailure = false;
  matching.rerender(0.7);
  act(() => finder()?.onPrevious());
  const pageId = finishCatalog();
  expect(pageId).not.toBe(firstId);
  expect(finder()?.results?.items[0].provider).toBe("Local");
  const mbHit = finder()?.results?.items.find(
    (item) => item.provider === "MusicBrainz",
  );
  if (!mbHit) throw new Error("Missing MusicBrainz result");
  expect(mbHit.id).toBe(single.id);
  act(() => finder()?.onSelectItem(mbHit));
  expect(startCatalog).toHaveBeenLastCalledWith({
    provider: "musicbrainz",
    selected: mbHit.id,
    search_operation_id: pageId,
  });
  expect(finishCatalog()).not.toBe(pageId);
  act(() => finder()?.onCatalogChange?.("MusicBrainz"));
  for (const query of [
    mbHit.id,
    "https://musicbrainz.org/release/" + mbHit.id,
  ]) {
    act(() => finder()?.onQueryChange(query));
    act(() => finder()?.onSearch());
    expect(startCatalog).toHaveBeenLastCalledWith({
      provider: "musicbrainz",
      selected: query,
    });
    finishCatalog();
    expect(model()?.candidate).toBe(model()?.editions?.[4].id);
    expect(finder()?.results).toBeUndefined();
  }
  catalogFailure = true;
  matching.rerender(0.7);
  act(() => finder()?.onSearch());
  const failing = finder()?.operation;
  if (!failing) throw new Error("Missing lookup");
  act(() => failing.read(failing.operation_id));
  expect(actionReads).toEqual([]);
  expect(finder()?.errors).toHaveLength(1);
  expect(model()?.candidate).toBe("");
  catalogFailure = false;
  act(() => model()?.onCancel?.());
  const rooms = library.find((item) => item.id === "rooms");
  if (!rooms) throw new Error("Missing retired edition");
  const retired = () => matching.result.current.forAlbum(rooms)?.rematch;
  const roomsId = retired()?.editions?.[4].id;
  if (!roomsId) throw new Error("Missing MusicBrainz edition");
  act(() => retired()?.onCandidateChange(roomsId));
  expect(retired()?.refresh).toBeUndefined();
  act(() => retired()?.onLoad());
  const cancelled = retired()?.refresh;
  expect(cancelled).toMatchObject({
    action: "accepted",
    editionId: expect.stringMatching(/^[a-f0-9-]{36}$/),
  });
  expect(cancelled?.mbid).toBeTruthy();
  act(() => retired()?.onCancel?.());
  act(() => cancelled?.onRefresh?.());
  act(() => retired()?.onCandidateChange(roomsId));
  act(() => retired()?.onLoad());
  const expiredGrant = retired()?.refresh;
  matching.rerender(0.71);
  act(() => expiredGrant?.onRefresh?.());
  expect(retired()?.refresh).toBeUndefined();
  matching.rerender(0.7);
  act(() => retired()?.onLoad());
  const grant = retired()?.refresh;
  act(() => grant?.onRefresh?.());
  act(() => retired()?.onDismiss());
  act(() => retired()?.onCancel?.());
  act(() => grant?.onRefresh?.());
  const submitted = retired()?.refresh?.receipt;
  if (submitted?.status !== "unknown")
    throw new Error("Missing refresh receipt");
  act(() => submitted.read("wrong"));
  act(() => retired()?.onLoad());
  expect(retired()?.positions).toBeNull();
  act(() => submitted.read(submitted.id));
  act(() => submitted.read(submitted.id));
  expect(retired()?.refresh?.receipt?.status).toBe("saved");
  const pendingRefresh = retired()?.refresh?.operation;
  if (!pendingRefresh?.read) throw new Error("Missing pending refresh");
  expect(pendingRefresh.requestId).toBe(submitted.id);
  expect(pendingRefresh.operationId).not.toBe(submitted.id);
  expect(pendingRefresh.result).toBe("pending");
  expect(retired()?.refresh?.refreshed).toBe(false);
  act(() => pendingRefresh.read?.("wrong"));
  act(() => retired()?.onLoad());
  expect(retired()?.positions).toBeNull();
  act(() => pendingRefresh.read?.(submitted.id));
  act(() => pendingRefresh.read?.(submitted.id));
  expect(retired()?.refresh?.operation).toMatchObject({
    operationId: pendingRefresh.operationId,
    result: "preview_required",
  });
  expect(retired()?.refresh?.onRefresh).toBeUndefined();
  expect(retired()?.preview).toBeNull();
  act(() => retired()?.onLoad());
  const roomRows = retired()?.positions;
  if (!roomRows) throw new Error("Missing refreshed graph");
  act(() => retired()?.onSelect(roomRows[0].id, roomRows[0].choices[0].id));
  act(() => retired()?.onPreview());
  const oldRooms = retired();
  expect(oldRooms?.preview?.token).toBeTruthy();
  act(() => retired()?.onSelect(roomRows[1].id, ""));
  graphRevision++;
  matching.rerender(0.7);
  act(() => retired()?.onLoad());
  expect(retired()?.refresh?.action).toBe("accepted");
  act(() => retired()?.refresh?.onRefresh?.());
  const admission = retired()?.refresh?.operation;
  if (!admission?.read) throw new Error("Missing accepted operation");
  expect(admission.result).toBeUndefined();
  expect(retired()?.refresh?.refreshed).toBe(false);
  act(() => retired()?.onLoad());
  expect(retired()?.positions).toBeNull();
  act(() => admission.read?.(admission.requestId));
  expect(retired()?.refresh?.operation?.result).toBe("pending");
  act(() => retired()?.refresh?.operation?.read?.(admission.requestId));
  act(() => retired()?.onLoad());
  expect(
    retired()
      ?.positions?.slice(0, 3)
      .map((p) => p.selectedTargetId),
  ).toEqual([roomRows[0].choices[0].id, "", roomRows[2].choices[2].id]);
  expect(retired()?.preview).toBeNull();
  act(() => oldRooms?.onConfirm());
  const removedRoomPosition = matching.result.current.forAlbum({
    ...rooms,
    tracks: rooms.tracks.slice(1),
  })?.rematch;
  expect(removedRoomPosition?.error).toMatch(/disappeared/);
  act(() => removedRoomPosition?.onConfirm());
  act(() => retired()?.onSelect(roomRows[1].id, roomRows[1].choices[1].id));
  graphRevision++;
  matching.rerender(0.7);
  act(() => retired()?.onLoad());
  act(() => retired()?.refresh?.onRefresh?.());
  const completeRefresh = retired()?.refresh?.operation;
  if (!completeRefresh) throw new Error("Missing complete refresh");
  for (const result of ["pending", "preview_required"]) {
    act(() => retired()?.refresh?.operation?.read?.(completeRefresh.requestId));
    expect(retired()?.refresh?.operation?.result).toBe(result);
  }
  act(() => retired()?.onLoad());
  expect(retired()?.preview?.token).toBeTruthy();
  expect(retired()?.preview?.token).not.toBe(oldRooms?.preview?.token);
  expect(retired()?.manual?.accepted).not.toBe(true);
  graphRevision++;
  for (const field of [
    "request_id",
    "lookup_operation_id",
    "operation_id",
    "edition_id",
    "mbid",
  ] as const) {
    readRefresh = (request_id) => {
      const current = retired()?.refresh;
      const op = current?.operation;
      if (!current || !op?.lookupOperationId)
        throw new Error("Missing registered refresh");
      const reply = {
        request_id,
        lookup_operation_id: op.lookupOperationId,
        operation_id: op.operationId,
        edition_id: current.editionId,
        mbid: current.mbid,
        stage: "refresh",
        state: "succeeded",
        result: "preview_required" as const,
        response_saved: true,
      };
      reply[field] = createUUID();
      return reply;
    };
    matching.rerender(0.7);
    act(() => retired()?.onLoad());
    act(() => retired()?.refresh?.onRefresh?.());
    const operation = retired()?.refresh?.operation;
    if (!operation?.read) throw new Error("Missing result");
    act(() => operation.read?.(operation.requestId));
    expect(retired()?.refresh?.operation?.result).toBe("stale");
    expect(retired()?.refresh?.refreshed).toBe(false);
    expect(retired()?.preview).toBeNull();
  }
  for (const outcome of ["failed", "stale", "incomplete"] as const) {
    const read = vi.fn((_id: string) => outcome);
    readRefresh = read;
    matching.rerender(0.7);
    act(() => retired()?.onLoad());
    expect(retired()?.refresh?.action).toBe("accepted");
    act(() => retired()?.refresh?.onRefresh?.());
    const op = retired()?.refresh?.operation;
    if (!op?.read) throw new Error("Missing refresh result reader");
    act(() => op.read?.(op.requestId));
    act(() => op.read?.(op.requestId));
    expect(read).toHaveBeenCalledOnce();
    expect(read).toHaveBeenCalledWith(op.requestId);
    expect(retired()?.refresh?.operation?.result).toBe(outcome);
    expect(retired()?.refresh?.refreshed).toBe(false);
    expect(retired()?.refresh?.retry).toBe(outcome !== "incomplete");
    expect(retired()?.refresh?.onRefresh).toBeUndefined();
    expect(retired()?.preview).toBeNull();
    if (outcome === "incomplete") {
      act(() => retired()?.onLoad());
      expect(retired()?.refresh?.reason).toMatch(/incomplete/);
      expect(retired()?.positions).toBeNull();
    }
  }
  readRefresh = undefined;
  expect(standardRead).not.toHaveBeenCalled();
  expect(save).not.toHaveBeenCalled();
  for (const id of ["signals", "north-japan-local"]) {
    const release = library.find((item) => item.id === id);
    if (!release) throw new Error("Missing standard owner");
    const owner = () => matching.result.current.forAlbum(release)?.rematch;
    const editionId = owner()?.editions?.[4].id;
    if (!editionId) throw new Error("Missing standard edition");
    act(() => owner()?.onCandidateChange(editionId));
    act(() => owner()?.onLoad());
    if (id === "signals") {
      const revoked = owner()?.refresh;
      const mbid = revoked?.mbid;
      if (!mbid) throw new Error("Missing Signals MBID");
      standardAvailable = false;
      matching.rerender(0.7);
      act(() => revoked?.onRefresh?.());
      expect(standardRead).not.toHaveBeenCalled();
      act(() => owner()?.onLoad());
      expect(owner()?.refresh).toMatchObject({ action: "unavailable" });
      expect(owner()?.refresh?.reason).toMatch(/permission/);
      expect(owner()?.refresh?.onRefresh).toBeUndefined();
      act(() => owner()?.onCancel?.());
      standardAvailable = true;
      refreshStage = "ready";
      matching.rerender(0.7);
      for (const completed of [false, true]) {
        act(() => owner()?.search?.onCatalogChange?.("MusicBrainz"));
        act(() => owner()?.search?.onQueryChange(mbid));
        act(() => owner()?.search?.onSearch());
        const priorLookup = owner()?.search?.operation;
        if (!priorLookup) throw new Error("Missing Signals lookup before M19");
        if (completed) {
          act(() => priorLookup.read(priorLookup.operation_id));
          expect(owner()?.search?.selectedItem?.id).toBe(mbid);
        }
        const priorLoad = owner()?.onLoad;
        standardRead.mockRejectedValueOnce(new Error("M19 failed"));
        await act(async () => {
          expect(
            await matching.result.current.standard(id)?.action.onPress(),
          ).toBe(false);
        });
        act(() => priorLookup.read(priorLookup.operation_id));
        act(() => priorLoad?.());
        expect(owner()?.search?.operation).toBeUndefined();
        expect(owner()?.search?.selectedItem).toBeUndefined();
        expect(owner()?.positions).toBeNull();
        if (completed) {
          act(() => owner()?.onLoad());
          expect(owner()?.refresh?.action).toBe("standard");
          expect(owner()?.positions).toBeNull();
        } else expect(owner()?.candidate).toBe("");
        act(() => owner()?.onCancel?.());
      }
      act(() => owner()?.search?.onCatalogChange?.("MusicBrainz"));
      act(() => owner()?.search?.onQueryChange(mbid));
      act(() => owner()?.search?.onSearch());
      const readyLookup = owner()?.search?.operation;
      if (!readyLookup) throw new Error("Missing ready Signals lookup");
      const beforeReady = actionReads.length;
      act(() => readyLookup.read(readyLookup.operation_id));
      expect(owner()?.search?.selectedItem?.id).toBe(mbid);
      act(() => owner()?.onLoad());
      expect(owner()?.positions).toHaveLength(release.tracks.length);
      expect(owner()?.refresh).toBeUndefined();
      expect(actionReads).toHaveLength(beforeReady);
      act(() => owner()?.onCancel?.());
      refreshStage = true;
      act(() => owner()?.search?.onCatalogChange?.("MusicBrainz"));
      act(() => owner()?.search?.onQueryChange(mbid));
      act(() => owner()?.search?.onSearch());
      const lookup = owner()?.search?.operation;
      if (!lookup) throw new Error("Missing Signals lookup");
      const reads = actionReads.length;
      act(() => lookup.read(lookup.operation_id));
      expect(actionReads.slice(reads)).toEqual([lookup.operation_id]);
      expect(owner()?.refresh).toMatchObject({ action: "standard", mbid });
      expect(owner()?.positions).toBeNull();
      expect(owner()?.search?.selectedItem).toBeUndefined();
      refreshStage = false;
    }
    changedGrant = true;
    const beforeStale = startRefresh.mock.calls.length;
    act(() => owner()?.refresh?.onRefresh?.());
    expect(startRefresh).toHaveBeenCalledTimes(beforeStale);
    expect(owner()?.refresh?.reason).toMatch(/changed/);
    changedGrant = false;
    act(() => owner()?.onLoad());
    busyRefresh = true;
    act(() => owner()?.refresh?.onRefresh?.());
    const rejectedRequest = startRefresh.mock.calls.at(-1)?.[0];
    expect(rejectedRequest?.refresh_token).toMatch(/^[a-f0-9]{64}$/);
    const admissions = startRefresh.mock.calls.length;
    expect(owner()?.refresh?.reason).toMatch(/busy/);
    expect(owner()?.refresh?.operation).toBeUndefined();
    expect(owner()?.refresh?.receipt).toBeUndefined();
    busyRefresh = false;
    if (id === "signals") {
      await act(async () => {
        expect(
          await matching.result.current.standard(id)?.action.onPress(),
        ).toBe(true);
      });
      expect(owner()?.refresh?.refreshed).toBe(false);
      expect(owner()?.positions).toBeNull();
    }
    const beforeReread = actionReads.length;
    act(() => owner()?.onLoad());
    expect(actionReads.slice(beforeReread)).toEqual([
      rejectedRequest?.lookup_operation_id,
    ]);
    expect(owner()?.refresh?.refreshed).toBe(false);
    expect(owner()?.refresh?.onRefresh).toBeDefined();
    expect(owner()?.positions).toBeNull();
    expect(startRefresh).toHaveBeenCalledTimes(admissions);
    const before = standardRead.mock.calls.length;
    const refresh = owner()?.refresh;
    expect(refresh?.action).toBe("standard");
    await act(async () => {
      refresh?.onRefresh?.();
    });
    act(() => refresh?.onRefresh?.());
    const registration = owner()?.refresh?.receipt;
    if (registration?.status !== "unknown")
      throw new Error("Missing standard receipt");
    act(() => registration.read(registration.id));
    const runningRefresh = owner()?.refresh?.operation;
    expect(runningRefresh?.requestId).toBe(registration.id);
    const admittedRequest = startRefresh.mock.calls.at(-1)?.[0];
    expect(admittedRequest?.refresh_token).not.toBe(
      rejectedRequest?.refresh_token,
    );
    expect(admittedRequest?.lookup_operation_id).toBe(
      runningRefresh?.lookupOperationId,
    );
    expect(admittedRequest?.request_id).toBe(registration.id);
    expect(startRefresh).toHaveBeenCalledTimes(admissions + 1);
    expect(runningRefresh?.lookupOperationId).not.toBe(
      runningRefresh?.operationId,
    );
    expect(runningRefresh?.result).toBe("pending");
    expect(owner()?.refresh?.refreshed).toBe(false);
    act(() => runningRefresh?.read?.(registration.id));
    expect(owner()?.refresh?.refreshed).toBe(true);
    expect(startRefresh).toHaveBeenCalledTimes(admissions + 1);
    act(() => owner()?.onLoad());
    if (id === "signals")
      expect(owner()?.positions).toHaveLength(release.tracks.length);
    else {
      expect(owner()?.error).toMatch(/incomplete/);
      act(() => owner()?.onLoad());
      expect(owner()?.refresh).toBeUndefined();
      expect(owner()?.positions).toBeNull();
    }
    expect(standardRead).toHaveBeenCalledTimes(before);
    if (id === "signals") {
      const rows = owner()?.positions;
      if (!rows) throw new Error("Missing Signals mapping");
      act(() => owner()?.onSelect(rows[0].id, rows[0].choices[0].id));
      act(() => owner()?.onPreview());
      const loaded = owner();
      expect(loaded?.preview?.token).toBeTruthy();
      let finishRead: (() => void) | undefined;
      standardRead.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            finishRead = () => resolve({ state: "succeeded" });
          }),
      );
      const detailsAction = matching.result.current.standard(id)?.action;
      if (!detailsAction) throw new Error("Missing Signals refresh");
      let reading: Promise<boolean> | undefined;
      act(() => {
        reading = detailsAction.onPress();
        loaded?.onConfirm();
      });
      expect(owner()?.refresh?.pending).toBe(true);
      expect(owner()?.preview).toBeNull();
      act(() => owner()?.onLoad());
      const pendingMapping = owner();
      await act(async () => {
        finishRead?.();
        expect(await reading).toBe(true);
      });
      act(() => pendingMapping?.onLoad());
      act(() => loaded?.onLoad());
      act(() => loaded?.onConfirm());
      expect(save).not.toHaveBeenCalled();
      expect(owner()?.stale).toBe(true);
      expect(owner()?.preview).toBeNull();
      act(() => owner()?.onLoad());
      expect(owner()?.refresh).toBeUndefined();
      expect(owner()?.positions?.[0].selectedTargetId).toBe(
        rows[0].choices[0].id,
      );
      act(() => owner()?.onPreview());
      expect(owner()?.preview?.token).toBeTruthy();
      expect(owner()?.preview?.token).not.toBe(loaded?.preview?.token);
      act(() => owner()?.onSelect(rows[0].id, rows[0].choices[1].id));
      act(() => owner()?.onSelect(rows[2].id, ""));
      await act(async () => {
        await matching.result.current.standard(id)?.action.onPress();
      });
      expect(owner()?.stale).toBe(true);
      act(() => owner()?.onLoad());
      expect(
        owner()
          ?.positions?.slice(0, 4)
          .map((row) => row.selectedTargetId),
      ).toEqual([rows[0].choices[1].id, undefined, "", rows[3].choices[3].id]);
      expect(owner()?.refresh).toBeUndefined();
      expect(standardRead).toHaveBeenCalledTimes(before + 2);
    }
    act(() => owner()?.onCancel?.());
  }
  expect(standardRead).toHaveBeenCalledTimes(5);
  const details = (id: string) => matching.result.current.standard(id);
  const entry = library.find((item) => item.id === "signals");
  const target = details("signals");
  if (!entry || !target) throw new Error("Missing Signals search");
  const picker = () => matching.result.current.forAlbum(entry)?.rematch?.search;
  act(() => picker()?.onQueryChange(entry.title));
  act(() => picker()?.onSearch());
  finishCatalog(picker);
  const card = picker()?.results?.items.find(
    (item) => item.provider === "MusicBrainz" && item.id === target.mbid,
  );
  if (!card) throw new Error("Missing current Signals edition");
  act(() => picker()?.onSelectItem(card));
  finishCatalog(picker);
  expect(picker()?.selectedItem?.id).toBe(target.mbid);
  const beforeRefresh = picker();
  let finish: (() => void) | undefined;
  standardRead.mockImplementationOnce(
    () =>
      new Promise((resolve) => {
        finish = () => resolve({ state: "succeeded" });
      }),
  );
  let pendingRead: Promise<boolean> | undefined;
  act(() => {
    pendingRead = target.action.onPress();
  });
  expect(details("signals")?.action.disabled).toBe(true);
  act(() => beforeRefresh?.onCatalogChange?.("Local"));
  expect(picker()?.catalog).toBe("");
  act(() => picker()?.onCatalogChange?.("Local"));
  expect(picker()?.catalog).toBe("Local");
  act(() => picker()?.onCatalogChange?.("MusicBrainz"));
  expect(picker()?.catalog).toBe("Local");
  const starts = startCatalog.mock.calls.length;
  act(() => picker()?.onQueryChange(entry.title));
  act(() => picker()?.onSearch());
  expect(picker()?.results?.items[0]?.provider).toBe("Local");
  expect(startCatalog).toHaveBeenCalledTimes(starts);
  await act(async () => {
    finish?.();
    expect(await pendingRead).toBe(true);
  });
  useDefaults = true;
  graphRevision++;
  matching.rerender(0.7);
  expect(details("rooms")).toBeUndefined();
  const previousSignals = details("signals");
  const previousJapan = details("north-japan-local");
  if (!previousSignals || !previousJapan)
    throw new Error("Missing M19 actions");
  mbEnabled = false;
  matching.rerender(0.7);
  expect(details("signals")).toBeUndefined();
  expect(details("north-japan-local")).toBeUndefined();
  expect(await previousSignals.action.onPress()).toBe(false);
  mbEnabled = true;
  matching.rerender(0.7);
  expect(await previousJapan.action.onPress()).toBe(false);
  const restoredRooms = {
    ...rooms,
    catalogueMatches: {
      MusicBrainz: {
        edition: "p-rooms",
        positions: Object.fromEntries(
          roomRows.map((row, i) => [row.id, row.choices[i].id]),
        ),
      },
    },
  };
  library = library.map((item) =>
    item.id === rooms.id ? restoredRooms : item,
  );
  graphRevision++;
  matching.rerender(0.7);
  const roomsOwner = () =>
    matching.result.current.forAlbum(restoredRooms)?.rematch;
  act(() => roomsOwner()?.onLoad());
  const restoredLookup = roomsOwner()?.refresh;
  expect(restoredLookup?.action).toBe("standard");
  await act(async () => {
    expect(await details("rooms")?.action.onPress()).toBe(true);
  });
  expect(roomsOwner()?.refresh?.refreshed).toBe(true);
  act(() => restoredLookup?.onRefresh?.());
  act(() => roomsOwner()?.onLoad());
  expect(roomsOwner()?.positions).toHaveLength(rooms.tracks.length);
  expect(roomsOwner()?.refresh).toBeUndefined();
  expect(details("signals")?.fresh).toBe(false);
  expect(
    matching.result.current.standard("rooms", {
      edition_id: "p-rooms",
      mbid: "wrong",
    }),
  ).toBeUndefined();
  for (const id of ["signals", "north-japan-local"]) {
    const release = library.find((item) => item.id === id);
    if (!release) throw new Error("Missing M19 owner");
    const owner = () => matching.result.current.forAlbum(release)?.rematch;
    const editionId = owner()?.editions?.[4].id;
    if (!editionId) throw new Error("Missing M19 target");
    await act(async () => {
      expect(await details(id)?.action.onPress()).toBe(true);
    });
    act(() => owner()?.onCandidateChange(editionId));
    act(() => owner()?.onLoad());
    expect(owner()?.refresh).toBeUndefined();
    if (id === "signals")
      expect(owner()?.positions).toHaveLength(release.tracks.length);
    else expect(owner()?.error).toMatch(/incomplete/);
    act(() => owner()?.onCancel?.());
  }
  useDefaults = false;
  library = originalReleases;
  graphRevision++;
  matching.rerender(0.7);
  expect(details("rooms")).toBeUndefined();
  expect(details("signals")?.fresh).toBe(false);
  const choices = model()?.editions;
  if (!choices) throw new Error("Missing editions");
  act(() => model()?.onCandidateChange(choices[5].id));
  act(() => model()?.onLoad());
  const retainedFirst = model()?.positions?.[0];
  if (!retainedFirst) throw new Error("Missing retained edition row");
  act(() => model()?.onSelect(retainedFirst.id, retainedFirst.choices[0].id));
  act(() => model()?.onPreview());
  expect(model()?.preview?.blockers).toEqual([
    {
      position_id: "00000000-0000-0000-0000-000000000000",
      code: "edition_retained",
    },
  ]);
  act(() => model()?.onConfirm());
  expect(save).not.toHaveBeenCalled();
  act(() => model()?.onCandidateChange(choices[3].id));
  expect(model()?.error).toMatch(/another album/);
  act(() => model()?.onCandidateChange(choices[2].id));
  expect(model()?.error).toMatch(/Too few/);
  act(() => model()?.onCandidateChange(choices[0].id));
  act(() => model()?.onLoad());
  const weak = model()?.positions?.[0];
  if (!weak) throw new Error("Missing weak pair");
  expect(weak.selectedTargetId).toBeUndefined();
  expect(weak.choices[0].label).toMatch(/weak pair/);
  act(() => model()?.onSelect(weak.id, weak.choices[0].id));
  act(() => model()?.onPreview());
  const old = model();
  expect(old?.preview?.pairs?.map((row) => row.label)).toHaveLength(
    north.tracks.length,
  );
  expect(old?.preview?.token).toBeTruthy();
  expect(old?.preview?.pairs?.at(-1)?.effects).toEqual({
    tags: "unpublished",
    path: "unpublished",
    file: "unpublished",
  });
  expect(old?.preview?.pairs?.[0]).toMatchObject({
    id: weak.id,
    assignmentBefore: "automatic",
    assignmentAfter: "manual",
    originUnknown: true,
    needsApproval: false,
    effects: { tags: "unchanged", path: "unchanged", file: "unchanged" },
    weak: true,
    comparison: "same",
    currentRecording: { namespace: "musicbrainz" },
    proposedRecording: { namespace: "musicbrainz" },
  });
  expect(old?.preview?.pairs?.[1]).toMatchObject({
    assignmentBefore: "automatic",
    assignmentAfter: "automatic",
    weak: false,
    comparison: "different",
    recordingBound: true,
  });
  const proposed = old?.preview?.pairs?.[0].proposedRecording;
  const firstRecording = old?.preview?.pairs?.[0].recording_id;
  if (!firstRecording) throw new Error("Missing position recording");
  expect(
    old?.recording?.(firstRecording)?.alternatives?.length,
  ).toBeGreaterThan(0);
  expect(old?.recording?.("foreign")).toBeUndefined();
  const localRows = {
    artists: [],
    releases: [
      {
        provider: "Local",
        id: "edition",
        key: "key",
        tracks: [
          {
            id: "pair",
            recordingId: "rec",
            titleOverride: "",
            durationOverrideMs: null,
          },
        ],
      },
    ],
    recordings: [
      { id: "rec", provider: "MusicBrainz", key: "demo-rec-north-1" },
    ],
  };
  expect(providerRecording("Local", "key", "pair", localRows)).toEqual(
    proposed,
  );
  localRows.recordings[0].key = "not-a-recording";
  expect(providerRecording("Local", "key", "pair", localRows)).toBeUndefined();
  localRows.recordings[0].provider = "Local";
  const localKey = providerRecording("Local", "key", "pair", localRows);
  expect(localKey).toEqual({ namespace: "local", id: "rec" });
  expect(
    compareRecording(north.tracks[0], localKey, localRows).comparison,
  ).toBe("unknown");
  expect(
    compareRecording(
      { ...north.tracks[0], localRecordingId: "rec" },
      localKey,
      localRows,
    ).comparison,
  ).toBe("same");
  localRows.recordings.push({
    ...localRows.recordings[0],
    provider: "MusicBrainz",
  });
  expect(providerRecording("Local", "key", "pair", localRows)).toBeUndefined();
  for (const track of [
    { ...north.tracks[0], recordingId: "arbitrary" },
    { ...north.tracks[0], recordingId: null },
    {
      ...north.tracks[0],
      recordingProviderLinks: [
        { provider: "MusicBrainz", id: "demo-rec-north-1" },
        { provider: "MusicBrainz", id: "demo-rec-north-2" },
      ],
    },
  ]) {
    expect(compareRecording(track, proposed)).toMatchObject({
      comparison: "unknown",
      currentRecording: { namespace: "library" },
    });
  }
  matching.rerender(0.8);
  act(() => old?.onConfirm());
  expect(save).not.toHaveBeenCalled();
  expect(model()?.stale).toBe(true);
  act(() => model()?.onLoad());
  expect(model()?.positions?.[0].selectedTargetId).toBe(weak.choices[0].id);
  localEnabled = false;
  matching.rerender(0.8);
  expect(model()?.disabledDraftCatalog).toBe("Local");
  expect(model()?.error).toBeUndefined();
  expect(model()?.stale).toBe(true);
  localEnabled = true;
  matching.rerender(0.8);
  act(() => model()?.onLoad());
  expect(model()?.positions?.[0].selectedTargetId).toBe(weak.choices[0].id);
  const refreshedRows = model()?.positions;
  if (!refreshedRows) throw new Error("Missing refreshed positions");
  act(() => model()?.onSelect(weak.id, weak.choices[1].id));
  act(() => model()?.onSelect(refreshedRows[2].id, ""));
  matching.rerender(0.95);
  act(() => model()?.onLoad());
  expect(model()?.positions?.[3].selectedTargetId).toBeUndefined();
  matching.rerender(0.8);
  act(() => model()?.onLoad());
  expect(
    model()
      ?.positions?.map((row) => row.selectedTargetId)
      .slice(0, 4),
  ).toEqual([weak.choices[1].id, undefined, "", weak.choices[3].id]);
  act(() => model()?.onPreview());
  act(() => model()?.onConfirm());
  expect(model()?.preview).toBeNull();
  expect(save).not.toHaveBeenCalled();
  act(() => model()?.onSelect(weak.id, weak.choices[0].id));
  act(() => model()?.onSelect(refreshedRows[2].id, weak.choices[2].id));
  act(() => model()?.onLoad());
  act(() => model()?.onPreview());
  expect(model()?.preview?.token).not.toBe(old?.preview?.token);
  act(() => model()?.onDismiss());
  expect(model()?.preview).toBeNull();
  expect(model()?.positions?.[0].selectedTargetId).toBe(weak.choices[0].id);
  act(() => model()?.onPreview());
  const sourceForMatching = () =>
    matching.result.current.sources.forRelease(north);
  act(() => sourceForMatching().album.choose("MusicBrainz"));
  act(() => sourceForMatching().preview?.confirm());
  expect(model()?.stale).toBe(true);
  expect(model()?.preview).toBeNull();
  act(() => model()?.onLoad());
  act(() => model()?.onPreview());
  save.mockReturnValueOnce(false);
  act(() => model()?.onConfirm());
  expect(model()?.receipt?.status).toBe("rejected");
  expect(model()?.preview).toBeNull();
  save.mockClear();
  // Start with just one explicit confirmation of the original automatic pair.
  act(() => model()?.onCancel?.());
  act(() => model()?.onCandidateChange(choices[0].id));
  act(() => model()?.onLoad());
  act(() => model()?.onSelect(weak.id, weak.choices[0].id));
  act(() => model()?.onPreview());
  const confirming = model();
  act(() => confirming?.onConfirm());
  const matchReceipt = model()?.receipt;
  if (matchReceipt?.status !== "unknown")
    throw new Error("Missing match receipt");
  expect(matchReceipt.id).toBeTruthy();
  expect(matchReceipt.id).not.toBe(confirming?.preview?.token);
  act(() => matchReceipt.read("wrong-id"));
  expect(model()?.receipt).toBe(matchReceipt);
  act(() => matchReceipt.read(matchReceipt.id));
  expect(model()?.receipt).toMatchObject({
    status: "unknown",
    id: matchReceipt.id,
    notFound: true,
  });
  act(() => confirming?.onConfirm());
  act(() => matchReceipt.read(matchReceipt.id));
  const recoveredMatch = model()?.receipt;
  expect(recoveredMatch).toMatchObject({
    status: "saved",
    token: confirming?.preview?.token,
    request_id: matchReceipt.id,
    changed: 0,
    new_manual: 1,
  });
  act(() => matchReceipt.read(matchReceipt.id));
  expect(model()?.receipt).toBe(recoveredMatch);
  expect(model()?.receipt).not.toHaveProperty("updated");
  expect(save).toHaveBeenCalledOnce();
  const linked = save.mock.calls[0][1].find((item) => item.id === north.id);
  if (!linked) throw new Error("Missing linked release");
  expect(linked.catalogueMatches?.Local.positions[weak.id]).toBe(
    weak.choices[0].id,
  );
  expect(linked.tracks).toBe(north.tracks);
  expect(linked.catalogueMatches?.Local.assignments).toMatchObject({
    "north-t1": "manual",
    "north-t2": "automatic",
  });
  expect(
    matching.result.current.sources
      .forRelease(linked)
      .album.choices.find((item) => item.id === "Local")?.edition.catalog,
  ).toContain("FR-021 · A");
  const replacement = () => matching.result.current.forAlbum(linked)?.rematch;
  act(() => replacement()?.onCandidateChange(choices[0].id));
  act(() => replacement()?.onLoad());
  expect(replacement()?.manual).toBeUndefined();
  act(() => replacement()?.onPreview());
  expect(replacement()?.preview?.pairs?.[0].needsApproval).toBe(true);
  expect(replacement()?.positions?.[1].canAssignManual).toBe(true);
  act(() => replacement()?.onConfirm());
  expect(save).toHaveBeenCalledOnce();
  act(() => replacement()?.onSelect(weak.id, weak.choices[0].id));
  act(() => replacement()?.onSelect("north-t2", weak.choices[1].id));
  expect(replacement()?.preview).toBeNull();
  act(() => replacement()?.onPreview());
  expect(replacement()?.manual).toBeUndefined();
  expect(replacement()?.preview?.pairs?.[1]).toMatchObject({
    assignmentBefore: "automatic",
    assignmentAfter: "manual",
  });
  act(() => replacement()?.onSelect("north-t2", weak.choices[2].id));
  act(() => replacement()?.onSelect("north-t3", weak.choices[1].id));
  act(() => replacement()?.onPreview());
  expect(replacement()?.manual).toBeUndefined();
  act(() => replacement()?.onCandidateChange(choices[1].id));
  act(() => replacement()?.onLoad());
  const alternate = replacement()?.positions?.[0];
  if (!alternate) throw new Error("Missing replacement");
  act(() => replacement()?.onSelect(alternate.id, alternate.choices[0].id));
  act(() => replacement()?.onPreview());
  expect(replacement()?.preview?.pairs).toHaveLength(north.tracks.length);
  // A strong automatic proposal in another edition also becomes manual.
  expect(replacement()?.preview?.pairs?.[1]).toMatchObject({
    weak: false,
    assignmentBefore: "automatic",
    assignmentAfter: "manual",
  });
  act(() => replacement()?.onConfirm());
  expect(save).toHaveBeenCalledOnce();
  act(() => replacement()?.manual?.change(true));
  expect(replacement()?.manual?.accepted).toBe(true);
  matching.rerender(0.81);
  expect(replacement()?.preview).toBeNull();
  expect(replacement()?.manual?.accepted).toBe(false);
  act(() => replacement()?.onLoad());
  act(() => replacement()?.onPreview());
  expect(replacement()?.preview?.pairs?.map((row) => row.label)).toHaveLength(
    north.tracks.length,
  );
  act(() => replacement()?.manual?.change(true));
  act(() => replacement()?.onDismiss());
  expect(replacement()?.manual?.accepted).toBe(false);
  expect(save).toHaveBeenCalledOnce();
  const identity = () => matching.result.current.forAlbum(north)?.identity;
  const occupied = identity()?.alternatives?.at(-1);
  if (!occupied) throw new Error("Missing occupied recording");
  act(() => identity()?.onChange(occupied.id));
  expect(identity()?.error).toMatch(/another position/);
  act(() => identity()?.onCancel?.());
  expect(identity()?.input).toBe("");
  expect(replacement()?.candidate).toBe(choices[1].id);
  act(() => identity()?.onChange(north.tracks[0].id));
  act(() => identity()?.onLoad());
  expect(identity()?.affected?.length).toBeGreaterThan(1);
  const identityPreview = identity()?.preview;
  if (!identityPreview) throw new Error("Missing First Light preview");
  expect(completeIdentity(identityPreview, identity()?.intent)).toBe(true);
  expect(identityPreview).toMatchObject({
    release_id: identityId("release", north.id),
    recording_id: north.tracks[0].libraryRecordingId,
    provider: "musicbrainz",
    current_id: identityPreview.current.id,
    target_id: identityPreview.target.id,
    token: expect.stringMatching(/^[0-9a-f]{64}$/),
    complete: true,
    method_before: "automatic",
    needs_approval: false,
    affected_positions: 3,
    affected_releases: 3,
    blockers: [],
  });
  const firstLightPositions = ["mix", "north", "north-japan-local"].map(
    (release_id) => ({ release_id, position_id: release_id + "-t1" }),
  );
  expect(identityPreview.positions.map((p) => p.position_id)).toEqual(
    firstLightPositions.map((p) => identityId("position", p.position_id)),
  );
  expect(identityPreview?.positions[0]).toMatchObject({
    published: false,
    current: null,
    effects: { file: "unpublished" },
  });
  expect(identityPreview?.positions[1]).toMatchObject({
    published: true,
    origin_unknown: true,
    current: {
      generation: identityId("generation", JSON.stringify(["north-t1", 1, 1])),
      output_epoch: identityId("epoch", "1"),
      source: null,
    },
    recording_bound_before: true,
    recording_bound_after: false,
    effects: { complete: true, file: "unchanged" },
  });
  expect(identityPreview?.positions[2]).toMatchObject({
    effective: {
      provider: "musicbrainz",
      edition_id: identityId("musicbrainz/edition", "p-japan"),
      provider_track_id: identityId("musicbrainz/track", "p-japan-t1"),
    },
    origin_unknown: true,
    current: { source: null },
    recording_bound_before: true,
    recording_bound_after: false,
  });
  const missingPair = originalReleases.map((r) =>
    r.id !== "north-japan-local"
      ? r
      : {
          ...r,
          tracks: r.tracks.map((t) =>
            t.id === "north-japan-local-t1"
              ? { ...t, providerTrackId: null }
              : t,
          ),
        },
  );
  const identityGap = renderHook(() => {
    const sources = useDemoPriorities(missingPair, ["MusicBrainz", "Local"]);
    return usePublishedMatching(
      missingPair,
      ["MusicBrainz"],
      0.7,
      0,
      "en",
      save,
      sources.protection,
    )(north)?.identity;
  });
  act(() => identityGap.result.current?.onChange("north-t1"));
  act(() => identityGap.result.current?.onLoad());
  expect(identityGap.result.current?.preview?.positions[2]).toMatchObject({
    effective: null,
    effects: { complete: false, file: "blocked", before: null, after: null },
  });
  expect(identityGap.result.current?.preview?.blockers).toContainEqual({
    code: "projection_unverified",
    release_id: identityId("release", "north-japan-local"),
    position_id: identityId("position", "north-japan-local-t1"),
  });
  expect(identityGap.result.current?.preview?.token).toBeUndefined();
  act(() => identityGap.result.current?.onConfirm());
  expect(save).toHaveBeenCalledOnce();
  const partialIdentity = identity();
  if (!partialIdentity?.preview) throw new Error("Missing identity preview");
  partialIdentity.preview.target_id = createUUID();
  act(() => partialIdentity.onConfirm());
  expect(save).toHaveBeenCalledOnce();
  partialIdentity.preview.target_id = identityPreview.target_id;
  partialIdentity.preview.positions.pop();
  act(() => partialIdentity.onConfirm());
  expect(save).toHaveBeenCalledOnce();
  act(() => identity()?.onDismiss());
  expect(identity()?.input).toBe(north.tracks[0].id);
  expect(identity()?.preview).toBeUndefined();
  act(() => identity()?.onLoad());
  expect(identity()?.preview?.token).not.toBe(identityPreview?.token);
  act(() => replacement()?.onCancel?.());
  expect(replacement()?.candidate).toBe("");
  expect(replacement()?.positions).toBeNull();
  expect(identity()?.candidate).toBeDefined();
  act(() => identity()?.onConfirm());
  const recordingReceipt = identity()?.receipt;
  if (recordingReceipt?.status !== "unknown")
    throw new Error("Missing recording receipt");
  const shared = save.mock.calls[1][1];
  for (const phase of ["before", "after"] as const) {
    const rows = planDemoPublication(
      {
        ...catalog,
        releases: phase === "before" ? library : shared,
        publicationHeld: matching.result.current.sources.publicationHeld,
        publicationSource: matching.result.current.sources.publicationSource,
      },
      firstLightPositions,
    );
    expect(rows).toHaveLength(3);
    for (const row of rows) {
      const projection = identityPreview?.positions.find(
        (p) => p.position_id === identityId("position", row.position_id),
      )?.effects[phase];
      expect(projection?.tags).toEqual(row.output?.tags);
      expect(projection?.tags.MUSICBRAINZ_TRACKID).toEqual([]);
      expect(projection?.relative_path).toBe(
        row.current ? row.output?.path.slice("/srv/music/".length) : null,
      );
    }
  }
  library = shared;
  matching.rerender(0.8);
  const japan = shared.find((r) => r.id === "north-japan-local");
  if (!japan) throw new Error("Missing shared edition");
  const reverse = () => matching.result.current.forAlbum(japan)?.identity;
  const sharedReceipt = reverse()?.receipt;
  if (sharedReceipt?.status !== "unknown")
    throw new Error("Missing shared receipt");
  expect(sharedReceipt.id).toBe(recordingReceipt.id);
  expect(sharedReceipt.release_id).toBe(identityPreview.release_id);
  act(() => reverse()?.onChange(japan.tracks[0].id));
  act(() => reverse()?.onLoad());
  expect(reverse()?.candidate).toBeUndefined();
  act(() => reverse()?.onConfirm());
  expect(save).toHaveBeenCalledTimes(2);
  expect(identity()?.receipt).toBe(recordingReceipt);
  act(() => sharedReceipt.read(sharedReceipt.id));
  expect(reverse()?.receipt).toMatchObject({
    status: "unknown",
    notFound: true,
  });
  act(() => sharedReceipt.read(sharedReceipt.id));
  act(() => sharedReceipt.read(sharedReceipt.id));
  expect(identity()?.receipt).toMatchObject({
    identity: {
      request_id: sharedReceipt.id,
      release_id: identityPreview.release_id,
      provider: "musicbrainz",
      recording_id: north.tracks[0].libraryRecordingId,
      current_id: identityPreview?.current.id,
      target_id: identityPreview?.target.id,
      affected_positions: 3,
      affected_releases: 3,
    },
  });
  for (const field of ["changed", "new_manual", "updated"])
    expect(identity()?.receipt).not.toHaveProperty(field);
  expect(identity()?.receipt?.status).toBe("saved");
  expect(reverse()?.receipt).toBe(identity()?.receipt);
  const recoveredIdentity = reverse()?.receipt;
  const receiptView = render(
    <CommandReceipt receipt={recoveredIdentity} locale="ru" />,
  );
  const receiptText =
    "Northern Lines · MusicBrainz · 01 · First Light → First Light";
  const ruText = `${receiptText} (другая запись)`;
  const enText = `${receiptText} (alternate recording)`;
  expect(receiptView.container).toHaveTextContent(ruText);
  receiptView.rerender(
    <CommandReceipt receipt={recoveredIdentity} locale="en" />,
  );
  expect(receiptView.container).toHaveTextContent(enText);
  expect(receiptView.container).not.toHaveTextContent(ruText);
  expect(receiptView.container).toHaveTextContent(sharedReceipt.id);
  receiptView.rerender(
    <CommandReceipt receipt={recoveredIdentity} locale="ru" />,
  );
  expect(receiptView.container).toHaveTextContent(ruText);
  expect(receiptView.container).not.toHaveTextContent(enText);
  expect(receiptView.container).toHaveTextContent(sharedReceipt.id);
  receiptView.unmount();
  expect(reverse()?.receipt).toBe(recoveredIdentity);
  expect(save).toHaveBeenCalledTimes(2);
  {
    const target = originalProviders.find((r) => r.id === "p-north");
    if (!target) throw new Error("Missing provider edition");
    const state = createIncomingState();
    const addAudio = (
      albums: OriginalRelease[],
      edition: OriginalRelease,
      releaseId: string | null,
      publish = false,
    ) => {
      const file = "mix-f1";
      const group = { ...state.groups[0], fileIds: [file], drafts: {} };
      const track = edition.tracks[0];
      const plan: IncomingPlan = {
        groupId: group.id,
        mode: edition.provider === "Local" ? "local" : "provider",
        target: edition,
        localReleaseId: releaseId,
        inventoryVersion: state.inventoryVersion,
        assignments: {
          [track.id]: {
            sourceIds: [file],
            selectedSourceId: file,
            sourceMeta: {},
            method: "manual",
            confidence: null,
            providerTrackId: edition.provider === "Local" ? null : track.id,
            included: true,
          },
        },
      };
      if (publish)
        return { links: applyPlan(plan, originalFiles, albums, [edition]) };
      return saveMatchingLinks(plan, group, state, originalFiles, albums, [
        edition,
      ]);
    };
    const withAudio = structuredClone(shared);
    expect(addAudio(withAudio, target, north.id)?.links).toBe(1);
    const linkedTrack = withAudio.find((r) => r.id === north.id)?.tracks[0];
    expect(linkedTrack).toMatchObject({
      recordingId: "alternate/north/north-t1",
      manualRecordingBindings: { recordingId: "demo-rec-north-1" },
      libraryRecordingId: north.tracks[0].libraryRecordingId,
      libraryTrackId: north.tracks[0].libraryTrackId,
    });
    expect(linkedTrack?.sourceIds).toContain("mix-f1");
    expect(addAudio(withAudio, target, north.id, true)?.links).toBe(1);
    expect(linkedTrack?.recordingId).toBe("alternate/north/north-t1");
    const publishedImports: OriginalRelease[] = [];
    expect(addAudio(publishedImports, target, null, true)?.links).toBe(1);
    expect(publishedImports[0].tracks[0].libraryRecordingId).toBeTruthy();
    expect(publishedImports[0].tracks[0].libraryTrackId).toBeTruthy();
    const receiptImports: OriginalRelease[] = [];
    expect(addAudio(receiptImports, target, null)?.links).toBe(1);
    const importReceipt = state.receipts.at(-1);
    if (!importReceipt) throw new Error("Missing import receipt");
    const firstPlan = prepareMatchingReceiptPublication(
      importReceipt,
      receiptImports,
      originalFiles,
    );
    expect(
      applyMatchingReceiptPublication(
        firstPlan,
        importReceipt,
        receiptImports,
        originalFiles,
      ).created,
    ).toBe(1);

    const autoImports: OriginalRelease[] = [];
    const auto = createIncomingState();
    const edition = { ...target, tracks: [target.tracks[0]] };
    const file = {
      ...originalFiles["mix-f1"],
      providerTrackId: edition.tracks[0].id,
      confidence: "high",
      sha256: "demo-import-first-light",
    };
    const files = { [file.id]: file };
    auto.groups = [
      {
        ...auto.groups[0],
        autoEligible: true,
        processed: false,
        mode: "provider",
        candidateId: edition.id,
        fileIds: [file.id],
        drafts: {},
      },
    ];
    const assignments = getDraft(auto.groups[0], files, [edition], autoImports);
    assignments[edition.tracks[0].id].sourceMeta[file.id].score = {
      value: 0.9,
      sourceSHA256: file.sha256,
    };
    expect(
      runAutomaticMatching(
        auto,
        files,
        autoImports,
        [new Set([file.id])],
        0.7,
        true,
        [edition],
      ),
    ).toEqual({ links: 1, retired: 1, publications: 1 });
    expect(autoImports[0].tracks[0].sourceId).toBe(file.id);

    for (const imported of [publishedImports, receiptImports, autoImports]) {
      const position = imported[0].tracks[0];
      expect(position.libraryRecordingId).toBeTruthy();
      expect(position.libraryTrackId).toBeTruthy();
      const preview = renderHook(() => {
        const sources = useDemoPriorities(imported, ["MusicBrainz"]);
        return usePublishedMatching(
          imported,
          ["MusicBrainz"],
          0.7,
          0,
          "en",
          save,
          sources.protection,
        )(imported[0])?.identity;
      });
      act(() => preview.result.current?.onChange(position.id));
      act(() => preview.result.current?.onLoad());
      expect(preview.result.current?.preview).toMatchObject({
        complete: true,
        blockers: [],
        token: expect.any(String),
        positions: [
          {
            position_id: identityId("position", position.id),
            recording_id: position.libraryRecordingId,
            track_id: position.libraryTrackId,
            published: true,
            origin_unknown: true,
            current: {
              output_epoch: identityId("epoch", "1"),
              generation: identityId(
                "generation",
                JSON.stringify([position.id, 1, 1]),
              ),
              source: null,
            },
            effects: { complete: true, file: "unchanged" },
          },
        ],
      });
      preview.unmount();
    }
    const sharedImport = structuredClone(
      originalReleases.filter((r) => r.id !== north.id),
    );
    expect(addAudio(sharedImport, target, null)?.links).toBe(1);
    expect(sharedImport.at(-1)?.tracks[0].libraryRecordingId).toBe(
      north.tracks[0].libraryRecordingId,
    );
    expect(sharedImport.at(-1)?.tracks[0].libraryTrackId).not.toBe(
      north.tracks[0].libraryTrackId,
    );
    const localEdition = localProviderReleases(createLocalProviderState()).find(
      (r) => r.tracks.length,
    );
    if (!localEdition) throw new Error("Missing Local edition");
    for (const edition of [target, localEdition]) {
      const imports: OriginalRelease[] = [];
      expect(addAudio(imports, edition, null)?.links).toBe(1);
      const ids = () =>
        imports[0].tracks.map((t) => [t.libraryTrackId, t.libraryRecordingId]);
      const initial = ids();
      expect(initial.flat().every(Boolean)).toBe(true);
      expect(new Set(initial.map(([id]) => id)).size).toBe(
        edition.tracks.length,
      );
      expect(addAudio(imports, edition, imports[0].id)?.links).toBe(0);
      expect(ids()).toEqual(initial);
      if (edition === target) {
        expect(
          identityChoices(imports[0], false).some(
            (c) => c.id === imports[0].tracks[0].id,
          ),
        ).toBe(true);
        const partial = structuredClone([north]);
        partial[0].tracks.shift();
        expect(addAudio(partial, target, north.id)?.links).toBe(1);
        expect(partial[0].tracks.at(-1)?.libraryTrackId).toBeTruthy();
        expect(partial[0].tracks.at(-1)?.libraryRecordingId).toBeTruthy();
      }
    }
  }
  act(() => reverse()?.onChange(japan.tracks[0].id));
  expect(reverse()?.candidate).toBeUndefined();
  act(() => reverse()?.onLoad());
  expect(reverse()?.candidate).toBeDefined();
  expect(reverse()?.preview?.positions[1]).toMatchObject({
    recording_bound_before: false,
    recording_bound_after: true,
  });
  expect(reverse()?.manual?.accepted).toBe(false);
  act(() => reverse()?.onConfirm());
  expect(save).toHaveBeenCalledTimes(2);
  act(() => reverse()?.manual?.change(true));
  expect(reverse()?.manual?.accepted).toBe(true);
  act(() => reverse()?.onLoad());
  expect(reverse()?.manual?.accepted).toBe(false);
  act(() => reverse()?.onCancel?.());
  expect(save).toHaveBeenCalledTimes(2);
  for (const album of shared) {
    const before = originalReleases.find((item) => item.id === album.id);
    album.tracks.forEach((track, i) => {
      if (
        !before ||
        before.tracks[i].recordingId !== north.tracks[0].recordingId
      )
        return;
      expect(track.recordingId).toBe("alternate/north/north-t1");
      expect(track.libraryRecordingId).toBe(north.tracks[0].libraryRecordingId);
      expect(providerRecording("Local", "north/A", weak.choices[0].id)).toEqual(
        proposed,
      );
      expect(track.published).toBe(before.tracks[i].published);
    });
  }
  const signals = originalReleases.find((item) => item.id === "signals");
  if (!signals) throw new Error("Missing Signals");
  const change = () => matching.result.current.forAlbum(signals)?.identity;
  {
    const lookupAlbum = structuredClone(signals);
    const carrier = lookupAlbum.tracks[0];
    if (!carrier.recordingId) throw new Error("Missing Carrier recording");
    carrier.recordingProviderLinks = [
      { provider: "MusicBrainz", id: carrier.recordingId },
    ];
    const lookupLibrary = [lookupAlbum];
    const startOperation = vi.fn(() => ({ operation_id: createUUID() }));
    const readOperation = vi.fn((_id: string) => ({
      state: "running" as "running" | "failed" | "succeeded",
      display_state: "succeeded",
    }));
    const lookup = renderHook(() => {
      const sources = useDemoPriorities(lookupLibrary, ["MusicBrainz"]);
      return usePublishedMatching(
        lookupLibrary,
        ["MusicBrainz"],
        0.7,
        0,
        "en",
        save,
        {
          ...sources.protection,
          startRecordingLookup: startOperation,
          readRecordingOperation: readOperation,
        },
      )(lookupAlbum)?.identity;
    });
    const card = () => lookup.result.current;
    act(() => card()?.onChange(carrier.id));
    act(() => card()?.onLoad());
    expect(card()?.preview?.blockers.map((b) => b.code)).toEqual([
      "target_unverified",
    ]);
    expect(card()?.preview?.token).toBeUndefined();
    const startLookup = card()?.onLookup;
    act(() => startLookup?.());
    const first = card()?.operation;
    if (!first) throw new Error("Missing recording lookup");
    expect(first.state).toBe("queued");
    expect(startOperation).toHaveBeenCalledWith(
      identityId("release", signals.id),
      {
        recording_id: carrier.libraryRecordingId,
        provider: "musicbrainz",
        current_id: card()?.intent?.current_id,
        target_id: card()?.intent?.target_id,
      },
    );
    expect(card()?.onLookup).toBeUndefined();
    act(() => startLookup?.());
    act(() => first.read(createUUID()));
    act(() => card()?.onLoad());
    expect(card()?.preview).toBeUndefined();
    expect(readOperation).not.toHaveBeenCalled();
    expect(startOperation).toHaveBeenCalledOnce();
    act(() => first.read(first.operation_id));
    const running = card()?.operation;
    expect(running).toMatchObject({
      state: "running",
      operation_id: first.operation_id,
    });
    act(() => card()?.onChange(lookupAlbum.tracks[2].id));
    act(() => running?.read(first.operation_id));
    expect(readOperation).toHaveBeenCalledOnce();
    expect(card()?.operation).toBeUndefined();
    expect(card()?.input).toBe(lookupAlbum.tracks[2].id);
    act(() => card()?.onChange(carrier.id));
    act(() => card()?.onLoad());
    act(() => card()?.onLookup?.());
    const failed = card()?.operation;
    if (!failed) throw new Error("Missing second lookup");
    expect(failed.operation_id).not.toBe(first.operation_id);
    readOperation.mockReturnValueOnce({
      state: "failed",
      display_state: "succeeded",
    });
    act(() => failed.read(failed.operation_id));
    expect(card()?.operation?.state).toBe("failed");
    expect(card()?.preview).toBeUndefined();
    act(() => card()?.onLoad());
    act(() => card()?.onLookup?.());
    const last = card()?.operation;
    if (!last) throw new Error("Missing explicit retry");
    act(() => last.read(last.operation_id));
    readOperation.mockReturnValueOnce({
      state: "succeeded",
      display_state: "running",
    });
    act(() => card()?.operation?.read(last.operation_id));
    expect(readOperation.mock.calls.map(([id]) => id)).toEqual([
      first.operation_id,
      failed.operation_id,
      last.operation_id,
      last.operation_id,
    ]);
    expect(card()?.operation?.state).toBe("succeeded");
    expect(startOperation).toHaveBeenCalledTimes(3);
    expect(card()?.preview).toBeUndefined();
    expect(card()?.candidate).toBeUndefined();
    act(() => card()?.onConfirm());
    act(() => card()?.onLoad());
    expect(card()?.preview).toMatchObject({
      blockers: [],
      method_before: "manual",
      needs_approval: true,
      token: expect.stringMatching(/^[0-9a-f]{64}$/),
    });
    expect(card()?.manual?.accepted).toBe(false);
    act(() => card()?.manual?.change(true));
    const stale = card();
    expect(stale?.manual?.accepted).toBe(true);
    act(() => card()?.onChange(lookupAlbum.tracks[2].id));
    act(() => stale?.onConfirm());
    expect(card()?.manual).toBeUndefined();
    expect(save).toHaveBeenCalledTimes(2);
    lookup.unmount();
  }
  {
    const automaticLibrary = [signals];
    const saveCarrier = vi.fn(
      (_before: OriginalRelease[], _next: OriginalRelease[]) => true,
    );
    const automatic = renderHook(
      (language: "ru" | "en") => {
        const sources = useDemoPriorities(automaticLibrary, ["MusicBrainz"]);
        return usePublishedMatching(
          automaticLibrary,
          ["MusicBrainz"],
          0.7,
          0,
          language,
          saveCarrier,
          sources.protection,
        )(signals)?.identity;
      },
      { initialProps: "ru" as "ru" | "en" },
    );
    const carrier = () => automatic.result.current;
    act(() => carrier()?.onChange(signals.tracks[0].id));
    act(() => carrier()?.onLoad());
    act(() => carrier()?.onLookup?.());
    const operation = carrier()?.operation;
    if (!operation) throw new Error("Missing automatic Carrier lookup");
    act(() => operation.read(operation.operation_id));
    act(() => carrier()?.operation?.read(operation.operation_id));
    expect(carrier()?.operation?.state).toBe("succeeded");
    act(() => carrier()?.onLoad());
    const preview = carrier()?.preview;
    expect(preview).toMatchObject({
      method_before: "automatic",
      needs_approval: false,
      blockers: [],
      current: { label: "Carrier" },
      target: { label: "Carrier" },
      token: expect.stringMatching(/^[0-9a-f]{64}$/),
    });
    expect(carrier()?.candidate?.label).toContain("Carrier (другая запись)");
    automatic.rerender("en");
    expect(carrier()?.candidate?.label).toContain(
      "Carrier (alternate recording)",
    );
    expect(carrier()?.preview).toEqual(preview);
    act(() => carrier()?.onConfirm());
    expect(saveCarrier).toHaveBeenCalledOnce();
    expect(saveCarrier.mock.calls[0][1][0].tracks[0].recordingId).toBe(
      "alternate/signals/signals-t1",
    );
    const receipt = carrier()?.receipt;
    if (receipt?.status !== "unknown")
      throw new Error("Missing Carrier receipt");
    act(() => receipt.read(receipt.id));
    expect(carrier()?.receipt).toMatchObject({
      status: "unknown",
      notFound: true,
    });
    act(() => receipt.read(receipt.id));
    expect(carrier()?.receipt).toMatchObject({
      status: "saved",
      identity: { request_id: receipt.id, target_id: preview?.target_id },
    });
    expect(saveCarrier).toHaveBeenCalledOnce();
    automatic.unmount();
  }
  act(() => change()?.onChange(signals.tracks[2].id));
  act(() => change()?.onLoad());
  expect(change()?.candidate?.label).toMatch(/alternate recording/);
  act(() => change()?.onConfirm());
  const changed = save.mock.calls[2][1].find((r) => r.id === "signals")
    ?.tracks[2];
  if (!changed) throw new Error("Missing recording");
  expect(changed.recordingId).not.toBe(signals.tracks[2].recordingId);
  expect(changed.published).toBe(signals.tracks[2].published);
  const signalsMatch = () => matching.result.current.forAlbum(signals)?.rematch;
  const local = signalsMatch()?.editions?.[0];
  if (!local) throw new Error("Missing Local edition");
  act(() => signalsMatch()?.onCandidateChange(local.id));
  act(() => signalsMatch()?.onLoad());
  const pair = signalsMatch()?.positions?.[0];
  if (!pair) throw new Error("Missing Signals position");
  act(() => signalsMatch()?.onSelect(pair.id, pair.choices[0].id));
  act(() => signalsMatch()?.onPreview());
  expect(signalsMatch()?.preview?.pairs?.[0]).toMatchObject({
    before: null,
    assignmentBefore: null,
    assignmentAfter: "manual",
  });
  act(() => signalsMatch()?.onConfirm());
  const signalsReceipt = signalsMatch()?.receipt;
  if (signalsReceipt?.status !== "unknown")
    throw new Error("Missing Signals receipt");
  act(() => signalsReceipt.read(signalsReceipt.id));
  act(() => signalsReceipt.read(signalsReceipt.id));
  expect(signalsMatch()?.receipt).toMatchObject({ changed: 1, new_manual: 1 });
  const full = save.mock.calls[3][1].find((r) => r.id === "signals");
  if (!full) throw new Error("Missing complete Signals match");
  const fullSource = () => matching.result.current.sources.forRelease(full);
  expect(
    fullSource().album.choices.find((item) => item.id === "Local")?.covered,
  ).toBe(6);
  expect(fullSource().album.current?.provider).toBe("MusicBrainz");
  act(() => fullSource().tracks[0].choose("Local"));
  act(() => fullSource().preview?.confirm());
  const otherLocal = signalsMatch()?.editions?.[1];
  if (!otherLocal) throw new Error("Missing alternative edition");
  act(() => signalsMatch()?.onCandidateChange(otherLocal.id));
  act(() => signalsMatch()?.onLoad());
  const otherFirst = signalsMatch()?.positions?.[0];
  if (!otherFirst) throw new Error("Missing alternative row");
  act(() => signalsMatch()?.onSelect(otherFirst.id, otherFirst.choices[0].id));
  act(() => signalsMatch()?.onPreview());
  expect(signalsMatch()?.preview?.blockers).toContainEqual({
    position_id: "00000000-0000-0000-0000-000000000000",
    code: "edition_retained",
  });
  act(() => signalsMatch()?.onConfirm());
  expect(save).toHaveBeenCalledTimes(4);
  const protectedReleases = originalReleases.map((release) =>
    release.id !== "north-japan-local"
      ? release
      : {
          ...release,
          tracks: release.tracks.map((track) =>
            track.recordingId === north.tracks[0].recordingId
              ? { ...track, recordingMetadata: { genre: [] } }
              : track,
          ),
        },
  );
  const guarded = renderHook(() =>
    usePublishedMatching(
      protectedReleases,
      ["Local"],
      0.7,
      0,
      "ru",
      save,
      matching.result.current.sources.protection,
    ),
  );
  const sharedRecording = () => guarded.result.current(north)?.identity;
  act(() => sharedRecording()?.onChange(north.tracks[0].id));
  act(() => sharedRecording()?.onLoad());
  expect(sharedRecording()?.affected?.length).toBeGreaterThan(1);
  expect(sharedRecording()?.error).toMatch(/ручные решения/);
  expect(sharedRecording()?.preview?.blockers.map((b) => b.code)).toEqual(
    expect.arrayContaining(["manual_conflict", "source_unavailable"]),
  );
  act(() => sharedRecording()?.onConfirm());
  expect(save).toHaveBeenCalledTimes(4);

  const editedSignals: OriginalRelease = {
    ...signals,
    tracks: signals.tracks.map((track, i) =>
      i !== 2
        ? track
        : {
            ...track,
            recordingMetadata: { genre: [] },
            recordingScalarIntent: {
              title: { state: "value", value: ["My title"] },
            },
          },
    ),
  };
  const isolated = [editedSignals];
  const saveEdited = vi.fn(
    (_before: OriginalRelease[], _next: OriginalRelease[]) => true,
  );
  const preserved = renderHook(() => {
    const sources = useDemoPriorities(isolated, ["MusicBrainz"]);
    return usePublishedMatching(
      isolated,
      ["MusicBrainz"],
      0.7,
      0,
      "en",
      saveEdited,
      sources.protection,
    )(editedSignals)?.identity;
  });
  act(() => preserved.result.current?.onChange(editedSignals.tracks[2].id));
  act(() => preserved.result.current?.onLoad());
  const effects = preserved.result.current?.preview?.positions[0].effects;
  expect(effects?.before?.tags.GENRE).toEqual([]);
  expect(effects?.after?.tags.GENRE).toEqual([]);
  act(() => preserved.result.current?.onConfirm());
  expect(saveEdited).toHaveBeenCalledOnce();
  const savedTrack = saveEdited.mock.calls[0][1][0].tracks[2];
  expect(savedTrack.recordingMetadata).toBe(
    editedSignals.tracks[2].recordingMetadata,
  );
  expect(savedTrack.recordingScalarIntent).toBe(
    editedSignals.tracks[2].recordingScalarIntent,
  );
  expect(savedTrack.published).toBe(editedSignals.tracks[2].published);
  const identityItems = createLocalProviderState().items;
  const dualRecordingAlbum: OriginalRelease = {
    ...signals,
    tracks: signals.tracks.map((track, i) =>
      i
        ? track
        : {
            ...track,
            localRecordingId: "local-recording-mix-6",
          },
    ),
  };
  const dualLibrary = [dualRecordingAlbum];
  const dualMatch = renderHook(() => {
    const sources = useDemoPriorities(dualLibrary, ["MusicBrainz", "Local"]);
    return usePublishedMatching(
      dualLibrary,
      ["MusicBrainz", "Local"],
      0.7,
      0,
      "en",
      saveEdited,
      { ...sources.protection, localItems: identityItems },
    )(dualRecordingAlbum)?.identity;
  });
  const localChoice = dualMatch.result.current?.alternatives?.find(
    (row) =>
      row.label.startsWith("Local") && row.label.endsWith("Night Sketch"),
  );
  if (!localChoice) throw new Error("Missing Local recording");
  act(() => dualMatch.result.current?.onChange(localChoice.id));
  act(() => dualMatch.result.current?.onLoad());
  expect(dualMatch.result.current?.preview).toMatchObject({
    provider: "local",
    current: {
      namespace: "local",
      id: identityId("local", "local-recording-mix-6"),
    },
    target: {
      namespace: "local",
      id: identityId("local", "local-recording-mix-night-sketch"),
    },
    positions: [{ recording_bound_before: true, recording_bound_after: true }],
  });
  expect(dualMatch.result.current?.onLookup).toBeUndefined();
  act(() => dualMatch.result.current?.onConfirm());
  expect(saveEdited.mock.calls[1][1][0].tracks[0]).toMatchObject({
    localRecordingId: "local-recording-mix-night-sketch",
    recordingId: signals.tracks[0].recordingId,
    libraryRecordingId: signals.tracks[0].libraryRecordingId,
  });

  // Remap the accepted edition underneath a pin. Only a source preview can
  // adopt the new pairs, and removing the pin inherits the frozen album map.
  library = originalReleases;
  let retained = north;
  const remapping = renderHook(() => {
    const sources = useDemoPriorities(library, ["MusicBrainz", "Local"]);
    const edits = usePublishedMatching(
      library,
      ["MusicBrainz", "Local"],
      0.7,
      0,
      "en",
      (_, next) => {
        library = next;
        retained = next.find((item) => item.id === north.id) ?? retained;
        return true;
      },
      sources.protection,
    );
    return { sources, edit: edits(retained)?.rematch };
  });
  const retainedSource = () =>
    remapping.result.current.sources.forRelease(retained);
  const edit = () => remapping.result.current.edit;
  const maps = () =>
    remapping.result.current.sources.protection.maps(retained, "MusicBrainz");
  const initialMap = maps().album;
  expect(initialMap.positions["north-t9"]).toBeNull();
  act(() => retainedSource().tracks[0].choose("MusicBrainz"));
  act(() => retainedSource().preview?.confirm());
  const savedPin = retainedSource().receipt;
  if (savedPin?.status !== "unknown") throw new Error("Missing pin receipt");
  act(() => savedPin.read(savedPin.id));
  act(() => retainedSource().tracks[0].choose(""));
  expect(retainedSource().preview?.rows[0].pair?.after).toBe("p-north-t1");
  act(() => retainedSource().preview?.confirm());
  expect(maps().pins["north-t1"]).toBeUndefined();
  for (const index of [0, 1]) {
    act(() => retainedSource().tracks[index].choose("MusicBrainz"));
    act(() => retainedSource().preview?.confirm());
  }
  const originalPin = maps().pins["north-t1"];
  const beforeRemap = {
    ...catalog,
    publicationSource: remapping.result.current.sources.publicationSource,
  };
  const queuedPlan = planDemoPublication(beforeRemap, positions)[0];
  expect(queuedPlan.output?.sourceReference?.pair).toBe("p-north-t3");
  const activeEdition = edit()?.editions?.[0];
  if (!activeEdition) throw new Error("Missing used edition");
  act(() => edit()?.onCandidateChange(activeEdition.id));
  act(() => edit()?.onLoad());
  const rows = edit()?.positions;
  if (!rows) throw new Error("Missing pairs");
  rows.forEach((row, i) => {
    act(() => edit()?.onSelect(row.id, row.choices[i < 2 ? 1 - i : i].id));
  });
  const previousTracks = retained.tracks;
  act(() => edit()?.onPreview());
  expect(edit()?.preview?.pairs?.[0]).toMatchObject({
    before: "p-north-t1",
    after: "p-north-t2",
    weak: true,
    pin: expect.stringContaining("p-north-t1"),
  });
  act(() => edit()?.onConfirm());
  remapping.rerender();
  expect(retained.tracks).toBe(previousTracks);
  expect(maps().active.revision).not.toBe(initialMap.revision);
  expect(maps().album).toBe(initialMap);
  expect(maps().pins["north-t1"]).toBe(originalPin);
  expect(maps().album.positions["north-t9"]).toBeNull();
  expect(maps().active.positions["north-t9"]).toBe("p-north-t9");
  const comparison = (
    release: OriginalRelease,
    providers?: OriginalRelease[],
  ) =>
    tagsComparisonModel(
      {
        release,
        track: release.tracks[0],
        files: originalFiles,
        providers,
      },
      "",
    ).evidence;
  expect(comparison(retained)).toMatchObject({
    comparison: {
      provider: { status: "saved", tags: { TITLE: ["Still Water"] } },
    },
  });
  expect(
    comparison({
      ...retained,
      catalogueMatches: {
        MusicBrainz: { edition: maps().active.edition, positions: {} },
      },
    }),
  ).toMatchObject({ comparison: { provider: { status: "unlinked" } } });
  const mix = originalReleases.find((item) => item.id === "mix");
  if (!mix) throw new Error("Missing Local compilation");
  expect(comparison(mix)).toMatchObject({
    comparison: {
      provider: {
        name: "MusicBrainz",
        status: "saved",
        tags: { TITLE: ["First Light"] },
      },
    },
  });
  const localProviders = localProviderReleases(createLocalProviderState());
  const greenRoom = mix.tracks.find((track) => track.id === "mix-t3");
  if (!greenRoom) throw new Error("Missing Green Room");
  const green = { ...mix, tracks: [greenRoom] };
  for (const id of ["mix-t3", "mix-t4", "mix-t5"]) {
    const position = mix.tracks.find((track) => track.id === id);
    if (!position) throw new Error("Missing Local position " + id);
    expect(
      comparison({ ...mix, tracks: [position] }, localProviders),
    ).toMatchObject({
      comparison: {
        provider: {
          name: "Local",
          status: "saved",
          tags: { TITLE: [position.title] },
        },
      },
    });
  }
  expect(comparison(green, [])).toMatchObject({
    comparison: { provider: { name: "Local", status: "unavailable" } },
  });
  expect(
    comparison(
      {
        ...green,
        catalogueMatches: {
          MusicBrainz: {
            edition: "p-north",
            positions: { "mix-t3": "p-north-t1" },
          },
        },
      },
      localProviders,
    ),
  ).toMatchObject({
    comparison: { provider: { name: "MusicBrainz", status: "unavailable" } },
  });
  const dual = {
    ...mix,
    catalogueMatches: {
      MusicBrainz: {
        edition: "p-north",
        positions: { "mix-t1": "p-north-t2" },
      },
    },
  };
  expect(comparison(dual)).toMatchObject({
    comparison: {
      provider: {
        name: "MusicBrainz",
        status: "saved",
        tags: { TITLE: ["Still Water"] },
      },
    },
  });
  expect(comparison(dual, [mix])).toMatchObject({
    comparison: { provider: { name: "MusicBrainz", status: "unavailable" } },
  });
  const gap = { edition: "p-north", positions: { "mix-t2": "p-north-t2" } };
  expect(
    comparison({ ...mix, catalogueMatches: { MusicBrainz: gap } }, [mix]),
  ).toMatchObject({
    comparison: { provider: { name: "Local", status: "saved" } },
  });
  expect(
    comparison(
      {
        ...mix,
        catalogueMatches: {
          MusicBrainz: gap,
          Local: { edition: mix.providerId!, positions: {} },
        },
      },
      [mix],
    ),
  ).toMatchObject({ comparison: { provider: { status: "unlinked" } } });
  const swapped = sourceReference(maps().active, retained.tracks[0], 1);
  expect(
    planDemoPublication(
      {
        ...beforeRemap,
        releases: library,
        publicationSource: () => swapped,
      },
      [positions[1]],
    )[0],
  ).toMatchObject({ disposition: "blocked", reason: "withheld" });
  const localMap = remapping.result.current.sources.protection.maps(
    retained,
    "Local",
  ).active;
  const fromLocal = [{ ...retained, acceptedAlbumMap: localMap }];
  const reorder = renderHook(() =>
    useDemoPriorities(fromLocal, ["MusicBrainz", "Local"]),
  );
  act(() => reorder.result.current.library.calculate());
  expect(reorder.result.current.library.preview?.rows[0].reason).toBe(
    "pairProjection",
  );
  act(() => reorder.result.current.library.apply());
  expect(
    reorder.result.current.publicationSource(fromLocal[0], retained.tracks[0])
      ?.map,
  ).toBe(localMap);
  act(() =>
    reorder.result.current
      .forRelease(fromLocal[0])
      .tracks[0].choose("MusicBrainz"),
  );
  expect(reorder.result.current.forRelease(fromLocal[0]).preview?.blocked).toBe(
    true,
  );
  expect(
    settleDemoPublication({ ...beforeRemap, releases: library }, queuedPlan)
      ?.sourceReference?.map,
  ).toBe(initialMap);
  act(() => retainedSource().tracks[0].choose("MusicBrainz"));
  expect(retainedSource().preview?.rows[0].pair).toMatchObject({
    before: "p-north-t1",
    after: "p-north-t2",
    recordingBound: false,
  });
  expect(retainedSource().preview?.rows[0].reason).toBe("pairProjection");
  expect(retainedSource().preview?.blocked).toBe(true);
  act(() => retainedSource().preview?.confirm());
  expect(maps().pins["north-t1"]).toBe(originalPin);
  act(() => retainedSource().preview?.cancel());
  expect(
    remapping.result.current.sources.publicationSource(
      retained,
      retained.tracks[0],
    )?.pair,
  ).toBe("p-north-t1");
  expect(maps().album).toBe(initialMap);
  // An unchanged pair can still adopt the new revision. Both swapped pairs
  // remain hidden under independent pins until an explicit, safe unpin.
  act(() => retainedSource().tracks[2].choose("MusicBrainz"));
  act(() => retainedSource().preview?.confirm());
  expect(maps().pins["north-t3"].revision).toBe(maps().active.revision);
  act(() => retainedSource().tracks[2].choose(""));
  act(() => retainedSource().preview?.confirm());
  expect(maps().pins["north-t3"]).toBeUndefined();
  expect(
    settleDemoPublication({ ...beforeRemap, releases: library }, queuedPlan),
  ).not.toBeNull();
  act(() => retainedSource().album.choose("MusicBrainz"));
  expect(retainedSource().preview?.rows[0].reason).toBe("pinned");
  act(() => retainedSource().preview?.confirm());
  expect(maps().album.positions["north-t1"]).toBe("p-north-t2");
  expect(maps().album.positions["north-t9"]).toBe("p-north-t9");
  expect(
    settleDemoPublication({ ...beforeRemap, releases: library }, queuedPlan),
  ).toBeNull();
  act(() => retainedSource().tracks[0].choose(""));
  expect(retainedSource().preview?.rows[0].pair?.after).toBe("p-north-t2");
  expect(retainedSource().preview?.blocked).toBe(true);
  act(() => retainedSource().preview?.confirm());
  expect(maps().pins["north-t1"]).toBe(originalPin);
  expect(
    remapping.result.current.sources.publicationSource(
      retained,
      retained.tracks[0],
    )?.pair,
  ).toBe("p-north-t1");

  act(() => retainedSource().preview?.cancel());
  const pendingMatch = edit()?.receipt;
  if (pendingMatch?.status !== "unknown")
    throw new Error("Missing remap receipt");
  act(() => pendingMatch.read(pendingMatch.id));
  expect(edit()?.receipt?.status).toBe("unknown");
  act(() => pendingMatch.read(pendingMatch.id));
  const selectedAlbum = maps().album;
  expect(edit()?.receipt).toMatchObject({
    status: "saved",
    changed: 4,
    new_manual: 10,
  });
  expect(edit()?.receipt).not.toHaveProperty("updated");
  act(() => edit()?.onCandidateChange(activeEdition.id));
  act(() => edit()?.onLoad());
  expect(edit()?.manual).toBeUndefined();
  // The actual saved cross-pair scores 21% even for the otherwise strong second row.
  expect(edit()?.positions?.[1].needsApproval).toBe(true);
  act(() => edit()?.onPreview());
  expect(edit()?.preview?.pairs?.[1]).toMatchObject({
    weak: true,
    needsApproval: true,
  });
  act(() => edit()?.onConfirm());
  expect(maps().active.positions["north-t2"]).toBe("p-north-t1");
  for (const [index, row] of rows.entries()) {
    act(() => edit()?.onSelect(row.id, row.choices[index].id));
  }
  act(() => edit()?.onPreview());
  expect(edit()?.manual?.accepted).toBe(false);
  act(() => edit()?.onConfirm());
  expect(maps().active.positions["north-t2"]).toBe("p-north-t1");
  act(() => edit()?.manual?.change(true));
  const invalid = edit();
  const invalidPairs = invalid?.preview?.pairs;
  if (!invalid || !invalidPairs)
    throw new Error("Missing manual correction preview");
  Reflect.deleteProperty(invalidPairs[0].effects, "path");
  act(() => invalid.onConfirm());
  expect(maps().active.positions["north-t2"]).toBe("p-north-t1");
  act(() => edit()?.onPreview());
  expect(edit()?.manual?.accepted).toBe(false);
  act(() => edit()?.manual?.change(true));
  act(() => edit()?.onConfirm());
  remapping.rerender();
  expect(maps().active.positions["north-t2"]).toBe("p-north-t2");
  expect(edit()?.receipt).toMatchObject({
    status: "saved",
    changed: 2,
    new_manual: 0,
  });
  act(() => edit()?.onCandidateChange(activeEdition.id));
  act(() => edit()?.onLoad());
  for (const row of edit()?.positions ?? []) {
    if (row.needsApproval)
      act(() => edit()?.onSelect(row.id, row.selectedTargetId ?? ""));
  }
  act(() => edit()?.onPreview());
  expect(
    edit()?.preview?.pairs?.every(
      (row) =>
        row.assignmentBefore === "manual" && row.assignmentAfter === "manual",
    ),
  ).toBe(true);
  expect(edit()?.manual).toBeUndefined();
  act(() => edit()?.onConfirm());
  remapping.rerender();
  expect(edit()?.receipt).toMatchObject({
    status: "saved",
    changed: 0,
    new_manual: 0,
  });
  expect(maps().album).toBe(selectedAlbum);
  expect(maps().pins["north-t1"]).toBe(originalPin);
  expect(retained.tracks).toBe(previousTracks);

  fireEvent.click(
    screen.getByRole("button", { name: "Delete AcoustID application key" }),
  );
  expect(onSettings).toHaveBeenLastCalledWith(
    expect.objectContaining({
      hasAcoustIDApplicationKey: false,
      hasAcoustIDUserKey: true,
      acoustIDKeysVerified: false,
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
