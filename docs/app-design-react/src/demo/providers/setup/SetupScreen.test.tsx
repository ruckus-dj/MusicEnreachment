import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { SetupScreenView } from "../../../ui/features/setup/SetupScreenView";
import { I18nProvider } from "../demoPreferences";
import { musicBrainzConfigurationFingerprint } from "../settings/providerValidation";
import { initialDemoSettings } from "../settings/SettingsScreen";
import { useSetupScreenDemoProvider } from "./useSetupScreenDemoProvider";
import { useSetupToolDownloadsDemoProvider } from "./useSetupToolDownloadsDemoProvider";

type SetupScreenProps = Parameters<typeof useSetupScreenDemoProvider>[0];

const conflict = "/var/lib/melotrove/tools/ffmpeg/8.0.1/ffmpeg";

function SetupScreen(props: SetupScreenProps) {
  return <SetupScreenView {...useSetupScreenDemoProvider(props)} />;
}

function setup(selectedRelease: string) {
  const start = vi.fn();
  render(
    <I18nProvider>
      <SetupScreen
        settings={{
          ...initialDemoSettings,
          selectedRelease: { ffmpeg: selectedRelease },
        }}
        onSettings={vi.fn()}
        persistedStep={1}
        toolActivity={{ start }}
      />
    </I18nProvider>,
  );
  return start;
}

beforeEach(() => {
  localStorage.setItem("music-design-v2-language", "en");
  window.location.hash = "";
});
afterEach(() => vi.restoreAllMocks());

it("associates an invalid self-hosted endpoint with the MusicBrainz URL field", async () => {
  render(
    <I18nProvider>
      <SetupScreen
        settings={{
          ...initialDemoSettings,
          musicBrainzMode: "self-hosted",
          musicBrainzURL: "not-a-url",
        }}
        onSettings={vi.fn()}
        persistedStep={2}
      />
    </I18nProvider>,
  );
  const group = screen.getByRole("group", { name: "MusicBrainz" });
  const field = within(group).getByRole("textbox", {
    name: "MusicBrainz base URL",
  });
  fireEvent.click(screen.getByRole("button", { name: "Check connection" }));
  expect(field).toHaveAttribute("aria-invalid", "true");
  expect(field).toHaveAccessibleDescription(/valid HTTP\(S\) URL/);
  expect(
    within(group).queryByRole("checkbox", { name: "LRCLIB enabled" }),
  ).not.toBeInTheDocument();
});

it("discards the write-only AcoustID draft when the publication panel unmounts", () => {
  const onSettings = vi.fn();
  render(
    <I18nProvider>
      <SetupScreen
        settings={{
          ...initialDemoSettings,
          selectedRelease: { ffmpeg: "8.0", fpcalc: "1.5.1" },
          setupVerified: { ffmpeg: "8.0", fpcalc: "1.5.1" },
        }}
        onSettings={onSettings}
        persistedStep={2}
      />
    </I18nProvider>,
  );
  const key = () => screen.getByLabelText("AcoustID application key");
  fireEvent.change(key(), { target: { value: "write-only-draft" } });
  expect(key()).toHaveValue("write-only-draft");
  fireEvent.click(screen.getByRole("button", { name: "Back" }));
  expect(screen.queryByLabelText("AcoustID application key")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(key()).toHaveValue("");
  expect(onSettings).not.toHaveBeenCalled();
});

it("renders an admitted tool download again when the host supplies its snapshot", () => {
  const operation = {
    id: "fixture-install",
    kind: "ffmpeg" as const,
    release: "8.0",
    status: "running" as const,
    phase: "download" as const,
    percent: 25,
  };
  const onSettings = vi.fn();
  const element = (
    <I18nProvider>
      <SetupScreen
        settings={initialDemoSettings}
        onSettings={onSettings}
        persistedStep={1}
        toolActivity={{ downloads: [operation] }}
      />
    </I18nProvider>
  );
  const progress = () =>
    screen.getByText(/FFmpeg 8\.0 · Downloading files · 25%/);
  const before = render(element);
  expect(progress()).toHaveAttribute("role", "status");
  expect(
    screen.getByRole("progressbar", {
      name: "FFmpeg 8.0 — Downloading files",
    }),
  ).toHaveAttribute("value", "25");
  before.unmount();
  render(element);
  expect(progress()).toHaveAttribute("role", "status");
  expect(onSettings).not.toHaveBeenCalled();
});

it("queues a clean download and marks the exact release ready only when it settles", () => {
  function Harness() {
    const { settings, setSettings, activity } =
      useSetupToolDownloadsDemoProvider({
        ...initialDemoSettings,
        selectedRelease: { ffmpeg: "8.0" },
      });
    return (
      <SetupScreen
        settings={settings}
        onSettings={setSettings}
        toolActivity={activity}
        persistedStep={1}
      />
    );
  }
  vi.useFakeTimers();
  try {
    render(
      <I18nProvider>
        <Harness />
      </I18nProvider>,
    );
    const action = () => screen.getByRole("button", { name: "Install FFmpeg" });
    fireEvent.click(action());
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(action()).toBeDisabled();
    expect(screen.getByText(/FFmpeg 8\.0 · Waiting/)).toBeVisible();
    act(() => vi.advanceTimersByTime(400));
    expect(
      screen.getByText(/FFmpeg 8\.0 · Downloading files · 42%/),
    ).toBeVisible();
    expect(
      screen.getByRole("progressbar", {
        name: "FFmpeg 8.0 — Downloading files",
      }),
    ).toHaveAttribute("value", "42");
    expect(screen.queryByText(/bytes/)).not.toBeInTheDocument();
    act(() => vi.advanceTimersByTime(800));
    expect(screen.getByText(/FFmpeg 8\.0 · Unpacking files/)).toBeVisible();
    expect(
      screen.getByRole("progressbar", {
        name: "FFmpeg 8.0 — Unpacking files",
      }),
    ).not.toHaveAttribute("value");
    act(() => vi.advanceTimersByTime(800));
    expect(screen.getByText("FFmpeg 8.0 — installed.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Install FFmpeg" })).toBeNull();
  } finally {
    vi.useRealTimers();
  }
});

it("shows exact preflight conflicts and confirms or cancels the retained plan", async () => {
  const start = setup("8.0.1");
  fireEvent.click(screen.getByRole("button", { name: "Install FFmpeg" }));
  const dialog = await screen.findByRole("dialog", {
    name: "Overwrite only these files:",
  });
  expect(within(dialog).getByText(conflict)).toBeVisible();
  expect(start).not.toHaveBeenCalled();
  fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(start).not.toHaveBeenCalled();
  await waitFor(() =>
    expect(
      screen.getByRole("button", { name: "Install FFmpeg" }),
    ).toHaveFocus(),
  );
  fireEvent.click(screen.getByRole("button", { name: "Install FFmpeg" }));
  fireEvent.click(
    within(
      await screen.findByRole("dialog", {
        name: "Overwrite only these files:",
      }),
    ).getByRole("button", { name: "Confirm overwrite" }),
  );
  expect(start).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      kind: "ffmpeg",
      release: "8.0.1",
      toolsRoot: initialDemoSettings.toolsPath,
      conflicts: [conflict],
    }),
  );
});

it("clamps a dirty Summary link, then navigates home only on accepted completion", () => {
  window.history.replaceState(null, "", "#/setup?step=summary");
  const onSettings = vi.fn();
  const initial = {
    ...initialDemoSettings,
    pathChecked: true,
    selectedRelease: { ffmpeg: "8.0", fpcalc: "1.5.1" },
    setupVerified: { ffmpeg: "8.0", fpcalc: "1.5.1" },
    outputCandidate: "/srv/new-music",
    outputChecked: true,
    musicBrainzMode: "public" as const,
    musicBrainzVerified: true,
    musicBrainzVerifiedFingerprint: musicBrainzConfigurationFingerprint({
      mode: "public",
    }),
  };
  const renderSetup = (dirty: boolean) => (
    <I18nProvider>
      <SetupScreen
        settings={{
          ...initial,
          publicationAutoCompleteAlbums: !dirty,
        }}
        onSettings={onSettings}
        routed
        initialDraft={{ publicationAutoCompleteAlbums: true }}
        initialGenreCatalogEndpoint="public"
      />
    </I18nProvider>
  );
  const view = render(renderSetup(true));
  expect(
    screen.getByRole("heading", { name: "Publication", level: 2 }),
  ).toHaveFocus();
  expect(window.location.hash).toBe("#/setup?step=publication");
  expect(screen.queryByRole("button", { name: "Finish setup" })).toBeNull();
  expect(onSettings).not.toHaveBeenCalled();

  view.rerender(renderSetup(false));
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(
    screen.getByRole("heading", { name: "Summary", level: 2 }),
  ).toHaveFocus();
  expect(window.location.hash).toBe("#/setup?step=summary");
  expect(onSettings).toHaveBeenLastCalledWith(
    expect.objectContaining({
      publicationAutoCompleteAlbums: true,
      currentOutput: initialDemoSettings.currentOutput,
    }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Finish setup" }));
  expect(onSettings).toHaveBeenLastCalledWith(
    expect.objectContaining({
      currentOutput: "/srv/new-music",
    }),
  );
  expect(window.location.hash).toBe("#/");
});
