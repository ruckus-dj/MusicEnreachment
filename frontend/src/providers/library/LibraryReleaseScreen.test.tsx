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
import { useEffect } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type {
  LibraryMetadataResponse,
  LibraryPublicationResponse,
  LibraryReleaseDetailResponse,
} from "../../api/generated/client.schemas";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { server } from "../../test/server";
import {
  LibraryReleaseWorkspaceView,
  useLibraryReleaseSelection,
} from "../../ui/features/library/LibraryReleaseWorkspaceView";
import {
  type LibraryPositionTab,
  parseLibraryPositionAddress,
} from "../../ui/features/library/libraryDetailRoute";
import type { ReleaseCoverEditorOutlet as CoverOutlet } from "../../ui/features/library/ReleaseCoverEditorOutlet";
import type { ContextPublicationPreviewModel } from "../../ui/features/publication/ContextPublicationPreview";
import type { useFirstPublicationPreviewModel } from "./FirstPublicationPreview";
import { useProductionLibraryReleaseModel } from "./LibraryReleaseScreen";
import { isUuid } from "./libraryRoute";
import type { useReleaseCoverEditorModel } from "./newReleaseCoverEditor";

type FirstPublicationPreviewArgs = Parameters<
  typeof useFirstPublicationPreviewModel
>[0];

const confirmPublication = vi.hoisted(() => vi.fn());
const coverEditorMockState = vi.hoisted(() => ({
  releaseID: "",
  onSnapshot: undefined as
    | ((releaseID: string, generation?: string) => void)
    | undefined,
  staleSnapshot: undefined as
    | ((releaseID: string, generation?: string) => void)
    | undefined,
  onConflict: undefined as (() => void) | undefined,
}));

vi.mock("./FirstPublicationPreview", () => ({
  firstPublicationPreviewSource: (
    key: string,
    args: FirstPublicationPreviewArgs,
  ) => ({
    key,
    useModel() {
      useEffect(() => {
        args.onController?.({
          prepare: () => {},
          confirm: confirmPublication,
          selectSource: () => {},
          refresh: () => {},
        });
        return () => args.onController?.(null);
      }, [args.onController]);
      return {
        locale: "en",
        sourceGroupName: "",
        onRefresh: args.onRefresh,
        testArgs: args,
      };
    },
  }),
}));

vi.mock("../../ui/features/publication/ContextPublicationPreviewView", () => ({
  ContextPublicationPreviewView: (
    model: ContextPublicationPreviewModel & {
      testArgs: FirstPublicationPreviewArgs;
    },
  ) => {
    const { positionId, refreshToken, aggregateManaged } = model.testArgs;
    return (
      <div
        data-testid="publication-preview"
        data-position-id={positionId}
        data-aggregate-managed={aggregateManaged}
        data-refresh-token={refreshToken}
      >
        <button
          type="button"
          data-testid="refresh-publication"
          onClick={() => model.onRefresh?.()}
        >
          Refresh publication
        </button>
      </div>
    );
  },
}));
vi.mock("./musicBrainzLinks", () => {
  const href = (
    baseURL: string | null | undefined,
    kind: string,
    links?: readonly { provider_code: string; provider_key: string }[] | null,
  ) => {
    const ids = new Set(
      (links ?? [])
        .filter((link) => link.provider_code.toLowerCase() === "musicbrainz")
        .map((link) => link.provider_key.toLowerCase()),
    );
    return ids.size === 1 ? `${baseURL}/${kind}/${[...ids][0]}` : undefined;
  };
  return {
    useMusicBrainzBaseURL: () => "https://mb.example",
    musicBrainzProviderHref: href,
  };
});
vi.mock("./newReleaseCoverEditor", () => ({
  useReleaseCoverEditorModel: ({
    releaseId,
    onCoverSnapshot,
    onAuthorityConflict,
  }: Parameters<typeof useReleaseCoverEditorModel>[0]): ReturnType<
    typeof useReleaseCoverEditorModel
  > => {
    if (
      coverEditorMockState.releaseID &&
      coverEditorMockState.releaseID !== releaseId
    )
      coverEditorMockState.staleSnapshot = coverEditorMockState.onSnapshot;
    coverEditorMockState.releaseID = releaseId;
    coverEditorMockState.onSnapshot = onCoverSnapshot;
    coverEditorMockState.onConflict = onAuthorityConflict;
    return {
      releaseId,
      busy: false,
      applyDisabled: true,
      retryDisabled: true,
      stageUpload: () => {},
      onApply: () => {},
      onRetry: () => {},
    };
  },
}));

vi.mock(
  "../../ui/features/library/ReleaseCoverEditorOutlet",
  async (importOriginal) => {
    const actual =
      await importOriginal<
        typeof import("../../ui/features/library/ReleaseCoverEditorOutlet")
      >();
    return {
      ...actual,
      ReleaseCoverEditorOutlet: ({
        source,
        children,
      }: Parameters<typeof CoverOutlet>[0]) => (
        <actual.ReleaseCoverEditorOutlet source={source}>
          <CoverTestControls />
          {children}
        </actual.ReleaseCoverEditorOutlet>
      ),
    };
  },
);

function CoverTestControls() {
  return (
    <div>
      <button
        type="button"
        data-testid="emit-selected-cover"
        onClick={() =>
          coverEditorMockState.onSnapshot?.(
            coverEditorMockState.releaseID,
            "selected-generation",
          )
        }
      >
        Emit selected cover
      </button>
      <button
        type="button"
        data-testid="emit-pending-cover"
        onClick={() =>
          coverEditorMockState.onSnapshot?.(
            coverEditorMockState.releaseID,
            undefined,
          )
        }
      >
        Emit pending-only cover
      </button>
      <button
        type="button"
        data-testid="emit-stale-cover"
        onClick={() =>
          coverEditorMockState.staleSnapshot?.(
            "release-1",
            "late-old-generation",
          )
        }
      >
        Emit stale cover
      </button>
      <button
        type="button"
        data-testid="emit-authority-conflict"
        onClick={() => coverEditorMockState.onConflict?.()}
      >
        Emit authority conflict
      </button>
    </div>
  );
}

function LocaleToggle() {
  const { setPreference } = useI18n();
  return (
    <button type="button" onClick={() => setPreference("ru")}>
      Switch locale
    </button>
  );
}

function LibraryReleaseScreen({
  tab,
  ...input
}: Parameters<typeof useProductionLibraryReleaseModel>[0] & {
  tab?: LibraryPositionTab;
}) {
  const { releaseId, positionId, from } = input;
  const selection = useLibraryReleaseSelection(releaseId);
  const model = useProductionLibraryReleaseModel(input, selection);
  return (
    <LibraryReleaseWorkspaceView
      {...model}
      address={
        positionId ? { releaseId, positionId, tab, from } : { releaseId }
      }
    />
  );
}

const releaseID = "release-1";
const positionID = "position-1";
const mediaVariantID = "a".repeat(64);
const validatedAt = "2026-10-20T12:34:56Z";

class DataChangeEventSource extends EventTarget {
  static instances: DataChangeEventSource[] = [];
  readonly url: string;
  close = vi.fn();

  constructor(url: string) {
    super();
    this.url = url;
    DataChangeEventSource.instances.push(this);
  }
}

function release(
  published: boolean,
  generation = "generation-1",
  canRefreshMusicBrainz = false,
): LibraryReleaseDetailResponse {
  return {
    id: releaseID,
    title: "Contextual Release",
    artists: null,
    can_refresh_musicbrainz: canRefreshMusicBrainz,
    metadata: {},
    metadata_revision: 1,
    metadata_version: 1,
    primary_artist: {
      candidate_artist_ids: null,
      effective_artist_id: "",
      effective_artist_mbid: "",
      selected_artist_id: "",
      status: "unknown",
    },
    media: null,
    tracks: [
      {
        id: positionID,
        title: "Position One",
        artists: [],
        displayed_number: "1",
        position: 1,
        medium: 1,
        local_track_id: "local-track-1",
        metadata: {},
        metadata_revision: 1,
        metadata_version: 1,
        track_metadata_revision: 1,
        primary_artist: {
          candidate_artist_ids: null,
          effective_artist_id: "",
          effective_artist_mbid: "",
          selected_artist_id: "",
          status: "unknown",
        },
        duration_ms: null,
        recording_id: null,
        sources: [
          {
            compatible: true,
            decision_method: "manual",
            locations: [
              {
                location_id: "test-location",
                root_id: "test-root",
                relative_path: "01 - Position One.flac",
                root_status: "available",
                probe_status: "audio",
                mtime: validatedAt,
                size_bytes: 4096,
              },
            ],
            media_variant_id: mediaVariantID,
            metadata: {},
            decision_origin: "local_fallback",
            selected: true,
          },
        ],
        publication: published
          ? {
              container: "flac",
              codec: "FLAC",
              generation,
              matching_confidence: null,
              relative_path: "Artist/Album/01 - Position One.flac",
              validated_at: validatedAt,
            }
          : undefined,
      },
    ],
  };
}

function twoPositionRelease(): LibraryReleaseDetailResponse {
  const onePosition = release(false);
  const first = onePosition.tracks?.[0];
  const linked = first?.sources?.[0];
  const location = linked?.locations?.[0];
  if (!first || !linked || !location)
    throw new Error("release fixture is missing its first position or source");
  return {
    ...onePosition,
    media: [{ id: "medium-1", medium: 1, title: "Disc one", format: "CD" }],
    tracks: [
      {
        ...first,
        available_source_variant_count: 1,
        sources: [
          {
            ...linked,
            locations: [
              location,
              { ...location, location_id: "same-variant-second-location" },
            ],
          },
          {
            ...linked,
            selected: false,
            media_variant_id: "b".repeat(64),
            locations: [
              { ...location, location_id: "offline", root_status: "offline" },
            ],
          },
        ],
        source_audio: {
          bits_per_sample: 16,
          sample_rate_hz: 44100,
          bit_rate: 1048725,
        },
      },
      {
        ...first,
        id: "position-2",
        local_track_id: "local-track-2",
        title: "Position Two",
        displayed_number: "2",
        position: 2,
        medium: 2,
        available_source_variant_count: 0,
        sources: [],
      },
    ],
  };
}

const metadata: LibraryMetadataResponse = {
  envelope: { desired: {}, scope: "position", version: 1 },
  publication_applied: false,
  revision: 1,
};

function publication(
  published: boolean,
  generation = "generation-1",
): LibraryPublicationResponse {
  return {
    active_epoch: "epoch-1",
    can_apply_manual_lyrics: false,
    can_retry_lyrics: false,
    metadata_revision: 1,
    position_id: positionID,
    release_id: releaseID,
    ...(published
      ? {
          current_generation: generation,
          current_path: "Artist/Album/01 - Position One.flac",
          current_validated_at: validatedAt,
          current_metadata: {
            version: 1,
            tags: {
              TITLE: ["Position One"],
              REPLAYGAIN_TRACK_GAIN: ["-7.50 dB"],
              R128_TRACK_GAIN: ["0"],
            },
          },
          current_audio: {
            alac_capabilities_verified: false,
            codec: "FLAC",
            container: "flac",
            lossless: true,
            stream_index: 0,
            supported_source_container: true,
          },
        }
      : {}),
  };
}

function installHandlers(published: boolean) {
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json(release(published)),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => HttpResponse.json(publication(published)),
    ),
  );
}

function installReleaseHandlers(detail: LibraryReleaseDetailResponse) {
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json(detail),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => HttpResponse.json(publication(false)),
    ),
  );
}

const publicationTabName = {
  en: "Files and publication",
  ru: "Файлы и публикация",
} as const;
const metadataTabName = { en: "Metadata", ru: "Метаданные" } as const;

function releaseScreenTree(
  releaseId: string,
  positionId: string | undefined,
  client: QueryClient,
  options: {
    tab?: "overview" | "publication" | "metadata";
    from?: "publication-queue";
    resolvePrimaryArtist?: boolean;
  } = {},
) {
  return (
    <I18nProvider>
      <QueryClientProvider client={client}>
        <LibraryReleaseScreen
          releaseId={releaseId}
          positionId={positionId}
          {...options}
        />
      </QueryClientProvider>
    </I18nProvider>
  );
}

function renderScreen(
  releaseId: string,
  positionId?: string,
  client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  }),
  options: {
    tab?: "overview" | "publication" | "metadata";
    from?: "publication-queue";
    resolvePrimaryArtist?: boolean;
  } = {},
) {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  return render(releaseScreenTree(releaseId, positionId, client, options));
}

async function openPositionTab(
  name: "publication" | "metadata",
  locale: "en" | "ru" = "en",
) {
  fireEvent.click(
    await screen.findByRole("tab", {
      name:
        name === "publication"
          ? publicationTabName[locale]
          : metadataTabName[locale],
    }),
  );
}

function publicationRegion(locale: "en" | "ru" = "en") {
  return screen.getByRole("region", {
    name: locale === "ru" ? "Публикация" : "Publication",
  });
}

async function openTechnicalDetails(locale: "en" | "ru" = "en") {
  await openPositionTab("publication", locale);
  const summary = await screen.findByText(
    locale === "ru" ? "Технические сведения" : "Technical details",
    { selector: "summary" },
  );
  if (!summary.parentElement?.hasAttribute("open")) fireEvent.click(summary);
}

async function openCurrentDetails(locale: "en" | "ru" = "en") {
  await openPositionTab("publication", locale);
  const summary = await within(publicationRegion(locale)).findByText(
    locale === "ru" ? "Теги текущей публикации" : "Current publication tags",
    { selector: "summary" },
  );
  if (!summary.parentElement?.hasAttribute("open")) fireEvent.click(summary);
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
  coverEditorMockState.releaseID = "";
  coverEditorMockState.onSnapshot = undefined;
  coverEditorMockState.staleSnapshot = undefined;
  coverEditorMockState.onConflict = undefined;
});

beforeEach(() => {
  server.use(
    http.get("*/api/library/releases/:releaseId/metadata", () =>
      HttpResponse.json({
        envelope: { desired: {}, scope: "release", version: 1 },
        publication_applied: false,
        revision: 1,
      }),
    ),
  );
});

it("shows publication and source details from release detail without source inventory", async () => {
  installHandlers(true);

  renderScreen(releaseID, positionID);

  expect(
    await screen.findByRole("heading", { level: 1, name: "1 · Position One" }),
  ).toBeVisible();
  expect(
    screen.getByRole("link", { name: "Artist and release" }),
  ).toHaveAttribute("href", `#/library/releases/${releaseID}`);
  await openPositionTab("publication");
  const summary = await screen.findByRole("region", {
    name: "Current publication",
  });
  expect(screen.getByRole("region", { name: "Publication" })).toContainElement(
    summary,
  );
  expect(summary).toHaveTextContent("Published");
  expect(
    screen.getByText("Technical details").parentElement,
  ).not.toHaveAttribute("open");
  await openCurrentDetails();
  const path = within(publicationRegion()).getByText(
    "Artist/Album/01 - Position One.flac",
    { selector: "dd" },
  );
  expect(path).toBeVisible();
  const details = path.closest("dl");
  if (!details) throw new Error("Missing current publication details");
  expect(
    within(details).getByText("flac · FLAC", { selector: "dd *" }),
  ).toBeVisible();
  const formatted = new Intl.DateTimeFormat("en", {
    dateStyle: "medium",
    timeStyle: "short",
  }).format(new Date(validatedAt));
  expect(
    within(publicationRegion()).getByText(formatted, { selector: "time" }),
  ).toHaveAttribute("dateTime", validatedAt);
  expect(summary).not.toHaveTextContent("Источники");
  const sources = screen.getByRole("region", {
    name: "Audio sources for position 1",
  });
  expect(
    within(sources).getByRole("columnheader", { name: "Variant" }),
  ).toBeInTheDocument();
  const sourceRow = within(sources).getByRole("row", {
    name: /1 Selected · manual/,
  });
  expect(sourceRow).toHaveTextContent("local_fallback");
  expect(sourceRow).not.toHaveTextContent(mediaVariantID);
  expect(screen.queryByText(mediaVariantID)).not.toBeInTheDocument();
});

it("shows the saved source tag snapshot and its publication comparison", async () => {
  installHandlers(true);
  const readSource = vi.fn();
  server.use(
    http.get("*/api/sources/:rootId/locations/:locationId", () => {
      readSource();
      return HttpResponse.json({
        location_id: "test-location",
        root_id: "test-root",
        media_variant_id: mediaVariantID,
        steps: [
          {
            attempt: 1,
            name: "metadata",
            state: "succeeded",
            metadata: {
              provenance: {
                contract: "test-contract",
                name: "test-reader",
                version: "1",
              },
              tags: {
                TITLE: ["Position One"],
                ARTIST: ["Test Artist"],
              },
            },
          },
        ],
      });
    }),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/tag-comparison",
      () =>
        HttpResponse.json({
          overrides: {},
          provider: {
            name: "MusicBrainz",
            status: "saved",
            tags: { TITLE: ["Position One"] },
          },
        }),
    ),
  );

  renderScreen(releaseID, positionID);
  await openPositionTab("publication");
  const trigger = await screen.findByRole("button", { name: "Inspect tags" });
  expect(readSource).not.toHaveBeenCalled();
  fireEvent.click(trigger);
  const dialog = await screen.findByRole("dialog", { name: "Source tags" });
  expect(within(dialog).getByText("TITLE")).toBeVisible();
  expect(within(dialog).getByText("Position One")).toBeVisible();
  expect(within(dialog).getByText("Test Artist")).toBeVisible();

  fireEvent.click(
    within(dialog).getByRole("tab", { name: "Compare with publication" }),
  );
  expect(
    await within(dialog).findByRole("columnheader", { name: /MusicBrainz/ }),
  ).toBeVisible();
  // Both drawer tabs address the same saved location; one read is sufficient.
  expect(readSource).toHaveBeenCalledTimes(1);

  fireEvent.keyDown(dialog, { key: "Escape" });
  await waitFor(() =>
    expect(screen.queryByRole("dialog", { name: "Source tags" })).toBeNull(),
  );
  expect(trigger).toHaveFocus();
});

it("shows an explicit unpublished state when release detail has no publication summary", async () => {
  installHandlers(false);

  renderScreen(releaseID, positionID);

  await openPositionTab("publication");
  const summary = await screen.findByRole("region", {
    name: "Current publication",
  });
  expect(summary).toHaveTextContent("Not published");
  expect(summary).not.toHaveTextContent("Artist/Album");
  expect(
    screen.queryByLabelText("Current publication audio measurements"),
  ).toBeNull();
});

it("shows and localizes saved loudness measurements for the current publication", async () => {
  installHandlers(true);
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <I18nProvider>
      <LocaleToggle />
      <QueryClientProvider client={client}>
        <LibraryReleaseScreen releaseId={releaseID} positionId={positionID} />
      </QueryClientProvider>
    </I18nProvider>,
  );

  await openCurrentDetails();
  const measurements = await within(publicationRegion()).findByLabelText(
    "Current publication audio measurements",
  );
  expect(
    within(measurements).getByText("Track ReplayGain"),
  ).toBeInTheDocument();
  expect(within(measurements).getByText("-7.50 dB")).toBeInTheDocument();
  expect(within(measurements).getByText("Track R128")).toBeInTheDocument();
  expect(within(measurements).getByText("0")).toBeInTheDocument();
  expect(
    within(measurements).getByText("Album ReplayGain"),
  ).toBeInTheDocument();
  expect(within(measurements).getAllByText("Not calculated")).toHaveLength(4);
  expect(
    Array.from(
      measurements.querySelectorAll("dt, dd"),
      (element) => element.textContent,
    ),
  ).toEqual([
    "Track ReplayGain",
    "-7.50 dB",
    "Track ReplayGain peak",
    "Not calculated",
    "Album ReplayGain",
    "Not calculated",
    "Album ReplayGain peak",
    "Not calculated",
    "Track R128",
    "0",
    "Album R128",
    "Not calculated",
  ]);
  const snapshot = within(publicationRegion()).getByRole("region", {
    name: "Tag snapshot",
  });
  expect(within(snapshot).getByText("TITLE")).toBeInTheDocument();
  expect(within(snapshot).getByText("Position One")).toBeInTheDocument();
  expect(snapshot).not.toHaveTextContent("-7.50 dB");
  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));
  expect(snapshot).toHaveAccessibleName("Снимок тегов");
  expect(measurements).toHaveAccessibleName(
    "Измерения громкости текущей публикации",
  );
  expect(
    within(measurements).getByText("ReplayGain трека"),
  ).toBeInTheDocument();
  expect(within(measurements).getByText("-7.50 dB")).toBeInTheDocument();
  expect(within(measurements).getByText("0")).toBeInTheDocument();
  expect(within(measurements).getAllByText("Не рассчитано")).toHaveLength(4);
});

it("invalidates preview context immediately even if release detail refresh fails", async () => {
  let releaseReads = 0;
  let saves = 0;
  let resolveReleaseRefresh!: (response: Response) => void;
  const releaseGenreMetadata: LibraryMetadataResponse = {
    envelope: {
      desired: {
        title: {
          state: "value",
          value: "Contextual Release",
          authority: "manual",
          provenance: { kind: "manual" },
        },
      },
      scope: "release",
      version: 1,
    },
    publication_applied: false,
    revision: 1,
  };
  server.use(
    http.get("*/api/library/releases/:releaseId", () => {
      releaseReads += 1;
      if (releaseReads > 1)
        return new Promise<Response>((resolve) => {
          resolveReleaseRefresh = resolve;
        });
      return HttpResponse.json(release(false));
    }),
    http.get("*/api/library/releases/:releaseId/metadata", () =>
      HttpResponse.json(releaseGenreMetadata),
    ),
    http.patch(
      "*/api/library/releases/:releaseId/metadata",
      async ({ request }) => {
        expect(await request.json()).toEqual({
          expected_revision: 1,
          changes: {
            title: { state: "value", value: "New Release Title" },
            genre: { state: "explicit_empty" },
          },
        });
        saves += 1;
        if (saves === 1) {
          return HttpResponse.json(
            { detail: "temporary save failure" },
            { status: 503 },
          );
        }
        return HttpResponse.json({
          ...releaseGenreMetadata,
          revision: 2,
          envelope: {
            ...releaseGenreMetadata.envelope,
            desired: {
              title: {
                state: "value",
                value: "New Release Title",
                authority: "manual",
                provenance: { kind: "manual" },
              },
              genre: { state: "explicit_empty", authority: "manual" },
            },
          },
        });
      },
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => HttpResponse.json(publication(false)),
    ),
  );

  renderScreen(releaseID);
  await screen.findByRole("heading", { name: "Contextual Release" });
  const preview = await screen.findByTestId("publication-preview");
  expect(
    screen.queryByRole("region", { name: "Current publication" }),
  ).toBeNull();
  expect(screen.queryByRole("region", { name: "Publication" })).toBeNull();
  const initialToken = preview.getAttribute("data-refresh-token");
  fireEvent.click(screen.getByRole("button", { name: "Details" }));
  const card = within(
    await screen.findByRole("region", {
      name: "Release metadata",
    }),
  );
  const edit = card.getByRole("button", { name: "Edit" });
  await waitFor(() => expect(edit).toBeEnabled());
  fireEvent.click(edit);
  fireEvent.change(card.getByRole("textbox", { name: "Title" }), {
    target: { value: "New Release Title" },
  });
  fireEvent.click(card.getByRole("button", { name: "Clear genres" }));
  const save = card.getByRole("button", { name: "Save" });
  fireEvent.click(save);
  expect(await card.findByRole("alert")).toHaveTextContent(
    "temporary save failure",
  );
  expect(card.getByRole("textbox", { name: "Title" })).toHaveValue(
    "New Release Title",
  );
  expect(preview).toHaveAttribute("data-refresh-token", initialToken);
  fireEvent.click(save);

  await waitFor(() => expect(releaseReads).toBeGreaterThan(1));
  expect(saves).toBe(2);
  await waitFor(() =>
    expect(preview).not.toHaveAttribute("data-refresh-token", initialToken),
  );
  resolveReleaseRefresh(
    HttpResponse.json({ detail: "detail refresh failed" }, { status: 500 }),
  );
  expect(screen.getByTestId("publication-preview")).not.toHaveAttribute(
    "data-refresh-token",
    initialToken,
  );
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "detail refresh failed",
  );
  await waitFor(() =>
    expect(card.getByRole("button", { name: "Edit" })).toBeEnabled(),
  );
  expect(card.getByText("New Release Title")).toBeVisible();
  expect(card.getByText("Genres are explicitly cleared.")).toBeVisible();
});

it("replaces the release-detail publication summary with refreshed position state", async () => {
  let currentPublication = publication(true);
  currentPublication = {
    ...currentPublication,
    current_generation: "generation-2",
    current_path: "Artist/Album/rewritten.flac",
    current_validated_at: "2026-10-21T12:34:56Z",
  };
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json(release(false)),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => HttpResponse.json(currentPublication),
    ),
  );

  renderScreen(releaseID, positionID);

  await openPositionTab("publication");
  const summary = await screen.findByRole("region", {
    name: "Current publication",
  });
  await waitFor(() => expect(summary).toHaveTextContent("Published"));
  await openCurrentDetails();
  expect(
    await within(publicationRegion()).findByText(
      "Artist/Album/rewritten.flac",
      {
        selector: "dd",
      },
    ),
  ).toBeVisible();
  expect(summary).not.toHaveTextContent("Not published");
});

it("hides stale measurements on a failed position read and recovers with the new generation", async () => {
  let publicationRead = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json(release(true)),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => {
        publicationRead += 1;
        if (publicationRead === 1) return HttpResponse.json(publication(true));
        if (publicationRead === 2) return HttpResponse.error();
        return HttpResponse.json({
          ...publication(true),
          current_generation: "generation-2",
          current_path: "Artist/Album/rewritten.flac",
          current_validated_at: "2026-10-21T12:34:56Z",
          current_metadata: {
            version: 1,
            tags: { REPLAYGAIN_TRACK_GAIN: ["-3 dB"] },
          },
        });
      },
    ),
  );

  renderScreen(releaseID, positionID);

  await openCurrentDetails();
  expect(
    await within(publicationRegion()).findByText(
      "Artist/Album/01 - Position One.flac",
      {
        selector: "dd",
      },
    ),
  ).toBeVisible();
  expect(
    await within(publicationRegion()).findByText("-7.50 dB"),
  ).toBeVisible();
  fireEvent.click(screen.getByTestId("refresh-publication"));
  const retry = await screen.findByRole("button", { name: "Refresh data" });
  expect(
    within(publicationRegion()).queryByLabelText(
      "Current publication audio measurements",
    ),
  ).toBeNull();
  expect(within(publicationRegion()).queryByText(/-7\.50 dB/)).toBeNull();
  expect(
    within(publicationRegion()).queryByRole("region", { name: "Tag snapshot" }),
  ).toBeNull();
  expect(
    within(publicationRegion()).getByText("The tag snapshot is unavailable."),
  ).toBeVisible();
  expect(
    screen
      .getByTestId("publication-preview")
      .getAttribute("data-refresh-token"),
  ).not.toContain("generation-2");
  fireEvent.click(retry);
  await openCurrentDetails();
  expect(
    await within(publicationRegion()).findByText(
      "Artist/Album/rewritten.flac",
      {
        selector: "dd",
      },
    ),
  ).toBeVisible();
  expect(
    within(publicationRegion()).queryByText(
      "Artist/Album/01 - Position One.flac",
      {
        selector: "dd",
      },
    ),
  ).toBeNull();
  expect(
    within(
      await within(publicationRegion()).findByLabelText(
        "Current publication audio measurements",
      ),
    ).getByText("-3 dB"),
  ).toBeVisible();
  expect(
    within(
      within(publicationRegion()).getByRole("region", { name: "Tag snapshot" }),
    ).getByText("The snapshot contains only audio measurements."),
  ).toBeVisible();
  expect(within(publicationRegion()).queryByText(/-7\.50 dB/)).toBeNull();
  await waitFor(() =>
    expect(
      screen
        .getByTestId("publication-preview")
        .getAttribute("data-refresh-token"),
    ).toContain("generation-2"),
  );
});

it("shows the selected recording issue on its position", async () => {
  const data = release(false, "generation-1", true);
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json({
        ...data,
        tracks: data.tracks?.map((track) => ({
          ...track,
          recording_musicbrainz_issue: {
            status: "not_found",
            can_rematch: true,
            observed_at: "2026-01-01T00:00:00Z",
          },
        })),
      }),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => HttpResponse.json(publication(false)),
    ),
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <I18nProvider>
      <QueryClientProvider client={client}>
        <LibraryReleaseScreen releaseId={releaseID} positionId={positionID} />
      </QueryClientProvider>
    </I18nProvider>,
  );
  expect(
    await screen.findByText(/MusicBrainz could not find this recording/),
  ).toBeVisible();
});

it("reviews a published album without an MBID and renews a stale choice", async () => {
  const detail = release(true);
  const original = "a".repeat(64);
  const renewed = "b".repeat(64);
  const local = "11111111-1111-4111-8111-111111111111";
  const alternativeLocal = "33333333-3333-4333-8333-333333333333";
  const edition = "22222222-2222-4222-8222-222222222222";
  const confirmations: unknown[] = [];
  installReleaseHandlers(detail);
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json({
        ...detail,
        matching_review:
          confirmations.length < 3
            ? {
                reason: "track_missing",
                token: confirmations.length ? renewed : original,
                position_ids: [positionID],
              }
            : undefined,
      }),
    ),
    http.get("*/api/library/releases/:releaseId/metadata-edition", () =>
      HttpResponse.json({
        disabled: false,
        selected_provider_release_id: local,
        editions: [
          { code: "local", title: "Original", provider_release_id: local },
          {
            code: "local",
            title: "Deluxe",
            provider_release_id: alternativeLocal,
          },
          {
            code: "musicbrainz",
            title: "Deluxe",
            provider_release_id: edition,
          },
        ],
      }),
    ),
    http.post(
      "*/api/library/releases/:releaseId/matching-review",
      async ({ request }) => {
        confirmations.push(await request.json());
        if (confirmations.length === 1)
          return HttpResponse.json({}, { status: 409 });
        if (confirmations.length === 2)
          return HttpResponse.json(
            { detail: "local_output_unconfirmed" },
            { status: 409 },
          );
        return new HttpResponse(null, { status: 204 });
      },
    ),
  );
  renderScreen(releaseID);
  const panel = await screen.findByRole("region", {
    name: "Review album matching",
  });
  expect(panel).toHaveTextContent("A track is missing");
  expect(panel).toHaveTextContent("1. Position One");
  await within(panel).findByRole("combobox");
  fireEvent.click(within(panel).getByText("Confirm matching"));
  expect(await within(panel).findByRole("alert")).toHaveTextContent(
    "The album changed",
  );
  expect(confirmations).toEqual([{ token: original }]);
  fireEvent.click(within(panel).getByText("Refresh release"));
  await waitFor(() => expect(panel).not.toBeInTheDocument());
  const select = await screen.findByRole("combobox", { name: "Album edition" });
  const renewedPanel = within(
    screen.getByRole("region", { name: "Review album matching" }),
  );
  expect(select).toHaveDisplayValue(
    "Keep previous matching · local · Original",
  );
  fireEvent.change(select, { target: { value: alternativeLocal } });
  expect(select).toHaveDisplayValue("local · Deluxe");
  fireEvent.click(renewedPanel.getByText("Pin this edition for the album"));
  expect(await renewedPanel.findByRole("alert")).toHaveTextContent(
    "There isn’t enough information to compare the published file’s tags and path with the Local edition. The review remains open.",
  );
  expect(confirmations[1]).toEqual({
    token: renewed,
    provider_release_id: alternativeLocal,
  });
  expect(select).toBeEnabled();
  fireEvent.change(select, { target: { value: edition } });
  expect(select).toHaveDisplayValue("musicbrainz · Deluxe");
  expect(confirmations).toHaveLength(2);
  fireEvent.click(screen.getByText("Pin this edition for the album"));
  await waitFor(() =>
    expect(screen.queryByText("Review album matching")).not.toBeInTheDocument(),
  );
  expect(confirmations[2]).toEqual({
    token: renewed,
    provider_release_id: edition,
  });
});

it.each([
  ["not_found", "provider_entity_not_found", false],
  ["replacement_pending", "provider_entity_replacement_pending", true],
])("rereads the persistent MusicBrainz %s issue after refresh", async (status, stage, position) => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  let reads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId", () => {
      reads += 1;
      return HttpResponse.json({
        ...release(false, "generation-1", true),
        ...(reads > 1
          ? {
              musicbrainz_issue: {
                status,
                replacement_mbid:
                  status === "replacement_pending"
                    ? "replacement-id"
                    : undefined,
                observed_at: "2026-11-11T10:00:00Z",
              },
            }
          : {}),
      });
    }),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => HttpResponse.json(publication(false)),
    ),
    http.post("*/api/library/releases/:releaseId/musicbrainz-refresh", () =>
      HttpResponse.json(
        {
          id: "43119aa6-c611-4b4e-afbe-421d3e3d2809",
          kind: "refresh_library_release_musicbrainz",
          state: "failed",
          stage,
          safe_error: "transient failure",
          bytes_completed: 0,
          created_at: "2026-11-11T10:00:00Z",
          updated_at: "2026-11-11T10:00:01Z",
        },
        { status: 202 },
      ),
    ),
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <I18nProvider>
      <LocaleToggle />
      <QueryClientProvider client={client}>
        <LibraryReleaseScreen
          releaseId={releaseID}
          positionId={position ? positionID : undefined}
        />
      </QueryClientProvider>
    </I18nProvider>,
  );
  if (position) await openPositionTab("metadata");
  else fireEvent.click(await screen.findByRole("button", { name: "Details" }));
  fireEvent.click(
    await screen.findByRole("button", { name: "Refresh MusicBrainz data" }),
  );
  expect(
    await screen.findByText(
      status === "not_found"
        ? "MusicBrainz could not find this release. Existing links and files are unchanged."
        : "MusicBrainz reports a replacement for this release (replacement-id), but it has not been applied. Existing links and files are unchanged.",
    ),
  ).toBeVisible();
  expect(screen.queryByText("transient failure")).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));
  expect(
    await screen.findByText(
      status === "not_found"
        ? "MusicBrainz не нашёл этот релиз. Существующие связи и файлы не изменены."
        : "MusicBrainz сообщает о замене этого релиза (replacement-id), но она не применена. Существующие связи и файлы не изменены.",
    ),
  ).toBeVisible();
});

it("rematches an unavailable linked release only after a checked preview", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  const old = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa";
  const target = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb";
  const selected = `https://musicbrainz.org/release/${target}`;
  const lookup = vi.fn();
  let confirmed = false;
  const requests: unknown[] = [];
  installReleaseHandlers(release(false));
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json({
        ...release(false, "generation-1", true),
        provider_links: [
          {
            provider_code: "musicbrainz",
            provider_key: confirmed ? target : old,
            method: "manual",
          },
        ],
        ...(confirmed
          ? {}
          : {
              musicbrainz_issue: {
                status: "not_found",
                can_rematch: true,
                observed_at: "2026-11-11T10:00:00Z",
              },
            }),
      }),
    ),
    http.post(
      "*/api/library/releases/:releaseId/musicbrainz-rematch/lookup",
      async ({ request }) => {
        lookup(await request.json());
        return HttpResponse.json(
          { id: "op", state: "succeeded", target_mbid: target },
          { status: 202 },
        );
      },
    ),
    http.get(
      "*/api/library/releases/:releaseId/musicbrainz-rematch/candidate",
      () =>
        HttpResponse.json({
          local_id: releaseID,
          old_mbid: old,
          target_mbid: target,
          suggested_assignments: [
            { position_id: positionID, target_track_id: "target-track" },
          ],
          positions: [
            {
              position_id: positionID,
              medium: 1,
              position: 1,
              compatible_target_track_id: "target-track",
            },
          ],
          tracks: [
            {
              target_track_id: "target-track",
              medium: 1,
              position: 1,
              track_mbid: "native-track",
              recording_mbid: "recording",
            },
          ],
        }),
    ),
    http.post(
      "*/api/library/releases/:releaseId/musicbrainz-rematch/preview",
      async ({ request }) => {
        requests.push(await request.json());
        return HttpResponse.json({ preview_digest: "x".repeat(64) });
      },
    ),
    http.post(
      "*/api/library/releases/:releaseId/musicbrainz-rematch/confirm",
      async ({ request }) => {
        requests.push(await request.json());
        confirmed = true;
        return new HttpResponse(null, { status: 204 });
      },
    ),
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(releaseScreenTree(releaseID, undefined, client));
  fireEvent.click(await screen.findByRole("button", { name: "Details" }));
  fireEvent.click(
    await screen.findByRole("button", { name: "Rematch release" }),
  );
  fireEvent.change(screen.getByLabelText("MusicBrainz release MBID or URL"), {
    target: { value: `  ${selected}  ` },
  });
  fireEvent.click(screen.getByRole("button", { name: "Load release" }));
  const selector = await screen.findByRole("combobox", {
    name: /Position One/,
  });
  expect(lookup).toHaveBeenCalledExactlyOnceWith({
    old_mbid: old,
    selected_release: selected,
  });
  expect(selector).toHaveValue("target-track");
  fireEvent.change(selector, { target: { value: "" } });
  expect(
    screen.getByRole("button", { name: "Preview replacement" }),
  ).toBeDisabled();
  fireEvent.change(selector, { target: { value: "target-track" } });
  fireEvent.click(screen.getByRole("button", { name: "Preview replacement" }));
  fireEvent.click(
    await screen.findByRole("button", { name: "Confirm replacement" }),
  );
  await waitFor(() => expect(confirmed).toBe(true));
  expect(requests).toHaveLength(2);
  expect(requests[1]).toEqual(
    expect.objectContaining({
      old_mbid: old,
      target_mbid: target,
      preview_digest: "x".repeat(64),
      assignments: [
        { position_id: positionID, target_track_id: "target-track" },
      ],
    }),
  );
  await waitFor(() =>
    expect(
      screen.queryByRole("button", { name: "Rematch release" }),
    ).not.toBeInTheDocument(),
  );
});

it("reports a fresh MusicBrainz release without subscribing to an operation", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  DataChangeEventSource.instances = [];
  vi.stubGlobal("EventSource", DataChangeEventSource);
  let operationReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json(release(false, "generation-1", true)),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => HttpResponse.json(publication(false)),
    ),
    http.post(
      "*/api/library/releases/:releaseId/musicbrainz-refresh",
      () => new HttpResponse(null, { status: 204 }),
    ),
    http.get("*/api/operations/:operationId", () => {
      operationReads += 1;
      return HttpResponse.json({}, { status: 500 });
    }),
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <I18nProvider>
      <QueryClientProvider client={client}>
        <LibraryReleaseScreen releaseId={releaseID} positionId={positionID} />
      </QueryClientProvider>
    </I18nProvider>,
  );
  await openPositionTab("metadata");
  const button = await screen.findByRole("button", {
    name: "Refresh MusicBrainz data",
  });
  const streams = DataChangeEventSource.instances.length;
  fireEvent.click(button);
  expect(
    await screen.findByText(
      "MusicBrainz data is already fresh; no check is due.",
    ),
  ).toBeVisible();
  expect(button).toBeEnabled();
  expect(operationReads).toBe(0);
  expect(DataChangeEventSource.instances).toHaveLength(streams);
});

it("retains a lyrics draft and completed operation notice when locale changes without new requests", async () => {
  const reads = { release: 0, metadata: 0, publication: 0 };
  server.use(
    http.get("*/api/library/releases/:releaseId", () => {
      reads.release += 1;
      return HttpResponse.json(release(false, "generation-1", true));
    }),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => {
        reads.metadata += 1;
        return HttpResponse.json(metadata);
      },
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => {
        reads.publication += 1;
        return HttpResponse.json(publication(false));
      },
    ),
    http.post("*/api/library/releases/:releaseId/musicbrainz-refresh", () =>
      HttpResponse.json(
        {
          id: "43119aa6-c611-4b4e-afbe-421d3e3d2809",
          kind: "refresh_library_release_musicbrainz",
          state: "succeeded",
          stage: "succeeded",
          bytes_completed: 0,
          created_at: "2026-11-11T10:00:00Z",
          updated_at: "2026-11-11T10:00:01Z",
        },
        { status: 202 },
      ),
    ),
  );
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <I18nProvider>
      <LocaleToggle />
      <QueryClientProvider client={client}>
        <LibraryReleaseScreen releaseId={releaseID} positionId={positionID} />
      </QueryClientProvider>
    </I18nProvider>,
  );

  await openPositionTab("metadata");
  const lyrics = await screen.findByRole("textbox", { name: "Saved lyrics" });
  fireEvent.change(lyrics, { target: { value: "unsaved lyrics draft" } });
  fireEvent.click(
    screen.getByRole("button", { name: "Refresh MusicBrainz data" }),
  );
  const successNotice =
    "MusicBrainz check complete. Publication refresh runs separately.";
  await screen.findByText(successNotice);
  await waitFor(() => {
    expect(reads.release).toBeGreaterThan(1);
    expect(reads.metadata).toBeGreaterThan(1);
    expect(reads.publication).toBeGreaterThan(1);
  });
  const requestCountsBeforeLocaleChange = { ...reads };
  await openPositionTab("publication");
  const sourceLink = screen.getByRole("link", {
    name: "01 - Position One.flac",
  });
  const sourceDetails = sourceLink.parentElement;
  expect(sourceDetails).toHaveTextContent("root Available");
  expect(sourceDetails).toHaveTextContent("probe Audio");

  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));

  expect(sourceDetails).toHaveTextContent("корень Доступен");
  expect(sourceDetails).toHaveTextContent("проверка Аудио");
  await openPositionTab("metadata", "ru");
  expect(
    await screen.findByRole("textbox", { name: "Сохранённый текст песни" }),
  ).toHaveValue("unsaved lyrics draft");
  expect(
    await screen.findByText(
      "Проверка MusicBrainz завершена. Обновление публикаций выполняется отдельно.",
    ),
  ).toBeInTheDocument();
  expect(reads).toEqual(requestCountsBeforeLocaleChange);
});

it("refreshes deletion from authoritative position state without remounting publication preview", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
  let deleted = false;
  let generation = "generation-1";
  let previewReads = 0;
  let deletionCalls = 0;
  let failedDeletionRead = false;
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json(release(!deleted, generation, true)),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => {
        if (deleted && deletionCalls === 2) {
          failedDeletionRead = true;
          return HttpResponse.error();
        }
        return HttpResponse.json(publication(!deleted, generation));
      },
    ),
    http.get("*/api/library/releases/:releaseId/deletion/preview", () =>
      HttpResponse.json({
        blockers: [],
        confirmation_digest: "b".repeat(64),
        kind: "release",
        outputs: [],
        position_ids: [positionID],
        release_id: releaseID,
        title: "Contextual Release",
      }),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/deletion/preview",
      () => {
        previewReads += 1;
        return HttpResponse.json({
          blockers: [],
          confirmation_digest: "b".repeat(64),
          kind: "publication",
          outputs: [
            {
              capturable: true,
              position_id: positionID,
              relative_path: `Artist/Album/${generation}.flac`,
            },
          ],
          position_ids: [positionID],
          release_id: releaseID,
          title: "Contextual Release",
        });
      },
    ),
    http.post("*/api/library/deletion/confirm", () => {
      deletionCalls += 1;
      deleted = true;
      return HttpResponse.json(
        {
          id: "76092c63-0e0f-4dc1-af39-674dc1ce037c",
          kind: "delete_library_v1",
          state: "succeeded",
          stage: "succeeded",
          bytes_completed: 100,
          created_at: "2026-11-11T10:00:00Z",
          updated_at: "2026-11-11T10:00:01Z",
        },
        { status: 202 },
      );
    }),
    http.post("*/api/library/releases/:releaseId/musicbrainz-refresh", () => {
      deleted = false;
      generation = "generation-2";
      return HttpResponse.json(
        {
          id: "43119aa6-c611-4b4e-afbe-421d3e3d2809",
          kind: "refresh_library_release_musicbrainz",
          state: "succeeded",
          stage: "succeeded",
          bytes_completed: 0,
          created_at: "2026-11-11T10:00:00Z",
          updated_at: "2026-11-11T10:00:01Z",
        },
        { status: 202 },
      );
    }),
  );

  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <I18nProvider>
      <QueryClientProvider client={client}>
        <LibraryReleaseScreen releaseId={releaseID} positionId={positionID} />
      </QueryClientProvider>
    </I18nProvider>,
  );
  const publicationPreview = await screen.findByTestId("publication-preview");
  await openPositionTab("publication", "ru");
  const summary = await screen.findByRole("region", {
    name: "Текущая публикация",
  });
  const positionArticle = await screen.findByRole("article");
  expect(within(positionArticle).getByTestId("publication-preview")).toBe(
    publicationPreview,
  );
  await openTechnicalDetails("ru");
  expect(within(positionArticle).getByText("Композиция")).toBeVisible();
  expect(within(positionArticle).queryByText("Recording ID")).toBeNull();
  fireEvent.click(
    await within(positionArticle).findByRole("button", {
      name: "Удалить текущую публикацию",
    }),
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Загрузить точный предпросмотр" }),
  );
  expect(
    await screen.findByText("Artist/Album/generation-1.flac"),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Подтвердить удаление" }));

  await waitFor(() => expect(summary).toHaveTextContent("Не опубликовано"));
  expect(window.location.hash).toBe(
    `#/library/releases/${releaseID}/positions/${positionID}?tab=publication`,
  );
  expect(
    within(positionArticle).queryByRole("button", {
      name: "Удалить текущую публикацию",
    }),
  ).not.toBeInTheDocument();
  expect(screen.getByTestId("publication-preview")).toBe(publicationPreview);

  fireEvent.click(
    screen.getByRole("button", { name: "Обновить данные MusicBrainz" }),
  );
  await waitFor(() => expect(summary).toHaveTextContent("Опубликовано"));
  await waitFor(() =>
    expect(
      within(positionArticle).getByRole("button", {
        name: "Удалить текущую публикацию",
      }),
    ).toBeInTheDocument(),
  );
  await openCurrentDetails("ru");
  expect(within(publicationRegion("ru")).getByText("-7.50 dB")).toBeVisible();
  fireEvent.click(
    within(positionArticle).getByRole("button", {
      name: "Удалить текущую публикацию",
    }),
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Загрузить точный предпросмотр" }),
  );
  expect(
    await screen.findByText("Artist/Album/generation-2.flac"),
  ).toBeInTheDocument();
  expect(previewReads).toBe(2);
  expect(deletionCalls).toBe(1);
  fireEvent.click(screen.getByRole("button", { name: "Подтвердить удаление" }));
  await waitFor(() => expect(failedDeletionRead).toBe(true));
  expect(
    within(publicationRegion("ru")).queryByRole("region", {
      name: "Измерения громкости текущей публикации",
    }),
  ).not.toBeInTheDocument();
  expect(within(publicationRegion("ru")).queryByText(/-7\.50 dB/)).toBeNull();
  expect(screen.getByTestId("publication-preview")).toBe(publicationPreview);
  expect(screen.getByTestId("publication-preview")).toBe(publicationPreview);
});

it.each([
  "succeeded",
  "failed",
] as const)("keeps release readback for %s deletion and only leaves the edition on success", async (state) => {
  installHandlers(false);
  const editionHash = `#/library/releases/${releaseID}`;
  window.history.replaceState(null, "", editionHash);
  let readAfterConfirmation = false;
  let confirmed = false;
  server.use(
    http.get("*/api/library/releases/:releaseId", () => {
      if (confirmed) {
        readAfterConfirmation = true;
        return HttpResponse.json(
          { detail: "Readback unavailable" },
          { status: 503 },
        );
      }
      return HttpResponse.json(release(false));
    }),
    http.get("*/api/library/releases/:releaseId/deletion/preview", () =>
      HttpResponse.json({
        blockers: [],
        confirmation_digest: "b".repeat(64),
        kind: "release",
        outputs: [],
        position_ids: [positionID],
        recording_count: 0,
        release_id: releaseID,
        title: "Contextual Release",
      }),
    ),
    http.post("*/api/library/deletion/confirm", () => {
      confirmed = true;
      return HttpResponse.json(
        {
          id: "76092c63-0e0f-4dc1-af39-674dc1ce037c",
          kind: "delete_library_v1",
          state,
          stage: state,
          created_at: "2026-11-11T10:00:00Z",
          updated_at: "2026-11-11T10:00:01Z",
        },
        { status: 202 },
      );
    }),
  );

  renderScreen(releaseID);
  fireEvent.click(await screen.findByRole("button", { name: "Details" }));
  fireEvent.click(screen.getByRole("button", { name: "Delete release" }));
  fireEvent.click(screen.getByRole("button", { name: "Load exact preview" }));
  await waitFor(() =>
    expect(
      screen.getByRole("button", { name: "Confirm deletion" }),
    ).toBeEnabled(),
  );
  fireEvent.click(screen.getByRole("button", { name: "Confirm deletion" }));
  await waitFor(() => expect(readAfterConfirmation).toBe(true));
  await waitFor(() =>
    expect(window.location.hash).toBe(
      state === "succeeded" ? "#/library" : editionHash,
    ),
  );
});

it("keeps overview positions linked and publication controllers registered without mounting workspaces", async () => {
  const reads = new Map<string, { metadata: number; publication: number }>();
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json(twoPositionRelease()),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      ({ params }) => {
        const id = String(params.positionId);
        const positionReads = reads.get(id) ?? { metadata: 0, publication: 0 };
        positionReads.metadata += 1;
        reads.set(id, positionReads);
        return HttpResponse.json(metadata);
      },
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      ({ params }) => {
        const id = String(params.positionId);
        const positionReads = reads.get(id) ?? { metadata: 0, publication: 0 };
        positionReads.publication += 1;
        reads.set(id, positionReads);
        if (id === "position-2" && positionReads.publication === 1)
          return HttpResponse.error();
        return HttpResponse.json(publication(false));
      },
    ),
  );

  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const view = renderScreen(releaseID, undefined, client);

  const media = await screen.findByRole("region", {
    name: "Media and positions",
  });
  const disc = within(media).getByRole("table", {
    name: "Edition positions · Medium 1 · Disc one · CD",
  });
  expect(
    within(disc).getByRole("link", { name: "Position One" }),
  ).toHaveAttribute(
    "href",
    "#/library/releases/release-1/positions/position-1",
  );
  expect(within(disc).queryByRole("link", { name: "Position Two" })).toBeNull();
  expect(
    within(disc).getByRole("columnheader", { name: "Sources" }),
  ).toBeVisible();
  expect(within(disc).getByText("1/2")).toBeVisible();
  expect(
    within(disc).getByText("16 bit · 44.1 kHz · 1048725 bit/s"),
  ).toBeVisible();
  expect(
    within(media).getByText("Positions without saved media information:"),
  ).toBeVisible();
  const ungrouped = within(media).getByRole("table", {
    name: "Edition positions · Contextual Release",
  });
  expect(within(ungrouped).getByText("0/0")).toBeVisible();
  expect(
    within(ungrouped).getByRole("link", { name: "Position Two" }),
  ).toHaveAttribute(
    "href",
    "#/library/releases/release-1/positions/position-2",
  );
  expect(screen.getAllByTestId("publication-preview")).toHaveLength(2);
  expect(
    screen
      .getAllByTestId("publication-preview")
      .map((preview) => preview.getAttribute("data-position-id")),
  ).toEqual([positionID, "position-2"]);
  fireEvent.click(
    screen.getByRole("checkbox", {
      name: "Select all positions in this edition",
    }),
  );
  fireEvent.click(
    screen.getByRole("button", { name: /Publication preview, 2 selected/ }),
  );
  const publicationDialog = await screen.findByRole("dialog");
  await waitFor(() =>
    expect(
      within(publicationDialog).getByRole("button", {
        name: "Prepare preview",
      }),
    ).toBeEnabled(),
  );
  expect(
    within(publicationDialog).queryByRole("checkbox", {
      name: /Include position/,
    }),
  ).toBeNull();
  fireEvent.click(
    within(publicationDialog).getByRole("button", { name: "Close" }),
  );
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(
    screen.queryByRole("region", { name: "Current publication" }),
  ).toBeNull();
  expect(
    screen.queryByRole("region", { name: "Audio sources for position 1" }),
  ).toBeNull();
  expect(screen.queryByRole("textbox", { name: "Saved lyrics" })).toBeNull();
  const readFailure = await screen.findByRole("alert");
  expect(readFailure).toHaveTextContent("Failed to fetch");
  await waitFor(() => {
    expect(reads.get(positionID)).toEqual({ metadata: 1, publication: 1 });
    expect(reads.get("position-2")).toEqual({ metadata: 1, publication: 1 });
  });
  fireEvent.click(
    within(readFailure).getByRole("button", { name: "Refresh data" }),
  );
  await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  expect(reads.get("position-2")).toEqual({ metadata: 2, publication: 2 });

  const [firstPreview, secondPreview] = screen.getAllByTestId(
    "publication-preview",
  );
  function expectPreviewsPreserved() {
    const previews = screen.getAllByTestId("publication-preview");
    expect(previews).toHaveLength(2);
    expect(previews[0]).toBe(firstPreview);
    expect(previews[1]).toBe(secondPreview);
  }
  function rerender(positionId?: string) {
    view.rerender(
      <I18nProvider>
        <QueryClientProvider client={client}>
          <LibraryReleaseScreen releaseId={releaseID} positionId={positionId} />
        </QueryClientProvider>
      </I18nProvider>,
    );
  }

  expect(firstPreview).toHaveAttribute("data-aggregate-managed", "true");
  expect(secondPreview).toHaveAttribute("data-aggregate-managed", "true");
  const coverEditorControl = screen.getByTestId("emit-selected-cover");
  expect(coverEditorControl).toBeVisible();

  rerender(positionID);
  expectPreviewsPreserved();
  expect(screen.getByTestId("emit-selected-cover")).toBe(coverEditorControl);
  expect(coverEditorControl).not.toBeVisible();
  expect(
    screen.queryByRole("heading", { name: "Contextual Release" }),
  ).toBeNull();
  expect(firstPreview).toHaveAttribute("data-aggregate-managed", "false");
  expect(secondPreview).toHaveAttribute("data-aggregate-managed", "true");

  rerender("position-2");
  expectPreviewsPreserved();
  expect(firstPreview).toHaveAttribute("data-aggregate-managed", "true");
  expect(secondPreview).toHaveAttribute("data-aggregate-managed", "false");

  rerender();
  expectPreviewsPreserved();
  expect(screen.getByTestId("emit-selected-cover")).toBe(coverEditorControl);
  expect(coverEditorControl).toBeVisible();
  expect(firstPreview).toHaveAttribute("data-aggregate-managed", "true");
  expect(secondPreview).toHaveAttribute("data-aggregate-managed", "true");
});

const sourcePath = `/api/library/releases/${releaseID}/metadata-source`;
const editionPath = `/api/library/releases/${releaseID}/metadata-edition`;
const savedEdition = {
  code: "musicbrainz",
  provider_release_id: "00000000-0000-4000-8000-000000000001",
  title: "Stored edition",
};

function sourceSnapshot(detail: LibraryReleaseDetailResponse, writes = 0) {
  const choice = { edition: savedEdition, saved: true };
  return {
    token: "abcd"[writes]?.repeat(64),
    album: {
      disabled: true,
      choices: [{ ...choice, covered: writes ? 2 : 1, unavailable: false }],
    },
    tracks: detail.tracks?.map((track) => {
      const { id, medium, position, displayed_number, title } = track;
      // Another user links and pins the second track before our first PUT.
      const pinned = id === positionID ? writes === 2 : writes > 0;
      const unavailable = id !== positionID && !writes;
      return {
        id,
        medium,
        position,
        displayed_number,
        title,
        disabled: !pinned,
        current: pinned ? savedEdition : undefined,
        pinned: pinned ? savedEdition.provider_release_id : undefined,
        choices: [{ ...choice, unavailable, covered: unavailable ? 0 : 1 }],
      };
    }),
  };
}

function openPinChoice(label: RegExp) {
  const summary = screen.getByText(label, { selector: "summary" });
  fireEvent.click(summary);
  const details = summary.closest("details");
  if (!details) throw new Error("Missing edition details");
  return within(details).getByRole("button", { name: "Pin edition" });
}

it("keeps the track choice across a conflicting album snapshot and retries only on request", async () => {
  confirmPublication.mockClear();
  const detail = twoPositionRelease();
  installReleaseHandlers(detail);
  const writes = vi.fn();
  const read = vi.fn(() =>
    HttpResponse.json(sourceSnapshot(detail, writes.mock.calls.length)),
  );
  const publish = vi.fn(() => new HttpResponse(null, { status: 204 }));
  server.use(
    http.get(sourcePath, read),
    http.post("/api/*", publish),
    http.all(editionPath, async ({ request }) => {
      const params = new URL(request.url).searchParams;
      writes(
        request.method,
        params.get("position_id"),
        params.getAll("expected_token"),
        request.method === "PUT" ? await request.json() : undefined,
      );
      return writes.mock.calls.length === 1
        ? HttpResponse.json({ detail: "Changed" }, { status: 409 })
        : new HttpResponse(null, { status: 204 });
    }),
  );
  renderScreen(releaseID);
  expect(
    await screen.findByText(
      "No source selected. Linked catalogues are disabled.",
    ),
  ).toBeVisible();
  fireEvent.click(screen.getByText(/Linked editions · 1/));
  expect(
    screen.getByText(/Catalogue disabled, saved data · Linked tracks: 1 of 2/),
  ).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Add track pin" }));
  const search = "Title, disc or track number";
  const tracks = { name: /Unpinned tracks/ };
  fireEvent.change(screen.getByLabelText(search), {
    target: { value: "Position" },
  });
  const select = screen.getByRole("combobox", tracks);
  fireEvent.change(select, { target: { value: "position-2" } });
  expect(openPinChoice(/No exact match for this track/)).toBeDisabled();
  fireEvent.change(select, { target: { value: positionID } });
  const pin = openPinChoice(/Stored edition · Catalogue disabled, saved data$/);
  expect(read).toHaveBeenCalledOnce();
  expect(writes).not.toHaveBeenCalled();
  fireEvent.click(pin);

  expect(await screen.findByText(/Sources changed/)).toBeVisible();
  await screen.findByRole("button", {
    name: "Remove pin · 2.2 · Position Two",
  });
  expect(screen.getByLabelText(search)).toHaveValue("Position");
  expect(screen.getByRole("combobox", tracks)).toHaveValue(positionID);
  expect(screen.queryByRole("option", { name: /Position Two/ })).toBeNull();
  expect(pin).toBeVisible();
  await waitFor(() => expect(pin).toBeEnabled());
  expect(read).toHaveBeenCalledTimes(2);
  const body = { provider_release_id: savedEdition.provider_release_id };
  expect(writes).toHaveBeenCalledExactlyOnceWith(
    "PUT",
    positionID,
    ["a".repeat(64)],
    body,
  );
  fireEvent.click(pin);

  const remove = { name: "Remove pin · 1.1 · Position One" };
  const button = await screen.findByRole("button", remove);
  await waitFor(() => expect(button).toBeEnabled());
  fireEvent.click(button);
  await waitFor(() => expect(screen.queryByRole("button", remove)).toBeNull());
  expect(writes.mock.calls).toEqual([
    ["PUT", positionID, ["a".repeat(64)], body],
    ["PUT", positionID, ["b".repeat(64)], body],
    ["DELETE", positionID, ["c".repeat(64)], undefined],
  ]);
  expect(read).toHaveBeenCalledTimes(4);
  expect(confirmPublication).not.toHaveBeenCalled();
  expect(publish).not.toHaveBeenCalled();
});

it("offers only a metadata source retry when the snapshot has no token", async () => {
  const detail = twoPositionRelease();
  installReleaseHandlers(detail);
  const write = vi.fn(() => new HttpResponse(null, { status: 204 }));
  server.use(
    http.get(sourcePath, () =>
      HttpResponse.json({ ...sourceSnapshot(detail), token: undefined }),
    ),
    http.all(editionPath, write),
  );
  renderScreen(releaseID);
  expect(
    await screen.findByText(/Could not read metadata sources/),
  ).toBeVisible();
  expect(screen.queryByRole("button", { name: "Add track pin" })).toBeNull();
  expect(screen.queryByText("Pin edition")).toBeNull();
  expect(write).not.toHaveBeenCalled();
});

it("keeps one release-scoped table selection across edition and position routes", async () => {
  installReleaseHandlers(twoPositionRelease());
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const view = renderScreen(releaseID, undefined, client);

  const firstRow = await screen.findByRole("checkbox", {
    name: "Select Position One",
  });
  fireEvent.click(firstRow);
  expect(
    screen.getByRole("checkbox", { name: "Select Position One" }),
  ).toBeChecked();
  const floating = screen.getByRole("button", {
    name: /Publication preview, 1 selected/,
  });
  fireEvent.click(floating);
  const dialog = await screen.findByRole("dialog");
  expect(
    within(dialog).getByRole("button", { name: "1. Position One" }),
  ).toBeInTheDocument();
  expect(
    within(dialog).queryByRole("button", { name: "2. Position Two" }),
  ).toBeNull();
  expect(
    within(dialog).queryByRole("checkbox", { name: /Include position/ }),
  ).toBeNull();
  fireEvent.click(within(dialog).getByRole("button", { name: "Close" }));
  expect(screen.queryByRole("dialog")).toBeNull();

  view.rerender(releaseScreenTree(releaseID, positionID, client));
  view.rerender(releaseScreenTree(releaseID, undefined, client));

  expect(
    await screen.findByRole("checkbox", { name: "Select Position One" }),
  ).toBeChecked();
  expect(
    screen.getByRole("checkbox", { name: "Select Position Two" }),
  ).not.toBeChecked();
  expect(
    screen.getByRole("button", { name: /Publication preview, 1 selected/ }),
  ).toBeInTheDocument();
});

it("links the release heading and recording rows to the configured MusicBrainz website", async () => {
  const releaseMBID = "11111111-1111-4111-8111-111111111111";
  const recordingMBID = "22222222-2222-4222-8222-222222222222";
  const linked = twoPositionRelease();
  linked.provider_links = [
    {
      method: "manual",
      provider_code: "musicbrainz",
      provider_key: releaseMBID,
    },
  ];
  if (linked.tracks?.[0])
    linked.tracks[0].recording_provider_links = [
      {
        method: "manual",
        provider_code: "musicbrainz",
        provider_key: recordingMBID,
      },
    ];
  installReleaseHandlers(linked);
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const view = renderScreen(releaseID, undefined, client);

  await waitFor(() =>
    expect(screen.getAllByRole("link", { name: "MusicBrainz" })).toHaveLength(
      2,
    ),
  );
  const releaseLink = screen.getAllByRole("link", {
    name: "MusicBrainz",
  })[0];
  expect(releaseLink).toHaveAttribute(
    "href",
    `https://mb.example/release/${releaseMBID}`,
  );
  expect(await screen.findByAltText("Contextual Release")).toHaveAttribute(
    "src",
    `/api/library/provider-artwork/releases/${releaseMBID}/front`,
  );
  const media = await screen.findByRole("region", {
    name: "Media and positions",
  });
  expect(
    within(media).getByRole("link", { name: "MusicBrainz" }),
  ).toHaveAttribute("href", `https://mb.example/recording/${recordingMBID}`);

  view.rerender(releaseScreenTree(releaseID, positionID, client));
  const positionLinks = await screen.findAllByRole("link", {
    name: "MusicBrainz",
  });
  expect(positionLinks).toHaveLength(1);
  expect(positionLinks[0]).toHaveAttribute(
    "href",
    `https://mb.example/recording/${recordingMBID}`,
  );
  view.rerender(releaseScreenTree(releaseID, undefined, client));
});

it("opens the position tab and publication queue context from the parsed route", async () => {
  const routedReleaseID = "3f1c8e59-2a4b-4c7d-9e0f-1a2b3c4d5e6f";
  const routedPositionID = "4f1c8e59-2a4b-4c7d-9e0f-1a2b3c4d5e6f";
  const routed = release(false);
  routed.id = routedReleaseID;
  if (routed.tracks?.[0]) routed.tracks[0].id = routedPositionID;
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json(routed),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => HttpResponse.json(publication(false)),
    ),
  );
  const route = parseLibraryPositionAddress(
    `#/library/releases/${routedReleaseID}/positions/${routedPositionID}?tab=metadata&from=publication-queue`,
    isUuid,
  );
  if (!route) throw new Error("position route should parse");

  renderScreen(route.releaseId, route.positionId, undefined, {
    tab: route.tab,
    from: route.from,
  });

  expect(
    await screen.findByRole("tab", { name: "Metadata", selected: true }),
  ).toBeVisible();
  expect(
    screen.getByRole("link", { name: "Back to publication queue" }),
  ).toHaveAttribute("href", "#/incoming-groups?tab=publication");

  const historyLength = window.history.length;
  fireEvent.click(screen.getByRole("tab", { name: "Files and publication" }));
  await waitFor(() =>
    expect(window.location.hash).toBe(
      `#/library/releases/${routedReleaseID}/positions/${routedPositionID}?tab=publication&from=publication-queue`,
    ),
  );
  expect(window.history.length).toBe(historyLength + 1);
});

it("resolves the release primary artist from the publication queue deep link", async () => {
  installHandlers(false);
  const firstArtist = "11111111-1111-4111-8111-111111111111";
  const secondArtist = "22222222-2222-4222-8222-222222222222";
  const requiredRelease = release(false);
  requiredRelease.artists = [
    {
      artist_id: firstArtist,
      artist_name: "First Artist",
      credit_name: "First Artist",
      join_phrase: " & ",
    },
    {
      artist_id: secondArtist,
      artist_name: "Second Artist",
      credit_name: "Second Artist",
      join_phrase: "",
    },
  ];
  requiredRelease.primary_artist = {
    candidate_artist_ids: [firstArtist, secondArtist],
    effective_artist_id: "",
    effective_artist_mbid: "",
    selected_artist_id: "",
    status: "required",
  };
  let selectedArtist = "";
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json(
        selectedArtist
          ? {
              ...requiredRelease,
              primary_artist: {
                ...requiredRelease.primary_artist,
                effective_artist_id: selectedArtist,
                selected_artist_id: selectedArtist,
                status: "explicit",
              },
            }
          : requiredRelease,
      ),
    ),
    http.put("*/api/library/releases/:releaseId/primary-artist", () => {
      selectedArtist = firstArtist;
      return HttpResponse.json({
        publication_applied: false,
        revision: 2,
      });
    }),
  );

  renderScreen(releaseID, undefined, undefined, {
    resolvePrimaryArtist: true,
  });

  expect(
    await screen.findByText(
      "Choose the primary artist for the publication path. The release credits will not change.",
    ),
  ).toBeVisible();
  const select = screen.getByRole("combobox", {
    name: "Release primary artist",
  });
  expect(select).toHaveValue("");
  expect(
    screen.getByRole("link", { name: "Back to publication queue" }),
  ).toHaveAttribute("href", "#/incoming-groups?tab=publication");

  fireEvent.change(select, { target: { value: firstArtist } });

  expect(
    await screen.findByText(
      "Primary artist saved. You can now preview publication.",
    ),
  ).toBeVisible();
  expect(
    screen.getByRole("link", { name: "Open track publication" }),
  ).toHaveAttribute(
    "href",
    "#/library/releases/release-1/positions/position-1?tab=publication&from=publication-queue",
  );
});

it("shows only the current cover snapshot in the compact release header", async () => {
  installHandlers(false);
  renderScreen(releaseID);
  await screen.findByRole("heading", { name: "Contextual Release" });

  fireEvent.click(screen.getByTestId("emit-pending-cover"));
  expect(
    screen.queryByRole("img", { name: "Current release cover" }),
  ).toBeNull();
  fireEvent.click(screen.getByTestId("emit-selected-cover"));

  expect(
    await screen.findByRole("img", { name: "Current release cover" }),
  ).toHaveAttribute("src", expect.stringContaining("selected-generation"));
});

it("refreshes release publication authority after a cover conflict", async () => {
  let releaseReads = 0;
  let publicationReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId", () => {
      releaseReads += 1;
      return HttpResponse.json(release(false));
    }),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => {
        publicationReads += 1;
        return HttpResponse.json(publication(false));
      },
    ),
  );
  renderScreen(releaseID);
  await screen.findByRole("heading", { name: "Contextual Release" });
  await waitFor(() => expect(publicationReads).toBe(1));
  const releaseBefore = releaseReads;
  const publicationBefore = publicationReads;

  fireEvent.click(screen.getByTestId("emit-authority-conflict"));

  await waitFor(() => expect(releaseReads).toBeGreaterThan(releaseBefore));
  await waitFor(() =>
    expect(publicationReads).toBeGreaterThan(publicationBefore),
  );
});

it("refreshes only the open release on a committed data change", async () => {
  DataChangeEventSource.instances = [];
  vi.stubGlobal("EventSource", DataChangeEventSource);

  let releaseReads = 0;
  server.use(
    http.get("*/api/library/releases/:releaseId", () => {
      releaseReads += 1;
      return HttpResponse.json(release(true));
    }),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => HttpResponse.json(metadata),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => HttpResponse.json(publication(true)),
    ),
  );

  renderScreen(releaseID, positionID);
  expect(
    await screen.findByRole("heading", { level: 1, name: "1 · Position One" }),
  ).toBeVisible();
  expect(releaseReads).toBe(1);

  const stream = DataChangeEventSource.instances[0];
  if (!stream) throw new Error("EventSource was not created");
  // The first open closes the startup gap and reads the release once more.
  await act(async () => {
    stream.dispatchEvent(new Event("open"));
  });
  await waitFor(() => expect(releaseReads).toBe(2));
  const baseline = releaseReads;

  await act(async () => {
    stream.dispatchEvent(
      new MessageEvent("data-changed", {
        data: JSON.stringify({
          scope: "library-release",
          id: "another-release",
        }),
      }),
    );
  });
  await new Promise((resolve) => setTimeout(resolve, 250));
  expect(releaseReads).toBe(baseline);

  await act(async () => {
    stream.dispatchEvent(
      new MessageEvent("data-changed", {
        data: JSON.stringify({ scope: "library-release", id: releaseID }),
      }),
    );
  });
  await waitFor(() => expect(releaseReads).toBe(baseline + 1));
  expect(
    screen.getByRole("heading", { level: 1, name: "1 · Position One" }),
  ).toBeVisible();
});

it.each([
  202, 409,
])("retries lyrics once with fresh CURRENT versions and reloads after HTTP %i", async (status) => {
  DataChangeEventSource.instances = [];
  vi.stubGlobal("EventSource", DataChangeEventSource);
  installHandlers(true);
  const path =
    "*/api/library/releases/:releaseId/positions/:positionId/publication";
  const requests: unknown[] = [];
  let revision = 1;
  let available = true;
  server.use(
    http.get(path, () =>
      HttpResponse.json({
        ...publication(true, `generation-${revision}`),
        active_epoch: `epoch-${revision}`,
        current_epoch: `epoch-${revision}`,
        metadata_revision: revision,
        can_retry_lyrics: available,
      }),
    ),
    http.post(`${path}/lyrics-retry`, async ({ request }) => {
      requests.push(await request.json());
      if (status === 409) {
        available = false;
        return HttpResponse.json({}, { status });
      }
      return HttpResponse.json({ id: "retry", state: "queued" }, { status });
    }),
    http.get("*/api/operations/retry", () => {
      available = false;
      return HttpResponse.json({ id: "retry", state: "succeeded" });
    }),
  );

  renderScreen(releaseID, positionID);
  await openPositionTab("metadata");
  const name = "Retry lyrics search";
  const retry = await screen.findByRole("button", { name });
  revision = 2;
  fireEvent.click(retry);
  expect(retry).toBeDisabled();
  fireEvent.click(retry);
  if (status === 202) {
    await screen.findByText("Lyrics search started.");
    expect(screen.getByRole("button", { name })).toBeDisabled();
    await act(async () => {
      DataChangeEventSource.instances[0]?.dispatchEvent(new Event("open"));
    });
    await screen.findByText(/Operation completed\./);
  }
  await waitFor(() =>
    expect(screen.queryByRole("button", { name })).not.toBeInTheDocument(),
  );
  expect(requests).toEqual([
    {
      expected_epoch: "epoch-2",
      expected_generation: "generation-2",
      expected_metadata_revision: 2,
    },
  ]);
});

it("saves a dirty lyrics draft against the revision it was based on", async () => {
  let revision = 1;
  let patchBody: unknown;
  const metadataReads = vi.fn();
  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json(release(false)),
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      () => {
        metadataReads();
        return HttpResponse.json({ ...metadata, revision });
      },
    ),
    http.get(
      "*/api/library/releases/:releaseId/positions/:positionId/publication",
      () => HttpResponse.json(publication(false)),
    ),
    http.patch(
      "*/api/library/releases/:releaseId/positions/:positionId/metadata",
      async ({ request }) => {
        patchBody = await request.json();
        return HttpResponse.json({
          ...metadata,
          revision: 2,
          envelope: {
            desired: {
              synced_lyrics: { state: "value", value: "draft lyrics" },
            },
            scope: "position",
            version: 1,
          },
        });
      },
    ),
  );
  DataChangeEventSource.instances = [];
  vi.stubGlobal("EventSource", DataChangeEventSource);

  renderScreen(releaseID, positionID);
  expect(
    await screen.findByRole("heading", { level: 1, name: "1 · Position One" }),
  ).toBeVisible();
  await openPositionTab("metadata");
  const lyrics = await screen.findByRole("textbox", { name: "Saved lyrics" });
  fireEvent.change(lyrics, { target: { value: "draft lyrics" } });

  const readsBefore = metadataReads.mock.calls.length;
  revision = 2;
  const stream = DataChangeEventSource.instances[0];
  if (!stream) throw new Error("EventSource was not created");
  await act(async () => {
    stream.dispatchEvent(
      new MessageEvent("data-changed", {
        data: JSON.stringify({ scope: "library-release", id: releaseID }),
      }),
    );
  });
  await waitFor(() =>
    expect(metadataReads.mock.calls.length).toBeGreaterThan(readsBefore),
  );
  expect(screen.getByRole("textbox", { name: "Saved lyrics" })).toHaveValue(
    "draft lyrics",
  );

  fireEvent.click(screen.getByRole("button", { name: "Save lyrics" }));
  await waitFor(() => expect(patchBody).toBeDefined());
  expect(patchBody).toMatchObject({
    expected_revision: 1,
    changes: {
      synced_lyrics: { state: "value", value: "draft lyrics" },
    },
  });
});

it("ignores a late cover snapshot from the previous release scope", async () => {
  installHandlers(false);
  const view = renderScreen(releaseID);
  await screen.findByRole("heading", { name: "Contextual Release" });
  fireEvent.click(screen.getByTestId("emit-selected-cover"));
  expect(
    await screen.findByRole("img", { name: "Current release cover" }),
  ).toBeInTheDocument();

  server.use(
    http.get("*/api/library/releases/:releaseId", () =>
      HttpResponse.json({
        ...release(false),
        id: "release-2",
        title: "Second Release",
      }),
    ),
  );
  view.rerender(
    <I18nProvider>
      <QueryClientProvider client={new QueryClient()}>
        <LibraryReleaseScreen releaseId="release-2" />
      </QueryClientProvider>
    </I18nProvider>,
  );
  await screen.findByRole("heading", { name: "Second Release" });
  expect(
    screen.queryByRole("img", { name: "Current release cover" }),
  ).toBeNull();
  fireEvent.click(screen.getByTestId("emit-stale-cover"));
  expect(
    screen.queryByRole("img", { name: "Current release cover" }),
  ).toBeNull();
});
