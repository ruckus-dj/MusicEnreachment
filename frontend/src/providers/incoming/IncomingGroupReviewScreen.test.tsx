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
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  getGetIncomingGroupMatchingQueryKey,
  getGetIncomingGroupsQueryKey,
} from "../../api/generated/client";
import type {
  IncomingGroupsBody,
  LibraryFirstPublicationPreviewResponse,
  MatchingManualBody,
  MatchingManualConfirmBody,
  MatchingManualPreview,
  MatchingManualRecordingBody,
  MatchingReview,
  OperationResponse,
} from "../../api/generated/client.schemas";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { server } from "../../test/server";
import { useHashLocation } from "../../ui/app/hashLocation";
import { IncomingWorkspaceView } from "../../ui/features/incoming/IncomingWorkspaceView";
import {
  type IncomingGroupsRoute,
  incomingGroupMatchingHref,
  incomingGroupsListHref,
  parseIncomingGroupsRoute,
} from "../../ui/features/incoming/incomingGroupsRoute";
import * as localReleaseLookups from "../local-release/localReleaseLookups";
import {
  nextIncomingConfirmOrder,
  saveIncomingConfirmReceipt,
} from "./confirmReceipts";
import { useProductionIncomingModel } from "./IncomingGroupReviewScreen";
import { incomingGroupCountQueryKey } from "./incomingGroupsQueryKeys";

const incomingGroupsListRoute: IncomingGroupsRoute = {
  view: "list",
  expandedGroupIds: [],
};

const ids = {
  group: "group-1",
  memberOne: "1".repeat(64),
  memberTwo: "2".repeat(64),
  releaseOne: "release-1",
  releaseTwo: "release-2",
  trackOne: "track-1",
  trackOneAgain: "track-1b",
  trackTwo: "track-2",
};

const releases = [
  {
    provider_release_id: ids.releaseOne,
    release_id: "provider:album-one",
    title: "Первое издание",
    tracklist_complete: true,
    // Review layout coordinates are zero-based (medium/position start at 0).
    // The repeated recording spans two discs, so the one-based preview body
    // must report medium 1 for disc 0 and medium 2 for disc 1.
    positions: [
      {
        track_id: ids.trackOne,
        medium: 0,
        position: 0,
        displayed_number: "1",
        recording_id: "recording-repeat",
        title: "Открытие",
      },
      {
        track_id: ids.trackOneAgain,
        medium: 1,
        position: 0,
        displayed_number: "2",
        recording_id: "recording-repeat",
        title: "Открытие (повтор записи)",
      },
    ],
  },
  {
    provider_release_id: ids.releaseTwo,
    release_id: "provider:album-two",
    title: "Второе издание",
    tracklist_complete: true,
    positions: [
      {
        track_id: ids.trackTwo,
        medium: 0,
        position: 0,
        displayed_number: "1",
        recording_id: "recording-other",
        title: "Другая версия",
      },
    ],
  },
];

function incomingGroups(): IncomingGroupsBody {
  return {
    epoch: 1,
    revision: "group-revision",
    groups: [
      {
        id: ids.group,
        revision: "group-revision",
        manual: false,
        members: [ids.memberOne, ids.memberTwo],
        unready_members: [],
        diagnostics: [],
      },
    ],
    files: [
      {
        variant_id: ids.memberOne,
        capture_analysis_id: "cap-1",
        capture_identity: "capture-1",
        tags: { TITLE: ["Открытие"], ALBUM: ["Исходник"] },
        locations: [
          {
            location_id: "location-1",
            relative_path: "folder/01.flac",
            configured_path: "/inbox",
            inventory_path: "/inbox",
            root_id: "root-1",
            size_bytes: 100,
            mtime: "2026-01-01",
            technical_identity: "tech-1",
            work_id: "work-1",
          },
        ],
      },
      {
        variant_id: ids.memberTwo,
        capture_analysis_id: "cap-2",
        capture_identity: "capture-2",
        tags: { TITLE: ["Без ребра"], ARTIST: ["Исполнитель"] },
        locations: [
          {
            location_id: "location-2",
            relative_path: "folder/02.flac",
            configured_path: "/inbox",
            inventory_path: "/inbox",
            root_id: "root-1",
            size_bytes: 100,
            mtime: "2026-01-01",
            technical_identity: "tech-2",
            work_id: "work-2",
          },
        ],
      },
    ],
  };
}

function review(overrides: Partial<MatchingReview> = {}): MatchingReview {
  return {
    evaluated: true,
    proposal_available: true,
    evaluation_revision: "evaluation-1",
    group_id: ids.group,
    authority_mode: "automatic",
    authority_revision: 1,
    current_linked_manual_media_source_ids: [],
    members: [ids.memberOne, ids.memberTwo],
    releases,
    candidates: [
      {
        file_member_id: ids.memberOne,
        release_id: ids.releaseOne,
        release_confidence: 0.87,
        edges: [{ medium: 0, position: 0 }],
        positions: [
          {
            track_id: ids.trackOne,
            medium: 0,
            position: 0,
            displayed_number: "1",
            assignment_confidence: 0.87,
          },
        ],
      },
    ],
    proposal: {
      selected_release: null,
      releases,
      files: [
        {
          file_member_id: ids.memberOne,
          raw_tags: { ALBUM: ["Исходник"], TITLE: ["Открытие"] },
          diagnostics: [],
        },
        {
          file_member_id: ids.memberTwo,
          raw_tags: { TITLE: ["Без ребра"] },
          diagnostics: [],
        },
      ],
    },
    ...overrides,
  };
}

function preview(assignments: number): MatchingManualPreview {
  return {
    evaluation_revision: "evaluation-1",
    group_id: ids.group,
    local_release_id: "local-release-42",
    members: assignments
      ? [
          {
            file_member_id: ids.memberOne,
            locations: ["folder/01.flac"],
            assignment: {
              file_member_id: ids.memberOne,
              provider_track_id: ids.trackOne,
              medium: 1,
              position: 1,
            },
          },
        ]
      : [],
    omitted_member_ids: [ids.memberTwo],
    preview_digest: "digest-1",
    provider_release_id: ids.releaseOne,
    selected_release: {
      ...releases[0],
      // Frozen preview layouts may use one-based coordinates already.
      positions: releases[0].positions.map((position) => ({
        ...position,
        medium: position.medium + 1,
        position: position.position + 1,
      })),
    },
  };
}

type RequestCounts = { groups: number; review: number; preview: number };

function LocaleToggle() {
  const { locale, setPreference } = useI18n();
  return (
    <button
      type="button"
      onClick={() => setPreference(locale === "ru" ? "en" : "ru")}
    >
      Switch locale
    </button>
  );
}

function sourceAnalysisFixture(
  locationId: string | readonly string[] | undefined,
) {
  return HttpResponse.json({
    result: {
      container: {
        long_name: "FLAC",
        duration_ms: locationId === "location-1" ? 212000 : 183000,
      },
    },
  });
}

function setup(
  reviewBody = review(),
  locale: "en" | "ru" = "ru",
  counts?: RequestCounts,
  withLocaleToggle = false,
  initialRoute: IncomingGroupsRoute = incomingGroupsListRoute,
  groupsBody = incomingGroups(),
) {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", locale);
  vi.stubGlobal("localStorage", storage);
  window.location.hash =
    initialRoute.view === "list"
      ? incomingGroupsListHref(initialRoute.expandedGroupIds)
      : incomingGroupMatchingHref(
          initialRoute.groupId,
          initialRoute.releaseId,
          {
            localReleaseId: initialRoute.localReleaseId,
            prepareReleaseId: initialRoute.prepareReleaseId,
            creatingLocalRelease: initialRoute.creatingLocalRelease,
          },
        );
  server.use(
    http.get("/api/incoming-groups", () => {
      if (counts) counts.groups += 1;
      return HttpResponse.json(groupsBody);
    }),
    http.get("/api/incoming-groups/:groupId/matching", () => {
      if (counts) counts.review += 1;
      return HttpResponse.json(reviewBody);
    }),
    http.get("/api/sources/:rootId/locations/:locationId", ({ params }) =>
      sourceAnalysisFixture(params.locationId),
    ),
    http.post("/api/incoming-groups/:groupId/matching/preview", () => {
      if (counts) counts.preview += 1;
      return HttpResponse.json(preview(1));
    }),
  );
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={queryClient}>
      <I18nProvider>
        {withLocaleToggle ? <LocaleToggle /> : null}
        <IncomingRouteHarness />
      </I18nProvider>
    </QueryClientProvider>,
  );
  return queryClient;
}

function IncomingRouteHarness() {
  const hash = useHashLocation();
  const route = parseIncomingGroupsRoute(hash) ?? incomingGroupsListRoute;
  const model = useProductionIncomingModel();
  return <IncomingWorkspaceView {...model} route={route} />;
}

async function openMatching(locale: "en" | "ru" = "ru") {
  const label = locale === "ru" ? "Сопоставление" : "Matching";
  return screen.findByRole("region", { name: new RegExp(label) });
}

function findPositions(title = "Первое издание", locale: "en" | "ru" = "ru") {
  return screen.findByRole("region", {
    name: `${locale === "ru" ? "Позиции" : "Positions"} · ${title}`,
  });
}

function editionSearch(locale: "en" | "ru" = "ru") {
  const searchName = locale === "ru" ? "Поиск изданий" : "Search editions";
  const change = screen.queryByRole("button", {
    name: locale === "ru" ? "Сменить издание" : "Change edition",
  });
  if (change) fireEvent.click(change);
  return within(screen.getByRole("region", { name: searchName }));
}

async function chooseRelease(
  title = "Первое издание",
  locale: "en" | "ru" = "ru",
) {
  await openMatching(locale);
  const positionsName = `${locale === "ru" ? "Позиции" : "Positions"} · ${title}`;
  if (screen.queryByRole("region", { name: positionsName })) return;

  editionSearch(locale);
  // The saved editions share the search pane, but are outside the search form.
  const edition = await screen.findByRole("combobox", {
    name:
      locale === "ru"
        ? "Издание (выбор вручную)"
        : "Release (manual selection)",
  });
  fireEvent.change(edition, {
    target: {
      value: title === "Первое издание" ? ids.releaseOne : ids.releaseTwo,
    },
  });
  await findPositions(title, locale);
}

function selectPosition(position: string, locale = "ru") {
  fireEvent.click(
    screen.getByRole("button", {
      name: `${locale === "ru" ? "Открыть позицию" : "Inspect position"} ${position}`,
    }),
  );
}

function assignFromRail(file: string, position: string, locale = "ru") {
  const source = screen.getByRole("button", {
    name: locale === "ru" ? `Выбрать ${file}` : `Select ${file}`,
  });
  if (source.getAttribute("aria-pressed") !== "true") fireEvent.click(source);
  selectPosition(position, locale);
  fireEvent.click(
    screen.getByRole("button", {
      name:
        locale === "ru"
          ? `Добавить ${file} к позиции ${position}`
          : `Add ${file} to ${position}`,
    }),
  );
}

function expectAssigned(file: string, position: string, locale = "ru") {
  expect(
    screen.getByRole("button", {
      name:
        locale === "ru"
          ? `Снять ${file} с позиции ${position}`
          : `Remove ${file} from ${position}`,
    }),
  ).toBeInTheDocument();
}

beforeEach(() => {
  window.location.hash = "";
  vi.restoreAllMocks();
  server.use(
    http.get("/api/settings/catalogs", () =>
      HttpResponse.json([
        { code: "musicbrainz", enabled: true, priority: 10 },
        { code: "local", enabled: true, priority: 20 },
      ]),
    ),
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
});

it.each([
  "ru",
  "en",
] as const)("opens a deep-linked Local release in the common board without a saved evaluation (%s)", async (locale) => {
  server.use(
    http.get(
      "/api/incoming-groups/:group/matching/local/local-edition/suggestions",
      () => HttpResponse.json({}, { status: 503 }),
    ),
    http.get("/api/provider-catalog/releases/local-edition", () =>
      HttpResponse.json({
        id: "local-edition",
        title: "Local compilation",
        kind: "release",
        provider_code: "local",
        tracks: [
          {
            id: "local-track",
            recording_id: "local-recording",
            recording_title: "Local track",
            position: 0,
            displayed_number: "1",
          },
        ],
      }),
    ),
  );
  setup(
    review({
      evaluated: false,
      proposal_available: false,
      members: [],
      releases: [],
    }),
    locale,
    undefined,
    false,
    {
      view: "matching",
      groupId: ids.group,
      localReleaseId: "local-edition",
    },
  );
  await findPositions("Local compilation", locale);
  const matching = await openMatching(locale);
  expect(
    within(matching).queryByRole("region", {
      name: locale === "ru" ? "Поиск изданий" : "Search editions",
    }),
  ).not.toBeInTheDocument();
  expect(
    editionSearch(locale).getByRole("textbox", {
      name: locale === "ru" ? "Поиск по каталогам" : "Search catalogs",
    }),
  ).toHaveValue("Исходник");
  fireEvent.click(
    screen.getByRole("button", {
      name: locale === "ru" ? "К трекам" : "Back to tracks",
    }),
  );
  const position =
    locale === "ru"
      ? "Диск 1 · трек 1 · Local track"
      : "Disc 1 · track 1 · Local track";
  assignFromRail("folder/01.flac", position, locale);
  expectAssigned("folder/01.flac", position, locale);
});

it("retries catalog settings and excludes disabled MusicBrainz from group search", async () => {
  const musicBrainz = vi.fn();
  const unexpected = () => {
    musicBrainz();
    return HttpResponse.json({}, { status: 503 });
  };
  const local = vi.fn();
  server.use(
    http.get(
      "/api/settings/catalogs",
      () => HttpResponse.json({}, { status: 503 }),
      { once: true },
    ),
    http.get("/api/settings/catalogs", () =>
      HttpResponse.json([
        { code: "musicbrainz", enabled: false, priority: 10 },
        { code: "local", enabled: true, priority: 20 },
      ]),
    ),
    http.post("/api/incoming-groups/:group/manual-search", unexpected),
    http.post(
      "/api/incoming-groups/:group/matching/manual-release",
      unexpected,
    ),
    http.get("/api/provider-catalog/releases", ({ request }) => {
      local(new URL(request.url).searchParams.get("q"));
      return HttpResponse.json({ items: [], total: 0, limit: 10, offset: 0 });
    }),
  );
  setup(review(), "en", undefined, false, {
    view: "matching",
    groupId: ids.group,
  });
  await openMatching("en");
  await screen.findByRole("combobox", { name: "Release (manual selection)" });
  const pane = editionSearch("en");
  const retry = await pane.findByRole("button", {
    name: "Retry reading results",
  });
  await waitFor(() => expect(retry).toBeEnabled());
  fireEvent.click(retry);
  await pane.findByRole("option", { name: "Local" });
  fireEvent.click(pane.getByText("MusicBrainz MBID or link"));
  expect(
    pane.getByRole("textbox", { name: "Release MBID or official URL" }),
  ).toBeDisabled();
  const catalog = pane.getByRole("combobox", { name: "Catalog" });
  expect(catalog).toHaveValue("");
  expect(
    within(catalog).queryByRole("option", { name: "MusicBrainz" }),
  ).toBeNull();
  fireEvent.change(pane.getByRole("textbox", { name: "Search catalogs" }), {
    target: { value: "Anthology" },
  });
  fireEvent.click(pane.getByRole("button", { name: "Search" }));
  await pane.findByText("No matches found.");
  expect(local).toHaveBeenCalledExactlyOnceWith("Anthology");
  expect(musicBrainz).not.toHaveBeenCalled();
  expect(window.location.hash).toBe(incomingGroupMatchingHref(ids.group));
});

it("opens one group matching route from the list and keeps the draft when returning", async () => {
  const fixture = incomingGroups();
  const [first, second] = fixture.files ?? [];
  const [group] = fixture.groups ?? [];
  const [location] = first?.locations ?? [];
  if (!first || !second || !group || !location)
    throw new Error("Missing group fixture");
  const longCatalog = `SYNTHETIC-${"X".repeat(160)}`;
  const releaseMBID = "00000000-abcd-4000-8000-000000000001";
  const encodingRead = vi.fn();
  const analysisRead = vi.fn();
  server.use(
    http.get("/api/incoming-groups/:groupId/tag-encoding", () => {
      encodingRead();
      return HttpResponse.json({}, { status: 503 });
    }),
  );
  const counts: RequestCounts = { groups: 0, review: 0, preview: 0 };
  setup(review(), "ru", counts, true, incomingGroupsListRoute, {
    ...fixture,
    groups: [
      ...(fixture.groups ?? []),
      { ...group, id: "synthetic-neighbor", members: ["synthetic-file"] },
      { ...group, id: "synthetic-other", members: ["synthetic-other-file"] },
    ],
    files: [
      {
        ...first,
        tags: {
          ...first.tags,
          ARTIST: ["Encoded artist"],
          ALBUMARTIST: ["\u0085"],
          CATALOGNUMBER: [longCatalog],
          "\u0085year\u0085": [" 2026 ", "Équinoxe"],
          "MUSICBRAINZ ALBUM RELEASE COUNTRY": [" jp ", "JP"],
          RELEASE_COUNTRY: ["US"],
          RELEASEMBID: [
            `URN:UUID:${releaseMBID.toUpperCase()}`,
            `{${releaseMBID}}`,
            "invalid",
          ],
          ISRC: ["ZZXYZ2600002", "ZZXYZ2600001"],
        },
        display_tags: { ARTIST: ["Readable artist"] },
        tag_correction: { automatic: 1, candidates: 0 },
      },
      {
        ...second,
        tags: {
          ...second.tags,
          ARTIST: ["Encoded artist"],
          ALBUM: ["исходник"],
          CATALOG: [longCatalog],
          DATE: ["2026", "E\u0301QUINOXE"],
          RELEASECOUNTRY: ["JP", "US"],
          MUSICBRAINZ_ALBUMID: [releaseMBID.replaceAll("-", "")],
        },
      },
      {
        ...first,
        variant_id: "synthetic-file",
        tags: {
          ALBUM: ["Исходник"],
          ALBUMARTIST: ["Another artist"],
          "CATALOG NO": [longCatalog],
          ALBUMDATE: ["2026", "équinoxe"],
          MUSICBRAINZ_RELEASECOUNTRY: ["US", "JP"],
          MUSICBRAINZ_RELEASE_ID: [`[${releaseMBID}]`],
        },
        locations: [
          { ...location, relative_path: "temp/../folder//./03.flac/" },
        ],
      },
      {
        ...first,
        variant_id: "synthetic-other-file",
        tags: { ALBUM: ["Not a folder neighbor"] },
        locations: [
          { ...location, relative_path: "../folder/04.flac" },
          { ...location, relative_path: "/folder/04.flac" },
          { ...location, relative_path: "folder\\04.flac" },
          { ...location, root_id: "root-2", relative_path: "./folder/04.flac" },
        ],
      },
    ],
  });
  server.use(
    http.get("/api/sources/:rootId/locations/:locationId", ({ params }) => {
      analysisRead(params.locationId);
      return sourceAnalysisFixture(params.locationId);
    }),
  );
  expect(
    await screen.findByRole("region", { name: "Разбор входящих групп" }),
  ).toBeVisible();
  expect(
    screen.queryByRole("region", { name: /Сопоставление/ }),
  ).not.toBeInTheDocument();

  fireEvent.click(
    await screen.findByRole("button", { name: /Файлы.*01\.flac/ }),
  );
  fireEvent.click(await screen.findByText("Сравнить теги файлов"));
  const comparison = await screen.findByRole("region", {
    name: "Другие группы в той же папке",
  });
  expect(within(comparison).getByText("Another artist")).toBeVisible();
  expect(comparison).not.toHaveTextContent("Not a folder neighbor");
  expect(comparison).toHaveTextContent("/inbox/folder");
  expect(
    [...comparison.querySelectorAll("dt")].map((label) => label.textContent),
  ).toEqual(["Исполнитель альбома (ALBUMARTIST)", "Страна издания"]);
  expect(
    [...comparison.querySelectorAll("ol")].map((list) =>
      [...list.querySelectorAll("li")].map((item) => item.textContent?.trim()),
    ),
  ).toEqual([
    ["jp", "US"],
    ["US", "JP"],
  ]);
  expect(within(comparison).getByText(/Реконструкция/)).toBeVisible();
  expect(
    within(comparison).getByText(
      /При отсутствии ALBUMARTIST используется ARTIST/,
    ),
  ).toBeVisible();
  expect(
    screen.getByText("Readable artist", { selector: "bdi" }),
  ).toBeVisible();
  expect(screen.getByText(/Отличается · Исправлено/)).toBeVisible();
  const firstISRC = screen.getByText("ZZXYZ2600002").closest("li");
  expect(firstISRC?.nextElementSibling).toHaveTextContent("ZZXYZ2600001");
  expect(screen.getAllByText(longCatalog)).toHaveLength(2);
  expect(screen.getAllByText("Не задано").length).toBeGreaterThan(0);
  expect(counts.review).toBe(0);
  expect(encodingRead).not.toHaveBeenCalled();
  expect(analysisRead).not.toHaveBeenCalled();
  const originalTags = screen.getAllByText("Исходные теги файла")[0];
  const originalTagsPanel = originalTags.closest("details");
  if (!originalTagsPanel) throw new Error("Missing raw tags disclosure");
  fireEvent.click(originalTags);
  expect(await within(originalTagsPanel).findByRole("table")).toHaveTextContent(
    "Encoded artist",
  );
  fireEvent.click(screen.getByText("Кодировка тегов"));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Не удалось прочитать поправки кодировки.",
  );
  expect(encodingRead).toHaveBeenCalledOnce();
  fireEvent.click(screen.getByText("Switch locale"));
  expect(await screen.findByText("Compare file tags")).toBeVisible();
  expect(
    screen.getByText(/Reconstructed from current original tags/),
  ).toBeVisible();
  fireEvent.click(screen.getByText("Switch locale"));

  fireEvent.click(
    await screen.findByRole("link", { name: /Сопоставить группу.*01\.flac/ }),
  );
  await waitFor(() =>
    expect(window.location.hash).toBe(incomingGroupMatchingHref(ids.group)),
  );
  expect(screen.getByRole("region", { name: /Сопоставление/ })).toBeVisible();
  expect(
    screen.queryByRole("region", { name: "Разбор входящих групп" }),
  ).not.toBeInTheDocument();
  const fileList = screen.getByRole("region", { name: /Файлы/ });
  const firstFile = within(fileList).getByRole("button", {
    name: /Открытие.*Readable artist/,
  });
  const secondFile = within(fileList).getByRole("button", {
    name: /Без ребра/,
  });
  const fileInspector = within(
    screen.getByRole("region", { name: "Сведения о файле" }),
  );
  const search = editionSearch().getByRole("textbox", {
    name: "Поиск по каталогам",
  });
  expect(firstFile).toHaveAttribute("aria-pressed", "true");
  expect(search).toHaveValue("Readable artist Исходник");
  expect(fileInspector.getByText("Readable artist")).toBeVisible();
  expect(fileInspector.getByText("/inbox/folder/01.flac")).toBeVisible();
  expect(await fileInspector.findByText("3:32")).toBeVisible();
  expect(analysisRead.mock.calls).toEqual([["location-1"]]);
  expect(fileInspector.getByText("FLAC")).toBeVisible();
  expect(
    screen.queryByRole("region", { name: /^Позиции/ }),
  ).not.toBeInTheDocument();
  expect(screen.queryByText("Текущий режим:")).not.toBeInTheDocument();
  fireEvent.click(secondFile);
  expect(secondFile).toHaveAttribute("aria-pressed", "true");
  expect(search).toHaveValue("Encoded artist исходник");
  expect(fileInspector.getByText("Без ребра")).toBeVisible();
  expect(fileInspector.getByText("2026")).toBeVisible();
  expect(await fileInspector.findByText("3:03")).toBeVisible();
  expect(analysisRead.mock.calls).toEqual([["location-1"], ["location-2"]]);
  expect(
    fileInspector.getByRole("link", { name: "Полный анализ" }),
  ).toHaveAttribute("href", "#/sources/root-1/locations/location-2");
  expect(fileInspector.getByRole("table")).toHaveTextContent("Encoded artist");

  await chooseRelease();
  expect(window.location.hash).toBe(
    incomingGroupMatchingHref(ids.group, ids.releaseOne),
  );
  assignFromRail("folder/01.flac", "Диск 1 · трек 1 · Открытие");
  fireEvent.click(screen.getByRole("link", { name: "← Все входящие группы" }));
  await waitFor(() =>
    expect(window.location.hash).toBe(incomingGroupsListHref([ids.group])),
  );
  expect(
    screen.queryByRole("region", { name: /Сопоставление/ }),
  ).not.toBeInTheDocument();
  fireEvent.click(
    await screen.findByRole("link", { name: /Сопоставить группу.*01\.flac/ }),
  );
  await waitFor(() =>
    expect(window.location.hash).toBe(incomingGroupMatchingHref(ids.group)),
  );
  await chooseRelease();
  expectAssigned("folder/01.flac", "Диск 1 · трек 1 · Открытие");
});

it("mounts the Local creation editor only on its route and preserves the matching draft", async () => {
  const fixture = incomingGroups();
  const [file] = fixture.files ?? [];
  const [group] = fixture.groups ?? [];
  if (!file || !group) throw new Error("Missing group fixture");
  const create = vi.fn();
  const searchBody = vi.fn();
  const operationId = "22222222-2222-4222-8222-222222222222";
  const searchPath = `/api/incoming-groups/${ids.group}/manual-search`;
  server.use(
    http.get("/api/provider-catalog/releases", () =>
      HttpResponse.json({ items: [], total: 0, offset: 0, limit: 25 }),
    ),
    http.post(searchPath, async ({ request }) => {
      searchBody(await request.json());
      return HttpResponse.json({ operation_id: operationId }, { status: 202 });
    }),
    http.get(`/api/operations/${operationId}`, () =>
      HttpResponse.json({ id: operationId, state: "succeeded" }),
    ),
    http.get(`${searchPath}/${operationId}`, () =>
      HttpResponse.json({
        group_id: ids.group,
        operation_id: operationId,
        payload: {
          count: 1,
          offset: 0,
          releases: [
            {
              id: "11111111-1111-4111-8111-111111111111",
              title: "Readable album (Deluxe)",
            },
          ],
        },
      }),
    ),
    http.post(`/api/incoming-groups/${ids.group}/matching/local/create`, () => {
      create();
      return HttpResponse.error();
    }),
  );
  setup(
    review(),
    "ru",
    undefined,
    false,
    { view: "matching", groupId: ids.group, releaseId: ids.releaseOne },
    {
      ...fixture,
      groups: [{ ...group, members: [file.variant_id] }],
      files: [
        {
          ...file,
          tags: { ...file.tags, ARTIST: ["Encoded artist"] },
          display_tags: {
            ARTIST: ["Readable artist"],
            ALBUM: ["Readable album"],
          },
        },
      ],
    },
  );
  await findPositions();
  expect(
    screen.queryByRole("heading", {
      name: "Создать локальный релиз из группы",
    }),
  ).not.toBeInTheDocument();
  assignFromRail("folder/01.flac", "Диск 1 · трек 1 · Открытие");

  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
  vi.stubGlobal(
    "EventSource",
    class extends EventTarget {
      close = vi.fn();
    },
  );
  fireEvent.click(
    editionSearch().getByRole("link", {
      name: "Создать локальный релиз из группы",
    }),
  );
  expect(
    await screen.findByRole("heading", {
      name: "Создать локальный релиз из группы",
    }),
  ).toHaveFocus();
  expect(screen.getByLabelText("Исполнитель")).toHaveValue("Readable artist");
  expect(screen.getByLabelText("Название релиза")).toHaveValue(
    "Readable album",
  );
  expect(
    screen.queryByRole("region", { name: /Сопоставление/ }),
  ).not.toBeInTheDocument();

  fireEvent.click(screen.getByRole("button", { name: "Проверить издания" }));
  const editions = await screen.findByRole("list", {
    name: "Существующие издания",
  });
  expect(within(editions).getByText("Readable album (Deluxe)")).toBeVisible();
  expect(within(editions).getByText("MusicBrainz")).toBeVisible();
  expect(searchBody).toHaveBeenCalledExactlyOnceWith({
    entity: "release",
    expected_group_revision: group.revision,
    query: "Readable artist Readable album",
    offset: 0,
    limit: 25,
    request_id: expect.stringMatching(
      /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
    ),
  });
  fireEvent.change(screen.getByLabelText("Название релиза"), {
    target: { value: "Discarded" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Отмена" }));
  fireEvent.click(
    await screen.findByRole("button", { name: "Отменить релиз" }),
  );
  await openMatching();
  expect(create).not.toHaveBeenCalled();
  const backToTracks = screen.queryByRole("button", { name: "К трекам" });
  if (backToTracks) fireEvent.click(backToTracks);
  expectAssigned("folder/01.flac", "Диск 1 · трек 1 · Открытие");
});

it("retries a direct Local creation after the group disappears and returns to the list", async () => {
  const checkEditions = vi
    .spyOn(localReleaseLookups, "checkLocalReleaseEditions")
    .mockResolvedValue({
      key: "",
      hits: [],
      failedCatalogs: [],
      pages: new Map(),
    });
  const posts: { path: string; body: unknown }[] = [];
  server.use(
    http.post("/api/*", async ({ request }) => {
      posts.push({
        path: new URL(request.url).pathname,
        body: await request.json(),
      });
      return posts.length === 1
        ? HttpResponse.error()
        : HttpResponse.json({ provider_release_id: ids.releaseOne });
    }),
  );
  const fixture = incomingGroups();
  const file = fixture.files?.[0];
  if (!file) throw new Error("Missing first file");
  file.tags = {
    ...file.tags,
    ARTISTS: ["Первый", "Гость, мл."],
    ARTIST: ["Первый feat. Гость, мл."],
  };
  const client = setup(
    review({ authority_revision: 7 }),
    "ru",
    undefined,
    false,
    { view: "matching", groupId: ids.group, creatingLocalRelease: true },
    fixture,
  );
  const creationHref = window.location.hash;
  fireEvent.change(await screen.findByLabelText("Исполнитель"), {
    target: { value: "Solo" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Проверить издания" }));
  fireEvent.click(
    await screen.findByRole("button", { name: "Нет подходящего — продолжить" }),
  );
  const create = { name: "Создать релиз и закрепить Local" };
  await screen.findByRole("button", create);
  fireEvent.change(screen.getAllByLabelText("Исполнитель")[0], {
    target: { value: "Duo" },
  });
  fireEvent.click(
    screen.getByRole("button", { name: "Вернуться к проверке изданий" }),
  );
  expect(screen.getByLabelText("Исполнитель")).toHaveValue("Solo");
  expect(
    screen.getByText("По этому запросу изданий не найдено."),
  ).toBeVisible();
  fireEvent.click(
    screen.getByRole("button", { name: "Вернуться к черновику" }),
  );
  fireEvent.click(screen.getByRole("button", create));
  expect(await screen.findByLabelText("Исполнитель")).toHaveValue("Duo");
  expect(posts).toHaveLength(0);
  checkEditions.mockResolvedValueOnce({
    key: "",
    pages: new Map(),
    failedCatalogs: ["Local"],
    hits: [],
  });
  const recheck = { name: "Проверить издания" };
  const resume = { name: "Вернуться к черновику" };
  fireEvent.click(await screen.findByRole("button", recheck));
  expect(await screen.findByRole("alert")).toHaveTextContent("Local");
  expect(screen.queryByText("По этому запросу изданий не найдено.")).toBeNull();
  fireEvent.click(screen.getByRole("button", resume));
  expect(screen.getAllByLabelText("Исполнитель")[0]).toHaveValue("Duo");
  fireEvent.click(await screen.findByRole("button", create));
  expect(await screen.findByRole("alert")).toHaveTextContent("Local");
  expect(posts).toHaveLength(0);
  fireEvent.click(screen.getByRole("button", recheck));
  await screen.findByText("По этому запросу изданий не найдено.");
  const first = {
    id: "first",
    title: "First edition",
    artist: "Duo",
    provider: "MusicBrainz",
    selection: { kind: "prepare", id: "first" },
  } as const;
  const second = {
    ...first,
    id: "second",
    title: "Second edition",
    selection: { kind: "prepare", id: "second" },
  } as const;
  const localFirst = {
    ...first,
    provider: "Local",
    id: "local-first",
    title: "Local first",
    selection: { kind: "local", id: "first" },
  } as const;
  const localSecond = {
    ...localFirst,
    id: "local-second",
    title: "Local second",
    selection: { kind: "local", id: "second" },
  } as const;
  const checked: localReleaseLookups.EditionCheck = {
    key: "Duo",
    pages: new Map<string, localReleaseLookups.EditionCheck["hits"]>([
      ["local", [localFirst]],
      ["musicbrainz", [first]],
    ]),
    failedCatalogs: [],
    hits: [localFirst, first],
  };
  const cursor = {
    key: checked.key,
    groupId: ids.group,
    revision: "group-revision",
    query: "Duo",
    limit: 1,
    offset: 1,
    total: 2,
  };
  checkEditions.mockResolvedValueOnce({
    ...checked,
    next: cursor,
    localNext: { ...cursor },
  });
  let finishLocal!: () => void;
  const pendingLocal = new Promise<void>((resolve) => {
    finishLocal = resolve;
  });
  const more = vi
    .spyOn(localReleaseLookups, "loadMoreEditions")
    .mockRejectedValueOnce(new Error("offline"))
    .mockImplementationOnce(async (check) => {
      await pendingLocal;
      return {
        ...check,
        localNext: undefined,
        pages: new Map(check.pages).set("local", [localFirst, localSecond]),
        hits: [localFirst, localSecond, first],
      };
    })
    .mockResolvedValueOnce({
      ...checked,
      pages: new Map(checked.pages).set("musicbrainz", [first, second]),
      hits: [localFirst, first, second],
    });
  fireEvent.click(screen.getByRole("button", recheck));
  const load = { name: "Загрузить ещё · MusicBrainz" };
  fireEvent.click(await screen.findByRole("button", load));
  expect(await screen.findByRole("alert")).toHaveTextContent("MusicBrainz");
  expect(screen.getByText(first.title)).toBeVisible();
  const loadLocal = { name: "Загрузить ещё · Local" };
  fireEvent.click(screen.getByRole("button", loadLocal));
  expect(screen.getByText(localFirst.title)).toBeVisible();
  fireEvent.click(
    screen.getByRole("button", { name: "Повторить загрузку · MusicBrainz" }),
  );
  expect(await screen.findByText(second.title)).toBeVisible();
  expect(screen.queryByText(localSecond.title)).toBeNull();
  finishLocal();
  expect(await screen.findByText(localSecond.title)).toBeVisible();
  expect(screen.getByText(second.title)).toBeVisible();
  expect(screen.getByText(localFirst.title)).toBeVisible();
  expect(screen.getByText(first.title)).toBeVisible();
  expect(screen.queryByRole("button", load)).toBeNull();
  expect(screen.queryByRole("button", loadLocal)).toBeNull();
  expect(more.mock.calls.map(([, , slot]) => slot)).toEqual([
    "next",
    "localNext",
    "next",
  ]);
  fireEvent.click(screen.getByRole("button", resume));
  await screen.findByRole("button", create);
  expect(screen.getAllByLabelText("Исполнитель")[0]).toHaveValue("Duo");
  fireEvent.click(screen.getByRole("button", { name: "Править позицию 1" }));
  expect(screen.getByLabelText("Исполнитель 2")).toHaveValue("Гость, мл.");
  fireEvent.change(screen.getByLabelText("Название в этой позиции"), {
    target: { value: "" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Добавить исполнителя" }));
  fireEvent.change(screen.getByLabelText("Исполнитель 3"), {
    target: { value: " Новый " },
  });
  fireEvent.click(
    screen.getByRole("button", { name: "Переместить исполнителя выше 3" }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Убрать исполнителя 1" }));
  fireEvent.click(screen.getByRole("button", { name: "Править позицию 2" }));
  fireEvent.click(screen.getByRole("button", { name: "Убрать исполнителя 1" }));
  fireEvent.change(screen.getByLabelText("Позиция · Без ребра"), {
    target: { value: "0" },
  });
  const queryKey = getGetIncomingGroupMatchingQueryKey(ids.group);
  server.use(
    http.get(
      "/api/incoming-groups/:groupId/matching",
      () => HttpResponse.error(),
      { once: true },
    ),
  );
  async function refreshReview() {
    await act(async () => {
      await client.refetchQueries({ queryKey });
      // Flush the batched query observer notification before submitting.
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
  }
  await refreshReview();
  fireEvent.click(screen.getByRole("button", create));
  await screen.findByText(/Группа изменилась/);
  expect(posts).toHaveLength(0);
  await refreshReview();
  const retry = { name: "Повторить создание" };
  fireEvent.click(screen.getByRole("button", retry));
  await screen.findByText(
    "Результат неизвестен. Повторите создание с прежними значениями, чтобы получить результат без дубликата.",
  );
  expect(posts).toMatchObject([
    {
      path: `/api/incoming-groups/${ids.group}/matching/local/create`,
      body: {
        expected_authority_revision: 7,
        expected_group_revision: "group-revision",
        request_id: expect.any(String),
        artist: "Duo",
        tracks: [
          { file_member_id: ids.memberTwo, title: "Без ребра", artists: [] },
          {
            file_member_id: ids.memberOne,
            title: "Открытие",
            artists: ["Новый", "Гость, мл."],
          },
        ],
      },
    },
  ]);

  window.location.hash = incomingGroupsListHref();
  await screen.findByRole("region", { name: "Разбор входящих групп" });
  server.use(
    http.get("/api/incoming-groups", () =>
      HttpResponse.json({ epoch: 2, revision: "next", groups: [], files: [] }),
    ),
  );
  await act(async () => {
    await client.refetchQueries({ queryKey: getGetIncomingGroupsQueryKey() });
  });
  await screen.findByText("Входящих групп пока нет.");
  window.location.hash = creationHref;
  fireEvent.click(await screen.findByRole("button", retry));
  await screen.findByText("Входящих групп пока нет.");
  expect(window.location.hash).toBe(incomingGroupsListHref());
  expect(posts).toStrictEqual([posts[0], posts[0]]);
  expect(checkEditions).toHaveBeenCalledTimes(4);
});

it("does not refetch a closed group's review after returning to the list", async () => {
  const counts: RequestCounts = { groups: 0, review: 0, preview: 0 };
  const queryClient = setup(review(), "ru", counts);
  expect(
    await screen.findByRole("region", { name: "Разбор входящих групп" }),
  ).toBeVisible();
  fireEvent.click(
    await screen.findByRole("link", { name: "Сопоставить группу «Исходник»" }),
  );
  await openMatching();
  await waitFor(() => expect(counts.review).toBe(1));

  fireEvent.click(screen.getByRole("link", { name: "← Все входящие группы" }));
  await waitFor(() =>
    expect(window.location.hash).toBe(incomingGroupsListHref([ids.group])),
  );
  const closedReads = counts.review;
  await act(async () => {
    await queryClient.refetchQueries({
      queryKey: getGetIncomingGroupMatchingQueryKey(ids.group),
      type: "active",
    });
  });
  expect(counts.review).toBe(closedReads);
});

it("reads the publication queue only while its list tab is active", async () => {
  const positions = vi.fn();
  server.use(
    http.get("/api/library/positions", () => {
      positions();
      return HttpResponse.json({ items: [], total: 0 });
    }),
  );
  const queryClient = setup();
  await screen.findByRole("button", { name: "Файлы группы «Исходник»" });
  expect(positions).not.toHaveBeenCalled();

  fireEvent.click(screen.getByRole("tab", { name: "К публикации" }));
  expect(
    await screen.findByRole("tab", { name: "Готовы к публикации: 0" }),
  ).toBeVisible();
  expect(window.location.hash).toBe("#/incoming-groups?tab=publication");
  expect(positions).toHaveBeenCalledTimes(1);

  fireEvent.click(screen.getByRole("tab", { name: "Сопоставление: 1" }));
  window.location.hash = `${incomingGroupMatchingHref(ids.group)}?tab=publication`;
  await openMatching();
  await act(async () => {
    await queryClient.refetchQueries({
      queryKey: ["incoming", "publication-queue"],
      type: "active",
    });
  });
  expect(positions).toHaveBeenCalledTimes(1);
});

it("previews and confirms only the chosen file when creating a new group", async () => {
  const queryClient = setup();
  const invalidate = queryClient.invalidateQueries.bind(queryClient);
  let finishCountRefresh = () => {};
  const countRefresh = new Promise<void>((resolve) => {
    finishCountRefresh = resolve;
  });
  vi.spyOn(queryClient, "invalidateQueries").mockImplementation(
    (filters, options) =>
      filters?.queryKey?.at(-1) === incomingGroupCountQueryKey().at(-1)
        ? countRefresh
        : invalidate(filters, options),
  );
  const split = vi.fn();
  const confirm = vi.fn();
  const original = incomingGroups();
  const source = original.groups?.[0];
  if (!source) throw new Error("Missing source group fixture");
  const confirmed = {
    ...original,
    epoch: 2,
    revision: "confirmed-revision",
    groups: [
      {
        ...source,
        id: "confirmed-singleton",
        revision: "singleton-revision",
        manual: true,
        members: [ids.memberOne],
      },
      {
        ...source,
        id: "confirmed-remainder",
        revision: "remainder-revision",
        manual: true,
        members: [ids.memberTwo],
      },
    ],
  };
  server.use(
    http.post("/api/incoming-groups/preview", async ({ request }) => {
      split(await request.json());
      return HttpResponse.json({ ...original, draft_revision: "split-draft" });
    }),
    http.post("/api/incoming-groups/confirm", async ({ request }) => {
      confirm(await request.json());
      return HttpResponse.json(confirmed);
    }),
  );
  fireEvent.click(
    await screen.findByRole("button", { name: "Файлы группы «Исходник»" }),
  );
  fireEvent.click(
    await screen.findByRole("button", { name: "Действия с файлом: Открытие" }),
  );
  const create = await screen.findByRole("menuitem", {
    name: "Создать новую группу",
  });
  expect(split).not.toHaveBeenCalled();
  expect(confirm).not.toHaveBeenCalled();
  fireEvent.click(create);

  const action = {
    actions: [
      { kind: "split", group_id: ids.group, member_ids: [ids.memberOne] },
    ],
    base_revision: original.revision,
    epoch: original.epoch,
  };
  await waitFor(() =>
    expect(confirm.mock.calls).toEqual([
      [{ ...action, draft_revision: "split-draft" }],
    ]),
  );
  expect(split.mock.calls).toEqual([[action]]);
  await waitFor(() =>
    expect(window.location.hash).toBe(
      incomingGroupsListHref(["confirmed-remainder"]),
    ),
  );
  await waitFor(() =>
    expect(
      screen
        .getAllByRole("link", { name: /группу «/ })
        .map((link) => link.getAttribute("href")),
    ).toEqual([
      incomingGroupMatchingHref("confirmed-singleton"),
      incomingGroupMatchingHref("confirmed-remainder"),
    ]),
  );
  const remainder = screen
    .getAllByRole("link")
    .find(
      (link) =>
        link.getAttribute("href") ===
        incomingGroupMatchingHref("confirmed-remainder"),
    )
    ?.closest("tr");
  if (!remainder) throw new Error("Missing remainder group row");
  await waitFor(() => {
    const disclosure = within(remainder).getByRole("button", {
      name: /^Файлы группы/,
    });
    expect(disclosure).toHaveAttribute("aria-expanded", "true");
    expect(disclosure).toHaveFocus();
  });
  finishCountRefresh();
});

it("sorts source files before an edition is selected", async () => {
  const fixture = incomingGroups();
  const baseFile = fixture.files?.[0];
  const group = fixture.groups?.[0];
  const location = baseFile?.locations?.[0];
  if (!baseFile || !group || !location)
    throw new Error("Missing group fixture");
  const files = [
    {
      name: "alpha.flac",
      tags: { DISCNUMBER: ["2"], TRACKNUMBER: ["1"] },
    },
    { name: "aaa.flac", tags: { DISCNUMBER: null, TRACKNUMBER: null } },
    {
      name: "mike.flac",
      tags: { DISCNUMBER: ["1"], TRACKNUMBER: ["2"] },
    },
    {
      name: "zulu.flac",
      tags: { DISCNUMBER: ["1"], TRACKNUMBER: ["1"] },
    },
  ].map(({ name, tags }) => ({
    ...baseFile,
    variant_id: name,
    tags,
    locations: [{ ...location, relative_path: `folder/${name}` }],
  }));
  const members = files.map((file) => file.variant_id);
  const counts: RequestCounts = { groups: 0, review: 0, preview: 0 };
  setup(
    review({ members, candidates: [] }),
    "en",
    counts,
    false,
    { view: "matching", groupId: ids.group },
    { ...fixture, groups: [{ ...group, members }], files },
  );

  const sources = within(
    await screen.findByRole("region", { name: /^Source files/ }),
  );
  const names = () =>
    sources
      .getAllByRole("listitem")
      .map((row) => row.textContent?.match(/[a-z]+\.flac/)?.[0]);
  const trackOrder = ["zulu.flac", "mike.flac", "alpha.flac", "aaa.flac"];
  expect(names()).toEqual(trackOrder);
  const defaultFile = sources.getByRole("button", { name: /zulu\.flac/ });
  expect(defaultFile).toHaveAttribute("aria-pressed", "true");
  expect(defaultFile).toHaveTextContent("Track number: 1");

  fireEvent.click(sources.getByRole("button", { name: /sort/i }));
  fireEvent.click(await screen.findByRole("option", { name: "By file name" }));
  expect(names()).toEqual(["aaa.flac", "alpha.flac", "mike.flac", "zulu.flac"]);
  expect(defaultFile).toHaveAttribute("aria-pressed", "true");

  fireEvent.click(sources.getByRole("button", { name: /sort/i }));
  fireEvent.click(
    await screen.findByRole("option", { name: "By disc and track" }),
  );
  expect(names()).toEqual(trackOrder);
  expect(
    await screen.findByRole("combobox", { name: "Release (manual selection)" }),
  ).toHaveValue("");
  expect(window.location.hash).toBe(incomingGroupMatchingHref(ids.group));
  expect(counts.preview).toBe(0);

  fireEvent.click(sources.getByRole("button", { name: /sort/i }));
  fireEvent.click(await screen.findByRole("option", { name: "By file name" }));
  await chooseRelease("Первое издание", "en");
  expect(
    await screen.findByRole("button", { name: /by file name/i }),
  ).toBeVisible();
  assignFromRail("folder/zulu.flac", "Disc 1 · track 1 · Открытие", "en");

  await chooseRelease("Второе издание", "en");
  expect(screen.getByRole("button", { name: /by file name/i })).toBeVisible();

  await chooseRelease("Первое издание", "en");
  expectAssigned("folder/zulu.flac", "Disc 1 · track 1 · Открытие", "en");
  expect(screen.getByRole("button", { name: /by file name/i })).toBeVisible();
  expect(counts.preview).toBe(0);
});

it("keeps a direct matching link and rejects an unknown group without another group", async () => {
  const counts: RequestCounts = { groups: 0, review: 0, preview: 0 };
  setup(review(), "ru", counts, false, {
    view: "matching",
    groupId: "missing-group",
  });
  expect(
    await screen.findByText("Этой входящей группы больше нет в списке."),
  ).toBeInTheDocument();
  expect(
    screen.queryByRole("combobox", { name: "Издание (выбор вручную)" }),
  ).not.toBeInTheDocument();
  expect(counts.review).toBe(0);
});

it("restores the selected release from the URL without another first release", async () => {
  setup(review(), "ru", undefined, false, {
    view: "matching",
    groupId: ids.group,
    releaseId: ids.releaseTwo,
  });
  expect(
    await screen.findByRole("region", { name: "Позиции · Второе издание" }),
  ).toBeVisible();
  expect(
    screen.queryByRole("region", { name: "Позиции · Первое издание" }),
  ).not.toBeInTheDocument();
  expect(screen.getByRole("heading", { name: /^Сопоставление/ })).toHaveFocus();
});

it("keeps the same-group lock but ignores a stale preview error after a URL release switch", async () => {
  setup(review(), "ru", undefined, false, {
    view: "matching",
    groupId: ids.group,
    releaseId: ids.releaseOne,
  });
  const started = vi.fn();
  let releaseReply = () => {};
  const reply = new Promise<void>((resolve) => {
    releaseReply = resolve;
  });
  server.use(
    http.post("/api/incoming-groups/:groupId/matching/preview", async () => {
      started();
      await reply;
      return HttpResponse.json(
        { detail: "Failure from old preview" },
        { status: 409 },
      );
    }),
  );
  await findPositions();
  assignFromRail("folder/01.flac", "Диск 1 · трек 1 · Открытие");
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр назначений" }),
  );
  await waitFor(() => expect(started).toHaveBeenCalledOnce());

  window.location.hash = incomingGroupMatchingHref(ids.group, ids.releaseTwo);
  await screen.findByRole("region", { name: "Позиции · Второе издание" });
  editionSearch();
  const editions = screen.getByRole("combobox", {
    name: "Издание (выбор вручную)",
  });
  expect(editions).toHaveValue(ids.releaseTwo);
  expect(editions).toBeDisabled();
  releaseReply();
  await waitFor(() => expect(editions).toBeEnabled());
  expect(
    screen.queryByText("Failure from old preview"),
  ).not.toBeInTheDocument();
});

it("shows the selected edition reason instead of the generic preview error", async () => {
  setup(review(), "ru", undefined, false, {
    view: "matching",
    groupId: ids.group,
    releaseId: ids.releaseOne,
  });
  server.use(
    http.post("/api/incoming-groups/:groupId/matching/preview", () =>
      HttpResponse.json(
        {
          type: "urn:melotrove:matching:selected-edition-recording-data-required",
          detail:
            "Recording data for the selected edition is not ready. No changes were saved.",
        },
        { status: 409 },
      ),
    ),
  );
  await findPositions();
  assignFromRail("folder/01.flac", "Диск 1 · трек 1 · Открытие");
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр назначений" }),
  );

  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Данные записей выбранного издания ещё не готовы. Изменения не сохранены.",
  );
  expect(screen.queryByText(/Не удалось создать предпросмотр/)).toBeNull();
});

it("shows the selected edition reason instead of the generic confirm conflict", async () => {
  setup(review(), "ru", undefined, false, {
    view: "matching",
    groupId: ids.group,
    releaseId: ids.releaseOne,
  });
  await findPositions();
  assignFromRail("folder/01.flac", "Диск 1 · трек 1 · Открытие");
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр назначений" }),
  );
  await screen.findByRole("heading", { name: "Предпросмотр назначений" });

  server.use(
    http.post("/api/incoming-groups/:groupId/matching/confirm", () =>
      HttpResponse.json(
        {
          type: "urn:melotrove:matching:selected-edition-recording-data-required",
          detail:
            "Recording data for the selected edition is not ready. No changes were saved.",
        },
        { status: 409 },
      ),
    ),
  );
  fireEvent.click(screen.getByRole("button", { name: "Сохранить связи" }));

  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Данные записей выбранного издания ещё не готовы. Изменения не сохранены.",
  );
  expect(screen.queryByText(/Данные оценки или группы изменились/)).toBeNull();
  expect(
    screen.queryByRole("button", { name: "Сохранить связи" }),
  ).not.toBeInTheDocument();
});

it("loads selected edition recordings then retries the unchanged preview", async () => {
  const previewBodies: MatchingManualBody[] = [];
  const prepareBodies: MatchingManualRecordingBody[] = [];
  const pollParams: URLSearchParams[] = [];
  let previewCalls = 0;
  setup(review(), "ru", undefined, false, {
    view: "matching",
    groupId: ids.group,
    releaseId: ids.releaseOne,
  });
  server.use(
    http.post(
      "/api/incoming-groups/:groupId/matching/preview",
      async ({ request }) => {
        previewBodies.push((await request.json()) as MatchingManualBody);
        previewCalls += 1;
        if (previewCalls === 1) {
          return HttpResponse.json(
            {
              type: "urn:melotrove:matching:selected-edition-recording-data-required",
              detail: "Recording data is not ready.",
            },
            { status: 409 },
          );
        }
        return HttpResponse.json(preview(1));
      },
    ),
    http.post(
      "/api/incoming-groups/:groupId/matching/selected-edition-recordings",
      async ({ request }) => {
        prepareBodies.push(
          (await request.json()) as MatchingManualRecordingBody,
        );
        return HttpResponse.json({
          state: "pending",
          missing_recording_ids: ["recording-one"],
        });
      },
    ),
    http.get(
      "/api/incoming-groups/:groupId/matching/selected-edition-recordings",
      ({ request }) => {
        pollParams.push(new URL(request.url).searchParams);
        return HttpResponse.json({ state: "ready", missing_recording_ids: [] });
      },
    ),
  );
  await findPositions();
  assignFromRail("folder/01.flac", "Диск 1 · трек 1 · Открытие");
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр назначений" }),
  );
  await screen.findByRole("alert");

  fireEvent.click(
    screen.getByRole("button", {
      name: "Загрузить записи выбранного издания",
    }),
  );
  expect(
    screen.getByRole("button", { name: "Загружаем записи…" }),
  ).toBeDisabled();
  await screen.findByRole(
    "heading",
    { name: "Предпросмотр назначений" },
    { timeout: 3000 },
  );

  expect(previewCalls).toBe(2);
  expect(previewBodies[1]).toEqual(previewBodies[0]);
  expect(prepareBodies).toEqual([
    {
      expected_evaluation_revision: "evaluation-1",
      provider_release_id: ids.releaseOne,
    },
  ]);
  expect(pollParams).toHaveLength(1);
  expect(pollParams[0].get("expected_evaluation_revision")).toBe(
    "evaluation-1",
  );
  expect(pollParams[0].get("provider_release_id")).toBe(ids.releaseOne);
});

it("keeps the exact prepare action available when recordings are incomplete", async () => {
  const prepareBodies: MatchingManualRecordingBody[] = [];
  let pollCalls = 0;
  setup(review(), "ru", undefined, false, {
    view: "matching",
    groupId: ids.group,
    releaseId: ids.releaseOne,
  });
  server.use(
    http.post("/api/incoming-groups/:groupId/matching/preview", () =>
      HttpResponse.json(
        {
          type: "urn:melotrove:matching:selected-edition-recording-data-required",
          detail: "Recording data is not ready.",
        },
        { status: 409 },
      ),
    ),
    http.post(
      "/api/incoming-groups/:groupId/matching/selected-edition-recordings",
      async ({ request }) => {
        prepareBodies.push(
          (await request.json()) as MatchingManualRecordingBody,
        );
        return HttpResponse.json({
          state: "incomplete",
          missing_recording_ids: ["recording-one"],
        });
      },
    ),
    http.get(
      "/api/incoming-groups/:groupId/matching/selected-edition-recordings",
      () => {
        pollCalls += 1;
        return HttpResponse.json({ state: "ready", missing_recording_ids: [] });
      },
    ),
  );
  await findPositions();
  assignFromRail("folder/01.flac", "Диск 1 · трек 1 · Открытие");
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр назначений" }),
  );
  await screen.findByRole("alert");

  fireEvent.click(
    screen.getByRole("button", {
      name: "Загрузить записи выбранного издания",
    }),
  );
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Часть записей выбранного издания всё ещё отсутствует",
  );

  fireEvent.click(
    screen.getByRole("button", {
      name: "Загрузить записи выбранного издания",
    }),
  );
  await waitFor(() => expect(prepareBodies).toHaveLength(2));

  expect(prepareBodies[0]).toEqual(prepareBodies[1]);
  expect(prepareBodies[0]).toEqual({
    expected_evaluation_revision: "evaluation-1",
    provider_release_id: ids.releaseOne,
  });
  expect(pollCalls).toBe(0);
});

it("changes locale without resetting assignments, preview, feedback, or queries", async () => {
  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
  const counts: RequestCounts = { groups: 0, review: 0, preview: 0 };
  setup(
    review({
      automatic_history: {
        revision: "synthetic-automatic-revision",
        status: "no_results",
        stages: [
          {
            stage: "artist",
            query: "Synthetic artist",
            count: 0,
            reason: "artist_search_no_results",
          },
        ],
      },
    }),
    "ru",
    counts,
    true,
    { view: "matching", groupId: ids.group },
  );
  const historySummary = (
    await screen.findByText("MusicBrainz не нашёл исполнителя")
  ).closest("summary");
  const history = historySummary?.closest("details");
  if (!history || !historySummary)
    throw new Error("Missing automatic history disclosure");
  expect(history).not.toHaveAttribute("open");
  expect(history.querySelector("summary")).toHaveTextContent(
    "MusicBrainz не нашёл исполнителя",
  );
  const requestsBeforeOpeningHistory = { ...counts };
  fireEvent.click(historySummary);
  expect(history).toHaveAttribute("open");
  expect(history).not.toHaveTextContent("synthetic-automatic-revision");
  expect(history).toHaveTextContent("Запрос: Synthetic artist");
  expect(history).toHaveTextContent("Результаты: 0");
  expect(history).toHaveTextContent(
    "Причина: Поиск исполнителя не дал результатов",
  );
  expect(within(history).queryByText("Каталог")).not.toBeInTheDocument();
  expect(counts).toEqual(requestsBeforeOpeningHistory);
  await chooseRelease();
  assignFromRail("folder/01.flac", "Диск 1 · трек 1 · Открытие");
  const tagOverrideTitle = "Теги позиции · Диск 1 · трек 1 · Открытие";
  fireEvent.click(screen.getAllByText(tagOverrideTitle)[0]);
  const firstTrackTags = within(
    screen.getByRole("group", {
      name: tagOverrideTitle,
    }),
  );
  fireEvent.click(
    firstTrackTags.getByRole("checkbox", {
      name: /Переопределить название/,
    }),
  );
  fireEvent.change(firstTrackTags.getByLabelText("Название"), {
    target: { value: "Локальное название" },
  });
  fireEvent.click(
    firstTrackTags.getByRole("checkbox", {
      name: /Переопределить список исполнителей/,
    }),
  );
  fireEvent.click(
    firstTrackTags.getByRole("button", { name: /Добавить исполнителя/ }),
  );
  fireEvent.change(screen.getByLabelText("Исполнитель 1"), {
    target: { value: "Локальный исполнитель" },
  });
  fireEvent.click(
    screen.getByRole("button", { name: "Открыть источник folder/01.flac" }),
  );
  const inspector = screen.getByRole("region", { name: "Сведения о файле" });
  fireEvent.click(
    within(inspector).getByText("Оценка автоматического сопоставления"),
  );
  const evidence = within(inspector).getByRole("region", {
    name: "Доказательства текущей оценки",
  });
  expect(
    within(evidence)
      .getAllByText("87%")
      .filter((score) => !score.closest("details:not([open])")),
  ).toHaveLength(1);
  expect(evidence).not.toHaveTextContent("0.87");
  fireEvent.click(within(evidence).getByText("Исходные теги файла"));
  const rawTags = within(evidence).getByRole("table", { name: "Теги файла" });
  expect(rawTags).toHaveTextContent("Исходник");
  expect(rawTags).toHaveTextContent("Открытие");
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр назначений" }),
  );
  const previewRegion = await screen.findByRole("region", {
    name: "Предпросмотр назначений",
  });
  expect(
    within(previewRegion).getByRole("heading", {
      name: "Предпросмотр назначений",
    }),
  ).toHaveFocus();
  expect(inspector).not.toBeVisible();
  expect(
    within(previewRegion).getByRole("row", {
      name: "folder/01.flac Диск 1 · трек 1 · Открытие",
    }),
  ).toBeVisible();
  expect(
    within(previewRegion).getByRole("row", {
      name: "folder/02.flac Останется во входящих",
    }),
  ).toBeVisible();

  server.use(
    http.post("/api/incoming-groups/:groupId/matching/confirm", () =>
      HttpResponse.json({ detail: "Conflict" }, { status: 409 }),
    ),
  );
  fireEvent.click(screen.getByRole("button", { name: "Сохранить связи" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Данные оценки или группы изменились",
  );
  const requestsBeforeLocaleChange = { ...counts };

  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));

  expect(
    await screen.findByRole("heading", { name: "Preview assignments" }),
  ).toBeInTheDocument();
  expect(history).toHaveAttribute("open");
  expect(history).toHaveTextContent("Automatic matching history");
  expect(history.querySelector("summary")).toHaveTextContent(
    "MusicBrainz did not find the artist",
  );
  expect(within(history).queryByText("Catalog")).not.toBeInTheDocument();
  expect(history).toHaveTextContent("Query: Synthetic artist");
  const currentPreview = screen.getByRole("region", {
    name: "Preview assignments",
  });
  expect(currentPreview).toHaveTextContent("Локальное название");
  expect(currentPreview).toHaveTextContent("Локальный исполнитель");
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Evaluation or group data changed",
  );
  expect(
    screen.getByRole("button", { name: "Refresh saved evaluation" }),
  ).toBeInTheDocument();
  expect(counts).toEqual(requestsBeforeLocaleChange);

  fireEvent.click(
    screen.getByRole("button", { name: "Refresh saved evaluation" }),
  );
  expect(
    await screen.findByText(
      "Evaluation refreshed. Your assignment draft was kept for the selected release.",
    ),
  ).toBeInTheDocument();
  expectAssigned("folder/01.flac", "Disc 1 · track 1 · Открытие", "en");
  expect(screen.getByLabelText("Title")).toHaveValue("Локальное название");
  expect(screen.getByLabelText("Artist 1")).toHaveValue(
    "Локальный исполнитель",
  );
  const currentInspector = screen.getByRole("region", { name: "File details" });
  expect(currentInspector).toBe(inspector);
  const currentEvidence = within(currentInspector).getByRole("region", {
    name: "Current evaluation evidence",
  });
  expect(
    within(currentEvidence)
      .getAllByText("87%")
      .filter((score) => !score.closest("details:not([open])")),
  ).toHaveLength(1);
  expect(
    within(currentEvidence).getByRole("table", { name: "File tags" }),
  ).toHaveTextContent("Исходник");
  expect(
    screen.queryByRole("heading", { name: "Preview assignments" }),
  ).not.toBeInTheDocument();
  const requestsBeforeSecondLocaleChange = { ...counts };

  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));
  expect(
    await screen.findByText(
      "Оценка обновлена. Черновик назначений сохранён для выбранного издания.",
    ),
  ).toBeInTheDocument();
  expectAssigned("folder/01.flac", "Диск 1 · трек 1 · Открытие");
  expect(counts).toEqual(requestsBeforeSecondLocaleChange);
});

it("uses the live edition preview as a baseline and keeps explicit removals", async () => {
  setup(
    review({
      releases: releases.map((release) => ({
        ...release,
        suggested_assignments:
          release.provider_release_id === ids.releaseOne
            ? [
                {
                  file_member_id: ids.memberOne,
                  provider_track_id: ids.trackOne,
                },
              ]
            : [],
      })),
    }),
    "ru",
    undefined,
    false,
    { view: "matching", groupId: ids.group },
  );
  await chooseRelease();

  expectAssigned("folder/01.flac", "Диск 1 · трек 1 · Открытие");
  expect(screen.getByText("оценка 87%")).toBeInTheDocument();

  fireEvent.click(
    screen.getByRole("button", {
      name: "Снять folder/01.flac с позиции Диск 1 · трек 1 · Открытие",
    }),
  );
  expect(
    screen.queryByRole("button", { name: /Снять .* с позиции/ }),
  ).toBeNull();
  expect(
    screen.getByRole("button", { name: "Выбрать folder/01.flac" }),
  ).toBeInTheDocument();

  // The same IDs in another catalog must not inherit the MusicBrainz removal.
  server.use(
    http.get(`/api/provider-catalog/releases/${ids.releaseOne}`, () =>
      HttpResponse.json({
        id: ids.releaseOne,
        title: "Local edition",
        kind: "release",
        provider_code: "local",
        tracks: [
          {
            id: ids.trackOne,
            recording_id: "local-recording",
            recording_title: "Local track",
            position: 0,
            displayed_number: "1",
          },
        ],
      }),
    ),
    http.get(
      `/api/incoming-groups/:group/matching/local/${ids.releaseOne}/suggestions`,
      () =>
        HttpResponse.json([
          { file_member_id: ids.memberOne, provider_track_id: ids.trackOne },
        ]),
    ),
  );
  window.location.hash = incomingGroupMatchingHref(ids.group, undefined, {
    localReleaseId: ids.releaseOne,
  });
  await findPositions("Local edition");
  expectAssigned("folder/01.flac", "Диск 1 · трек 1 · Local track");
  window.location.hash = incomingGroupMatchingHref(ids.group, ids.releaseOne);
  await findPositions("Первое издание");
  expect(
    screen.queryByRole("button", { name: /Снять .* с позиции/ }),
  ).toBeNull();

  assignFromRail("folder/01.flac", "Диск 1 · трек 1 · Открытие");
  expectAssigned("folder/01.flac", "Диск 1 · трек 1 · Открытие");
});

describe("incoming manual group review", () => {
  it("confirms partial receipt; network retry preserves request id and payload", async () => {
    const queryClient = setup(
      review({
        authority_mode: "manual",
        current_linked_manual_media_source_ids: [
          "550e8400-e29b-41d4-a716-446655440000",
        ],
      }),
      "ru",
      undefined,
      false,
      { view: "matching", groupId: ids.group },
    );
    await openMatching();
    expect(await screen.findAllByText("folder/01.flac")).not.toHaveLength(0);
    expect(
      await screen.findByRole("button", {
        name: "Вернуть к автоматическому сопоставлению",
      }),
    ).toBeInTheDocument();
    expect(
      screen.queryByText("550e8400-e29b-41d4-a716-446655440000"),
    ).not.toBeInTheDocument();
    expect(screen.queryByText(ids.memberOne)).not.toBeInTheDocument();
    expect(screen.queryByText("recording-repeat")).not.toBeInTheDocument();
    await chooseRelease();
    expect(
      screen.getByRole("listitem", {
        name: "Диск 1 · трек 1 · Открытие",
      }),
    ).toBeInTheDocument();
    assignFromRail("folder/01.flac", "Диск 1 · трек 1 · Открытие");
    server.use(
      http.post("/api/incoming-groups/:groupId/matching/preview", () =>
        HttpResponse.json(preview(1)),
      ),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Предпросмотр назначений" }),
    );
    await screen.findByRole("heading", {
      name: "Предпросмотр назначений",
    });

    const requestBodies: MatchingManualConfirmBody[] = [];
    const releaseId = "a3da35e5-4aa4-4836-9b8b-eae918e1fccc";
    const positionId = "9b9869bf-50b4-43db-87b7-0be6c4ec9d9c";
    const source = {
      file_member_id: ids.memberOne,
      position_id: positionId,
      track_source_id: "9f302b4d-e26b-4798-8c85-a6bcc5c3b2cc",
      media_variant_id: ids.memberOne,
    };
    const publicationPath = `/api/library/releases/${releaseId}/positions/${positionId}/publication`;
    const previewRequests: Record<string, string>[] = [];
    const publicationRequests: unknown[] = [];
    const queuedPublication: OperationResponse = {
      id: "fixture-operation",
      kind: "publish_track_v1",
      state: "queued",
      stage: "queued",
      bytes_completed: 0,
      created_at: "2026-11-22T12:00:00Z",
      updated_at: "2026-11-22T12:00:00Z",
    };
    let publicationSnapshot = queuedPublication;
    const publicationReads = vi.fn();
    let publicationStream: EventTarget | undefined;
    const closePublicationStream = vi.fn();
    vi.stubGlobal(
      "EventSource",
      class extends EventTarget {
        constructor() {
          super();
          publicationStream = this;
        }

        close = closePublicationStream;
      },
    );
    let finishPublicationRequest = () => {};
    const publicationReply = new Promise<void>((resolve) => {
      finishPublicationRequest = resolve;
    });
    const chosenSource = {
      location_id: "f07413f2-ab38-4440-bb15-f43a6d6de158",
      media_variant_id: source.media_variant_id,
      stream_index: 0,
      root_id: "fixture-root",
      codec: "flac",
      title: "",
      language: "",
      audio_stream_count: 1,
      unsupported_audio_stream_count: 0,
      requires_explicit_stream_selection: false,
    };
    const planned: LibraryFirstPublicationPreviewResponse = {
      release_id: releaseId,
      position_id: positionId,
      mode: "ordinary",
      epoch: "301fe18b-0650-4f41-b690-e3b44185a388",
      context_digest: "a".repeat(64),
      native_status: "checked",
      metadata_revisions: {},
      blockers: [],
      warnings: [],
      desired_tags: {},
      selected_source: chosenSource,
      source_candidates: [chosenSource],
      transform: {
        action: "copy",
        bitrate: 0,
        extension: "mka",
        output_container: "mka",
      },
      resolved_path_components: ["Opening.mka"],
    };
    const olderOrder = nextIncomingConfirmOrder();
    let failOnce = true;
    server.use(
      http.post(
        "/api/incoming-groups/:groupId/matching/confirm",
        async ({ request }) => {
          requestBodies.push(
            (await request.json()) as MatchingManualConfirmBody,
          );
          if (failOnce) {
            failOnce = false;
            return HttpResponse.error();
          }
          return HttpResponse.json({
            ...preview(1),
            local_release_id: releaseId,
            confirmed_sources: [source],
          });
        },
      ),
      http.get(`${publicationPath}/preview`, ({ request }) => {
        previewRequests.push(
          Object.fromEntries(new URL(request.url).searchParams),
        );
        return HttpResponse.json(planned);
      }),
      http.post(publicationPath, async ({ request }) => {
        publicationRequests.push(await request.json());
        await publicationReply;
        return HttpResponse.json(
          { publication: queuedPublication },
          { status: 202 },
        );
      }),
      http.get("/api/operations/fixture-operation", () => {
        publicationReads();
        return HttpResponse.json(publicationSnapshot);
      }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Сохранить связи" }));
    await screen.findByRole("alert");
    server.use(
      http.get("/api/incoming-groups", () => {
        const original = incomingGroups();
        const originalGroup = original.groups?.[0];
        if (!originalGroup || !original.files)
          throw new Error("Missing incoming fixture");
        return HttpResponse.json({
          ...original,
          groups: [
            {
              ...originalGroup,
              id: "remaining-group",
              members: [ids.memberTwo],
            },
          ],
          files: original.files.filter(
            (file) => file.variant_id === ids.memberTwo,
          ),
        });
      }),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Повторить подтверждение" }),
    );
    expect(
      await screen.findByRole("heading", {
        name: "Связи сопоставления сохранены",
      }),
    ).toBeInTheDocument();
    await waitFor(() =>
      expect(screen.queryByText("folder/01.flac")).not.toBeInTheDocument(),
    );
    expect(requestBodies).toHaveLength(2);
    expect(requestBodies[1]).toEqual(requestBodies[0]);
    expect(requestBodies[0].request_id).toBeTruthy();
    expect(
      within(
        screen.getByRole("region", {
          name: "Остались во входящих",
        }),
      ).getByText(/02\.flac$/),
    ).toBeInTheDocument();
    expect(
      screen.queryByText("Этой входящей группы больше нет в списке."),
    ).not.toBeInTheDocument();
    expect(previewRequests).toEqual([]);
    expect(publicationRequests).toEqual([]);
    fireEvent.click(
      screen.getByRole("button", { name: "Проверить публикацию" }),
    );
    const publication = await screen.findByRole("region", {
      name: "Публикация по сохранённым связям",
    });
    expect(
      within(publication).queryByRole("radio", { name: "Принудительная" }),
    ).not.toBeInTheDocument();
    const confirmPublication = within(publication).getByRole("button", {
      name: "Опубликовать готовые позиции",
    });
    await waitFor(() => expect(confirmPublication).toBeEnabled());
    const proof = {
      kind: "manual",
      request_id: requestBodies[0].request_id,
      track_source_id: source.track_source_id,
    };
    expect(previewRequests).toEqual([
      {
        workflow: "matching_receipt",
        mode: "ordinary",
        receipt_kind: proof.kind,
        receipt_request_id: proof.request_id,
        receipt_track_source_id: proof.track_source_id,
      },
    ]);
    expect(publicationRequests).toEqual([]);
    fireEvent.click(confirmPublication);
    await waitFor(() =>
      expect(publicationRequests).toEqual([
        {
          workflow: "matching_receipt",
          mode: "ordinary",
          preview_digest: planned.context_digest,
          expected_epoch: planned.epoch,
          location_id: chosenSource.location_id,
          media_variant_id: chosenSource.media_variant_id,
          stream_index: 0,
          receipt: proof,
        },
      ]),
    );
    fireEvent.click(
      within(publication.parentElement ?? document.body).getByRole("button", {
        name: "К сохранённым связям",
      }),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Проверить публикацию" }),
    );
    const reopened = await screen.findByRole("region", {
      name: "Публикация по сохранённым связям",
    });
    expect(
      within(reopened).getByRole("button", {
        name: "Опубликовать готовые позиции",
      }),
    ).toBeDisabled();
    expect(previewRequests).toHaveLength(1);
    finishPublicationRequest();
    expect(
      await within(reopened).findByText(
        "Операция публикации поставлена в очередь.",
      ),
    ).toBeInTheDocument();
    const publicationFrame = within(reopened.parentElement ?? document.body);
    expect(publicationFrame.queryByText("Результаты публикации")).toBeNull();
    await waitFor(() => expect(publicationReads).toHaveBeenCalled());
    publicationSnapshot = {
      ...queuedPublication,
      state: "succeeded",
      stage: "succeeded",
      updated_at: "2026-11-22T12:00:01Z",
    };
    const stream = publicationStream;
    if (!stream) throw new Error("The admitted operation is not followed");
    act(() => {
      stream.dispatchEvent(new Event("operation-changed"));
    });
    expect(
      await publicationFrame.findByText(/Опубликовано позиций: 1\./),
    ).toBeVisible();
    await waitFor(() => expect(closePublicationStream).toHaveBeenCalled());
    expect(publicationRequests).toHaveLength(1);
    fireEvent.click(
      screen.getByRole("button", { name: "К сохранённым связям" }),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Проверить публикацию" }),
    );
    expect(await screen.findByText(/Опубликовано позиций: 1\./)).toBeVisible();
    expect(publicationStream).toBe(stream);
    expect(publicationRequests).toHaveLength(1);
    fireEvent.click(
      screen.getByRole("button", { name: "К сохранённым связям" }),
    );

    // An older successful response that arrives after this request cannot
    // replace the saved result for the same origin.
    act(() => {
      saveIncomingConfirmReceipt(queryClient, {
        kind: "manual",
        order: olderOrder,
        groupId: ids.group,
        releaseId: ids.releaseOne,
        requestId: "older-matching-request",
        response: { ...preview(1), omitted_member_ids: [] },
        omittedFileLabels: {},
      });
    });
    cleanup();
    render(
      <QueryClientProvider client={queryClient}>
        <I18nProvider>
          <IncomingRouteHarness />
        </I18nProvider>
      </QueryClientProvider>,
    );
    expect(
      await screen.findByRole("heading", {
        name: "Связи сопоставления сохранены",
      }),
    ).toBeInTheDocument();
    expect(
      within(
        screen.getByRole("region", { name: "Остались во входящих" }),
      ).getByText(/02\.flac$/),
    ).toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Сохранить связи" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", {
        name: "Вернуть к автоматическому сопоставлению",
      }),
    ).not.toBeInTheDocument();
    act(() => {
      window.location.hash = incomingGroupMatchingHref(
        ids.group,
        ids.releaseTwo,
      );
    });
    expect(
      await screen.findByText("Этой входящей группы больше нет в списке."),
    ).toBeInTheDocument();
    expect(
      screen.queryByRole("heading", {
        name: "Связи сопоставления сохранены",
      }),
    ).not.toBeInTheDocument();
  });

  it("does not compare a free file with an unrelated position or change the draft", async () => {
    setup(review(), "ru", undefined, false, {
      view: "matching",
      groupId: ids.group,
    });
    await chooseRelease();

    const details = () =>
      within(screen.getByRole("region", { name: "Сведения о файле" }));
    expect(details().getByText("/inbox/folder/01.flac")).toBeVisible();
    fireEvent.click(
      screen.getByRole("button", { name: "Выбрать folder/02.flac" }),
    );
    const position = "Диск 2 · трек 2 · Открытие (повтор записи)";
    selectPosition(position);

    expect(
      screen.getByRole("button", { name: `Открыть позицию ${position}` }),
    ).toHaveAttribute("aria-pressed", "true");
    expect(details().getByText("/inbox/folder/02.flac")).toBeVisible();
    expect(
      details().queryByText("Оценка автоматического сопоставления"),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", {
        name: /Снять .* с позиции/,
      }),
    ).toBeNull();
  });

  it("invalidates the old preview after a background revision and keeps the explicit draft", async () => {
    const previewBodies: MatchingManualBody[] = [];
    const queryClient = setup(review(), "ru", undefined, false, {
      view: "matching",
      groupId: ids.group,
    });
    server.use(
      http.post(
        "/api/incoming-groups/:groupId/matching/preview",
        async ({ request }) => {
          previewBodies.push((await request.json()) as MatchingManualBody);
          return HttpResponse.json(preview(1));
        },
      ),
    );
    await chooseRelease();
    const repeatedPosition = "Диск 2 · трек 2 · Открытие (повтор записи)";
    assignFromRail("folder/01.flac", repeatedPosition);

    fireEvent.click(
      screen.getByRole("button", { name: "Предпросмотр назначений" }),
    );
    await screen.findByRole("heading", {
      name: "Предпросмотр назначений",
    });
    expect(previewBodies[0]).toMatchObject({
      expected_evaluation_revision: "evaluation-1",
      assignments: [
        {
          file_member_id: ids.memberOne,
          provider_track_id: ids.trackOneAgain,
          medium: 2,
          position: 1,
        },
      ],
    });

    act(() => {
      queryClient.setQueryData(
        getGetIncomingGroupMatchingQueryKey(ids.group),
        review({ evaluation_revision: "evaluation-2" }),
      );
    });

    // The digest belongs to the replaced revision, so the old preview and its
    // confirmation must disappear while the explicit draft survives.
    await waitFor(() =>
      expect(
        screen.queryByRole("heading", {
          name: "Предпросмотр назначений",
        }),
      ).not.toBeInTheDocument(),
    );
    expect(
      screen.queryByRole("button", { name: "Сохранить связи" }),
    ).not.toBeInTheDocument();
    expectAssigned("folder/01.flac", repeatedPosition);

    fireEvent.click(
      screen.getByRole("button", { name: "Предпросмотр назначений" }),
    );
    await screen.findByRole("heading", {
      name: "Предпросмотр назначений",
    });
    expect(previewBodies).toHaveLength(2);
    expect(previewBodies[1]).toMatchObject({
      expected_evaluation_revision: "evaluation-2",
      assignments: [
        {
          file_member_id: ids.memberOne,
          provider_track_id: ids.trackOneAgain,
          medium: 2,
          position: 1,
        },
      ],
    });
  });
});
