import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { afterEach, expect, it, vi } from "vitest";
import { subscribeToOperation } from "../../api/client/operations";
import * as client from "../../api/generated/client";
import type { ManualPickerSearchBody } from "../../api/generated/client.schemas";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { server } from "../../test/server";
import { LocalReleaseEditor } from "../../ui/features/local-release/LocalReleaseEditor";
import { ManualSearchOutlet } from "../../ui/features/matching/ManualSearchOutlet";
import {
  MatchingReviewSearchView,
  queryFromTags,
} from "../../ui/features/matching/MatchingReviewSearchView";
import {
  checkLocalReleaseEditions,
  loadMoreEditions,
} from "../local-release/localReleaseLookups";
import { useManualSearchPicker } from "./ManualSearchPicker";

const { unsubscribe } = vi.hoisted(() => ({ unsubscribe: vi.fn() }));

vi.mock("../../api/client/operations", () => ({
  subscribeToOperation: vi.fn(() => unsubscribe),
}));

const freeformQuery = "anacondaz выходи за меня";
const sharedId = "11111111-1111-4111-8111-111111111111";
const officialURL = `https://musicbrainz.org/release/${sharedId}`;
const editionURL = `https://musicbrainz.example/release/${sharedId}`;
const policies = [
  { code: "musicbrainz", enabled: true, priority: 10 },
  { code: "local", enabled: true, priority: 20 },
];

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

function PickerMount(props: Parameters<typeof useManualSearchPicker>[0]) {
  const { locale } = useI18n();
  const model = useManualSearchPicker(props);
  return <ManualSearchOutlet locale={locale} source={model} />;
}

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it("sends the freeform release query unchanged and keeps pagination, results, and locale state", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);

  let starts = 0;
  let operationReads = 0;
  let resultReads = 0;
  const startBodies: ManualPickerSearchBody[] = [];
  const resultOperations: string[] = [];
  const onSelectRelease = vi.fn();
  const readCatalogs = vi.fn();
  server.use(
    http.get("/api/settings/catalogs", () => {
      readCatalogs();
      return HttpResponse.json(policies);
    }),
    http.post(
      "/api/incoming-groups/group-1/manual-search",
      async ({ request }) => {
        starts += 1;
        startBodies.push((await request.json()) as ManualPickerSearchBody);
        return HttpResponse.json(
          { operation_id: `operation-${starts}` },
          { status: 202 },
        );
      },
    ),
    http.get("/api/operations/:operationId", ({ params }) => {
      operationReads += 1;
      return HttpResponse.json({
        id: params.operationId,
        kind: "provider_fetch",
        state: "succeeded",
        stage: "complete",
        bytes_completed: 0,
        created_at: "2026-11-14T00:00:00Z",
        updated_at: "2026-11-14T00:00:01Z",
      });
    }),
    http.get(
      "/api/incoming-groups/group-1/manual-search/:operationId",
      ({ params }) => {
        resultReads += 1;
        resultOperations.push(String(params.operationId));
        const firstPage = params.operationId === "operation-1";
        return HttpResponse.json({
          group_id: "group-1",
          operation_id: params.operationId,
          payload:
            params.operationId === "operation-3"
              ? {}
              : {
                  count: 6,
                  offset: firstPage ? 0 : 2,
                  releases: firstPage
                    ? [
                        {
                          id: "11111111-1111-4111-8111-111111111111",
                          title: "Выходи за меня (deluxe edition)",
                          disambiguation: "deluxe edition",
                          "artist-credit": [{ name: "Anacondaz" }],
                          date: "2019-05-17",
                          country: "RU",
                          "track-count": 12,
                          media: [{ format: "CD", "track-count": 12 }],
                          "label-info": [
                            {
                              label: { name: "Warner Music Russia" },
                              "catalog-number": "5054197-1",
                            },
                          ],
                          score: 100,
                        },
                        {
                          id: "22222222-2222-4222-8222-222222222222",
                          title: "Выходи за меня",
                          "artist-credit": [{ name: "Anacondaz" }],
                          date: "2020-03-06",
                          media: [{ format: "Vinyl" }, { format: "CD" }],
                          score: 98,
                        },
                      ]
                    : [
                        {
                          id: "33333333-3333-4333-8333-333333333333",
                          title: "Выходи за меня (live)",
                          "artist-credit": [{ name: "Anacondaz" }],
                          date: "2021-11-12",
                          media: [{ format: "CD" }],
                          score: 87,
                        },
                        {
                          id: "44444444-4444-4444-8444-444444444444",
                          title: "Паганини",
                          "artist-credit": [{ name: "Anacondaz" }],
                          date: "2011-04-01",
                          media: [{ format: "CD" }],
                          score: 71,
                        },
                      ],
                },
        });
      },
    ),
  );

  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <I18nProvider>
      <QueryClientProvider client={queryClient}>
        <LocaleToggle />
        <PickerMount
          groupId="group-1"
          groupRevision="revision-1"
          onSelectRelease={onSelectRelease}
        />
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(screen.queryByRole("combobox")).toBeNull();
  fireEvent.change(
    screen.getByRole("textbox", { name: "Artist and release title" }),
    { target: { value: freeformQuery } },
  );
  fireEvent.change(
    screen.getByRole("spinbutton", { name: "Number of results" }),
    { target: { value: "2" } },
  );
  fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByText("Results 1–2 of 6");

  expect(screen.getByText("Выходи за меня")).toBeInTheDocument();
  expect(
    screen.getByText("Выходи за меня (deluxe edition)"),
  ).toBeInTheDocument();
  expect(screen.queryByText("(deluxe edition)")).toBeNull();
  const cdDetails = screen.getByText(/Released: 2019-05-17/);
  expect(cdDetails).toHaveTextContent("Country: RU");
  expect(cdDetails).toHaveTextContent("Tracks: 12");
  expect(cdDetails).toHaveTextContent("Format: CD");
  expect(cdDetails).toHaveTextContent(
    "Labels: Warner Music Russia (5054197-1)",
  );
  expect(cdDetails).toHaveTextContent("Discs: 1");
  expect(cdDetails).toHaveTextContent("Search score: 100");
  const vinylDetails = screen.getByText(/Format: Vinyl \/ CD · Discs: 2/);
  expect(vinylDetails).toHaveTextContent("Search score: 98");
  expect(
    screen.getByRole("button", {
      name: /Choose “Выходи за меня \(deluxe edition\)” \(Artist: Anacondaz,.*Format: CD, Discs: 1/,
    }),
  ).toBeInTheDocument();
  fireEvent.click(
    screen.getByRole("button", {
      name: /Choose “Выходи за меня” \(Artist: Anacondaz,.*Format: Vinyl \/ CD/,
    }),
  );
  expect(onSelectRelease).toHaveBeenCalledWith(
    "22222222-2222-4222-8222-222222222222",
  );

  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText("Results 3–4 of 6");
  await waitFor(() => {
    const secondPageQuery = queryClient.getQueryState([
      ...client.getGetIncomingGroupManualPickerSearchQueryKey(
        "group-1",
        "operation-2",
      ),
      startBodies[1].request_id,
    ]);
    expect(secondPageQuery?.status).toBe("success");
    expect(secondPageQuery?.fetchStatus).toBe("idle");
    expect(starts).toBe(2);
    expect(operationReads).toBe(2);
    expect(queryClient.isFetching()).toBe(0);
    expect(vi.mocked(subscribeToOperation)).toHaveBeenCalledTimes(2);
    expect(unsubscribe).toHaveBeenCalledTimes(2);
  });
  const secondPageBaseline = {
    starts,
    operationReads,
    resultReads,
    startBodies: startBodies.map((body) => ({ ...body })),
    resultOperations: [...resultOperations],
  };

  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));

  expect(
    await screen.findByRole("heading", { name: "Поиск MusicBrainz" }),
  ).toBeInTheDocument();
  expect(
    screen.getByRole("textbox", { name: "Артист и название издания" }),
  ).toHaveValue(freeformQuery);
  expect(
    screen.getByRole("spinbutton", { name: "Количество результатов" }),
  ).toHaveValue(2);
  expect(await screen.findByText("Результаты 3–4 из 6")).toBeInTheDocument();
  expect(screen.getByText("Выходи за меня (live)")).toBeInTheDocument();
  expect(
    screen.getByRole("button", {
      name: /Выбрать «Выходи за меня \(live\)» \(Исполнитель: Anacondaz,.*2021-11-12.*Оценка поиска: 87/,
    }),
  ).toBeInTheDocument();
  await waitFor(() => {
    expect(queryClient.isFetching()).toBe(0);
  });
  expect(vi.mocked(subscribeToOperation)).toHaveBeenCalledTimes(2);
  expect(unsubscribe).toHaveBeenCalledTimes(2);
  expect({
    starts,
    operationReads,
    resultReads,
    startBodies,
    resultOperations,
  }).toEqual(secondPageBaseline);

  fireEvent.click(screen.getByRole("button", { name: "Следующая" }));
  await waitFor(() => {
    const requestId =
      startBodies.length > 2 ? startBodies[2].request_id : undefined;
    const thirdPageQuery = requestId
      ? queryClient.getQueryState([
          ...client.getGetIncomingGroupManualPickerSearchQueryKey(
            "group-1",
            "operation-3",
          ),
          requestId,
        ])
      : undefined;
    expect(thirdPageQuery?.status).toBe("error");
    expect(thirdPageQuery?.fetchStatus).toBe("idle");
    expect(starts).toBe(3);
    expect(operationReads).toBe(3);
    expect(queryClient.isFetching()).toBe(0);
    expect(vi.mocked(subscribeToOperation)).toHaveBeenCalledTimes(3);
    expect(unsubscribe).toHaveBeenCalledTimes(3);
  });
  const thirdPageBaseline = {
    starts,
    operationReads,
    resultReads,
    startBodies: startBodies.map((body) => ({ ...body })),
    resultOperations: [...resultOperations],
  };
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "MusicBrainz вернул некорректные результаты поиска.",
  );

  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));

  expect(
    await screen.findByRole("heading", { name: "Search MusicBrainz" }),
  ).toBeInTheDocument();
  expect(
    screen.getByRole("textbox", { name: "Artist and release title" }),
  ).toHaveValue(freeformQuery);
  expect(
    screen.getByRole("spinbutton", { name: "Number of results" }),
  ).toHaveValue(2);
  const alert = screen.getByRole("alert");
  expect(
    within(alert).getByText("MusicBrainz returned invalid search results."),
  ).toBeVisible();
  expect(
    within(alert).getByRole("button", { name: "Retry reading results" }),
  ).toBeEnabled();
  await waitFor(() => {
    expect(queryClient.isFetching()).toBe(0);
  });
  expect(vi.mocked(subscribeToOperation)).toHaveBeenCalledTimes(3);
  expect(unsubscribe).toHaveBeenCalledTimes(3);
  expect({
    starts,
    operationReads,
    resultReads,
    startBodies,
    resultOperations,
  }).toEqual(thirdPageBaseline);
  expect(startBodies.map(({ offset }) => offset)).toEqual([0, 2, 4]);
  expect(
    startBodies.map(({ entity, query, expected_group_revision, limit }) => ({
      entity,
      query,
      expected_group_revision,
      limit,
    })),
  ).toEqual([
    {
      entity: "release",
      query: freeformQuery,
      expected_group_revision: "revision-1",
      limit: 2,
    },
    {
      entity: "release",
      query: freeformQuery,
      expected_group_revision: "revision-1",
      limit: 2,
    },
    {
      entity: "release",
      query: freeformQuery,
      expected_group_revision: "revision-1",
      limit: 2,
    },
  ]);
  expect(new Set(startBodies.map(({ request_id }) => request_id)).size).toBe(3);
  expect(new Set(resultOperations)).toEqual(
    new Set(["operation-1", "operation-2", "operation-3"]),
  );

  fireEvent.change(
    screen.getByRole("textbox", { name: "Artist and release title" }),
    { target: { value: "New draft" } },
  );
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  expect(starts).toBe(3);
  expect(readCatalogs).not.toHaveBeenCalled();

  queryClient.clear();
});

it("localizes a detail-less rejection and separates delivery, rereading and fresh searches", async () => {
  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
  const { queryClient, musicBrainzSearch, resultOperation } =
    editionSearchFixture();
  const rejected = vi.fn<(body: ManualPickerSearchBody) => void>();
  server.use(
    http.post(
      "/api/incoming-groups/group-1/manual-search",
      async ({ request }) => {
        rejected((await request.json()) as ManualPickerSearchBody);
        return HttpResponse.json(
          { title: "Service Unavailable" },
          { status: 503 },
        );
      },
      { once: true },
    ),
  );

  render(
    <I18nProvider>
      <QueryClientProvider client={queryClient}>
        <LocaleToggle />
        <PickerMount
          groupId="group-1"
          groupRevision="revision-1"
          onSelectRelease={vi.fn()}
        />
      </QueryClientProvider>
    </I18nProvider>,
  );

  fireEvent.change(
    screen.getByRole("textbox", { name: "Artist and release title" }),
    { target: { value: freeformQuery } },
  );
  fireEvent.click(screen.getByRole("button", { name: "Search" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Search was not accepted (HTTP 503).",
  );

  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));
  expect(
    await screen.findByRole("heading", { name: "Поиск MusicBrainz" }),
  ).toBeInTheDocument();
  expect(
    screen.getByRole("textbox", { name: "Артист и название издания" }),
  ).toHaveValue(freeformQuery);
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Поиск не принят (HTTP 503).",
  );
  expect(rejected).toHaveBeenCalledOnce();
  expect(musicBrainzSearch).not.toHaveBeenCalled();

  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));
  const search = screen.getByRole("button", { name: "Search" });
  resultOperation.mockReturnValueOnce("wrong-operation");
  fireEvent.click(search);
  fireEvent.click(
    await screen.findByRole("button", { name: "Retry reading results" }),
  );
  await screen.findByText("MusicBrainz anthology");
  expect(musicBrainzSearch).toHaveBeenCalledOnce();
  const [[accepted]] = musicBrainzSearch.mock.calls;
  expect(accepted.request_id).toMatch(
    /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
  );
  expect(accepted).toEqual(rejected.mock.calls[0][0]);
  expect(resultOperation.mock.calls).toEqual([["1"], ["1"]]);

  server.use(
    http.get("/api/incoming-groups/group-1/manual-search/2", () =>
      HttpResponse.json({
        group_id: "group-1",
        operation_id: "2",
        payload: {
          count: 1,
          offset: 0,
          releases: [{ id: sharedId, title: "Updated anthology" }],
        },
      }),
    ),
  );
  fireEvent.click(search);
  await screen.findByText("Updated anthology");
  expect(screen.queryByText("MusicBrainz anthology")).toBeNull();
  expect(musicBrainzSearch).toHaveBeenCalledTimes(2);
  const [fresh] = musicBrainzSearch.mock.calls[1];
  expect(fresh.request_id).toBeTruthy();
  expect(fresh.request_id).not.toBe(accepted.request_id);
  expect(fresh).toEqual({ ...accepted, request_id: fresh.request_id });

  server.use(
    http.get("/api/incoming-groups/group-1/manual-search/3", () =>
      HttpResponse.json({
        group_id: "group-1",
        operation_id: "3",
        payload: {
          count: 2,
          offset: 0,
          releases: [
            { id: sharedId, title: "First duplicate" },
            { id: sharedId, title: "Second duplicate" },
          ],
        },
      }),
    ),
  );
  fireEvent.click(search);
  const alert = await screen.findByRole("alert");
  expect(musicBrainzSearch).toHaveBeenCalledTimes(3);
  expect(
    within(alert).getByText("MusicBrainz returned invalid search results."),
  ).toBeVisible();
  expect(screen.queryByText("First duplicate")).toBeNull();
  expect(screen.queryByText("Second duplicate")).toBeNull();
  expect(screen.queryByText("No matches found.")).toBeNull();
  expect(
    within(alert).getByRole("button", { name: "Retry reading results" }),
  ).toBeEnabled();

  queryClient.clear();
});

function editionSearchFixture(mbCount = 1) {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);

  const onSelectRelease = vi.fn();
  const onSelectLocalRelease = vi.fn();
  const onPrepare = vi.fn();
  const localSearch = vi.fn();
  const musicBrainzSearch = vi.fn<(body: ManualPickerSearchBody) => void>();
  const resultOperation = vi.fn((id: string) => id);
  server.use(
    http.get("/api/settings/catalogs", () => HttpResponse.json(policies)),
    http.get("/api/provider-catalog/releases", ({ request }) => {
      const params = new URL(request.url).searchParams;
      const offset = Number(params.get("offset"));
      localSearch(Object.fromEntries(params));
      return HttpResponse.json({
        items: [
          {
            id: sharedId,
            title: "Local anthology",
            provider_code: "local",
            kind: "release",
            tracks: [],
            edition: {
              artist_credit: "Various Artists",
              track_count: 21,
              release_date: "2021-04",
              country: "GB",
              format: "CD",
              label: "Edition label",
              catalog_number: "EX-01",
              disambiguation: "Reissue",
            },
          },
        ].slice(offset),
        total: 1,
        limit: Number(params.get("limit")),
        offset,
      });
    }),
    http.post(
      "/api/incoming-groups/group-1/manual-search",
      async ({ request }) => {
        musicBrainzSearch((await request.json()) as ManualPickerSearchBody);
        return HttpResponse.json(
          { operation_id: String(musicBrainzSearch.mock.calls.length) },
          { status: 202 },
        );
      },
    ),
    http.get("/api/operations/:operationId", ({ params }) =>
      HttpResponse.json({
        id: params.operationId,
        kind: "provider_fetch",
        state: "succeeded",
        stage: "complete",
        bytes_completed: 0,
        created_at: "2026-11-14T00:00:00Z",
        updated_at: "2026-11-14T00:00:01Z",
      }),
    ),
    http.get(
      "/api/incoming-groups/group-1/manual-search/:operationId",
      ({ params }) => {
        const [body] =
          musicBrainzSearch.mock.calls[Number(params.operationId) - 1];
        const offset = body.offset ?? 0;
        const count = body.query === editionURL ? 1 : mbCount;
        const releases = Array.from({ length: count }, (_, index) => {
          const id = index
            ? sharedId.slice(0, -12) + String(index + 1).padStart(12, "0")
            : sharedId;
          return {
            id,
            url: editionURL.replace(sharedId, id),
            title: index ? `Edition ${index + 1}` : "MusicBrainz anthology",
            "artist-credit": [{ name: "MusicBrainz anthology" }],
            date: "2021-04-17",
            "track-count": 12,
            media: [{ format: "CD" }],
            score: 100,
          };
        });
        return HttpResponse.json({
          group_id: "group-1",
          operation_id: resultOperation(String(params.operationId)),
          payload: {
            count,
            offset,
            releases: releases.slice(offset, offset + (body.limit ?? 0)),
          },
        });
      },
    ),
  );

  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  function ReviewMount({
    sourceTags,
    selectedLocalReleaseId,
  }: {
    sourceTags?: Record<string, readonly string[] | null>;
    selectedLocalReleaseId?: string;
  }) {
    const { locale } = useI18n();
    const search = useManualSearchPicker({
      suggestedQuery: queryFromTags(sourceTags, false),
      groupId: "group-1",
      groupRevision: "revision-1",
      selectedLocalReleaseId,
      onSelectRelease,
      onSelectLocalRelease,
    });
    return (
      <MatchingReviewSearchView
        locale={locale}
        search={search}
        preparation={{
          value: officialURL,
          onValueChange: vi.fn(),
          onPrepare,
        }}
        sourceTags={sourceTags}
        createLocalReleaseHref="/local/create"
      />
    );
  }
  const view = (
    sourceTags?: Record<string, readonly string[] | null>,
    selectedLocalReleaseId?: string,
  ) => (
    <I18nProvider>
      <QueryClientProvider client={queryClient}>
        <LocaleToggle />
        <ReviewMount
          sourceTags={sourceTags}
          selectedLocalReleaseId={selectedLocalReleaseId}
        />
      </QueryClientProvider>
    </I18nProvider>
  );

  return {
    view,
    queryClient,
    localSearch,
    musicBrainzSearch,
    resultOperation,
    onPrepare,
    onSelectRelease,
    onSelectLocalRelease,
  };
}

it("shows Local and MusicBrainz editions with shared metadata and no relevance score or implicit selection", async () => {
  const {
    view,
    queryClient,
    localSearch,
    musicBrainzSearch,
    onPrepare,
    onSelectRelease,
    onSelectLocalRelease,
  } = editionSearchFixture();
  const { rerender } = render(
    view({ TITLE: ["Not an edition title"], ALBUM: null }),
  );
  await screen.findByRole("option", { name: "MusicBrainz" });
  const catalog = screen.getByRole("combobox", { name: "Catalog" });
  expect(catalog).toHaveValue("");
  expect(
    within(catalog).getByRole("option", { name: "All enabled catalogs" }),
  ).toHaveValue("");
  expect(within(catalog).getByRole("option", { name: "Local" })).toHaveValue(
    "local",
  );
  expect(
    within(catalog).getByRole("option", { name: "MusicBrainz" }),
  ).toHaveValue("musicbrainz");
  const query = screen.getByRole("textbox", {
    name: "Search catalogs",
  });
  expect(query).toHaveValue("");
  expect(
    screen.getByText("Results per page").closest("details"),
  ).not.toHaveAttribute("open");
  expect(
    screen.getByRole("link", {
      name: "Create a local release from this group",
    }),
  ).toHaveAttribute("href", "/local/create");
  const exact = screen.getByText("MusicBrainz MBID or link");
  expect(exact.closest("details")).not.toHaveAttribute("open");
  fireEvent.click(exact);
  expect(exact.closest("details")).toHaveAttribute("open");
  expect(
    screen.getByRole("textbox", { name: "Release MBID or official URL" }),
  ).toHaveValue(officialURL);
  fireEvent.click(screen.getByRole("button", { name: "Prepare release" }));
  expect(onPrepare).toHaveBeenCalledOnce();
  fireEvent.click(exact);

  rerender(
    view({
      album_artist: [" ", " Synthetic Artist "],
      ARTIST: ["Track artist"],
      ALBUM: ["Synthetic Compilation"],
      DATE: ["2024"],
      TITLE: ["Track title"],
    }),
  );
  const suggested = "Synthetic Artist Synthetic Compilation";
  expect(query).toHaveValue(suggested);
  expect(localSearch).not.toHaveBeenCalled();
  expect(musicBrainzSearch).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByText("Results 1–2 of 2");
  expect(localSearch).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ q: suggested, provider: "local", limit: "10" }),
  );
  expect(musicBrainzSearch).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      query: suggested,
      entity: "release",
      offset: 0,
      limit: 10,
    }),
  );

  fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByText("Results 1–2 of 2");
  const [[first], [fresh]] = musicBrainzSearch.mock.calls;
  expect(fresh.request_id).not.toBe(first.request_id);
  expect(fresh).toEqual({ ...first, request_id: fresh.request_id });

  const localRow = screen.getByText("Local anthology").closest("li");
  const musicBrainzRow = screen
    .getByText("MusicBrainz anthology")
    .closest("li");
  if (!localRow || !musicBrainzRow) throw new Error("Missing result rows");
  expect(
    within(localRow).getByText("Artist: Various Artists"),
  ).toBeInTheDocument();
  expect(localRow).toHaveTextContent(
    /Reissue.*Released: 2021-04.*Country: GB.*Tracks: 21.*Format: CD.*Edition label \(EX-01\)/,
  );
  expect(
    within(musicBrainzRow).getByText("Artist: MusicBrainz anthology"),
  ).toBeInTheDocument();
  expect(within(musicBrainzRow).getByText(/Tracks: 12/)).toBeInTheDocument();
  expect(
    within(musicBrainzRow).queryByText(/Search score|MusicBrainz score/),
  ).not.toBeInTheDocument();
  expect(localRow.nextElementSibling).toBe(musicBrainzRow);
  expect(within(localRow).queryByRole("link")).toBeNull();
  const link = within(musicBrainzRow).getByRole("link", {
    name: "Open edition in MusicBrainz",
  });
  expect(link).toHaveAttribute("href", editionURL);
  expect(link).toHaveAttribute("target", "_blank");
  expect(link).toHaveAttribute("rel", "noopener noreferrer");
  link.focus();
  expect(link).toHaveFocus();
  fireEvent.keyDown(link, { key: "Enter" });
  // jsdom does not dispatch the native keyboard click for an anchor.
  fireEvent.click(link, { detail: 0 });
  fireEvent.keyUp(link, { key: "Enter" });
  fireEvent.click(link, { detail: 1 });
  expect(onPrepare).toHaveBeenCalledOnce();
  expect(onSelectRelease).not.toHaveBeenCalled();
  expect(onSelectLocalRelease).not.toHaveBeenCalled();
  fireEvent.click(within(localRow).getByRole("button"));
  expect(onSelectLocalRelease).toHaveBeenCalledExactlyOnceWith(sharedId);
  expect(onSelectRelease).not.toHaveBeenCalled();
  rerender(view({ ALBUM: [suggested] }, sharedId));
  expect(within(localRow).getByRole("button")).toHaveAttribute(
    "aria-pressed",
    "true",
  );
  expect(within(musicBrainzRow).getByRole("button")).toHaveAttribute(
    "aria-pressed",
    "false",
  );
  fireEvent.click(within(musicBrainzRow).getByRole("button"));
  expect(onSelectRelease).toHaveBeenCalledExactlyOnceWith(sharedId);
  expect(onSelectLocalRelease).toHaveBeenCalledOnce();

  rerender(view({ ARTIST: ["Другой артист"], ALBUM: ["Другой альбом"] }));
  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));
  expect(
    screen.getByRole("textbox", { name: "Поиск по каталогам" }),
  ).toHaveValue(suggested);
  fireEvent.change(catalog, { target: { value: "local" } });
  expect(query).toHaveValue(suggested);
  fireEvent.change(query, { target: { value: "manual draft" } });
  rerender(view({ ALBUM: ["New album"] }));
  expect(query).toHaveValue("manual draft");
  expect(catalog).toHaveValue("local");
  expect(localSearch).toHaveBeenCalledTimes(2);
  expect(musicBrainzSearch).toHaveBeenCalledTimes(2);

  queryClient.clear();
});

async function openEditionSearch(mbCount = 1) {
  const fixture = editionSearchFixture(mbCount);
  const { unmount } = render(fixture.view({ ALBUM: ["Anthology"] }));
  await screen.findByRole("option", { name: "Local" });
  const catalog = screen.getByRole("combobox", { name: "Catalog" });
  return {
    ...fixture,
    unmount,
    select: (value: "local" | "musicbrainz") =>
      fireEvent.change(catalog, { target: { value } }),
    search: () =>
      fireEvent.click(screen.getByRole("button", { name: "Search" })),
  };
}

it.each([
  "catalog disabled",
  "group closed",
])("starts both catalogs and ignores late responses after %s", async (reason) => {
  const { search, queryClient, unmount } = await openEditionSearch();
  let release!: () => void;
  const pending = new Promise<void>((resolve) => {
    release = resolve;
  });
  const response = pending.then(() => ({
    status: 200 as const,
    headers: new Headers(),
    data: { items: [], total: 0, offset: 0, limit: 10 },
  }));
  const local = vi
    .spyOn(client, "listLocalProviderReleases")
    .mockReturnValueOnce(response);
  const start = vi.spyOn(client, "startIncomingGroupManualPickerSearch");
  const read = vi.spyOn(client, "getIncomingGroupManualPickerSearch");
  search();
  expect(local).toHaveBeenCalledOnce();
  expect(start).toHaveBeenCalledOnce();
  if (reason === "group closed") {
    unmount();
    expect(local.mock.calls[0][1]?.signal?.aborted).toBe(true);
    expect(start.mock.calls[0][2]?.signal?.aborted).toBe(true);
  } else {
    queryClient.setQueryData(client.getGetCatalogPoliciesQueryKey(), {
      status: 200,
      data: policies.map((item) => ({
        ...item,
        enabled: item.code === "local",
      })),
    });
    await waitFor(() =>
      expect(screen.queryByRole("option", { name: "MusicBrainz" })).toBeNull(),
    );
    expect(local.mock.calls[0][1]?.signal?.aborted).toBe(true);
    expect(start.mock.calls[0][2]?.signal?.aborted).toBe(true);
    queryClient.setQueryData(client.getGetCatalogPoliciesQueryKey(), {
      status: 200,
      data: policies,
    });
    await screen.findByRole("option", { name: "MusicBrainz" });
    expect(screen.getByRole("button", { name: "Search" })).toBeEnabled();
  }
  await act(async () => {
    release();
    await response;
  });
  expect(start).toHaveBeenCalledOnce();
  expect(read).not.toHaveBeenCalled();
  expect(screen.queryByText("MusicBrainz anthology")).toBeNull();
  expect(screen.queryByText("No matches found.")).toBeNull();
  queryClient.clear();
});

async function openFirstMixedPage() {
  const fixture = await openEditionSearch(3);
  fireEvent.click(screen.getByText("Results per page"));
  fireEvent.change(
    screen.getByRole("spinbutton", { name: "Number of results" }),
    { target: { value: "2" } },
  );
  fixture.search();
  await screen.findByText("Results 1–2 of 4");
  return fixture;
}

it("pages from Local into MusicBrainz and resets the page when changing catalog", async () => {
  const { localSearch, musicBrainzSearch, select, search, queryClient } =
    await openFirstMixedPage();
  expect(screen.getByText("Local anthology")).toBeVisible();
  expect(screen.getByText("MusicBrainz anthology")).toBeVisible();
  server.use(
    http.get(
      "/api/provider-catalog/releases",
      () => HttpResponse.json({ detail: "Local offline" }, { status: 503 }),
      { once: true },
    ),
  );
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText("Results 3–4 of 4");
  expect(screen.getByText("Edition 2")).toBeVisible();
  expect(screen.getByText("Edition 3")).toBeVisible();
  expect(screen.queryByText("Local anthology")).toBeNull();
  expect(
    musicBrainzSearch.mock.calls.map(([{ offset, limit }]) => [offset, limit]),
  ).toEqual([
    [0, 2],
    [1, 2],
  ]);

  expect(screen.getByRole("alert")).toHaveTextContent("Local offline");
  fireEvent.click(
    screen.getByRole("button", { name: "Retry reading results" }),
  );
  await waitFor(() =>
    expect(screen.getByRole("button", { name: "Search" })).toBeEnabled(),
  );
  expect(screen.queryByRole("alert")).toBeNull();
  expect(localSearch).toHaveBeenCalledTimes(2);
  expect(screen.getByText("Edition 2")).toBeVisible();
  expect(screen.getByText("Edition 3")).toBeVisible();
  expect(musicBrainzSearch).toHaveBeenCalledTimes(2);
  server.use(
    http.get(
      "/api/provider-catalog/releases",
      () => HttpResponse.json({ detail: "Local offline" }, { status: 503 }),
      { once: true },
    ),
  );
  search();
  await screen.findByText("Results 1–2 of 3");
  expect(screen.getByText("Edition 2")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText("Results 3–3 of 3");
  expect(screen.queryByText("Edition 2")).toBeNull();
  expect(screen.getByText("Edition 3")).toBeVisible();
  fireEvent.click(
    screen.getByRole("button", { name: "Retry reading results" }),
  );
  await screen.findByText("Results 1–2 of 4");
  expect(screen.getByText("Local anthology")).toBeVisible();
  expect(screen.getByText("MusicBrainz anthology")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText("Results 3–4 of 4");
  expect(screen.getByText("Edition 2")).toBeVisible();
  expect(screen.getByText("Edition 3")).toBeVisible();

  server.use(
    http.get(
      "/api/provider-catalog/releases",
      ({ request }) => {
        localSearch(Object.fromEntries(new URL(request.url).searchParams));
        return HttpResponse.json({ detail: "Local offline" }, { status: 503 });
      },
      { once: true },
    ),
  );
  fireEvent.click(screen.getByRole("button", { name: "Previous" }));
  await screen.findByText("MusicBrainz anthology");
  expect(screen.getByRole("alert")).toHaveTextContent("Local offline");
  expect(screen.getAllByRole("button", { name: /^Choose “/ })).toHaveLength(1);
  expect(screen.queryByText("Local anthology")).toBeNull();
  expect(screen.queryByText("Edition 2")).toBeNull();
  expect(screen.queryByText("Edition 3")).toBeNull();
  fireEvent.click(
    screen.getByRole("button", { name: "Retry reading results" }),
  );
  await screen.findByText("Local anthology");
  expect(screen.queryByRole("alert")).toBeNull();
  expect(screen.getByText("Results 1–2 of 4")).toBeVisible();
  expect(screen.getByText("MusicBrainz anthology")).toBeVisible();
  expect(screen.getAllByRole("button", { name: /^Choose “/ })).toHaveLength(2);
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText("Results 3–4 of 4");
  expect(screen.getByText("Edition 2")).toBeVisible();
  expect(screen.getByText("Edition 3")).toBeVisible();
  expect(screen.getAllByRole("button", { name: /^Choose “/ })).toHaveLength(2);
  expect(screen.queryByText("MusicBrainz anthology")).toBeNull();
  expect(screen.queryByText("Local anthology")).toBeNull();
  expect(localSearch.mock.calls.slice(-3)).toMatchObject([
    [{ offset: "0", limit: "2" }],
    [{ offset: "0", limit: "2" }],
    [{ offset: "2", limit: "2" }],
  ]);
  // Recovery fills the reserved Local slot without another MB request.
  expect(musicBrainzSearch.mock.calls.slice(-3)).toMatchObject([
    [{ offset: 1, limit: 2 }],
    [{ offset: 0, limit: 1 }],
    [{ offset: 1, limit: 2 }],
  ]);

  const localPages = localSearch.mock.calls.length;
  select("musicbrainz");
  expect(screen.queryByText("Edition 3")).toBeNull();
  search();
  await screen.findByText("Results 1–2 of 3");
  expect(localSearch).toHaveBeenCalledTimes(localPages);
  expect(musicBrainzSearch).toHaveBeenLastCalledWith(
    expect.objectContaining({ offset: 0, limit: 2 }),
  );
  select("local");
  search();
  await screen.findByText("Results 1–1 of 1");
  expect(screen.getByText("Local anthology")).toBeVisible();
  expect(screen.queryByText("MusicBrainz anthology")).toBeNull();
  expect(musicBrainzSearch).toHaveBeenCalledTimes(9);
  queryClient.clear();
});

it("restarts the combined list when retrying Local changes its total", async () => {
  const { musicBrainzSearch, queryClient } = await openFirstMixedPage();
  server.use(
    http.get(
      "/api/provider-catalog/releases",
      () => HttpResponse.json({ detail: "Local offline" }, { status: 503 }),
      { once: true },
    ),
    http.get("/api/incoming-groups/group-1/manual-search/2", () =>
      HttpResponse.json({ detail: "Page unavailable" }, { status: 503 }),
    ),
  );
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText(/Page unavailable/);
  const local = screen
    .getAllByRole("alert")
    .find((alert) => alert.textContent?.includes("Local offline"));
  if (!local) throw new Error("Missing Local retry");
  expect(screen.getByRole("button", { name: "Previous" })).toBeEnabled();
  // A second Local edition appeared while both catalogs were offline.
  const offsets: number[] = [];
  server.use(
    http.get("/api/provider-catalog/releases", ({ request }) => {
      const offset = Number(new URL(request.url).searchParams.get("offset"));
      offsets.push(offset);
      const items = [sharedId, "22222222-2222-4222-8222-222222222222"].map(
        (id, index) => ({
          id,
          provider_code: "local",
          title: `Local ${index + 1}`,
        }),
      );
      return HttpResponse.json({
        items: items.slice(offset),
        total: 2,
        limit: 2,
        offset,
      });
    }),
  );
  fireEvent.click(within(local).getByRole("button"));
  await screen.findByText("Results 1–2 of 5");
  expect(offsets).toEqual([2, 0]);
  expect(screen.getByText("Local 1")).toBeVisible();
  expect(screen.getByText("Local 2")).toBeVisible();
  expect(screen.queryByText("MusicBrainz anthology")).toBeNull();
  expect(screen.queryByRole("alert")).toBeNull();
  expect(musicBrainzSearch).toHaveBeenCalledTimes(3);
  const [, [failed], [replacement]] = musicBrainzSearch.mock.calls;
  expect(failed).toMatchObject({ offset: 1, limit: 2 });
  expect(replacement).toMatchObject({ offset: 0, limit: 1 });
  expect(replacement.request_id).not.toBe(failed.request_id);
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText("Results 3–4 of 5");
  expect(screen.getByText("MusicBrainz anthology")).toBeVisible();
  expect(screen.getByText("Edition 2")).toBeVisible();

  server.use(
    http.post(
      "/api/incoming-groups/group-1/manual-search",
      () => HttpResponse.json({ detail: "MB offline" }, { status: 503 }),
      { once: true },
    ),
  );
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText(/MB offline/);
  expect(screen.queryByText("No matches found.")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Previous" }));
  await screen.findByText("Results 3–4 of 5");
  expect(screen.getByText("MusicBrainz anthology")).toBeVisible();
  expect(screen.getByText("Edition 2")).toBeVisible();
  expect(musicBrainzSearch).toHaveBeenLastCalledWith(
    expect.objectContaining({ offset: 0, limit: 2 }),
  );

  server.use(
    http.get("/api/incoming-groups/group-1/manual-search/6", () =>
      HttpResponse.json({
        group_id: "group-1",
        operation_id: "6",
        payload: { count: 2, offset: 2, releases: [] },
      }),
    ),
  );
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "MusicBrainz returned invalid search results.",
  );
  expect(screen.getByRole("button", { name: "Search" })).toBeEnabled();

  // An admitted page can lose both status channels before its first
  // snapshot or after a queued snapshot. Normal waiting still blocks paging.
  const statusReads = vi.fn();
  server.use(
    http.get("/api/operations/7", () => {
      statusReads();
      return new HttpResponse(null, { status: 503 });
    }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Previous" }));
  await screen.findByText(/503/);
  const previous = screen.getByRole("button", { name: "Previous" });
  expect(previous).toBeEnabled();
  const subscription = vi.mocked(subscribeToOperation).mock.calls.at(-1);
  if (!subscription || subscription[0] !== "7")
    throw new Error("Missing page subscription");
  act(() =>
    subscription[1]({
      id: "7",
      kind: "provider_fetch",
      state: "queued",
      stage: "search",
      bytes_completed: 0,
      created_at: "2026-11-14T00:00:00Z",
      updated_at: "2026-11-14T00:00:01Z",
    }),
  );
  expect(previous).toBeDisabled();
  expect(screen.getByRole("button", { name: "Search" })).toBeDisabled();
  act(() => subscription[2](new Error("Status stream unavailable")));
  await waitFor(() => expect(statusReads).toHaveBeenCalledTimes(2));
  expect(previous).toBeEnabled();
  fireEvent.click(previous);
  await screen.findByText("Results 1–2 of 5");
  expect(screen.queryByRole("alert")).toBeNull();

  // The next page starts at MB offset 2. A changed Local total resets it
  // to zero while that POST is still in flight.
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText("Results 3–4 of 5");
  server.use(
    http.get("/api/provider-catalog/releases", ({ request }) => {
      const offset = Number(new URL(request.url).searchParams.get("offset"));
      return HttpResponse.json({ items: [], total: 0, limit: 2, offset });
    }),
  );
  let releasePost!: () => void;
  const postGate = new Promise<void>((resolve) => {
    releasePost = resolve;
  });
  const post = client.startIncomingGroupManualPickerSearch;
  let cancelled = false;
  const corrected = vi.fn();
  const admissions = vi
    .spyOn(client, "startIncomingGroupManualPickerSearch")
    .mockImplementationOnce(async (_group, _body, options) => {
      options?.signal?.addEventListener("abort", () => {
        cancelled = true;
      });
      await postGate;
      return {
        headers: new Headers(),
        status: 202 as const,
        data: { operation_id: "obsolete" },
      };
    })
    .mockImplementationOnce((...args) => {
      corrected(cancelled);
      return post(...args);
    });
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByText("Results 1–2 of 3");
  expect(corrected).toHaveBeenCalledWith(true);
  expect(admissions.mock.calls.map(([, body]) => body.offset)).toEqual([2, 0]);
  await act(async () => {
    releasePost();
    await admissions.mock.results[0].value;
  });
  expect(screen.getByText("MusicBrainz anthology")).toBeVisible();
  expect(screen.queryByRole("alert")).toBeNull();
  admissions.mockRestore();

  server.use(
    http.get("/api/provider-catalog/releases", () =>
      HttpResponse.json({ items: [], total: 0, limit: 2, offset: 0 }),
    ),
    http.post("/api/incoming-groups/group-1/manual-search", () =>
      HttpResponse.json({ detail: "MusicBrainz offline" }, { status: 503 }),
    ),
  );
  fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByText(/MusicBrainz offline/);
  expect(screen.queryByText("No matches found.")).toBeNull();

  server.use(
    http.get("/api/provider-catalog/releases", () =>
      HttpResponse.json({
        items: [{ id: sharedId, provider_code: "local", title: "Short" }],
        total: 3,
        offset: 0,
        limit: 2,
      }),
    ),
    http.post("/api/incoming-groups/group-1/manual-search", () =>
      HttpResponse.json({ operation_id: "short" }, { status: 202 }),
    ),
    http.get("/api/incoming-groups/group-1/manual-search/short", () =>
      HttpResponse.json({
        group_id: "group-1",
        operation_id: "short",
        payload: {
          count: 3,
          offset: 0,
          releases: [{ id: sharedId, title: "Short" }],
        },
      }),
    ),
  );
  fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await waitFor(() =>
    expect(screen.getAllByText(/invalid search results/)).toHaveLength(2),
  );
  expect(screen.queryByText("Short")).toBeNull();
  queryClient.clear();
});

it("routes an official release URL only to MusicBrainz and rejects it in Local", async () => {
  const { localSearch, musicBrainzSearch, select, search, queryClient } =
    await openEditionSearch();
  fireEvent.change(screen.getByRole("textbox", { name: "Search catalogs" }), {
    target: { value: officialURL },
  });
  search();
  await screen.findByText("MusicBrainz anthology");
  expect(musicBrainzSearch).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ query: officialURL, limit: 10, offset: 0 }),
  );
  const rejected = vi.fn();
  const foreign = `https://other.invalid/release/${sharedId}`;
  server.use(
    http.post(
      "/api/incoming-groups/group-1/manual-search",
      async ({ request }) => {
        rejected(await request.json());
        return HttpResponse.json({ detail: "invalid" }, { status: 422 });
      },
    ),
  );
  fireEvent.change(screen.getByRole("textbox", { name: "Search catalogs" }), {
    target: { value: foreign },
  });
  search();
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "No selected catalog recognizes this release link.",
  );
  expect(rejected).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ query: foreign }),
  );
  expect(screen.queryByText("MusicBrainz anthology")).toBeNull();
  select("local");
  search();
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "No selected catalog recognizes this release link.",
  );
  expect(screen.queryByText("MusicBrainz anthology")).toBeNull();
  expect(localSearch).not.toHaveBeenCalled();
  expect(musicBrainzSearch).toHaveBeenCalledOnce();
  expect(rejected).toHaveBeenCalledOnce();
  queryClient.clear();
});

it.each([
  ["Local", "unavailable"],
  ["MusicBrainz", "unavailable"],
  ["Local", "wrong offset"],
  ["MusicBrainz", "wrong operation"],
])("retries only %s after %s", async (failed, reason) => {
  const {
    localSearch,
    musicBrainzSearch,
    resultOperation,
    search,
    queryClient,
  } = await openEditionSearch();
  const unavailable = () =>
    HttpResponse.json({ detail: `${failed} unavailable` }, { status: 503 });
  const localFailed = failed === "Local";
  if (reason === "wrong operation") {
    resultOperation.mockReturnValueOnce("different-operation");
  } else if (reason === "wrong offset") {
    server.use(
      http.get(
        "/api/provider-catalog/releases",
        () => HttpResponse.json({ items: [], total: 1, limit: 10, offset: 1 }),
        { once: true },
      ),
    );
  } else {
    server.use(
      localFailed
        ? http.get("/api/provider-catalog/releases", unavailable, {
            once: true,
          })
        : http.post("/api/incoming-groups/group-1/manual-search", unavailable, {
            once: true,
          }),
    );
  }
  search();
  const other = localFailed ? "MusicBrainz anthology" : "Local anthology";
  await screen.findByText(other);
  const alert = await screen.findByRole("alert");
  expect(alert).toHaveTextContent(failed);
  if (reason !== "unavailable") {
    expect(alert).toHaveTextContent("invalid search results");
  }
  expect(screen.queryByText(`${failed} anthology`)).toBeNull();
  fireEvent.click(
    await screen.findByRole("button", { name: "Retry reading results" }),
  );
  expect(screen.getByText(other)).toBeVisible();
  await screen.findByText("Results 1–2 of 2");
  expect(screen.getByText("Local anthology")).toBeVisible();
  expect(screen.getByText("MusicBrainz anthology")).toBeVisible();
  expect(screen.queryByRole("alert")).toBeNull();
  expect(localSearch).toHaveBeenCalledOnce();
  expect(musicBrainzSearch).toHaveBeenCalledOnce();
  expect(resultOperation).toHaveBeenCalledTimes(
    reason === "wrong operation" ? 2 : 1,
  );
  queryClient.clear();
});

it("keeps duplicate-check routes distinct for identical Local and external IDs", async () => {
  const { localSearch, musicBrainzSearch, queryClient } =
    editionSearchFixture();
  const both = { catalogs: ["local", "musicbrainz"], key: "both" };
  const args = ["group-1", "revision", "Artist", "Anthology"] as const;
  server.use(
    http.get(
      "/api/provider-catalog/releases",
      () => HttpResponse.json({}, { status: 503 }),
      { once: true },
    ),
  );
  const details = vi.fn();
  server.use(
    http.get("/api/provider-catalog/releases/:id", ({ params }) => {
      details(params.id);
      return HttpResponse.json({
        id: details.mock.calls.length === 1 ? sharedId : params.id,
        kind: "release",
        provider_code: "local",
        tracks: [
          {
            id: "opening",
            displayed_number: " ",
            position: 0,
            recording_title: "Opening",
            recording_duration_ms: 90000,
          },
        ],
      });
    }),
  );
  const partial = await checkLocalReleaseEditions(...args, both);
  expect(partial.failedCatalogs).toEqual(["Local"]);
  expect(partial.hits.map((hit) => hit.selection)).toEqual([
    { kind: "prepare", id: sharedId },
  ]);
  const { hits, failedCatalogs } = await checkLocalReleaseEditions(
    ...args,
    both,
    undefined,
    partial,
  );
  expect(failedCatalogs).toEqual([]);
  expect(musicBrainzSearch).toHaveBeenCalledOnce();
  expect(localSearch).toHaveBeenCalledWith(
    expect.objectContaining({ q: "Artist Anthology" }),
  );
  expect(musicBrainzSearch).toHaveBeenCalledWith(
    expect.objectContaining({ query: "Artist Anthology" }),
  );
  expect(hits.map((hit) => hit.selection)).toEqual([
    { kind: "local", id: sharedId },
    { kind: "prepare", id: sharedId },
  ]);
  expect(hits[0].id).not.toBe(hits[1].id);
  expect(hits[0]).toMatchObject({
    year: "2021-04",
    country: "GB",
    disambiguation: "Reissue",
    trackCount: 21,
  });
  expect(hits[1].loadTracks).toBeUndefined();
  expect(hits[1]).toMatchObject({
    href: editionURL,
    year: "2021-04-17",
    trackCount: 12,
    mediaCount: 1,
  });

  const offsets: number[] = [];
  const queries: (string | null)[] = [];
  // Local matches credit substrings. Equal titles are ordered by release ID,
  // so all 26 are valid candidates and the requested artist comes last.
  const cards = Array.from({ length: 26 }, (_, index) => ({
    id: sharedId.slice(0, -2) + String(index).padStart(2, "0"),
    provider_code: "local",
    title: "Anthology",
    kind: "release",
    tracks: [],
    edition: {
      artist_credit: index === 25 ? "Artist" : `Artist ${index + 1}`,
    },
  }));
  let incomplete = true;
  server.use(
    http.get("/api/provider-catalog/releases", ({ request }) => {
      const params = new URL(request.url).searchParams;
      const offset = Number(params.get("offset"));
      const limit = Number(params.get("limit"));
      offsets.push(offset);
      queries.push(params.get("q"));
      return HttpResponse.json({
        items: incomplete && offset ? [] : cards.slice(offset, offset + limit),
        total: cards.length,
        offset,
        limit,
      });
    }),
  );
  let complete = await checkLocalReleaseEditions(...args, both);
  expect(complete.failedCatalogs).toEqual([]);
  expect(complete.hits).toHaveLength(26);
  expect(complete.localNext).toMatchObject({ offset: 25, total: 26 });
  await expect(
    loadMoreEditions(
      { ...complete, key: "another draft" },
      new AbortController().signal,
      "localNext",
    ),
  ).rejects.toThrow("Stale edition cursor");
  const onUseRelease = vi.fn();
  const editor = () => (
    <LocalReleaseEditor
      locale="en"
      incomingLabel="Group"
      suggestedArtist={args[2]}
      suggestedTitle={args[3]}
      groupDraft={{}}
      artists={[]}
      recordings={[]}
      checkRelease={async () => complete.hits}
      checkedHits={complete.hits}
      moreEditions={
        complete.localNext
          ? [
              {
                key: "local",
                provider: "Local",
                load: async (signal) => {
                  complete = await loadMoreEditions(
                    complete,
                    signal,
                    "localNext",
                  );
                  view.rerender(editor());
                  return complete.hits;
                },
              },
            ]
          : []
      }
      findRecordings={vi.fn()}
      findArtists={vi.fn()}
      saveRecording={vi.fn()}
      saveArtist={vi.fn()}
      useGenreCatalog={vi.fn()}
      onUseRelease={onUseRelease}
      onSave={vi.fn()}
      onCancel={vi.fn()}
    />
  );
  const view = render(editor());
  fireEvent.click(screen.getByRole("button", { name: "Check editions" }));
  const list = await screen.findByRole("list", { name: "Existing editions" });
  expect(offsets).toEqual([0]);
  expect(within(list).getAllByText("Anthology")).toHaveLength(25);
  expect(within(list).queryByText("Artist: Artist")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Load more · Local" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Local");
  expect(offsets).toEqual([0, 25]);
  expect(complete.failedCatalogs).toEqual([]);
  expect(within(list).getAllByText("Anthology")).toHaveLength(25);
  incomplete = false;
  fireEvent.click(
    screen.getByRole("button", { name: "Retry loading · Local" }),
  );
  await within(list).findByText("Artist: Artist");
  expect(offsets).toEqual([0, 25, 25]);
  expect(queries).toEqual(Array(3).fill("Artist Anthology"));
  expect(complete.localNext).toBeUndefined();
  expect(complete.failedCatalogs).toEqual([]);
  expect(complete.hits.slice(0, 26).map((hit) => hit.artist)).toEqual(
    cards.map((card) => card.edition.artist_credit),
  );
  expect(complete.hits[25].selection).toEqual({
    kind: "local",
    id: cards[25].id,
  });
  expect(musicBrainzSearch).toHaveBeenCalledTimes(2);

  expect(within(list).getAllByText("Anthology")).toHaveLength(26);
  expect(onUseRelease).not.toHaveBeenCalled();
  const target = within(list).getByText("Artist: Artist").closest("li");
  if (!target) throw new Error("Missing requested artist");
  expect(within(target).getByText("Local")).toBeVisible();
  expect(within(target).getByText("Anthology")).toBeVisible();
  expect(details).not.toHaveBeenCalled();
  const summary = within(target).getByText("Tracklist");
  fireEvent.click(summary);
  const error = await within(target).findByRole("alert");
  expect(within(target).queryByText("Opening")).toBeNull();
  expect(within(list).getAllByText("Anthology")).toHaveLength(26);
  fireEvent.click(summary);
  await waitFor(() => expect(error).not.toBeInTheDocument());
  fireEvent.click(summary);
  const tracks = await within(target).findByRole("list", { name: "Anthology" });
  expect(within(tracks).getByText("1")).toBeVisible();
  expect(within(tracks).getByText("Opening")).toBeVisible();
  expect(within(tracks).getByText("1:30")).toBeVisible();
  expect(details.mock.calls).toEqual([[cards[25].id], [cards[25].id]]);
  fireEvent.click(
    within(target).getByRole("button", { name: "Return with this edition" }),
  );
  expect(onUseRelease).toHaveBeenCalledExactlyOnceWith(
    JSON.stringify(["local", cards[25].id]),
  );
  queryClient.clear();
});

it("checks only applicable enabled catalogs and invalidates partial pages on policy or query change", async () => {
  const { localSearch, musicBrainzSearch, queryClient } =
    editionSearchFixture(26);
  const both = { catalogs: ["local", "musicbrainz"], key: "both" };
  const args = ["group-1", "revision", "Artist"] as const;
  server.use(
    http.post(
      "/api/incoming-groups/group-1/manual-search",
      () => HttpResponse.json({}, { status: 503 }),
      { once: true },
    ),
  );
  const partial = await checkLocalReleaseEditions(...args, "Album", both);
  expect(partial.failedCatalogs).toEqual(["MusicBrainz"]);
  const local = await checkLocalReleaseEditions(
    ...args,
    "Album",
    { catalogs: ["local"], key: "local" },
    undefined,
    partial,
  );
  expect(local.failedCatalogs).toEqual([]);
  expect(localSearch).toHaveBeenCalledTimes(2);
  expect(musicBrainzSearch).not.toHaveBeenCalled();
  const another = await checkLocalReleaseEditions(
    ...args,
    "Another",
    both,
    undefined,
    partial,
  );
  expect(another.hits).toHaveLength(26);
  expect(another.next).toMatchObject({ offset: 25, limit: 25 });
  expect(musicBrainzSearch).toHaveBeenCalledOnce();
  server.use(
    http.get(
      "/api/incoming-groups/group-1/manual-search/2",
      () => HttpResponse.json({}, { status: 503 }),
      { once: true },
    ),
  );
  const { signal } = new AbortController();
  await expect(loadMoreEditions(another, signal)).rejects.toThrow();
  expect(another.hits).toHaveLength(26);
  const complete = await loadMoreEditions(another, signal);
  expect(complete.hits.slice(0, 26)).toEqual(another.hits);
  expect(complete.hits[26].title).toBe("Edition 26");
  expect(complete.next).toBeUndefined();
  expect(musicBrainzSearch.mock.calls.map(([body]) => body.offset)).toEqual([
    0, 25, 25,
  ]);
  expect(localSearch).toHaveBeenCalledTimes(3);
  const direct = await checkLocalReleaseEditions(...args, editionURL, both);
  expect(direct.failedCatalogs).toEqual([]);
  expect(direct.hits).toHaveLength(1);
  expect(musicBrainzSearch).toHaveBeenLastCalledWith(
    expect.objectContaining({ query: editionURL }),
  );
  expect(localSearch).toHaveBeenCalledTimes(3);

  const first = { id: sharedId, title: "Same title" };
  const second = { ...first, id: "abcdefab-cdef-4abc-8def-abcdefabcdef" };
  let releases = [first, second];
  server.use(
    http.get(
      "/api/incoming-groups/group-1/manual-search/:operationId",
      ({ params }) =>
        HttpResponse.json({
          group_id: "group-1",
          operation_id: params.operationId,
          payload: { count: releases.length, offset: 0, releases },
        }),
    ),
  );
  // A malformed MB page must not hide Local or count as a successful miss.
  // Use a distinct second ID to isolate canonical spelling from uniqueness.
  for (const invalid of [
    { ...second, id: first.id, title: "Another title" },
    { ...second, title: "   " },
    { ...second, id: second.id.toUpperCase() },
    { ...second, id: ` ${second.id} ` },
  ]) {
    releases = [first, invalid];
    const failed = await checkLocalReleaseEditions(...args, "Album", both);
    expect(failed.failedCatalogs).toEqual(["MusicBrainz"]);
    expect(failed.pages.has("musicbrainz")).toBe(false);
    expect(failed.hits.map((hit) => hit.title)).toEqual(["Local anthology"]);
  }
  releases = [first, second];
  const valid = await checkLocalReleaseEditions(...args, "Album", both);
  expect(valid.failedCatalogs).toEqual([]);
  expect(valid.pages.get("musicbrainz")?.map((hit) => hit.selection)).toEqual([
    { kind: "prepare", id: first.id },
    { kind: "prepare", id: second.id },
  ]);
  releases = [];
  const empty = await checkLocalReleaseEditions(...args, "Album", both);
  expect(empty.failedCatalogs).toEqual([]);
  expect(empty.pages.get("musicbrainz")).toEqual([]);
  queryClient.clear();
});
