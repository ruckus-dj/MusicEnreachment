import "@testing-library/jest-dom/vitest";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { useCallback, useRef, useState } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { LibraryFirstPublicationPreviewResponse } from "../../api/generated/client.schemas";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { AggregatePublicationPreviewView } from "../../ui/features/library/AggregatePublicationPreviewView";
import { ContextPublicationPreviewOutlet } from "../../ui/features/publication/ContextPublicationPreview";
import {
  useAggregatePublicationPreviewModel,
  useReleasePublicationPreviewState,
} from "./AggregatePublicationPreview";

const api = vi.hoisted(() => ({
  getLibraryFirstPublicationPreview: vi.fn(),
  getOperation: vi.fn(),
  prepareLibraryReleaseCover: vi.fn(),
  startLibraryFirstPublication: vi.fn(),
}));

vi.mock("../../api/generated/client", () => api);

import {
  firstPublicationPreviewSource,
  type PublicationPreviewController,
  type PublicationPreviewState,
  useFirstPublicationPreviewModel,
} from "./FirstPublicationPreview";

function AggregatePublicationPreview(
  props: Parameters<typeof useAggregatePublicationPreviewModel>[0],
) {
  const { locale } = useI18n();
  const model = useAggregatePublicationPreviewModel(props);
  return (
    <AggregatePublicationPreviewView
      {...model}
      locale={locale}
      inlineInspector
      hideHeading
    />
  );
}

function FirstPublicationPreview(
  args: Parameters<typeof useFirstPublicationPreviewModel>[0] & {
    aggregateManaged: true;
  },
) {
  useFirstPublicationPreviewModel(args);
  return null;
}

const preview = {
  blockers: [],
  context_digest: "frozen-digest",
  epoch: "epoch-1",
  metadata_revisions: {},
  resolved_path_components: ["Artist", "Release", "01 - Track.flac"],
  selected_source: {
    audio_stream_count: 1,
    codec: "FLAC",
    language: "",
    location_id: "location-1",
    media_variant_id: "variant-1",
    requires_explicit_stream_selection: false,
    root_id: "root-1",
    stream_index: 0,
    title: "Track",
    unsupported_audio_stream_count: 0,
  },
  source_candidates: [],
  desired_tags: { TITLE: [" Track  ", "Second"], GENRE: [] },
  transform: { action: "copy", output_container: "flac" },
} as unknown as LibraryFirstPublicationPreviewResponse;

function component(
  refreshToken: number,
  onAdmitted = vi.fn(),
  comparisonOnly = false,
  positionId = "position-1",
) {
  return (
    <I18nProvider>
      <ContextPublicationPreviewOutlet
        source={firstPublicationPreviewSource("release-1:position-1", {
          releaseId: "release-1",
          positionId,
          refreshToken,
          comparisonOnly,
          onAdmitted,
          onRefresh: vi.fn(),
        })}
      />
    </I18nProvider>
  );
}

it("ignores a preview that resolves after dismissing or switching positions", async () => {
  let resolveDismissed!: (response: {
    status: number;
    data: typeof preview;
  }) => void;
  let resolveOldPosition!: (response: {
    status: number;
    data: typeof preview;
  }) => void;
  api.getLibraryFirstPublicationPreview
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveDismissed = resolve;
        }),
    )
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveOldPosition = resolve;
        }),
    )
    .mockResolvedValueOnce({
      status: 200,
      data: { ...preview, context_digest: "new-position-digest" },
    });
  api.startLibraryFirstPublication.mockResolvedValue({
    status: 202,
    data: { publication: { id: "new-position-operation" } },
  });
  const onAdmitted = vi.fn();
  const view = render(component(0, onAdmitted));
  const open = () =>
    fireEvent.click(
      screen.getByRole("button", { name: "Предпросмотр публикации" }),
    );
  open();
  fireEvent.click(
    within(screen.getByRole("dialog")).getByRole("button", { name: "Закрыть" }),
  );
  // A refresh would issue another request if the discarded result were kept.
  await act(async () => resolveDismissed({ status: 200, data: preview }));
  view.rerender(component(1, onAdmitted));
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(1);

  open();
  view.rerender(component(1, onAdmitted, false, "position-2"));
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  open();
  await act(async () => resolveOldPosition({ status: 200, data: preview }));
  const confirm = within(screen.getByRole("dialog")).getByRole("button", {
    name: "Опубликовать",
  });
  await waitFor(() => expect(confirm).toBeEnabled());
  fireEvent.click(confirm);
  expect(api.startLibraryFirstPublication).toHaveBeenCalledWith(
    "release-1",
    "position-2",
    expect.objectContaining({ preview_digest: "new-position-digest" }),
  );
  await waitFor(() =>
    expect(onAdmitted).toHaveBeenCalledWith("new-position-operation"),
  );
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});

function AggregatePreviewFixture() {
  const [states, setStates] = useState<
    Record<string, PublicationPreviewState | undefined>
  >({});
  const controllers = useRef(new Map<string, PublicationPreviewController>());
  const [, setControllerVersion] = useState(0);
  const [selected, setSelected] = useState<ReadonlySet<string>>(
    () => new Set(["first", "current"]),
  );
  const [mounted, setMounted] = useState(true);
  const [authority, setAuthority] = useState("authority-1");
  const preview = useReleasePublicationPreviewState("release-1");
  const register = useCallback(
    (positionID: string, controller: PublicationPreviewController | null) => {
      if (controller) controllers.current.set(positionID, controller);
      else controllers.current.delete(positionID);
      setControllerVersion((version) => version + 1);
    },
    [],
  );
  const update = useCallback(
    (positionID: string, state: PublicationPreviewState) => {
      setStates((current) => ({ ...current, [positionID]: state }));
    },
    [],
  );
  const firstController = useCallback(
    (controller: PublicationPreviewController | null) =>
      register("first", controller),
    [register],
  );
  const currentController = useCallback(
    (controller: PublicationPreviewController | null) =>
      register("current", controller),
    [register],
  );
  const firstState = useCallback(
    (state: PublicationPreviewState) => update("first", state),
    [update],
  );
  const currentState = useCallback(
    (state: PublicationPreviewState) => update("current", state),
    [update],
  );

  return (
    <>
      <button type="button" onClick={() => setSelected(new Set(["first"]))}>
        Select first only
      </button>
      <button type="button" onClick={() => setMounted(false)}>
        Close preview
      </button>
      <button type="button" onClick={() => setMounted(true)}>
        Open preview
      </button>
      <button type="button" onClick={() => setAuthority("authority-2")}>
        Change authority
      </button>
      <button
        type="button"
        onClick={() =>
          setStates((current) => {
            const state = current.first;
            if (!state?.identity) return current;
            return {
              ...current,
              first: {
                ...state,
                identity: { ...state.identity, digest: "unrelated-digest" },
              },
            };
          })
        }
      >
        Change snapshot
      </button>
      {mounted && (
        <section aria-label="Aggregate preview">
          <AggregatePublicationPreview
            positions={[
              { id: "first", label: "First position", current: false },
              { id: "current", label: "Current position", current: true },
            ]}
            selectedIds={selected}
            preview={preview}
            authority={authority}
            controllers={controllers.current}
            states={states}
          />
        </section>
      )}
      <FirstPublicationPreview
        releaseId="release-1"
        positionId="first"
        aggregateManaged
        onAdmitted={vi.fn()}
        onRefresh={vi.fn()}
        onController={firstController}
        onStateChange={firstState}
      />
      <FirstPublicationPreview
        releaseId="release-1"
        positionId="current"
        comparisonOnly
        aggregateManaged
        onAdmitted={vi.fn()}
        onRefresh={vi.fn()}
        onController={currentController}
        onStateChange={currentState}
      />
    </>
  );
}

beforeEach(() => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

it("reads the frozen preview without scheduling cover preparation", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: preview,
  });
  render(component(0));
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  const dialog = await screen.findByRole("dialog", {
    name: "Предпросмотр публикации",
  });
  expect(
    await within(dialog).findByRole("button", { name: "Опубликовать" }),
  ).toBeEnabled();
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(1);
  expect(api.prepareLibraryReleaseCover).not.toHaveBeenCalled();
  expect(api.startLibraryFirstPublication).not.toHaveBeenCalled();
  expect(
    within(dialog).getByText("Новая публикация из выбранного источника"),
  ).toBeVisible();
});

it("follows preparation only after admission and aborts the read on unmount", async () => {
  const openStream = vi.fn();
  const closeStream = vi.fn();
  class TestEventSource extends EventTarget {
    constructor() {
      super();
      openStream();
    }

    close = closeStream;
  }
  vi.stubGlobal("EventSource", TestEventSource);
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: preview,
  });
  api.startLibraryFirstPublication.mockResolvedValueOnce({
    status: 202,
    data: {
      preparation: {
        kind: "artwork",
        state: "pending",
        operation: { id: "cover-preparation", state: "queued" },
      },
    },
  });
  api.getOperation.mockReturnValueOnce(new Promise(() => {}));

  const { unmount } = render(component(0));
  expect(api.getLibraryFirstPublicationPreview).not.toHaveBeenCalled();
  expect(api.getOperation).not.toHaveBeenCalled();
  expect(openStream).not.toHaveBeenCalled();
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  const dialog = await screen.findByRole("dialog");
  const confirm = await within(dialog).findByRole("button", {
    name: "Опубликовать",
  });
  expect(api.getOperation).not.toHaveBeenCalled();
  expect(openStream).not.toHaveBeenCalled();

  await waitFor(() => expect(confirm).toBeEnabled());
  fireEvent.click(confirm);
  await waitFor(() =>
    expect(api.getOperation).toHaveBeenCalledWith(
      "cover-preparation",
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    ),
  );
  const signal: AbortSignal = api.getOperation.mock.calls[0][1].signal;
  expect(openStream).toHaveBeenCalledTimes(1);
  expect(signal.aborted).toBe(false);
  unmount();
  expect(signal.aborted).toBe(true);
  expect(closeStream).toHaveBeenCalledTimes(1);
});

it("keeps the preview open when confirmation starts cover preparation, not publication", async () => {
  const onAdmitted = vi.fn();
  api.getLibraryFirstPublicationPreview
    .mockResolvedValueOnce({ status: 200, data: preview })
    .mockResolvedValueOnce({
      status: 200,
      data: { ...preview, context_digest: "new-cover-digest" },
    });
  api.startLibraryFirstPublication
    .mockResolvedValueOnce({
      status: 202,
      data: { preparation: { kind: "artwork", state: "pending" } },
    })
    .mockResolvedValueOnce({
      status: 202,
      data: { preparation: { kind: "artwork", state: "ready" } },
    })
    .mockResolvedValueOnce({
      status: 202,
      data: { publication: { id: "publication-after-cover" } },
    });
  render(component(0, onAdmitted));
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  const dialog = await screen.findByRole("dialog", {
    name: "Предпросмотр публикации",
  });
  fireEvent.click(
    await within(dialog).findByRole("button", { name: "Опубликовать" }),
  );
  expect(
    await within(dialog).findByText(
      "Обложка ещё готовится. Попробуйте опубликовать чуть позже.",
    ),
  ).toBeVisible();
  expect(onAdmitted).not.toHaveBeenCalled();
  expect(api.startLibraryFirstPublication).toHaveBeenCalledTimes(1);
  fireEvent.click(within(dialog).getByRole("button", { name: "Опубликовать" }));
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(2),
  );
  expect(onAdmitted).not.toHaveBeenCalled();
  expect(api.startLibraryFirstPublication).toHaveBeenCalledTimes(2);
  const confirm = within(dialog).getByRole("button", { name: "Опубликовать" });
  await waitFor(() => expect(confirm).toBeEnabled());
  fireEvent.click(confirm);
  await waitFor(() =>
    expect(onAdmitted).toHaveBeenCalledWith("publication-after-cover"),
  );
  expect(api.startLibraryFirstPublication).toHaveBeenLastCalledWith(
    "release-1",
    "position-1",
    expect.objectContaining({ preview_digest: "new-cover-digest" }),
  );
});

it("keeps a pending admission fenced across a metadata refresh and delivers its admitted operation", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: preview,
  });
  let resolveAdmission!: (response: {
    status: number;
    data: { publication: { id: string } };
  }) => void;
  api.startLibraryFirstPublication.mockImplementation(
    () =>
      new Promise((resolve) => {
        resolveAdmission = resolve;
      }),
  );
  const onAdmitted = vi.fn();
  const view = render(component(0, onAdmitted));
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  const dialog = await screen.findByRole("dialog", {
    name: "Предпросмотр публикации",
  });
  const confirm = within(dialog).getByRole("button", { name: "Опубликовать" });
  await waitFor(() => expect(confirm).toBeEnabled());
  fireEvent.click(confirm);
  expect(api.startLibraryFirstPublication).toHaveBeenCalledTimes(1);

  view.rerender(component(1, onAdmitted));
  expect(
    within(dialog).getByRole("button", { name: "Проверка и запуск…" }),
  ).toBeDisabled();
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(1);

  await act(async () =>
    resolveAdmission({
      status: 202,
      data: { publication: { id: "operation-1" } },
    }),
  );
  await waitFor(() => expect(onAdmitted).toHaveBeenCalledWith("operation-1"));
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

  // Reopening after admission reveals the frozen state; it never prepares or
  // submits another publication.
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  const reopened = await screen.findByRole("dialog", {
    name: "Предпросмотр публикации",
  });
  expect(
    within(reopened).getByRole("button", { name: "Опубликовать" }),
  ).toBeDisabled();
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(1);
  expect(api.startLibraryFirstPublication).toHaveBeenCalledTimes(1);
});

it("prepares and confirms through the aggregate controller using its frozen identity", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: preview,
  });
  api.startLibraryFirstPublication.mockResolvedValue({
    status: 202,
    data: { publication: { id: "aggregate-operation" } },
  });
  const controller: { current: PublicationPreviewController | null } = {
    current: null,
  };
  const state: { current: PublicationPreviewState | undefined } = {
    current: undefined,
  };
  render(
    <I18nProvider>
      <FirstPublicationPreview
        releaseId="release-1"
        positionId="position-1"
        refreshToken={3}
        aggregateManaged
        onAdmitted={vi.fn()}
        onRefresh={vi.fn()}
        onController={(value) => {
          controller.current = value;
        }}
        onStateChange={(value) => {
          state.current = value;
        }}
      />
    </I18nProvider>,
  );

  await waitFor(() => expect(controller.current).not.toBeNull());
  controller.current?.prepare("forced");
  await waitFor(() => expect(state.current?.canConfirm).toBe(true));
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledWith(
    "release-1",
    "position-1",
    { mode: "ordinary" },
    { cache: "no-store" },
  );
  expect(state.current?.identity).toMatchObject({
    digest: "frozen-digest",
    epoch: "epoch-1",
    mode: "ordinary",
    workflow: "first",
    refreshToken: 3,
  });

  const identity = state.current?.identity;
  if (identity) controller.current?.confirm(identity);
  await waitFor(() =>
    expect(api.startLibraryFirstPublication).toHaveBeenCalledWith(
      "release-1",
      "position-1",
      expect.objectContaining({
        preview_digest: "frozen-digest",
        expected_epoch: "epoch-1",
      }),
    ),
  );
});

it("requires a fresh aggregate prepare after mode, selection or authority changes and keeps it across dialog mounts", async () => {
  let currentPreviewCount = 0;
  const sourceCandidates = [
    {
      audio_stream_count: 1,
      codec: "FLAC",
      language: "",
      location_id: "location-1",
      media_variant_id: "variant-1",
      requires_explicit_stream_selection: false,
      root_id: "root-1",
      stream_index: 0,
      title: "Candidate One",
      unsupported_audio_stream_count: 0,
    },
    {
      audio_stream_count: 1,
      codec: "FLAC",
      language: "",
      location_id: "location-1",
      media_variant_id: "variant-2",
      requires_explicit_stream_selection: false,
      root_id: "root-1",
      stream_index: 1,
      title: "Candidate Two",
      unsupported_audio_stream_count: 0,
    },
  ];
  api.getLibraryFirstPublicationPreview.mockImplementation(
    async (
      _releaseId: string,
      positionID: string,
      params: { mode?: string },
    ) =>
      positionID === "first"
        ? {
            status: 200,
            data: { ...preview, source_candidates: sourceCandidates },
          }
        : {
            status: 200,
            data: {
              ...preview,
              current_comparison: {
                audio_status: "matches",
                current_components: [],
                generation: "generation-1",
                reason: "same content",
                rendered_components: [],
                rendered_matches: true,
                resolved_components: [],
                resolved_matches: true,
                status: "matches",
                tag_differences: [
                  {
                    key: "TITLE",
                    current_present: true,
                    current: ["Track", "First"],
                    desired_present: true,
                    desired: [" Track  ", "Second"],
                  },
                  {
                    key: "GENRE",
                    current_present: false,
                    current: null,
                    desired_present: true,
                    desired: [],
                  },
                ],
              },
              confirmation_capability: {
                kind: "retained_same_path",
                status: currentPreviewCount++ === 0 ? "ready" : "unchanged",
                reason_codes: [],
                current_generation: "generation-1",
              },
              mode: params.mode ?? "ordinary",
              source_candidates: [],
            },
          },
  );
  api.startLibraryFirstPublication.mockResolvedValue({
    status: 202,
    data: { publication: { id: "aggregate-first-operation" } },
  });
  render(
    <I18nProvider>
      <AggregatePreviewFixture />
    </I18nProvider>,
  );

  const aggregate = () =>
    screen.getByRole("region", { name: "Aggregate preview" });
  const confirm = () =>
    screen.getByRole("button", { name: "Подтвердить готовые публикации" });
  const prepare = () =>
    screen.getByRole("button", { name: "Подготовить предпросмотр" });
  expect(confirm()).toBeDisabled();

  fireEvent.click(screen.getByRole("radio", { name: "Принудительная" }));
  fireEvent.click(prepare());
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(2),
  );
  await waitFor(() => expect(aggregate()).toHaveTextContent(/Обновить\s*1/));
  expect(aggregate()).not.toHaveTextContent(/Создать\s*1/);
  fireEvent.click(screen.getByRole("button", { name: "First position" }));
  expect(aggregate()).toHaveTextContent("Нет исходной публикации CURRENT");
  expect(aggregate()).toHaveTextContent('[" Track ","Second"]');
  fireEvent.click(screen.getByRole("radio", { name: /Candidate One/ }));
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(3),
  );
  await waitFor(() =>
    expect(screen.getByRole("radio", { name: /Candidate One/ })).toBeChecked(),
  );
  await waitFor(() => expect(aggregate()).toHaveTextContent(/Создать\s*1/));
  fireEvent.click(screen.getByRole("button", { name: "Current position" }));
  expect(aggregate()).toHaveTextContent('["Track","First"]');
  expect(aggregate()).toHaveTextContent("отсутствует");
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(3);
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledWith(
    "release-1",
    "first",
    { mode: "ordinary" },
    { cache: "no-store" },
  );
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledWith(
    "release-1",
    "current",
    { workflow: "retained_same_path", mode: "forced" },
    { cache: "no-store" },
  );
  expect(api.prepareLibraryReleaseCover).not.toHaveBeenCalledWith("release-1", {
    position_id: "current",
  });
  await waitFor(() => expect(confirm()).toBeEnabled());

  // The enclosing dialog closes and reopens without losing the prepared set.
  fireEvent.click(screen.getByRole("button", { name: "Close preview" }));
  expect(
    screen.queryByRole("region", { name: "Aggregate preview" }),
  ).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Open preview" }));
  expect(
    within(aggregate()).getByRole("radio", { name: "Принудительная" }),
  ).toBeChecked();
  expect(confirm()).toBeEnabled();
  expect(aggregate()).toHaveTextContent(/Обновить\s*1/);
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(3);

  // A changed release authority invalidates the prepared snapshot.
  fireEvent.click(screen.getByRole("button", { name: "Change authority" }));
  await waitFor(() => expect(confirm()).toBeDisabled());
  expect(aggregate()).not.toHaveTextContent(/Обновить\s*1/);
  expect(aggregate()).toHaveTextContent("Предпросмотр не подготовлен");
  fireEvent.click(prepare());
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(5),
  );
  await waitFor(() => expect(aggregate()).toHaveTextContent(/Создать\s*1/));
  await waitFor(() =>
    expect(aggregate()).toHaveTextContent(/Без изменений\s*1/),
  );

  // Excluding a position in the release table invalidates the prepared set.
  fireEvent.click(screen.getByRole("button", { name: "Select first only" }));
  await waitFor(() => expect(confirm()).toBeDisabled());
  expect(aggregate()).not.toHaveTextContent("Current position");
  expect(aggregate()).not.toHaveTextContent(/Создать\s*1/);
  fireEvent.click(prepare());
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(6),
  );
  await waitFor(() => expect(aggregate()).toHaveTextContent(/Создать\s*1/));
  expect(aggregate()).not.toHaveTextContent(/Без изменений\s*1/);

  // A mode change invalidates the prepared set even for one position.
  fireEvent.click(screen.getByRole("radio", { name: "Обычная" }));
  await waitFor(() => expect(confirm()).toBeDisabled());
  fireEvent.click(prepare());
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(7),
  );
  await waitFor(() => expect(confirm()).toBeEnabled());

  fireEvent.click(confirm());
  await waitFor(() =>
    expect(api.startLibraryFirstPublication).toHaveBeenCalledTimes(1),
  );
  await waitFor(() => expect(confirm()).toBeDisabled());
  expect(api.startLibraryFirstPublication).toHaveBeenCalledWith(
    "release-1",
    "first",
    expect.objectContaining({ preview_digest: "frozen-digest" }),
  );
});

it("invalidates the prepared aggregate when an unrelated identity snapshot changes", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: preview,
  });
  render(
    <I18nProvider>
      <AggregatePreviewFixture />
    </I18nProvider>,
  );
  const aggregate = () =>
    screen.getByRole("region", { name: "Aggregate preview" });
  const confirm = () =>
    screen.getByRole("button", { name: "Подтвердить готовые публикации" });

  fireEvent.click(screen.getByRole("button", { name: "Select first only" }));
  fireEvent.click(screen.getByRole("radio", { name: "Принудительная" }));
  fireEvent.click(
    screen.getByRole("button", { name: "Подготовить предпросмотр" }),
  );
  await waitFor(() => expect(aggregate()).toHaveTextContent(/Создать\s*1/));
  await waitFor(() => expect(confirm()).toBeEnabled());

  // The changed digest did not come from this dialog's prepare or replan, so
  // the frozen prepared set is no longer authoritative.
  fireEvent.click(screen.getByRole("button", { name: "Change snapshot" }));
  await waitFor(() => expect(confirm()).toBeDisabled());
  expect(aggregate()).not.toHaveTextContent(/Создать\s*1/);
  expect(aggregate()).toHaveTextContent("Предпросмотр не подготовлен");

  fireEvent.click(
    screen.getByRole("button", { name: "Подготовить предпросмотр" }),
  );
  await waitFor(() => expect(confirm()).toBeEnabled());
});

it("exposes a failed aggregate prepare without leaving the preview pending", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 500,
    data: {},
  });
  render(
    <I18nProvider>
      <AggregatePreviewFixture />
    </I18nProvider>,
  );
  const aggregate = () =>
    screen.getByRole("region", { name: "Aggregate preview" });
  fireEvent.click(screen.getByRole("button", { name: "Select first only" }));
  fireEvent.click(
    screen.getByRole("button", { name: "Подготовить предпросмотр" }),
  );
  await waitFor(() =>
    expect(aggregate()).toHaveTextContent("Запрос не выполнен (HTTP 500)."),
  );
  expect(
    screen.getByRole("button", { name: "Подтвердить готовые публикации" }),
  ).toBeDisabled();
  expect(
    screen.getByRole("button", { name: "Подготовить предпросмотр" }),
  ).toBeEnabled();
});

it("retains the disabled fence after an uncertain admission when metadata refreshes", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: preview,
  });
  api.startLibraryFirstPublication.mockRejectedValue(
    new Error("connection lost"),
  );
  const view = render(component(0));
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  const dialog = await screen.findByRole("dialog", {
    name: "Предпросмотр публикации",
  });
  const confirm = within(dialog).getByRole("button", { name: "Опубликовать" });
  await waitFor(() => expect(confirm).toBeEnabled());
  fireEvent.click(confirm);
  expect(await within(dialog).findAllByRole("alert")).not.toHaveLength(0);
  expect(
    within(dialog).getByRole("button", { name: "Опубликовать" }),
  ).toBeDisabled();

  view.rerender(component(1));
  expect(
    within(dialog).getByRole("button", { name: "Опубликовать" }),
  ).toBeDisabled();
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(1);
  expect(api.startLibraryFirstPublication).toHaveBeenCalledTimes(1);
});

it("invalidates an unsubmitted preview and reloads its digest when metadata refreshes", async () => {
  api.getLibraryFirstPublicationPreview
    .mockResolvedValueOnce({ status: 200, data: preview })
    .mockResolvedValueOnce({
      status: 200,
      data: { ...preview, context_digest: "new-digest" },
    });
  const view = render(component(0));
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  const dialog = await screen.findByRole("dialog", {
    name: "Предпросмотр публикации",
  });
  await within(dialog).findByText("План первой публикации");

  view.rerender(component(1));
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(2),
  );
  expect(
    within(dialog).getByRole("button", { name: "Опубликовать" }),
  ).toBeEnabled();
  api.startLibraryFirstPublication.mockResolvedValue({
    status: 202,
    data: { publication: { id: "operation-after-refresh" } },
  });
  fireEvent.click(within(dialog).getByRole("button", { name: "Опубликовать" }));
  await waitFor(() =>
    expect(api.startLibraryFirstPublication).toHaveBeenCalledWith(
      "release-1",
      "position-1",
      expect.objectContaining({ preview_digest: "new-digest" }),
    ),
  );
});

it("opens a read-only comparison from the current publication action", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: {
      ...preview,
      current_comparison: {
        audio_status: "unavailable",
        current_components: null,
        generation: "generation-1",
        reason: "not published",
        rendered_components: [],
        rendered_matches: false,
        resolved_components: null,
        resolved_matches: false,
        status: "absent",
        tag_differences: [],
      },
    },
  });

  render(component(0, vi.fn(), true));
  expect(
    screen.getByRole("button", { name: "Подготовить повторную публикацию" }),
  ).toBeEnabled();
  const compare = screen.getByRole("button", { name: "Сравнить с текущей" });
  compare.focus();
  fireEvent.click(compare);

  const dialog = await screen.findByRole("dialog", {
    name: "Сравнение с текущей публикацией",
  });
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(1);
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledWith(
    "release-1",
    "position-1",
    { mode: "ordinary" },
    { cache: "no-store" },
  );
  for (const label of [
    "Путь текущей публикации",
    "Отображённый путь",
    "Разрешённый путь",
  ]) {
    expect(
      within(dialog).getByText(`${label}: не определён`),
    ).toBeInTheDocument();
  }
  expect(within(dialog).getByText("Различий тегов нет.")).toBeInTheDocument();
  expect(
    within(dialog).queryByRole("button", { name: "Опубликовать" }),
  ).not.toBeInTheDocument();
  expect(
    within(dialog).queryByRole("button", { name: "Опубликовать повторно" }),
  ).not.toBeInTheDocument();
  expect(
    within(dialog).getByText("Сравнение доступно только для чтения."),
  ).toBeVisible();

  fireEvent.keyDown(dialog, { key: "Escape" });
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  await waitFor(() => expect(compare).toHaveFocus());
});

it("submits retained republish workflow and frozen CURRENT identity", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: {
      ...preview,
      warnings: ["output_quality_would_downgrade", "unmapped_warning_code"],
      current_comparison: {
        audio_status: "matches",
        current_components: ["Artist", "Release", "01 - Track.flac"],
        generation: "generation-1",
        reason: "same path",
        rendered_components: ["Artist", "Release", "01 - Track.flac"],
        rendered_matches: true,
        resolved_components: ["Artist", "Release", "01 - Track.flac"],
        resolved_matches: true,
        status: "matches",
        tag_differences: [],
      },
      confirmation_capability: {
        kind: "retained_same_path",
        status: "ready",
        reason_codes: [],
        current_generation: "generation-1",
      },
      mode: "ordinary",
      source_candidates: [],
    },
  });
  api.startLibraryFirstPublication.mockResolvedValue({
    status: 202,
    data: { publication: { id: "retained-operation" } },
  });

  render(component(0, vi.fn(), true));
  fireEvent.click(
    screen.getByRole("button", { name: "Подготовить повторную публикацию" }),
  );
  const dialog = await screen.findByRole("dialog", {
    name: "Повторная публикация",
  });
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledWith(
      "release-1",
      "position-1",
      { workflow: "retained_same_path", mode: "ordinary" },
      { cache: "no-store" },
    ),
  );
  const confirmRepublish = within(dialog).getByRole("button", {
    name: "Опубликовать повторно",
  });
  await waitFor(() => expect(confirmRepublish).toBeEnabled());

  expect(
    within(dialog).getByText(
      "Подтверждение заменит CURRENT аудио более низкого качества.",
    ),
  ).toBeInTheDocument();
  expect(within(dialog).getByText("unmapped_warning_code")).toBeInTheDocument();
  expect(api.startLibraryFirstPublication).not.toHaveBeenCalled();

  fireEvent.click(confirmRepublish);

  await waitFor(() =>
    expect(api.startLibraryFirstPublication).toHaveBeenCalledWith(
      "release-1",
      "position-1",
      {
        workflow: "retained_same_path",
        mode: "ordinary",
        preview_digest: "frozen-digest",
        expected_epoch: "epoch-1",
        expected_generation: "generation-1",
      },
    ),
  );
});

it("labels a retained cover preparation and starts it on confirmation", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: {
      ...preview,
      current_comparison: {
        audio_status: "matches",
        current_components: ["Artist", "Release", "01 - Track.flac"],
        generation: "generation-1",
        reason: "same path",
        rendered_components: ["Artist", "Release", "01 - Track.flac"],
        rendered_matches: true,
        resolved_components: ["Artist", "Release", "01 - Track.flac"],
        resolved_matches: true,
        status: "matches",
        tag_differences: [],
      },
      confirmation_capability: {
        kind: "retained_same_path",
        status: "preparation_required",
        reason_codes: ["artwork_pending"],
        current_generation: "generation-1",
      },
      mode: "ordinary",
      source_candidates: [],
    },
  });
  api.startLibraryFirstPublication.mockResolvedValue({
    status: 202,
    data: { preparation: { kind: "artwork", state: "pending" } },
  });

  render(component(0, vi.fn(), true));
  fireEvent.click(
    screen.getByRole("button", { name: "Подготовить повторную публикацию" }),
  );
  const dialog = await screen.findByRole("dialog", {
    name: "Повторная публикация",
  });
  expect(
    await within(dialog).findByText(
      "Подготовьте обложку, прежде чем подтверждать замену.",
    ),
  ).toBeVisible();
  const prepareCover = within(dialog).getByRole("button", {
    name: "Подготовить обложку",
  });
  await waitFor(() => expect(prepareCover).toBeEnabled());

  fireEvent.click(prepareCover);

  await waitFor(() =>
    expect(api.startLibraryFirstPublication).toHaveBeenCalledWith(
      "release-1",
      "position-1",
      {
        workflow: "retained_same_path",
        mode: "ordinary",
        preview_digest: "frozen-digest",
        expected_epoch: "epoch-1",
        expected_generation: "generation-1",
      },
    ),
  );
  expect(
    await within(dialog).findByText(
      "Обложка ещё готовится. Попробуйте опубликовать чуть позже.",
    ),
  ).toBeVisible();
});

it("does not offer confirmation when retained CURRENT content is unchanged", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: {
      ...preview,
      current_comparison: {
        audio_status: "matches",
        current_components: [],
        generation: "generation-1",
        reason: "same content",
        rendered_components: [],
        rendered_matches: true,
        resolved_components: [],
        resolved_matches: true,
        status: "matches",
        tag_differences: [],
      },
      confirmation_capability: {
        kind: "retained_same_path",
        status: "unchanged",
        reason_codes: ["content_unchanged"],
        current_generation: "generation-1",
      },
      mode: "ordinary",
      source_candidates: [],
    },
  });

  render(component(0, vi.fn(), true));
  fireEvent.click(
    screen.getByRole("button", { name: "Подготовить повторную публикацию" }),
  );
  const dialog = await screen.findByRole("dialog", {
    name: "Повторная публикация",
  });

  const confirm = within(dialog).getByRole("button", {
    name: "Опубликовать повторно",
  });
  await waitFor(() => expect(confirm).toBeDisabled());
  expect(
    within(dialog).getByText(
      "Выбранный источник не изменит текущую публикацию; действие недоступно.",
    ),
  ).toBeInTheDocument();
  expect(
    within(dialog).getByText(
      "Источник и эффективные теги совпадают с публикацией",
    ),
  ).toBeVisible();
  expect(api.startLibraryFirstPublication).not.toHaveBeenCalled();
});

it("keeps forced republish out of a read-only comparison preview", async () => {
  api.getLibraryFirstPublicationPreview.mockImplementation(
    async (
      _releaseId: string,
      _positionID: string,
      params: { mode?: string },
    ) => ({
      status: 200,
      data: {
        ...preview,
        current_comparison: {
          audio_status: "matches",
          current_components: ["Artist", "Release", "01 - Track.flac"],
          generation: "generation-1",
          reason: "same path",
          rendered_components: ["Artist", "Release", "01 - Track.flac"],
          rendered_matches: true,
          resolved_components: ["Artist", "Release", "01 - Track.flac"],
          resolved_matches: true,
          status: "matches",
          tag_differences: [],
        },
        confirmation_capability: {
          kind: "retained_same_path",
          status: "ready",
          reason_codes: [],
          current_generation: "generation-1",
        },
        mode: params.mode ?? "ordinary",
        source_candidates: [],
      },
    }),
  );

  render(component(0, vi.fn(), true));
  fireEvent.click(
    screen.getByRole("button", { name: "Подготовить повторную публикацию" }),
  );
  const republish = await screen.findByRole("dialog", {
    name: "Повторная публикация",
  });
  fireEvent.click(
    within(republish).getByRole("radio", { name: "Принудительный" }),
  );
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenLastCalledWith(
      "release-1",
      "position-1",
      { workflow: "retained_same_path", mode: "forced" },
      { cache: "no-store" },
    ),
  );
  fireEvent.click(within(republish).getByRole("button", { name: "Закрыть" }));

  const compare = screen.getByRole("button", { name: "Сравнить с текущей" });
  fireEvent.click(compare);
  const comparison = await screen.findByRole("dialog", {
    name: "Сравнение с текущей публикацией",
  });
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenLastCalledWith(
      "release-1",
      "position-1",
      { mode: "ordinary" },
      { cache: "no-store" },
    ),
  );
  expect(
    within(comparison).queryByRole("radio", { name: "Принудительный" }),
  ).not.toBeInTheDocument();
  expect(
    within(comparison).queryByRole("button", { name: "Опубликовать повторно" }),
  ).not.toBeInTheDocument();
});

it("resets an unconfirmed first-publication source choice when the dialog reopens", async () => {
  const sourceCandidates = [
    {
      audio_stream_count: 1,
      codec: "FLAC",
      language: "",
      location_id: "location-1",
      media_variant_id: "variant-1",
      requires_explicit_stream_selection: false,
      root_id: "root-1",
      stream_index: 0,
      title: "Candidate One",
      unsupported_audio_stream_count: 0,
    },
    {
      audio_stream_count: 1,
      codec: "FLAC",
      language: "",
      location_id: "location-2",
      media_variant_id: "variant-2",
      requires_explicit_stream_selection: false,
      root_id: "root-2",
      stream_index: 0,
      title: "Candidate Two",
      unsupported_audio_stream_count: 0,
    },
  ];
  api.getLibraryFirstPublicationPreview.mockImplementation(
    async (
      _releaseId: string,
      _positionID: string,
      params: { media_variant_id?: string },
    ) => ({
      status: 200,
      data: {
        ...preview,
        selected_source:
          sourceCandidates.find(
            (candidate) =>
              candidate.media_variant_id === params.media_variant_id,
          ) ?? sourceCandidates[0],
        source_candidates: sourceCandidates,
      },
    }),
  );

  render(component(0));
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  let dialog = await screen.findByRole("dialog", {
    name: "Предпросмотр публикации",
  });
  expect(
    await within(dialog).findByRole("radio", { name: "Источник не выбран" }),
  ).toBeChecked();
  fireEvent.click(within(dialog).getByRole("radio", { name: /Candidate Two/ }));
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenLastCalledWith(
      "release-1",
      "position-1",
      {
        location_id: "location-2",
        media_variant_id: "variant-2",
        stream_index: "0",
        mode: "ordinary",
      },
      { cache: "no-store" },
    ),
  );
  fireEvent.click(within(dialog).getByRole("button", { name: "Закрыть" }));
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  dialog = await screen.findByRole("dialog", {
    name: "Предпросмотр публикации",
  });
  expect(
    await within(dialog).findByRole("radio", { name: "Источник не выбран" }),
  ).toBeChecked();
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenLastCalledWith(
    "release-1",
    "position-1",
    { mode: "ordinary" },
    { cache: "no-store" },
  );
});

it("keeps source choices mounted and focused while replanning", async () => {
  const sourceCandidates = [
    {
      audio_stream_count: 1,
      codec: "FLAC",
      language: "",
      location_id: "location-1",
      media_variant_id: "variant-1",
      requires_explicit_stream_selection: false,
      root_id: "root-1",
      stream_index: 0,
      title: "Candidate One",
      unsupported_audio_stream_count: 0,
    },
    {
      audio_stream_count: 1,
      codec: "FLAC",
      language: "",
      location_id: "location-2",
      media_variant_id: "variant-2",
      requires_explicit_stream_selection: false,
      root_id: "root-2",
      stream_index: 0,
      title: "Candidate Two",
      unsupported_audio_stream_count: 0,
    },
  ];
  let resolveReplan!:
    | ((response: {
        status: number;
        data: LibraryFirstPublicationPreviewResponse;
      }) => void)
    | undefined;
  api.getLibraryFirstPublicationPreview
    .mockResolvedValueOnce({
      status: 200,
      data: {
        ...preview,
        selected_source: sourceCandidates[0],
        source_candidates: sourceCandidates,
      },
    })
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveReplan = resolve;
        }),
    );

  render(component(0));
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  const dialog = await screen.findByRole("dialog", {
    name: "Предпросмотр публикации",
  });
  const candidate = within(dialog).getByRole("radio", {
    name: /Candidate Two/,
  });
  candidate.focus();
  fireEvent.click(candidate);

  // The chosen radio stays mounted and focused while its plan is requested.
  expect(
    within(dialog).getByRole("radio", { name: /Candidate Two/ }),
  ).toBeChecked();
  expect(
    within(dialog).getByRole("radio", { name: /Candidate Two/ }),
  ).toHaveFocus();
  await waitFor(() =>
    expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(2),
  );
  expect(
    within(dialog).getByRole("radio", { name: /Candidate Two/ }),
  ).toBeChecked();
  expect(
    within(dialog).getByRole("radio", { name: /Candidate Two/ }),
  ).toHaveFocus();

  await act(async () => {
    resolveReplan?.({
      status: 200,
      data: {
        ...preview,
        selected_source: sourceCandidates[1],
        source_candidates: sourceCandidates,
      },
    });
  });
  const replanned = within(dialog).getByRole("radio", {
    name: /Candidate Two/,
  });
  expect(replanned).toBeChecked();
  expect(replanned).toHaveFocus();
  await waitFor(() =>
    expect(
      within(dialog).getByRole("button", { name: "Опубликовать" }),
    ).toBeEnabled(),
  );
});

it("reopens a submitted republish as a read-only comparison", async () => {
  api.getLibraryFirstPublicationPreview.mockResolvedValue({
    status: 200,
    data: {
      ...preview,
      current_comparison: {
        audio_status: "matches",
        current_components: ["Artist", "Release", "01 - Track.flac"],
        generation: "generation-1",
        reason: "same path",
        rendered_components: ["Artist", "Release", "01 - Track.flac"],
        rendered_matches: true,
        resolved_components: ["Artist", "Release", "01 - Track.flac"],
        resolved_matches: true,
        status: "matches",
        tag_differences: [],
      },
      confirmation_capability: {
        kind: "retained_same_path",
        status: "ready",
        reason_codes: [],
        current_generation: "generation-1",
      },
      mode: "ordinary",
      source_candidates: [],
    },
  });
  let resolveAdmission!: (response: {
    status: number;
    data: { publication: { id: string } };
  }) => void;
  api.startLibraryFirstPublication.mockImplementation(
    () =>
      new Promise((resolve) => {
        resolveAdmission = resolve;
      }),
  );
  const onAdmitted = vi.fn();

  render(component(0, onAdmitted, true));
  fireEvent.click(
    screen.getByRole("button", { name: "Подготовить повторную публикацию" }),
  );
  let dialog = await screen.findByRole("dialog", {
    name: "Повторная публикация",
  });
  const confirm = within(dialog).getByRole("button", {
    name: "Опубликовать повторно",
  });
  await waitFor(() => expect(confirm).toBeEnabled());
  fireEvent.click(confirm);
  expect(api.startLibraryFirstPublication).toHaveBeenCalledTimes(1);
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(1);

  fireEvent.click(within(dialog).getByRole("button", { name: "Закрыть" }));
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

  fireEvent.click(screen.getByRole("button", { name: "Сравнить с текущей" }));
  dialog = await screen.findByRole("dialog", {
    name: "Сравнение с текущей публикацией",
  });
  expect(
    within(dialog).getByText("Сравнение доступно только для чтения."),
  ).toBeVisible();
  expect(
    within(dialog).queryByRole("button", { name: "Опубликовать повторно" }),
  ).not.toBeInTheDocument();
  expect(
    within(dialog).queryByRole("radio", { name: "Принудительный" }),
  ).not.toBeInTheDocument();
  expect(api.getLibraryFirstPublicationPreview).toHaveBeenCalledTimes(1);

  await act(async () =>
    resolveAdmission({
      status: 202,
      data: { publication: { id: "fenced-operation" } },
    }),
  );
  await waitFor(() =>
    expect(onAdmitted).toHaveBeenCalledWith("fenced-operation"),
  );
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  expect(api.startLibraryFirstPublication).toHaveBeenCalledTimes(1);
});
