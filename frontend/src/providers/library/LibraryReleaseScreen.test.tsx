import "@testing-library/jest-dom/vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  cleanup,
  fireEvent,
  render,
  renderHook,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { useEffect } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import * as api from "../../api/generated/client";
import type {
  CatalogMatchCandidate,
  CatalogMatchConfirmInputBody,
  CatalogMatchRefreshRequest,
  CatalogMatchSearch,
  LibraryMetadataResponse,
  LibraryPublicationResponse,
  LibraryReleaseDetailResponse,
  MetadataSourceCommand,
  MetadataSourceConfirm,
  RecordingIdentityConfirm,
  RecordingIdentityDraft,
  RecordingIdentityPreviewResponse,
} from "../../api/generated/client.schemas";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { server } from "../../test/server";
import {
  type EntityRematchModel,
  EntityRematchView,
} from "../../ui/features/library/EntityRematchView";
import {
  LibraryReleaseWorkspaceView,
  useLibraryReleaseSelection,
} from "../../ui/features/library/LibraryReleaseWorkspaceView";
import {
  type LibraryPositionTab,
  parseLibraryPositionAddress,
} from "../../ui/features/library/libraryDetailRoute";
import type { MetadataSourceData } from "../../ui/features/library/MetadataSource";
import type { ReleaseCoverEditorOutlet as CoverOutlet } from "../../ui/features/library/ReleaseCoverEditorOutlet";
import {
  type ReleaseRematchModel,
  ReleaseRematchView,
} from "../../ui/features/library/ReleaseRematchView";
import type { ContextPublicationPreviewModel } from "../../ui/features/publication/ContextPublicationPreview";
import type { useFirstPublicationPreviewModel } from "./FirstPublicationPreview";
import { useProductionLibraryReleaseModel } from "./LibraryReleaseScreen";
import { isUuid } from "./libraryRoute";
import type { useReleaseCoverEditorModel } from "./newReleaseCoverEditor";
import { useCatalogMatch } from "./useCatalogMatch";
import * as sourceHost from "./useMetadataSource";
import { useRecordingIdentity } from "./useRecordingIdentity";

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
const nil = "00000000-0000-0000-0000-000000000000";
const publishedId = "10000000-0000-4000-8000-000000000001";
const position = "10000000-0000-4000-8000-000000000002";
const recording = "10000000-0000-4000-8000-000000000003";
const generation = "10000000-0000-4000-8000-000000000004";
const trackId = "10000000-0000-4000-8000-000000000005";
const editionId = "10000000-0000-4000-8000-000000000006";
const providerTrack = "10000000-0000-4000-8000-000000000007";
const lookupId = "10000000-0000-4000-8000-000000000008";
const catalogPath = `/api/library/releases/${publishedId}/catalog-match`;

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

const published = release(true, generation);
const firstTrack = published.tracks?.[0];
if (!firstTrack?.publication) throw new Error("Missing published track");
const relative_path = firstTrack.publication.relative_path;
const publishedTrack = {
  ...firstTrack,
  id: position,
  local_track_id: trackId,
  recording_id: recording,
  medium: 2,
};
const publishedRelease = {
  ...published,
  id: publishedId,
  tracks: [publishedTrack],
};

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

it("shows the selected recording issue and verifies a recording change across releases", async () => {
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
  const issueView = render(
    <I18nProvider>
      <QueryClientProvider client={client}>
        <LibraryReleaseScreen releaseId={releaseID} positionId={positionID} />
      </QueryClientProvider>
    </I18nProvider>,
  );
  expect(
    await screen.findByText(/MusicBrainz could not find this recording/),
  ).toBeVisible();
  expect(screen.queryByText("Change recording identity")).toBeNull();
  issueView.unmount();

  const path = `/api/library/releases/${publishedId}/recording-identity`;
  const current_id = "30000000-0000-4000-8000-000000000001";
  const target_id = "30000000-0000-4000-8000-000000000002";
  const otherRelease = "30000000-0000-4000-8000-000000000003";
  const mbid = "30000000-0000-4000-8000-000000000004";
  const provider_key = "local-key";
  const detail = {
    ...publishedRelease,
    tracks: [
      {
        ...publishedTrack,
        recording_provider_links: [
          { provider_code: "local", provider_key, method: "manual" },
          {
            provider_code: "musicbrainz",
            provider_key: mbid,
            method: "automatic",
          },
        ],
      },
    ],
  };
  const intent = {
    release_id: publishedId,
    recording_id: recording,
    provider: "local",
    current_id,
    target_id,
  };
  const counts = { affected_positions: 2, affected_releases: 2 };
  installReleaseHandlers(detail);
  server.use(
    http.get(
      `/api/library/releases/${publishedId}/positions/${position}/publication`,
      () =>
        HttpResponse.json({
          ...publication(true, generation),
          release_id: publishedId,
          position_id: position,
        }),
    ),
  );
  const trackView = renderScreen(publishedId, position, client);
  fireEvent.click(
    await screen.findByRole("button", { name: "Change recording identity" }),
  );
  expect(
    screen.getByRole("button", { name: "Check candidate" }),
  ).toBeDisabled();
  expect(screen.getByRole("button", { name: "Rematch release" })).toBeVisible();
  trackView.unmount();
  const source = {
    provider: "local",
    edition_id: editionId,
    provider_track_id: providerTrack,
  };
  const current = { namespace: "local", id: current_id, label: "Old" };
  const projection = { relative_path, tags: { ARTIST: ["One", "Two"] } };
  const token = "c".repeat(64);
  const preview: RecordingIdentityPreviewResponse = {
    ...intent,
    ...counts,
    current,
    target: { namespace: "local", id: target_id, label: "New" },
    complete: true,
    needs_approval: true,
    method_before: "manual",
    token,
    blockers: [],
    positions: [publishedId, otherRelease].map((release_id, index) => ({
      release_id,
      recording_id: recording,
      medium: 2,
      position: 1,
      track_id: index ? "30000000-0000-4000-8000-000000000005" : trackId,
      position_id: index ? "30000000-0000-4000-8000-000000000006" : position,
      live: source,
      album: null,
      pin: source,
      effective: source,
      pending_source: null,
      pending: false,
      pending_proven: false,
      origin_unknown: false,
      published: true,
      current: {
        ...projection,
        generation,
        output_epoch: "30000000-0000-4000-8000-000000000007",
        source,
      },
      provider_recording: current,
      recording_bound_before: true,
      recording_bound_after: false,
      effects: {
        complete: true,
        file: "unchanged",
        before: projection,
        after: projection,
      },
    })),
  };
  const pages = vi.fn();
  const lookups = vi.fn();
  const drafts = vi.fn();
  const writes = vi.fn();
  const receipts = vi.fn();
  const invalidate = vi.fn();
  const refresh = vi
    .fn<(id: string) => Promise<void>>()
    .mockResolvedValue(undefined);
  server.use(
    http.post(`${path}/lookup`, async ({ request }) => {
      lookups(await request.json());
      return HttpResponse.json({ operation_id: lookupId }, { status: 202 });
    }),
    http.get(`/api/operations/${lookupId}`, () =>
      HttpResponse.json({
        id: lookupId,
        kind: "provider_recording_lookup",
        state: "queued",
        stage: "lookup",
        bytes_completed: 0,
        created_at: validatedAt,
        updated_at: validatedAt,
      }),
    ),
    http.get("/api/provider-catalog/recordings", ({ request }) => {
      const params = new URL(request.url).searchParams;
      pages(Object.fromEntries(params));
      const offset = Number(params.get("offset"));
      return HttpResponse.json({
        offset,
        limit: 100,
        total: 2,
        items: [
          {
            id: offset ? current_id : target_id,
            kind: "recording",
            provider_code: "local",
            provider_id: "30000000-0000-4000-8000-000000000008",
            provider_key:
              offset || pages.mock.calls.length === 1
                ? provider_key
                : "local-key-extra",
            tracks: null,
            genres: null,
            credits: null,
          },
        ],
      });
    }),
    http.post<never, RecordingIdentityDraft>(
      `${path}/preview`,
      async ({ request }) => {
        const body = await request.json();
        if (body.provider === "musicbrainz")
          return HttpResponse.json({
            ...preview,
            provider: body.provider,
            current_id: mbid,
            current: { namespace: body.provider, id: mbid, label: "Current" },
            target: { namespace: body.provider, id: target_id, label: "" },
            complete: false,
            method_before: "automatic",
            needs_approval: false,
            token: undefined,
            blockers: [
              { code: "target_unverified", release_id: nil, position_id: nil },
            ],
            positions: preview.positions.map((row) => ({
              ...row,
              live: null,
              provider_recording: null,
              recording_bound_before: false,
              effects: {
                file: "blocked",
                complete: false,
                before: null,
                after: null,
              },
            })),
          });
        drafts(body);
        if (drafts.mock.calls.length === 1)
          return HttpResponse.json({
            ...preview,
            complete: false,
            method_before: "",
            needs_approval: false,
            token: undefined,
            blockers: [
              { code: "binding_changed", release_id: nil, position_id: nil },
            ],
          });
        return HttpResponse.json(preview);
      },
    ),
    http.post<never, RecordingIdentityConfirm>(
      `${path}/confirm`,
      async ({ request }) => {
        const body = await request.json();
        writes(body);
        if (writes.mock.calls.length === 1)
          return HttpResponse.json(
            { detail: "recording_identity_confirm_busy" },
            { status: 503 },
          );
        return HttpResponse.json({
          ...intent,
          ...counts,
          target_id: mbid,
          request_id: body.request_id,
        });
      },
    ),
    http.get(`${path}/receipts/:id`, ({ params }) => {
      receipts(params.id);
      return HttpResponse.json({ ...intent, ...counts, request_id: params.id });
    }),
  );
  const { result } = renderHook(
    () =>
      useRecordingIdentity({
        release: detail,
        locale: "en",
        invalidateCatalogPreview: invalidate,
        refresh,
      })(recording),
    {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );
  const model = (): EntityRematchModel => {
    if (!result.current) throw new Error("Missing recording identity");
    return result.current;
  };
  act(() => model().onChange(mbid));
  const identityView = render(<EntityRematchView {...model()} />);
  fireEvent.click(
    screen.getByRole("button", { name: "Change recording identity" }),
  );
  const check = screen.getByRole("button", { name: "Check candidate" });
  expect(check).toBeDisabled();
  fireEvent.change(screen.getByRole("combobox", { name: "Catalogue" }), {
    target: { value: "musicbrainz" },
  });
  identityView.rerender(<EntityRematchView {...model()} />);
  const input = screen.getByRole("textbox", { name: "Recording ID" });
  expect(input).toHaveValue(mbid);
  fireEvent.change(input, { target: { value: target_id } });
  identityView.rerender(<EntityRematchView {...model()} />);
  expect(input).toHaveValue(target_id);
  fireEvent.click(check);
  await waitFor(() =>
    expect(model().preview?.blockers).toEqual([
      { code: "target_unverified", release_id: nil, position_id: nil },
    ]),
  );
  expect(model().candidate).toBeUndefined();
  identityView.rerender(<EntityRematchView {...model()} />);
  fireEvent.click(
    screen.getByRole("button", { name: "Load MusicBrainz recording card" }),
  );
  await waitFor(() =>
    expect(model().operation).toMatchObject({
      operation_id: lookupId,
      state: "queued",
    }),
  );
  expect(lookups).toHaveBeenCalledExactlyOnceWith({
    provider: "musicbrainz",
    recording_id: recording,
    current_id: mbid,
    target_id,
  });
  act(() => model().catalog?.change("local"));
  expect(model().input).toBe(target_id);
  expect(model().operation).toBeUndefined();
  act(() => model().onLoad());
  await waitFor(() => expect(model().error).toBeTruthy());
  expect(drafts).not.toHaveBeenCalled();
  act(() => model().onLoad());
  await waitFor(() =>
    expect(model().preview).toMatchObject({
      ...intent,
      complete: false,
      method_before: "",
      needs_approval: false,
      blockers: [{ code: "binding_changed" }],
      positions: preview.positions,
    }),
  );
  expect(model().preview?.token).toBeUndefined();
  expect(model().candidate).toBeUndefined();
  expect(model().manual).toBeUndefined();
  act(() => model().onConfirm());
  expect(writes).not.toHaveBeenCalled();
  expect(pages.mock.calls).toEqual(
    ["0", "1", "0", "1"].map((offset) => [
      {
        provider: "local",
        q: provider_key,
        limit: "100",
        offset,
      },
    ]),
  );
  const draft = {
    provider: "local",
    recording_id: recording,
    current_id,
    target_id,
  };
  expect(drafts).toHaveBeenCalledExactlyOnceWith(draft);
  act(() => model().onLoad());
  await waitFor(() => expect(model().manual?.accepted).toBe(false));
  expect(drafts).toHaveBeenLastCalledWith(draft);
  expect(model().preview?.positions).toEqual(preview.positions);
  expect(model().candidate).toEqual({ label: "New" });
  expect(model().affected).toEqual([
    { id: position, label: "2.1 · Position One" },
  ]);
  act(() => model().onConfirm());
  act(() => model().manual?.change(true));
  act(() => model().onDismiss());
  expect(model().manual?.accepted).toBe(false);
  expect(model().preview?.token).toBe(token);
  identityView.rerender(<EntityRematchView {...model()} />);
  const confirmIdentity = { name: "Confirm identity change" };
  expect(screen.getByRole("button", confirmIdentity)).toBeDisabled();
  fireEvent.click(screen.getByRole("checkbox", { name: /manual recording/ }));
  identityView.rerender(<EntityRematchView {...model()} />);
  fireEvent.click(screen.getByRole("button", confirmIdentity));
  await waitFor(() =>
    expect(model().receipt).toEqual({ status: "rejected", reason: "busy" }),
  );
  expect(model().input).toBe(target_id);
  expect(model().catalog?.value).toBe("local");
  expect(model().preview).toBeUndefined();
  expect(sessionStorage.getItem(`recording-identity:${recording}`)).toBeNull();
  expect(receipts).not.toHaveBeenCalled();
  identityView.rerender(<EntityRematchView {...model()} />);
  expect(screen.getByText(/Data is temporarily busy/)).toBeVisible();
  act(() => model().onLoad());
  await waitFor(() => expect(model().manual?.accepted).toBe(false));
  expect(writes).toHaveBeenCalledOnce();
  act(() => model().manual?.change(true));
  act(() => model().onConfirm());
  await waitFor(() =>
    expect(refresh).toHaveBeenCalledExactlyOnceWith(recording),
  );
  expect(writes).toHaveBeenCalledTimes(2);
  expect(writes.mock.calls[0][0].request_id).not.toBe(
    writes.mock.calls[1][0].request_id,
  );
  for (const [body] of writes.mock.calls)
    expect(body).toEqual({
      ...draft,
      request_id: expect.any(String),
      token,
      accept_manual: true,
    });
  expect(invalidate).toHaveBeenCalledOnce();
  expect(receipts).toHaveBeenCalledExactlyOnceWith(
    writes.mock.calls[1][0].request_id,
  );
  expect(model().receipt).toMatchObject({
    status: "saved",
    identity: {
      ...intent,
      ...counts,
      request_id: writes.mock.calls[1][0].request_id,
    },
  });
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
  expect(within(select).getAllByRole("option")).toHaveLength(1);
  expect(renewedPanel.queryByText(/Pin this edition/)).toBeNull();
  fireEvent.click(renewedPanel.getByText("Confirm matching"));
  expect(await renewedPanel.findByRole("alert")).toHaveTextContent(
    "There isn’t enough information to compare the published file’s tags and path with the Local edition. The review remains open.",
  );
  expect(confirmations[1]).toEqual({ token: renewed });
  expect(select).toBeEnabled();
  expect(confirmations).toHaveLength(2);
  fireEvent.click(renewedPanel.getByText("Confirm matching"));
  await waitFor(() =>
    expect(screen.queryByText("Review album matching")).not.toBeInTheDocument(),
  );
  expect(confirmations[2]).toEqual({ token: renewed });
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

it("rematches unpublished and published releases only after a checked preview", async ({
  onTestFinished,
}) => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  const old = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa";
  const target = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb";
  const selected = `https://musicbrainz.org/release/${target}`;
  const lookup = vi.fn();
  DataChangeEventSource.instances = [];
  vi.stubGlobal("EventSource", DataChangeEventSource);
  let reread: Promise<void> | undefined;
  let unavailable = false;
  let confirmed = false;
  const requests: unknown[] = [];
  installReleaseHandlers(release(false));
  server.use(
    http.get("*/api/library/releases/:releaseId", async () => {
      await reread;
      if (unavailable) return new HttpResponse(null, { status: 503 });
      return HttpResponse.json({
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
      });
    }),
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
        if (requests.length === 2) return HttpResponse.error();
        confirmed = true;
        return new HttpResponse(null, { status: 204 });
      },
    ),
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(releaseScreenTree(releaseID, undefined, client));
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
  const retryButton = { name: "Retry confirmation" };
  await screen.findByRole("button", retryButton);
  expect(screen.getByText(/The result is unknown/)).toBeVisible();
  expect(screen.getByRole("button", { name: "Load release" })).toBeDisabled();
  expect(
    screen.getByRole("button", { name: "Preview replacement" }),
  ).toBeDisabled();
  expect(requests).toHaveLength(2);
  expect(confirmed).toBe(false);
  let finishReleaseRead!: () => void;
  reread = new Promise<void>((resolve) => {
    finishReleaseRead = resolve;
  });
  onTestFinished(() => finishReleaseRead());
  const stream = DataChangeEventSource.instances[0];
  const refresh = () =>
    stream.dispatchEvent(
      new MessageEvent("data-changed", {
        data: JSON.stringify({ scope: "all" }),
      }),
    );
  refresh();
  await waitFor(() => expect(selector).toBeDisabled());
  expect(screen.queryByRole("button", retryButton)).toBeNull();
  finishReleaseRead();
  await screen.findByRole("button", retryButton);
  unavailable = true;
  refresh();
  await waitFor(() =>
    expect(screen.queryByLabelText(/MusicBrainz release MBID/)).toBeNull(),
  );
  expect(screen.queryByRole("button", retryButton)).toBeNull();
  expect(screen.queryByRole("button", { name: "Rematch release" })).toBeNull();
  expect(requests).toHaveLength(2);
  unavailable = false;
  refresh();
  fireEvent.click(
    await screen.findByRole("button", { name: "Rematch release" }),
  );
  const retryConfirmation = await screen.findByRole("button", retryButton);
  expect(screen.getByLabelText("MusicBrainz release MBID or URL")).toHaveValue(
    `  ${selected}  `,
  );
  expect(screen.getByRole("combobox", { name: /Position One/ })).toHaveValue(
    "target-track",
  );
  expect(requests).toHaveLength(2);
  fireEvent.click(retryConfirmation);
  await waitFor(() => expect(confirmed).toBe(true));
  expect(requests).toHaveLength(3);
  expect(requests[2]).toStrictEqual(requests[1]);
  expect(requests[1]).toEqual(
    expect.objectContaining({
      old_mbid: old,
      target_mbid: target,
      preview_digest: "x".repeat(64),
      request_id: expect.any(String),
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

  const provider = "local";
  const before = {
    provider,
    provider_release_id: old,
    provider_track_id: target,
  };
  const after = {
    provider,
    provider_release_id: editionId,
    provider_track_id: providerTrack,
  };
  const key = { namespace: "musicbrainz", id: recording };
  const row = { medium: 2, position: 1, title: publishedTrack.title };
  const plan: CatalogMatchCandidate = {
    provider,
    edition_id: editionId,
    release_id: publishedId,
    before_edition: old,
    threshold: 0.8,
    album_pinned: false,
    needs_approval: true,
    blockers: [],
    targets: [
      {
        ...row,
        displayed_number: "1",
        provider_track_id: providerTrack,
        recording: key,
      },
    ],
    positions: [
      {
        ...row,
        position_id: position,
        recording_id: recording,
        relative_path,
        published: true,
        before,
        after,
        current: before,
        album: null,
        pin: before,
        assignment_before: "manual",
        assignment_after: "manual",
        explicit: false,
        current_recording: key,
        proposed_recording: key,
        comparison: "same",
        recording_bound: false,
        pending: false,
        pending_proven: false,
        pending_source: null,
        origin_unknown: false,
        score: 1,
        weak: false,
        needs_approval: true,
        effects: { file: "unchanged", path: "unchanged", tags: "unchanged" },
      },
    ],
  };
  const token = "b".repeat(64);
  const pages = vi.fn();
  const drafts = vi.fn();
  const previews = vi.fn();
  const writes = vi.fn();
  const receiptReads = vi.fn();
  let finishConfirm!: () => void;
  const confirming = new Promise<void>((resolve) => {
    finishConfirm = resolve;
  });
  const saved = vi.fn<() => Promise<void>>().mockResolvedValue(undefined);
  server.use(
    http.post<never, CatalogMatchSearch>(
      `${catalogPath}/search`,
      async ({ request }) => {
        const { offset, limit } = await request.json();
        pages(offset);
        return HttpResponse.json({
          page: {
            provider,
            offset,
            limit,
            total: 2,
            items: [{ id: offset ? editionId : old, title: "Edition" }],
          },
        });
      },
    ),
    http.post(`${catalogPath}/lookup`, () =>
      HttpResponse.json({
        edition: { provider, id: editionId, edition_id: editionId },
      }),
    ),
    http.post(`${catalogPath}/candidate`, async ({ request }) => {
      drafts(await request.json());
      return HttpResponse.json(plan);
    }),
    http.post(`${catalogPath}/preview`, async ({ request }) => {
      previews(await request.json());
      return HttpResponse.json({
        ...plan,
        token,
        release_id: previews.mock.calls.length === 1 ? old : publishedId,
        positions: [{ ...plan.positions[0], explicit: true }],
      });
    }),
    http.post<never, CatalogMatchConfirmInputBody>(
      `${catalogPath}/confirm`,
      async ({ request }) => {
        const body = await request.json();
        writes(body);
        if (writes.mock.calls.length === 1)
          return HttpResponse.json(
            { detail: "catalog_match_busy" },
            { status: 409 },
          );
        if (writes.mock.calls.length === 2)
          return HttpResponse.json(
            { detail: "catalog_match_unavailable" },
            { status: 503 },
          );
        if (writes.mock.calls.length === 3)
          return HttpResponse.json(
            { detail: "catalog_match_confirm_busy" },
            { status: 503 },
          );
        await confirming;
        return HttpResponse.json({
          request_id: body.request_id,
          release_id: publishedId,
          token,
          changed: 1,
          new_manual: 0,
        });
      },
    ),
    http.get(`${catalogPath}/receipts/:id`, ({ params }) => {
      receiptReads(params.id);
      return new HttpResponse(null, { status: 404 });
    }),
  );
  const { result, rerender } = renderHook(
    (positionId: string | undefined) =>
      useCatalogMatch({
        positionId,
        release: publishedRelease,
        locale: "en",
        onConfirmed: saved,
      }),
    {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );
  const match = (): ReleaseRematchModel => {
    if (!result.current.model) throw new Error("Missing catalog match");
    return result.current.model;
  };
  const policies = api.getGetCatalogPoliciesQueryKey();
  const enabled = ["local", "musicbrainz"];
  await waitFor(() => expect(match().search?.catalogs).toEqual(enabled));
  expect(match().search).toMatchObject({ catalog: "", limit: "10" });
  const original = client.getQueryData(policies);
  async function enableLocal(on: boolean) {
    act(() => {
      client.setQueryData(
        policies,
        on
          ? original
          : {
              status: 200,
              data: [{ code: "musicbrainz", enabled: true, priority: 10 }],
            },
      );
    });
    await waitFor(() =>
      expect(match().search?.catalogs).toEqual(on ? enabled : ["musicbrainz"]),
    );
  }
  act(() => {
    client.setQueryData(policies, {
      status: 200,
      data: [
        { code: "local", enabled: true, priority: 20 },
        { code: "musicbrainz", enabled: false, priority: 10 },
      ],
    });
  });
  await waitFor(() => expect(match().search?.catalogs).toEqual(["local"]));
  act(() => match().search?.onCatalogChange?.("musicbrainz"));
  expect(match().search?.catalog).toBe("");
  expect(match().directLookupDisabled).toBe(true);
  act(() => match().search?.onCatalogChange?.(provider));
  act(() => match().search?.onQueryChange("Edition"));
  act(() => match().search?.onLimitChange("1"));
  act(() => match().search?.onSearch());
  await waitFor(() => expect(match().search?.results?.items[0].id).toBe(old));
  act(() => match().search?.onNext());
  await waitFor(() => expect(match().search?.offset).toBe(1));
  act(() => match().search?.onNext());
  expect(pages.mock.calls).toEqual([[0], [1]]);
  act(() => {
    client.setQueryData(policies, original);
  });
  await waitFor(() => expect(match().search?.catalogs).toEqual(enabled));

  // The same key exists in both catalogs. Returning to the first page
  // creates a new search, even though its card is identical.
  const searches = [1, 2, 3, 4, 5, 6].map(
    (n) => `30000000-0000-4000-8000-00000000000${n}`,
  );
  let releaseLocal!: () => void;
  const localGate = new Promise<void>((resolve) => {
    releaseLocal = resolve;
  });
  const originalSearch = api.searchCatalogMatch;
  const windows = vi
    .spyOn(api, "searchCatalogMatch")
    .mockImplementation(async (...args) => {
      const response = await originalSearch(...args);
      if (args[1].provider === "local") await localGate;
      return response;
    });
  onTestFinished(() => windows.mockRestore());
  const selections = vi.fn();
  const reads = vi.fn();
  let started = 0;
  let queued = true;
  let stale = false;
  server.use(
    http.post<never, CatalogMatchSearch>(
      `${catalogPath}/search`,
      async ({ request }) => {
        const { provider, offset, limit } = await request.json();
        if (provider === "musicbrainz")
          return HttpResponse.json(
            { operation_id: searches[started++] },
            { status: 202 },
          );
        return HttpResponse.json({
          page: {
            provider,
            offset,
            limit,
            total: 1,
            items: offset ? [] : [{ id: editionId, title: "Edition" }],
          },
        });
      },
    ),
    http.get("/api/operations/:id", ({ params }) => {
      const pending = queued && params.id === searches[3];
      if (pending) queued = false;
      return HttpResponse.json({
        id: params.id,
        kind:
          params.id === lookupId
            ? "provider_release_lookup"
            : "provider_release_search",
        state: pending ? "queued" : "succeeded",
      });
    }),
    http.get(`${catalogPath}/search/:id`, ({ params }) => {
      reads(params.id);
      if (params.id === searches[1]) {
        if (stale)
          return HttpResponse.json(
            { detail: "catalog_match_stale" },
            { status: 409 },
          );
        stale = true;
        return new HttpResponse(null, { status: 503 });
      }
      return params.id === searches[2]
        ? new HttpResponse(null, { status: 503 })
        : HttpResponse.json({
            provider: "musicbrainz",
            offset: 0,
            limit: params.id === searches[0] ? 2 : 1,
            total: 3,
            items: [
              { id: editionId, title: "External" },
              { id: target, title: "Next edition" },
            ].slice(0, params.id === searches[0] ? 2 : 1),
          });
    }),
    http.post(`${catalogPath}/lookup`, async ({ request }) => {
      const body = await request.json();
      selections(body);
      if (selections.mock.calls.length === 1)
        return HttpResponse.json({ operation_id: lookupId }, { status: 202 });
      return HttpResponse.json({
        edition: { provider, id: editionId, edition_id: editionId },
      });
    }),
    http.get(
      `${catalogPath}/lookup/${lookupId}`,
      () => new HttpResponse(null, { status: 503 }),
    ),
  );
  act(() => match().search?.onCatalogChange?.(""));
  act(() => match().search?.onLimitChange("2"));
  act(() => match().search?.onSearch());
  expect(windows.mock.calls.map(([, body]) => body.provider)).toEqual(enabled);
  releaseLocal();
  await waitFor(() => expect(match().search?.results?.count).toBe(4));
  expect(match().search?.results?.items).toHaveLength(2);
  const firstPage = match().search;
  act(() => match().search?.onNext());
  await waitFor(() =>
    expect(match().search?.errors?.[0]?.id).toBe("musicbrainz"),
  );
  expect(match().search).toMatchObject({
    offset: 2,
    results: { count: 1, items: [] },
  });
  act(() => match().search?.errors?.[0]?.onRetry?.());
  await waitFor(() => expect(match().busy).toBe(false));
  expect(reads.mock.calls).toEqual([
    [searches[0]],
    [searches[1]],
    [searches[1]],
  ]);
  // The repeated GET returned stale. Only MB must restart, at the same offset.
  act(() => match().search?.errors?.[0]?.onRetry?.());
  await waitFor(() => expect(match().busy).toBe(false));
  expect(reads).toHaveBeenLastCalledWith(searches[2]);
  expect(match().search?.errors?.[0]?.id).toBe("musicbrainz");
  act(() => match().search?.onPrevious());
  await waitFor(() =>
    expect(match().search?.operation?.operation_id).toBe(searches[3]),
  );
  act(() => match().search?.operation?.read(searches[2]));
  expect(match().busy).toBe(false);
  act(() => match().search?.operation?.read(searches[3]));
  await waitFor(() => expect(match().search?.results?.count).toBe(4));
  expect(match().search?.results?.items.map((item) => item.provider)).toEqual(
    enabled,
  );
  expect(
    windows.mock.calls.map(([, body]) => [
      body.provider,
      body.offset,
      body.limit,
    ]),
  ).toEqual([
    ["local", 0, 2],
    ["musicbrainz", 0, 2],
    ["local", 2, 2],
    ["musicbrainz", 1, 2],
    ["musicbrainz", 1, 2],
    ["local", 0, 2],
    ["musicbrainz", 0, 1],
  ]);
  const external = { provider: "musicbrainz", id: editionId };
  act(() => firstPage?.onSelectItem(external));
  act(() => match().search?.onSelectItem(external));
  await waitFor(() => expect(match().error).toBeTruthy());
  expect(selections.mock.calls).toEqual([
    [
      {
        provider: "musicbrainz",
        selected: editionId,
        search_operation_id: searches[3],
      },
    ],
  ]);
  expect(match().search?.errors).toEqual([]);

  // The speculative search was admitted and is reading its page when
  // Local changes. Cancel the read before issuing the corrected search.
  let reading!: () => void;
  const readStarted = new Promise<void>((resolve) => {
    reading = resolve;
  });
  let finishRead!: () => void;
  const readGate = new Promise<void>((resolve) => {
    finishRead = resolve;
  });
  let cancelled = false;
  const oldRead = vi
    .spyOn(api, "getCatalogMatchSearch")
    .mockImplementationOnce(async (_release, _id, options) => {
      options?.signal?.addEventListener("abort", () => {
        cancelled = true;
      });
      reading();
      await readGate;
      return { status: 503 as const, data: {}, headers: new Headers() };
    });
  onTestFinished(() => oldRead.mockRestore());
  const replacement = vi.fn();
  windows
    .mockImplementationOnce(async (...args) => {
      const result = await originalSearch(...args);
      await readStarted;
      if (result.status === 200 && result.data.page) result.data.page.total = 0;
      return result;
    })
    .mockImplementationOnce(originalSearch)
    .mockImplementationOnce(originalSearch)
    .mockImplementationOnce((...args) => {
      replacement(cancelled, args[1]);
      return originalSearch(...args);
    });
  act(() => match().search?.onNext());
  await waitFor(() => expect(match().search?.results?.count).toBe(4));
  expect(oldRead.mock.calls[0][1]).toBe(searches[4]);
  expect(replacement).toHaveBeenCalledWith(
    true,
    expect.objectContaining({ provider: "musicbrainz", offset: 0, limit: 1 }),
  );
  await act(async () => {
    finishRead();
    await oldRead.mock.results[0].value;
  });
  expect(match().search?.errors).toEqual([]);
  expect(match().search?.offset).toBe(0);
  act(() => match().search?.onSelectItem({ provider, id: editionId }));
  await waitFor(() =>
    expect(match().positions?.[0].selectedTargetId).toBe(providerTrack),
  );
  expect(selections).toHaveBeenLastCalledWith({
    provider,
    selected: editionId,
  });
  expect(match().editions).toEqual([
    { id: editionId, edition: expect.objectContaining({ title: "Edition" }) },
  ]);
  expect(match().threshold).toBe(80);
  expect(match().positions?.[0].needsApproval).toBe(false);
  act(() => match().onSelect(position, ""));
  act(() => match().onLoad());
  await waitFor(() => expect(match().busy).toBe(false));
  expect(match().positions?.[0].selectedTargetId).toBeUndefined();
  expect(match().stale).toBe(false);
  act(() => match().onSelect(position, providerTrack));
  act(() => match().onLoad());
  await waitFor(() => expect(match().busy).toBe(false));
  const draft = {
    provider,
    edition_id: editionId,
    pairs: [
      {
        position_id: position,
        provider_track_id: providerTrack,
        explicit: true,
      },
    ],
  };
  expect(drafts).toHaveBeenLastCalledWith(draft);
  act(() => match().onPreview());
  await waitFor(() => expect(match().error).toBeTruthy());
  expect(match().preview).toBeNull();
  act(() => match().onLoad());
  await waitFor(() => expect(match().stale).toBe(false));
  act(() => match().onPreview());
  await waitFor(() => expect(match().manual?.accepted).toBe(false));
  expect(previews).toHaveBeenLastCalledWith(draft);
  expect(match().preview).toMatchObject({
    changes: [position],
    pairs: [
      {
        album: null,
        after: providerTrack,
        needsApproval: false,
        pin: expect.stringContaining(target),
        comparison: "same",
        recordingBound: false,
      },
    ],
  });
  act(() => match().onConfirm());
  act(() => match().manual?.change(true));
  const approved = match();
  expect(approved.manual?.accepted).toBe(true);
  await enableLocal(false);
  expect(match().stale).toBe(true);
  expect(match().preview).toBeNull();
  expect(match().manual).toBeUndefined();
  expect(match().positions?.[0].selectedTargetId).toBe(providerTrack);
  const disabledView = render(<ReleaseRematchView {...match()} />);
  fireEvent.click(screen.getByRole("button", { name: "Rematch release" }));
  expect(
    screen.getByRole("button", { name: "Refresh mapping" }),
  ).toBeDisabled();
  expect(screen.getByText(/Local is disabled/)).toBeVisible();
  disabledView.rerender(<ReleaseRematchView {...match()} locale="ru" />);
  expect(
    screen.getByRole("button", { name: "Обновить расстановку" }),
  ).toBeDisabled();
  expect(screen.getByText(/Каталог Local отключён/)).toBeVisible();
  disabledView.unmount();
  act(() => approved.onConfirm());
  act(() => match().onLoad());
  expect(match().busy).toBe(false);
  await enableLocal(true);
  expect(match().stale).toBe(true);
  expect(match().disabledDraftCatalog).toBeUndefined();

  const candidate = api.getCatalogMatchCandidate;
  let received!: () => void;
  const responseReady = new Promise<void>((resolve) => {
    received = resolve;
  });
  let finishLoad!: () => void;
  const held = new Promise<void>((resolve) => {
    finishLoad = resolve;
  });
  const reload = vi
    .spyOn(api, "getCatalogMatchCandidate")
    .mockImplementationOnce(async (...args) => {
      const response = await candidate(...args);
      received();
      await held;
      return response;
    });
  onTestFinished(() => reload.mockRestore());
  const beforeLoad = drafts.mock.calls.length;
  act(() => match().onLoad());
  await responseReady;
  expect(drafts).toHaveBeenCalledTimes(beforeLoad + 1);
  await enableLocal(false);
  await enableLocal(true);
  await act(async () => {
    finishLoad();
    await reload.mock.results[0].value;
  });
  expect(match().stale).toBe(true);
  expect(match().positions?.[0].selectedTargetId).toBe(providerTrack);
  expect(match().manual).toBeUndefined();
  act(() => match().onLoad());
  await waitFor(() => expect(match().stale).toBe(false));
  expect(drafts).toHaveBeenLastCalledWith(draft);

  // A response already read from the network can arrive after re-enabling.
  const preview = api.previewCatalogMatch;
  let finishPreview!: () => void;
  const delayed = new Promise<void>((resolve) => {
    finishPreview = resolve;
  });
  const ready = vi.fn();
  const late = vi
    .spyOn(api, "previewCatalogMatch")
    .mockImplementationOnce(async (...args) => {
      const response = await preview(...args);
      ready();
      await delayed;
      return response;
    });
  onTestFinished(() => late.mockRestore());
  act(() => match().onPreview());
  await waitFor(() => expect(ready).toHaveBeenCalledOnce());
  await enableLocal(false);
  await enableLocal(true);
  await act(async () => {
    finishPreview();
    await late.mock.results[0].value;
  });
  expect(match().preview).toBeNull();
  expect(match().stale).toBe(true);
  expect(writes).not.toHaveBeenCalled();
  act(() => match().onLoad());
  await waitFor(() => expect(match().stale).toBe(false));
  act(() => match().onPreview());
  await waitFor(() => expect(match().manual?.accepted).toBe(false));
  const catalogView = render(<ReleaseRematchView {...match()} />);
  fireEvent.click(screen.getByRole("button", { name: "Rematch release" }));
  const confirmMatch = { name: "Confirm replacement" };
  expect(screen.getByRole("button", confirmMatch)).toBeDisabled();
  fireEvent.click(screen.getByRole("checkbox", { name: /manual matches/ }));
  catalogView.rerender(<ReleaseRematchView {...match()} />);
  fireEvent.click(screen.getByRole("button", confirmMatch));
  catalogView.unmount();
  await waitFor(() => expect(match().receipt?.status).toBe("rejected"));
  expect(match().stale).toBe(true);
  expect(saved).not.toHaveBeenCalled();
  act(() => match().onLoad());
  await waitFor(() => expect(match().stale).toBe(false));
  act(() => match().onPreview());
  await waitFor(() => expect(match().manual?.accepted).toBe(false));
  expect(previews).toHaveBeenLastCalledWith(draft);
  act(() => match().manual?.change(true));
  act(() => match().onConfirm());
  await waitFor(() => expect(match().receipt?.status).toBe("rejected"));
  act(() => match().onLoad());
  await waitFor(() => expect(match().stale).toBe(false));
  act(() => match().onPreview());
  await waitFor(() => expect(match().manual?.accepted).toBe(false));
  act(() => match().manual?.change(true));
  act(() => match().onConfirm());
  await waitFor(() =>
    expect(match().receipt).toEqual({ status: "rejected", reason: "busy" }),
  );
  expect(match().stale).toBe(false);
  expect(match().preview).toBeNull();
  expect(sessionStorage.getItem(`catalog-match:${publishedId}`)).toBeNull();
  const refused = render(<ReleaseRematchView {...match()} locale="ru" />);
  expect(screen.getByText(/Данные временно заняты/)).toBeVisible();
  refused.unmount();
  act(() => match().onPreview());
  await waitFor(() => expect(match().manual?.accepted).toBe(false));
  expect(previews).toHaveBeenLastCalledWith(draft);
  expect(writes).toHaveBeenCalledTimes(3);
  act(() => match().manual?.change(true));
  act(() => match().onConfirm());
  await waitFor(() => expect(writes).toHaveBeenCalledTimes(4));
  const id = writes.mock.calls[3][0].request_id;
  await enableLocal(false);
  expect(match().receipt).toMatchObject({ status: "unknown", id });
  expect(sessionStorage.getItem(`catalog-match:${publishedId}`)).toContain(id);
  expect(match().busy).toBe(true);
  rerender(position);
  await waitFor(() =>
    expect(match().receipt).toMatchObject({ notFound: true }),
  );
  expect(receiptReads).toHaveBeenCalledExactlyOnceWith(id);
  finishConfirm();
  await waitFor(() => expect(saved).toHaveBeenCalledOnce());
  expect(writes).toHaveBeenCalledTimes(4);
  for (const [body] of writes.mock.calls)
    expect(body).toEqual({
      ...draft,
      token,
      request_id: expect.any(String),
      accept_manual: true,
    });
  expect(writes.mock.calls[0][0].request_id).not.toBe(
    writes.mock.calls[1][0].request_id,
  );
  expect(match().receipt).toMatchObject({
    status: "saved",
    changed: 1,
    new_manual: 0,
  });
});

it("reports fresh MusicBrainz data and recovers a pending catalog refresh without replay", async () => {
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

  const mbid = "20000000-0000-4000-8000-000000000001";
  const operationId = "20000000-0000-4000-8000-000000000002";
  const other = {
    mbid: "20000000-0000-4000-8000-000000000003",
    edition_id: "20000000-0000-4000-8000-000000000004",
    lookupId: "20000000-0000-4000-8000-000000000005",
  };
  const storageKey = `catalog-match-refresh:${publishedId}`;
  const tokens = ["a", "b", "c", "d"].map((value) => value.repeat(64));
  let action: "standard" | "accepted" = "standard";
  let storedAtPost: string | null = null;
  let permissions = 0;
  const otherPermission = vi.fn();
  const posts = vi.fn();
  const reads = vi.fn();
  const refreshed = vi.fn<() => Promise<void>>().mockResolvedValue(undefined);
  server.use(
    http.post(`${catalogPath}/lookup`, async ({ request }) => {
      const { selected } = (await request.json()) as { selected: string };
      return HttpResponse.json(
        { operation_id: selected === other.mbid ? other.lookupId : lookupId },
        { status: 202 },
      );
    }),
    http.get("/api/operations/:id", ({ params }) =>
      HttpResponse.json({
        id: params.id,
        kind: "provider_release_lookup",
        state: "succeeded",
        stage: "refresh_required",
        bytes_completed: 0,
        created_at: validatedAt,
        updated_at: validatedAt,
      }),
    ),
    http.get(`${catalogPath}/lookup/${other.lookupId}/refresh`, () => {
      otherPermission();
      return HttpResponse.json({
        action: "standard",
        reason: "live_binding",
        edition_id: other.edition_id,
        mbid: other.mbid,
        refresh_token: "e".repeat(64),
      });
    }),
    http.get(`${catalogPath}/lookup/${lookupId}/refresh`, () =>
      HttpResponse.json({
        action,
        reason: action === "standard" ? "live_binding" : "accepted_map",
        edition_id: editionId,
        mbid,
        refresh_token: tokens[permissions++],
      }),
    ),
    http.post<never, CatalogMatchRefreshRequest>(
      `${catalogPath}/refresh`,
      async ({ request }) => {
        storedAtPost = sessionStorage.getItem(storageKey);
        posts(await request.json());
        if (posts.mock.calls.length === 1)
          return HttpResponse.json(
            { detail: "catalog_match_busy" },
            { status: 409 },
          );
        if (posts.mock.calls.length === 2)
          return HttpResponse.json(
            { detail: "catalog_match_stale" },
            { status: 409 },
          );
        if (action === "accepted") return HttpResponse.error();
        return HttpResponse.json(
          { operation_id: operationId },
          { status: 202 },
        );
      },
    ),
    http.get(`${catalogPath}/refresh/:id`, ({ params }) => {
      reads(params.id);
      const attempt = reads.mock.calls.length;
      if (attempt === 1 || attempt === 3)
        return HttpResponse.json({ detail: "Unavailable" }, { status: 503 });
      if (attempt === 2)
        return HttpResponse.json({ detail: "Not found" }, { status: 404 });
      const pending = attempt === 4;
      return HttpResponse.json({
        request_id: params.id,
        lookup_operation_id: lookupId,
        edition_id: editionId,
        mbid,
        operation_id: attempt === 5 ? mbid : operationId,
        result: pending ? "pending" : "preview_required",
        response_saved: !pending,
        state: pending ? "running" : "succeeded",
        stage: pending ? "lookup" : "complete",
      });
    }),
  );
  const mount = (useMatch: typeof useCatalogMatch) =>
    renderHook(
      (positionId: string | undefined) =>
        useMatch({
          release: publishedRelease,
          positionId,
          locale: "en",
          onConfirmed: refreshed,
        }).model,
      {
        wrapper: ({ children }) => (
          <QueryClientProvider client={client}>{children}</QueryClientProvider>
        ),
      },
    );
  vi.resetModules();
  let hook = mount((await import("./useCatalogMatch")).useCatalogMatch);
  const reload = async () => {
    hook.unmount();
    vi.resetModules();
    hook = mount((await import("./useCatalogMatch")).useCatalogMatch);
  };
  const refresh = () => hook.result.current?.refresh;
  await waitFor(() =>
    expect(hook.result.current?.search?.catalogs).toContain("musicbrainz"),
  );
  act(() => hook.result.current?.onCandidateChange(mbid));
  act(() => hook.result.current?.onLoad());
  await waitFor(() => expect(refresh()?.action).toBe("standard"));
  expect(refresh()?.reason).toBeUndefined();
  act(() => refresh()?.onRefresh?.());
  await waitFor(() => expect(refresh()?.retry).toBe(true));
  expect(hook.result.current?.error).toMatch(/already in progress/);
  expect(refresh()?.onRefresh).toBeDefined();
  expect(permissions).toBe(2);
  expect(posts).toHaveBeenCalledOnce();
  act(() => refresh()?.onRefresh?.());
  await waitFor(() => expect(hook.result.current?.busy).toBe(false));
  expect(permissions).toBe(3);
  expect(posts).toHaveBeenCalledTimes(2);
  expect(reads).not.toHaveBeenCalled();
  expect(sessionStorage.getItem(storageKey)).toBeNull();
  for (const kind of ["standard", "accepted"] as const) {
    action = kind;
    if (kind === "accepted") {
      act(() => hook.result.current?.onCandidateChange(mbid));
      act(() => hook.result.current?.onLoad());
      await waitFor(() => expect(refresh()?.action).toBe("accepted"));
    }
    reads.mockClear();
    refreshed.mockClear();
    act(() => refresh()?.onRefresh?.());
    await waitFor(() => expect(hook.result.current?.error).toBeTruthy());
    const requestId =
      posts.mock.calls[posts.mock.calls.length - 1][0].request_id;
    expect(isUuid(requestId)).toBe(true);
    const expected = {
      releaseId: publishedId,
      requestId,
      lookupId,
      editionId,
      mbid,
      action,
    };
    expect(JSON.parse(storedAtPost ?? "null")).toEqual(expected);
    expect(posts).toHaveBeenLastCalledWith({
      request_id: requestId,
      lookup_operation_id: lookupId,
      refresh_token: tokens[permissions - 1],
    });
    if (kind === "standard") {
      const stored = sessionStorage.getItem(storageKey);
      sessionStorage.setItem(
        storageKey,
        JSON.stringify({ ...expected, releaseId: recording }),
      );
      await reload();
      expect(refresh()).toBeUndefined();
      expect(hook.result.current?.busy).toBe(false);
      sessionStorage.setItem(storageKey, stored ?? "null");
    }
    await reload();
    await waitFor(() =>
      expect(refresh()?.receipt).toMatchObject({
        status: "unknown",
        id: requestId,
        notFound: true,
      }),
    );
    expect(refresh()?.action).toBe(kind);
    expect(refresh()?.onRefresh).toBeUndefined();
    expect(JSON.parse(sessionStorage.getItem(storageKey) ?? "null")).toEqual(
      kind === "standard" ? { ...expected, operationId } : expected,
    );
    if (kind === "accepted") {
      const old = refresh()?.receipt;
      act(() => hook.result.current?.onCandidateChange(other.mbid));
      act(() => hook.result.current?.onLoad());
      await waitFor(() => expect(refresh()?.mbid).toBe(other.mbid));
      if (old?.status === "unknown") act(() => old.read(requestId));
      expect(hook.result.current?.busy).toBe(false);
      for (const attempt of [3, 4, 5, 6]) {
        expect(refresh()?.onRefresh).toBeUndefined();
        const previous = refresh()?.receipt;
        expect(previous).toMatchObject({ status: "unknown", id: requestId });
        if (previous?.status !== "unknown")
          throw new Error("Missing previous refresh");
        act(() => previous.read(other.lookupId));
        expect(hook.result.current?.busy).toBe(false);
        act(() => previous.read(requestId));
        await waitFor(() => expect(hook.result.current?.busy).toBe(false));
        expect(reads).toHaveBeenCalledTimes(attempt);
        expect(otherPermission).toHaveBeenCalledTimes(attempt === 6 ? 2 : 1);
        expect(hook.result.current?.candidate).toBe(other.mbid);
        expect(refresh()).toMatchObject({
          mbid: other.mbid,
          editionId: other.edition_id,
          action: "standard",
          refreshed: false,
        });
        expect(refresh()?.operation).toBeUndefined();
        if (attempt < 6) {
          expect(refreshed).not.toHaveBeenCalled();
          expect(
            JSON.parse(sessionStorage.getItem(storageKey) ?? "null"),
          ).toEqual(attempt === 3 ? expected : { ...expected, operationId });
        }
      }
      expect(refresh()?.receipt).toBeUndefined();
      expect(refresh()?.onRefresh).toBeDefined();
    } else {
      hook.rerender(undefined);
      expect(hook.result.current?.busy).toBe(false);
      expect(reads).toHaveBeenCalledTimes(2);
      hook.rerender(positionID);
      await waitFor(() => expect(hook.result.current?.busy).toBe(false));
      expect(reads).toHaveBeenCalledTimes(3);
      const receipt = refresh()?.receipt;
      expect(receipt?.status).toBe("unknown");
      if (receipt?.status === "unknown") act(() => receipt.read(requestId));
      await waitFor(() =>
        expect(refresh()?.operation).toMatchObject({
          operationId,
          requestId,
          result: "pending",
        }),
      );
      act(() => refresh()?.operation?.read?.(mbid));
      expect(hook.result.current?.busy).toBe(false);
      act(() => refresh()?.operation?.read?.(requestId));
      await waitFor(() => expect(hook.result.current?.error).toBeTruthy());
      expect(refreshed).not.toHaveBeenCalled();
      expect(JSON.parse(sessionStorage.getItem(storageKey) ?? "null")).toEqual({
        ...expected,
        operationId,
      });
      await reload();
      await waitFor(() => expect(refresh()?.refreshed).toBe(true));
    }
    expect(refreshed).toHaveBeenCalledOnce();
    expect(sessionStorage.getItem(storageKey)).toBeNull();
    expect(reads.mock.calls).toEqual(Array(6).fill([requestId]));
  }
  expect(new Set(posts.mock.calls.map(([body]) => body.request_id)).size).toBe(
    4,
  );
  expect(posts.mock.calls.map(([body]) => body.refresh_token)).toEqual(tokens);
  expect(posts).toHaveBeenCalledTimes(4);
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
      // Another user links and pins the second track before our first confirmation.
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

function metadataSourceScenario(
  mode: "track" | "album",
  onTestFinished: (cleanup: () => void) => void,
) {
  confirmPublication.mockClear();
  DataChangeEventSource.instances = [];
  vi.stubGlobal("EventSource", DataChangeEventSource);
  const host = vi.spyOn(sourceHost, "useMetadataSource");
  onTestFinished(() => host.mockRestore());
  const model = (): MetadataSourceData => {
    const result = host.mock.results.at(-1);
    if (result?.type !== "return" || !result.value || "retry" in result.value)
      throw new Error("Missing metadata source");
    return result.value;
  };
  const preview = vi.spyOn(api, "previewMetadataSource");
  onTestFinished(() => preview.mockRestore());
  // Direct previews start synchronously. Wait for this request, not a
  // previous preview or an unrelated DOM mutation.
  const previewAfter = async (action: () => void) => {
    const next = preview.mock.calls.length;
    await act(async () => {
      action();
      await preview.mock.results[next].value;
    });
    expect(preview).toHaveBeenCalledTimes(next + 1);
  };
  const clickPreview = (button: HTMLElement) =>
    previewAfter(() => fireEvent.click(button));
  const detail = twoPositionRelease();
  installReleaseHandlers(detail);
  const writes = vi.fn();
  const read = vi.fn(() =>
    Promise.resolve(
      HttpResponse.json(
        sourceSnapshot(detail, mode === "album" ? 3 : writes.mock.calls.length),
      ),
    ),
  );
  const publish = vi.fn(() => new HttpResponse(null, { status: 204 }));
  const previews = vi.fn();
  const preparations = vi.fn();
  const receipts = vi.fn();
  const pinBody = {
    scope: "position",
    position_id: positionID,
    action: "pin",
    provider_release_id: savedEdition.provider_release_id,
  };
  const unpinBody = {
    scope: "position",
    position_id: positionID,
    action: "unpin",
  };
  const tokens = ["e", "f", "0", "1"].map((char) => char.repeat(64));
  const initial = "2".repeat(64);
  const failed = "4".repeat(64);
  const pinPreviews = [
    { token: initial, state: "needsPreparation", effect: "pending" },
    { token: "3".repeat(64), state: "preparing", effect: "pending" },
    { token: failed, state: "failed", effect: "keep" },
    { token: tokens[0], state: "found", effect: "replace" },
    { token: tokens[1], state: "disabled", effect: "keep" },
  ];
  const before = "old line\nsecond line";
  const after = "[00:01.00]new line\n[00:02.00]next line";
  const result = (index: number) => ({
    release_id: releaseID,
    request_id: writes.mock.calls[index]?.[0].request_id,
    token: tokens[index],
    queued: 1,
    source: sourceSnapshot(detail, index + 1),
  });
  const matching = vi.fn();
  let finishMatching!: () => void;
  const confirming = new Promise<void>((resolve) => {
    finishMatching = resolve;
  });
  let confirmed = false;
  const renewed = "c".repeat(64);
  const review = { fail: false };
  const reviewReads = vi.fn(() => {
    if (review.fail)
      return HttpResponse.json({ detail: "Read failed" }, { status: 503 });
    const pinned = writes.mock.calls.length === 2;
    return HttpResponse.json({
      ...detail,
      matching_review:
        pinned && confirmed
          ? undefined
          : {
              reason: "track_missing",
              token: pinned ? renewed : "b".repeat(64),
              position_ids: [positionID],
            },
    });
  });
  server.use(
    http.get(`/api/library/releases/${releaseID}`, reviewReads),
    http.post(
      `/api/library/releases/${releaseID}/matching-review`,
      async ({ request }) => {
        matching(await request.json());
        await confirming;
        confirmed = true;
        return new HttpResponse(null, { status: 204 });
      },
    ),
    http.get(editionPath, () =>
      HttpResponse.json({
        selected_provider_release_id: savedEdition.provider_release_id,
        editions: [savedEdition],
      }),
    ),
    http.get(sourcePath, read),
    http.post(`${sourcePath}/prepare-lyrics`, async ({ request }) => {
      preparations(await request.json());
      return HttpResponse.json({ queued: 1 }, { status: 202 });
    }),
    http.post<never, MetadataSourceCommand>(
      `${sourcePath}/preview`,
      async ({ request }) => {
        const body = await request.json();
        previews(body);
        const album = body.scope === "album";
        const pinning = body.action === "pin";
        const repeat = !album && pinning && writes.mock.calls.length === 2;
        const { token, state, effect } = album
          ? { token: tokens[3], state: "instrumental", effect: "remove" }
          : pinning
            ? pinPreviews[
                repeat ? pinPreviews.length - 1 : previews.mock.calls.length - 1
              ]
            : { token: tokens[2], state: "absent", effect: "none" };
        const target = album ? "new-position" : positionID;
        const selected = {
          provider: savedEdition.code,
          provider_release_id: savedEdition.provider_release_id,
          provider_track_id: providerTrack,
        };
        const empty = { effective: null, saved: null, pinned: false };
        const pinned = { effective: selected, saved: selected, pinned: true };
        const selection = {
          position_id: target,
          before: pinning && !repeat ? empty : pinned,
          after: album
            ? { effective: selected, saved: null, pinned: false }
            : pinning
              ? pinned
              : empty,
        };
        const albumKey = { ...selected, provider_track_id: nil };
        return HttpResponse.json({
          token,
          intent: {
            release_id: releaseID,
            position_id: body.position_id ?? nil,
            provider_release_id: body.provider_release_id ?? nil,
          },
          selection: album
            ? {
                position_id: nil,
                before: empty,
                after: { effective: albumKey, saved: albumKey, pinned: true },
              }
            : selection,
          hidden_album_changes: album
            ? [
                {
                  position_id: "position-2",
                  before: empty,
                  after: {
                    effective: { ...selected, provider_track_id: trackId },
                    saved: null,
                    pinned: false,
                  },
                },
              ]
            : null,
          affected: [selection],
          active_review: true,
          requires_full_projection: pinning,
          blockers: null,
          file_diff: pinning
            ? [
                {
                  position_id: target,
                  generation,
                  empty: false,
                  origin_unknown: true,
                  before_path: "old.flac",
                  after_path: "new.flac",
                  lyrics: { state, effect, retryable: state === "failed" },
                  tags: {
                    LABEL: { before: ["old", "second"], after: [] },
                    ARTIST: { before: null, after: ["one", "two"] },
                    ...(effect === "replace" || effect === "remove"
                      ? {
                          LYRICS: {
                            before: [before],
                            after: effect === "remove" ? [] : [after],
                          },
                        }
                      : {}),
                  },
                },
              ]
            : null,
        });
      },
    ),
    http.post(`${sourcePath}/confirm`, async ({ request }) => {
      writes(await request.json());
      if (writes.mock.calls.length === 1)
        return HttpResponse.json({ detail: "Changed" }, { status: 409 });
      if (writes.mock.calls.length === 2) return HttpResponse.error();
      return HttpResponse.json(result(2));
    }),
    http.get(`${sourcePath}/receipts/:id`, ({ params }) => {
      receipts(params.id);
      if (receipts.mock.calls.length === 1)
        return HttpResponse.json({ detail: "Not found" }, { status: 404 });
      return HttpResponse.json(result(1));
    }),
    http.post("/api/*", publish),
  );
  return {
    model,
    clickPreview,
    previewAfter,
    read,
    writes,
    previews,
    preparations,
    receipts,
    pinBody,
    unpinBody,
    tokens,
    initial,
    failed,
    pinPreviews,
    before,
    after,
    result,
    matching,
    finishMatching,
    renewed,
    review,
    reviewReads,
    publish,
    detail,
  };
}

it("keeps the track choice across a conflicting album snapshot and retries only on request", async ({
  onTestFinished,
}) => {
  const {
    model,
    clickPreview,
    previewAfter,
    read,
    writes,
    previews,
    preparations,
    receipts,
    pinBody,
    unpinBody,
    tokens,
    initial,
    failed,
    pinPreviews,
    before,
    after,
    result,
    matching,
    finishMatching,
    renewed,
    review,
    reviewReads,
    publish,
  } = metadataSourceScenario("track", onTestFinished);
  const pinDialog = () =>
    within(screen.getByRole("dialog", { name: "Pin metadata source" }));
  renderScreen(releaseID);
  expect(
    await screen.findByText(
      "No source selected. Linked catalogues are disabled.",
    ),
  ).toBeVisible();
  const linked = screen.getByText(/Linked editions · 1/);
  const section = linked.closest("section");
  if (!section) throw new Error("Missing metadata source section");
  const source = within(section);
  fireEvent.click(linked);
  expect(
    screen.getByText(/Catalogue disabled, saved data · Linked tracks: 1 of 2/),
  ).toBeVisible();
  fireEvent.click(source.getByRole("button", { name: "Add track pin" }));
  const search = "Title, disc or track number";
  const tracks = { name: /Unpinned tracks/ };
  fireEvent.change(screen.getByLabelText(search), {
    target: { value: "Position" },
  });
  const select = source.getByRole("combobox", tracks);
  fireEvent.change(select, { target: { value: "position-2" } });
  expect(openPinChoice(/No exact match for this track/)).toBeDisabled();
  fireEvent.change(select, { target: { value: positionID } });
  const pin = openPinChoice(/Stored edition · Catalogue disabled, saved data$/);
  expect(read).toHaveBeenCalledOnce();
  expect(writes).not.toHaveBeenCalled();
  await clickPreview(pin);
  expect(model().preview?.fullReplacement?.accepted).toBe(false);
  expect(previews).toHaveBeenCalledExactlyOnceWith(pinBody);
  expect(preparations).not.toHaveBeenCalled();
  expect(model().preview?.blocked).toBe(true);
  expect(model().preview?.rows[0]).toMatchObject({
    id: positionID,
    lyrics: { state: "needsPreparation", effect: "pending" },
    incomplete: false,
    originUnknown: true,
    path: { before: "old.flac", after: "new.flac" },
    change: {
      before: { effective: null, saved: null, pinned: false },
      after: { effective: { provider_track_id: providerTrack }, pinned: true },
    },
    tags: [
      { name: "LABEL", before: ["old", "second"], after: [], removed: true },
      { name: "ARTIST", before: null, after: ["one", "two"], removed: false },
    ],
  });
  act(() => model().preview?.fullReplacement?.change(true));
  act(() => model().preview?.confirm());
  act(() => model().preview?.prepareLyrics?.());
  await waitFor(() =>
    expect(model().preview?.rows[0].lyrics?.state).toBe("preparing"),
  );
  expect(preparations).toHaveBeenCalledExactlyOnceWith({
    ...pinBody,
    token: initial,
    retry: false,
  });
  expect(model().preview?.prepareLyrics).toBeUndefined();
  expect(model().preview?.fullReplacement?.accepted).toBe(false);
  expect(model().preview?.stale).toBe(false);
  await clickPreview(
    pinDialog().getByRole("button", { name: "Check lyrics status" }),
  );
  expect(model().preview?.rows[0].lyrics).toEqual({
    state: "failed",
    effect: "keep",
    retryable: true,
  });
  expect(preparations).toHaveBeenCalledOnce();
  act(() => model().preview?.fullReplacement?.change(true));
  const retryLyrics = model().preview?.prepareLyrics;
  act(() => retryLyrics?.());
  await waitFor(() =>
    expect(model().preview?.rows[0].lyrics?.state).toBe("found"),
  );
  expect(preparations).toHaveBeenLastCalledWith({
    ...pinBody,
    token: failed,
    retry: true,
  });
  expect(model().preview?.fullReplacement?.accepted).toBe(false);
  expect(model().preview?.rows[0].tags).toEqual([
    expect.objectContaining({ name: "LABEL", removed: true }),
    expect.objectContaining({ name: "ARTIST", before: null }),
    { name: "LYRICS", before: [before], after: [after], removed: false },
  ]);
  act(() => model().preview?.confirm());
  expect(writes).not.toHaveBeenCalled();
  act(() => model().preview?.fullReplacement?.change(true));
  act(() => model().preview?.confirm());
  await waitFor(() => expect(model().feedback).toBe("conflict"));
  expect(model().receipt).toEqual({ status: "rejected" });
  expect(model().preview?.stale).toBe(true);
  act(() => model().preview?.confirm());
  expect(writes).toHaveBeenCalledOnce();
  await waitFor(() => expect(model().album.busy).toBe(false));
  fireEvent.click(pinDialog().getByRole("button", { name: "Close" }));
  await source.findByRole("button", {
    name: "Remove pin · 2.2 · Position Two",
  });
  expect(screen.getByLabelText(search)).toHaveValue("Position");
  expect(source.getByRole("combobox", tracks)).toHaveValue(positionID);
  expect(screen.queryByRole("option", { name: /Position Two/ })).toBeNull();
  expect(pin).toBeVisible();
  await waitFor(() => expect(pin).toBeEnabled());
  expect(read).toHaveBeenCalledTimes(2);
  fireEvent.click(
    source.getByRole("button", { name: "Resume source selection" }),
  );
  await clickPreview(pinDialog().getByRole("button", { name: "Refresh" }));
  expect(model().preview?.stale).toBe(false);
  expect(model().preview?.rows[0].lyrics).toMatchObject({
    state: "disabled",
    effect: "keep",
  });
  expect(model().preview?.prepareLyrics).toBeUndefined();
  expect(model().preview?.blocked).toBe(false);
  expect(model().preview?.fullReplacement?.accepted).toBe(false);
  expect(writes).toHaveBeenCalledOnce();
  act(() => model().preview?.fullReplacement?.change(true));
  act(() => model().preview?.confirm());

  const retryReceipt = await source.findByRole("button", {
    name: "Read receipt",
  });
  const requestId = result(1).request_id;
  const storageKey = `metadata-source:${releaseID}`;
  expect(sessionStorage.getItem(storageKey)).toContain(requestId);
  expect(model().receipt).toMatchObject({
    status: "unknown",
    id: requestId,
    notFound: true,
  });
  expect(model().preview).toBeUndefined();
  expect(receipts).toHaveBeenCalledExactlyOnceWith(requestId);
  expect(writes).toHaveBeenCalledTimes(2);
  const reviewPanel = { name: "Review album matching" };
  expect(screen.queryByRole("region", reviewPanel)).toBeNull();
  act(() => retryLyrics?.());
  review.fail = true;
  fireEvent.click(retryReceipt);
  await waitFor(() => expect(model().review?.status).toBe("error"));
  const savedReceipt = {
    status: "saved",
    request_id: requestId,
    release_id: releaseID,
    token: tokens[1],
    queued: 1,
  };
  expect(model().receipt).toMatchObject(savedReceipt);
  expect(model()).not.toHaveProperty("updated");
  expect(model().receipt).not.toHaveProperty("updated");
  expect(screen.queryByRole("region", reviewPanel)).toBeNull();
  expect(receipts.mock.calls).toEqual([[requestId], [requestId]]);
  expect(sessionStorage.getItem(storageKey)).toBeNull();
  expect(screen.queryByRole("button", { name: "Read receipt" })).toBeNull();
  const remove = { name: "Remove pin · 1.1 · Position One" };
  const button = await source.findByRole("button", remove);
  await waitFor(() => expect(button).toBeEnabled());
  expect(model().feedback).toBe("saved");
  expect(screen.queryByLabelText(search)).toBeNull();
  const failedReview = model().review;
  if (failedReview?.status !== "error") throw new Error("Missing review retry");
  review.fail = false;
  act(() => failedReview.retry());
  expect(model().review?.status).toBe("loading");
  expect(screen.queryByRole("region", reviewPanel)).toBeNull();
  await waitFor(() => expect(model().review?.status).toBe("waiting"));
  expect(reviewReads).toHaveBeenCalledTimes(4);
  expect(read).toHaveBeenCalledTimes(3);
  expect(receipts).toHaveBeenCalledTimes(2);
  expect(writes).toHaveBeenCalledTimes(2);
  expect(matching).not.toHaveBeenCalled();
  fireEvent.click(source.getByRole("button", { name: "Go to album review" }));
  const panel = within(await screen.findByRole("region", reviewPanel));
  await panel.findByRole("combobox");
  fireEvent.click(panel.getByText("Confirm matching"));
  // A background read replaces the review object while the same token is in flight.
  await waitFor(() => expect(matching).toHaveBeenCalledOnce());
  await act(async () => {
    DataChangeEventSource.instances[0].dispatchEvent(new Event("open"));
  });
  await waitFor(() => expect(read).toHaveBeenCalledTimes(4));
  await waitFor(() => expect(model().album.busy).toBe(false));
  expect(model().review?.status).toBe("waiting");
  finishMatching();
  await waitFor(() => expect(model().review?.status).toBe("clear"));
  expect(matching).toHaveBeenCalledExactlyOnceWith({ token: renewed });
  expect(screen.queryByRole("region", reviewPanel)).toBeNull();
  expect(model().receipt).toMatchObject(savedReceipt);
  expect(writes).toHaveBeenCalledTimes(2);
  await waitFor(() => expect(read).toHaveBeenCalledTimes(5));
  await waitFor(() => expect(model().album.busy).toBe(false));
  await clickPreview(
    source.getByRole("button", { name: "Preview installation" }),
  );
  expect(model().preview?.installation).toBe(true);
  expect(model().preview?.rows[0].change).toMatchObject({
    before: { pinned: true },
    after: { pinned: true },
  });
  act(() => model().preview?.fullReplacement?.change(true));
  act(() => model().preview?.close());
  expect(model().preview).toBeUndefined();
  act(() => model().resume?.());
  expect(model().preview?.fullReplacement?.accepted).toBe(false);
  act(() => model().preview?.cancel());
  expect(model().receipt).toMatchObject(savedReceipt);
  const pinnedTrack = source
    .getByRole("button", remove)
    .closest("div")?.parentElement;
  if (!pinnedTrack) throw new Error("Missing pinned track");
  fireEvent.click(within(pinnedTrack).getByText("Change edition"));
  fireEvent.click(
    within(pinnedTrack).getByText(
      /Stored edition · Catalogue disabled, saved data$/,
    ),
  );
  const reviewPin = within(pinnedTrack).getByRole("button", {
    name: "Review pinning again",
  });
  await clickPreview(reviewPin);
  expect(model().preview?.pin).toBe(true);
  expect(writes).toHaveBeenCalledTimes(2);
  act(() => model().preview?.cancel());
  await clickPreview(source.getByRole("button", remove));
  expect(model().preview?.pin).toBe(false);
  expect(model().preview?.fullReplacement).toBeUndefined();
  expect(writes).toHaveBeenCalledTimes(2);
  act(() => model().preview?.confirm());
  // Avoid computing every button's accessible name while the pin is present.
  await waitFor(() => {
    const track = model().tracks.find((item) => item.id === positionID);
    if (track?.pinned) throw new Error("Track pin still present");
    expect(screen.queryByRole("button", remove)).toBeNull();
  });
  expect(previews.mock.calls).toEqual([
    ...pinPreviews.map(() => [pinBody]),
    [pinBody],
    [pinBody],
    [unpinBody],
  ]);
  expect(preparations).toHaveBeenCalledTimes(2);
  expect(writes.mock.calls).toEqual(
    [pinBody, pinBody, unpinBody].map((body, index) => [
      {
        ...body,
        request_id: expect.any(String),
        token: tokens[index],
        allow_full_projection: index < 2,
      },
    ]),
  );
  expect(new Set(writes.mock.calls.map(([body]) => body.request_id)).size).toBe(
    3,
  );
  expect(read).toHaveBeenCalledTimes(6);
  await waitFor(() => expect(model().review?.status).toBe("waiting"));
  expect(reviewReads).toHaveBeenCalledTimes(7);
  fireEvent.click(source.getByRole("button", { name: "Go to album review" }));
  expect(
    screen.getByRole("region", { name: "Review album matching" }),
  ).toBeVisible();

  // A new CURRENT may not be in the earlier source snapshot.
  const saved = vi.fn();
  await previewAfter(() =>
    model().album.choose(savedEdition.provider_release_id, saved),
  );
  expect(model().preview?.rows).toContainEqual(
    expect.objectContaining({
      id: "new-position",
      lyrics: expect.objectContaining({
        state: "instrumental",
        effect: "remove",
      }),
      tags: [
        expect.objectContaining({ name: "LABEL", removed: true }),
        expect.objectContaining({ name: "ARTIST", after: ["one", "two"] }),
        { name: "LYRICS", before: [before], after: [], removed: true },
      ],
    }),
  );
  expect(model().preview?.active_review).toBe(true);
  expect(model().preview?.hidden_album_changes).toMatchObject([
    {
      position_id: "position-2",
      from: null,
      to: expect.stringContaining(trackId),
      after: {
        effective: { provider_track_id: trackId },
        saved: null,
        pinned: false,
      },
    },
  ]);
  expect(model().preview?.rows).toHaveLength(1);
  const albumBody = {
    scope: "album",
    action: "pin",
    provider_release_id: savedEdition.provider_release_id,
  };
  expect(previews).toHaveBeenLastCalledWith(albumBody);
  expect(model().preview?.token).toBe(tokens[3]);
  act(() => model().preview?.fullReplacement?.change(true));
  expect(model().preview?.fullReplacement?.accepted).toBe(true);
  act(() => model().preview?.cancel());
  expect(model().preview).toBeUndefined();
  expect(saved).not.toHaveBeenCalled();
  expect(writes).toHaveBeenCalledTimes(3);

  // Reopen on the same screen with a new server plan and no prior consent.
  expect(await screen.findByRole("region", reviewPanel)).toBeVisible();
  const confirm = vi.spyOn(api, "confirmMetadataSource");
  onTestFinished(() => confirm.mockRestore());
  tokens[3] = "5".repeat(64);
  await previewAfter(() =>
    model().album.choose(savedEdition.provider_release_id, saved),
  );
  expect(previews).toHaveBeenLastCalledWith(albumBody);
  expect(model().preview).toMatchObject({
    token: tokens[3],
    stale: false,
    active_review: true,
    fullReplacement: { accepted: false },
  });
  act(() => model().preview?.confirm());
  expect(confirm).not.toHaveBeenCalled();
  expect(saved).not.toHaveBeenCalled();
  expect(writes).toHaveBeenCalledTimes(3);
  expect(sessionStorage.getItem(storageKey)).toBeNull();
  expect(confirmPublication).not.toHaveBeenCalled();
  expect(publish).not.toHaveBeenCalled();
  expect(matching).toHaveBeenCalledOnce();
});

it("distinguishes album refusals from lost responses and recovers once across remounts", async ({
  onTestFinished,
}) => {
  // Start with the same source snapshot as after removing the track pin.
  const {
    model,
    previewAfter,
    detail,
    read,
    writes,
    tokens,
    matching,
    reviewReads,
    publish,
  } = metadataSourceScenario("album", onTestFinished);
  const storageKey = `metadata-source:${releaseID}`;
  const saved = vi.fn();
  let view = renderScreen(releaseID);
  await waitFor(() => expect(model().album.busy).toBe(false));
  expect(read).toHaveBeenCalledOnce();
  expect(writes).not.toHaveBeenCalled();
  const refusals = [
    { status: 503, detail: "metadata source is busy" },
    { status: 404, detail: "release or request not found" },
  ];
  const albumWrites = vi.fn();
  const albumReceipt = vi.fn(() => {
    const body = albumWrites.mock.calls.at(-1)?.[0];
    return HttpResponse.json({
      release_id: releaseID,
      request_id: body.request_id,
      token: body.token,
      queued: 1,
      source: sourceSnapshot(detail, 3),
    });
  });
  server.use(
    http.post(`${sourcePath}/confirm`, async ({ request }) => {
      albumWrites(await request.json());
      const { status, detail } = refusals[
        albumWrites.mock.calls.length - 1
      ] ?? { status: 503, detail: "upstream unavailable" };
      return HttpResponse.json({ detail }, { status });
    }),
    http.get(`${sourcePath}/receipts/:id`, albumReceipt),
  );
  await previewAfter(() =>
    model().album.choose(savedEdition.provider_release_id, saved),
  );
  expect(model().preview?.stale).toBe(false);
  const confirm = vi.spyOn(api, "confirmMetadataSource");
  onTestFinished(() => confirm.mockRestore());
  for (const index of refusals.keys()) {
    act(() => model().preview?.fullReplacement?.change(true));
    await act(async () => {
      model().preview?.confirm();
      await confirm.mock.results[index].value;
    });
    expect(model().receipt).toEqual({
      status: "rejected",
      reason: index === 0 ? "busy" : undefined,
    });
    expect(sessionStorage.getItem(storageKey)).toBeNull();
    expect(albumReceipt).not.toHaveBeenCalled();
    expect(saved).not.toHaveBeenCalled();
    expect(model().preview?.stale).toBe(index !== 0);
    expect(model().preview?.confirmationBusy).toBe(index === 0);
    expect(model().preview?.fullReplacement?.accepted).toBe(false);
    await waitFor(() => expect(model().album.busy).toBe(false));
    expect(read).toHaveBeenCalledTimes(2 + index);
    await previewAfter(() => model().preview?.refresh());
    expect(model().preview?.stale).toBe(false);
    expect(model().preview?.fullReplacement?.accepted).toBe(false);
    expect(albumWrites).toHaveBeenCalledTimes(index + 1);
  }
  act(() => model().preview?.fullReplacement?.change(true));
  act(() => model().preview?.confirm());
  await waitFor(() => expect(saved).toHaveBeenCalledOnce());
  expect(albumReceipt).toHaveBeenCalledOnce();
  expect(albumWrites).toHaveBeenCalledTimes(3);
  expect(sessionStorage.getItem(storageKey)).toBeNull();

  // Return to the release while the previous screen's POST is still in flight.
  const recovery = vi.spyOn(api, "getMetadataSourceReceipt");
  onTestFinished(() => recovery.mockRestore());
  for (const [index, refusal] of [
    ...refusals,
    undefined,
    undefined,
  ].entries()) {
    let receivedPost!: () => void;
    const posted = new Promise<void>((resolve) => {
      receivedPost = resolve;
    });
    let finishPost!: () => void;
    let finishGet!: () => void;
    const post = new Promise<void>((resolve) => {
      finishPost = resolve;
    });
    const get = new Promise<void>((resolve) => {
      finishGet = resolve;
    });
    server.use(
      http.post<never, MetadataSourceConfirm>(
        `${sourcePath}/confirm`,
        async ({ request }) => {
          const body = await request.json();
          albumWrites(body);
          receivedPost();
          await post;
          if (refusal)
            return HttpResponse.json(
              { detail: refusal.detail },
              { status: refusal.status },
            );
          return HttpResponse.json({
            release_id: releaseID,
            request_id: body.request_id,
            token: body.token,
            queued: 1,
            source: sourceSnapshot(detail, 3),
          });
        },
      ),
      http.get(`${sourcePath}/receipts/:id`, async () => {
        await get;
        return HttpResponse.json({ detail: "Not found" }, { status: 404 });
      }),
    );
    await waitFor(() => expect(model().album.busy).toBe(false));
    // Wait for this preview and the handler receiving this POST, keeping
    // its response blocked until the next screen has started recovery.
    await previewAfter(() =>
      model().album.choose(savedEdition.provider_release_id, saved),
    );
    expect(model().preview?.stale).toBe(false);
    act(() => model().preview?.fullReplacement?.change(true));
    const pendingPost = confirm.mock.calls.length;
    await act(async () => {
      model().preview?.confirm();
      await posted;
    });
    expect(albumWrites).toHaveBeenCalledTimes(4 + index);
    const id = albumWrites.mock.calls.at(-1)?.[0].request_id;
    view.unmount();
    const receiptFirst = index % 2 === 0;
    const delaySource = !refusal && !receiptFirst;
    const previousReads = read.mock.calls.length;
    const previousReviews = reviewReads.mock.calls.length;
    let finishSource!: () => void;
    if (delaySource) {
      const first = new Promise<void>((resolve) => {
        finishSource = resolve;
      });
      read
        .mockImplementationOnce(async () => {
          await first;
          return HttpResponse.json(sourceSnapshot(detail, 3));
        })
        .mockResolvedValueOnce(HttpResponse.json(sourceSnapshot(detail, 2)));
    }
    view = renderScreen(releaseID);
    await waitFor(() =>
      expect(recovery).toHaveBeenCalledWith(releaseID, id, expect.anything()),
    );
    const completeRead = async () => {
      finishGet();
      await recovery.mock.results.at(-1)?.value;
    };
    if (receiptFirst) {
      await act(completeRead);
      await waitFor(() =>
        expect(model().receipt).toMatchObject({ status: "unknown", id }),
      );
    }
    if (delaySource) {
      await waitFor(() =>
        expect(read).toHaveBeenCalledTimes(previousReads + 1),
      );
      await waitFor(() =>
        expect(reviewReads).toHaveBeenCalledTimes(previousReviews + 1),
      );
    } else {
      await waitFor(() => expect(model().album).toBeDefined());
    }
    const beforeSource = read.mock.calls.length;
    const expected = refusal
      ? { status: "rejected" }
      : {
          status: "saved",
          request_id: id,
          release_id: releaseID,
          token: tokens[3],
          queued: 1,
        };
    const beforeReview = reviewReads.mock.calls.length;
    await act(async () => {
      finishPost();
      await confirm.mock.results[pendingPost].value;
    });
    await waitFor(() => expect(model().receipt).toMatchObject(expected));
    if (!receiptFirst) await act(completeRead);
    await waitFor(() => expect(model().album.busy).toBe(false));
    if (delaySource) {
      const pinned = expect.objectContaining({
        id: positionID,
        pinned: savedEdition.provider_release_id,
      });
      expect(model().tracks).toContainEqual(pinned);
      await act(async () => {
        finishSource();
        await read.mock.results[previousReads]?.value;
      });
      expect(model().tracks).toContainEqual(pinned);
    }
    expect(sessionStorage.getItem(storageKey)).toBeNull();
    expect(model().receipt).toMatchObject(expected);
    if (!refusal) {
      await waitFor(() => expect(model().review?.status).toBe("waiting"));
      expect(model().feedback).toBe("saved");
      expect(reviewReads).toHaveBeenCalledTimes(beforeReview + 1);
      expect(read).toHaveBeenCalledTimes(beforeSource + 1);
    }
    expect(recovery).toHaveBeenCalledTimes(index + 1);
    expect(albumWrites).toHaveBeenCalledTimes(4 + index);
    expect(saved).toHaveBeenCalledOnce();
  }
  expect(confirmPublication).not.toHaveBeenCalled();
  expect(publish).not.toHaveBeenCalled();
  expect(matching).not.toHaveBeenCalled();
  expect(writes).not.toHaveBeenCalled();
});

it("offers only a metadata source retry when the snapshot has no token", async () => {
  const detail = twoPositionRelease();
  installReleaseHandlers(detail);
  const write = vi.fn(() => new HttpResponse(null, { status: 204 }));
  server.use(
    http.get(sourcePath, () =>
      HttpResponse.json({ ...sourceSnapshot(detail), token: undefined }),
    ),
    http.post(`${sourcePath}/*`, write),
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
