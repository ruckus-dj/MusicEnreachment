import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { afterEach, expect, it, vi } from "vitest";
import { subscribeToOperation } from "../../api/client/operations";
import { getGetIncomingGroupManualPickerSearchQueryKey } from "../../api/generated/client";
import type { ManualPickerSearchBody } from "../../api/generated/client.schemas";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { server } from "../../test/server";
import { ManualSearchOutlet } from "../../ui/features/matching/ManualSearchOutlet";
import { MatchingReviewSearchView } from "../../ui/features/matching/MatchingReviewSearchView";
import { useManualSearchPicker } from "./ManualSearchPicker";

const { unsubscribe } = vi.hoisted(() => ({ unsubscribe: vi.fn() }));

vi.mock("../../api/client/operations", () => ({
  subscribeToOperation: vi.fn(() => unsubscribe),
}));

const freeformQuery = "anacondaz выходи за меня";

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
  server.use(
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
                          title: "Выходи за меня",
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

  expect(screen.getAllByText("Выходи за меня")).toHaveLength(2);
  expect(screen.getByText("(deluxe edition)")).toBeInTheDocument();
  const cdDetails = screen.getByText(/Released: 2019-05-17/);
  expect(cdDetails).toHaveTextContent("Country: RU");
  expect(cdDetails).toHaveTextContent("Tracks: 12");
  expect(cdDetails).toHaveTextContent("Format: CD");
  expect(cdDetails).toHaveTextContent(
    "Labels: Warner Music Russia (5054197-1)",
  );
  expect(cdDetails).toHaveTextContent("MusicBrainz score: 100");
  expect(screen.getByText(/Format: Vinyl \/ CD · 2 discs/)).toHaveTextContent(
    "MusicBrainz score: 98",
  );
  expect(
    screen.getByRole("button", {
      name: /Choose “Выходи за меня” \(deluxe edition, Artist: Anacondaz,.*Format: CD/,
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
      ...getGetIncomingGroupManualPickerSearchQueryKey(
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
      name: /Выбрать «Выходи за меня \(live\)» \(Исполнитель: Anacondaz,.*2021-11-12/,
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
          ...getGetIncomingGroupManualPickerSearchQueryKey(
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
  expect(screen.getByRole("alert").textContent).toBe(
    "MusicBrainz returned invalid search results.",
  );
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

  queryClient.clear();
});

it("shows a localized fallback for a detail-less rejection without extra requests", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);

  let starts = 0;
  server.use(
    http.post("/api/incoming-groups/group-1/manual-search", () => {
      starts += 1;
      return HttpResponse.json(
        { title: "Service Unavailable" },
        { status: 503 },
      );
    }),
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
  expect(starts).toBe(1);

  queryClient.clear();
});

it("shows Local and MusicBrainz editions with shared metadata and no relevance score or implicit selection", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);

  const localReleaseId = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
  const musicBrainzReleaseId = "11111111-1111-4111-8111-111111111111";
  const onSelectRelease = vi.fn();
  const onSelectLocalRelease = vi.fn();
  const onPrepare = vi.fn();
  const localSearch = vi.fn();
  const musicBrainzSearch = vi.fn();
  server.use(
    http.get("/api/provider-catalog/releases", ({ request }) => {
      localSearch(new URL(request.url).searchParams.get("q"));
      return HttpResponse.json({
        items: [
          {
            id: localReleaseId,
            title: "Local anthology",
            provider_code: "local",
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
        ],
        total: 1,
        limit: 10,
        offset: 0,
      });
    }),
    http.post(
      "/api/incoming-groups/group-1/manual-search",
      async ({ request }) => {
        musicBrainzSearch(await request.json());
        return HttpResponse.json(
          { operation_id: "operation-1" },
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
    http.get("/api/incoming-groups/group-1/manual-search/:operationId", () =>
      HttpResponse.json({
        payload: {
          count: 1,
          offset: 0,
          releases: [
            {
              id: musicBrainzReleaseId,
              title: "MusicBrainz anthology",
              "artist-credit": [{ name: "MusicBrainz anthology" }],
              "track-count": 12,
              score: 100,
            },
          ],
        },
      }),
    ),
  );

  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  function ReviewMount({
    sourceTags,
  }: {
    sourceTags?: Record<string, readonly string[] | null>;
  }) {
    const { locale } = useI18n();
    const search = useManualSearchPicker({
      groupId: "group-1",
      groupRevision: "revision-1",
      onSelectRelease,
      onSelectLocalRelease,
    });
    return (
      <MatchingReviewSearchView
        locale={locale}
        search={search}
        preparation={{
          value: `https://musicbrainz.org/release/${musicBrainzReleaseId}`,
          onValueChange: vi.fn(),
          onPrepare,
        }}
        sourceTags={sourceTags}
        createLocalReleaseHref="/local/create"
      />
    );
  }
  const view = (sourceTags?: Record<string, readonly string[] | null>) => (
    <I18nProvider>
      <QueryClientProvider client={queryClient}>
        <LocaleToggle />
        <ReviewMount sourceTags={sourceTags} />
      </QueryClientProvider>
    </I18nProvider>
  );

  const { rerender } = render(
    view({ TITLE: ["Not an edition title"], ALBUM: null }),
  );
  const query = screen.getByRole("textbox", {
    name: "Artist, release title, or both",
  });
  expect(query).toHaveAccessibleDescription("Searches Local and MusicBrainz.");
  expect(
    screen.queryByRole("button", { name: "Use file tags" }),
  ).not.toBeInTheDocument();
  expect(
    screen.getByText("Results per page").closest("details"),
  ).not.toHaveAttribute("open");
  expect(
    screen.getByRole("link", { name: "Create your own release" }),
  ).toHaveAttribute("href", "/local/create");
  const exact = screen.getByText("Use a MusicBrainz MBID or link");
  expect(exact.closest("details")).not.toHaveAttribute("open");
  fireEvent.click(exact);
  expect(exact.closest("details")).toHaveAttribute("open");
  expect(
    screen.getByRole("textbox", { name: "Release MBID or official URL" }),
  ).toHaveValue(`https://musicbrainz.org/release/${musicBrainzReleaseId}`);
  fireEvent.click(screen.getByRole("button", { name: "Prepare release" }));
  expect(onPrepare).toHaveBeenCalledOnce();
  fireEvent.click(exact);

  fireEvent.change(query, { target: { value: "manual draft" } });
  rerender(
    view({
      album_artist: [" ", " Synthetic Artist "],
      ARTIST: ["Track artist"],
      ALBUM: ["Synthetic Compilation"],
      DATE: ["2024"],
      TITLE: ["Track title"],
    }),
  );
  expect(query).toHaveValue("manual draft");
  const replacement = screen.getByRole("button", {
    name: "Replace query with file tags",
  });
  const suggested = "Synthetic Artist Synthetic Compilation";
  expect(replacement).toHaveAccessibleDescription(suggested);
  fireEvent.click(replacement);
  expect(query).toHaveValue(suggested);
  expect(query).toHaveFocus();
  expect(localSearch).not.toHaveBeenCalled();
  expect(musicBrainzSearch).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByText("Results 1–2 of 2");
  expect(localSearch).toHaveBeenCalledExactlyOnceWith(suggested);
  expect(musicBrainzSearch).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      query: suggested,
      entity: "release",
      offset: 0,
      limit: 9,
    }),
  );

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
    within(musicBrainzRow).queryByText(/MusicBrainz score/),
  ).not.toBeInTheDocument();
  expect(onSelectRelease).not.toHaveBeenCalled();
  expect(onSelectLocalRelease).not.toHaveBeenCalled();

  rerender(view({ ARTIST: ["Другой артист"], ALBUM: ["Другой альбом"] }));
  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));
  expect(
    screen.getByRole("textbox", { name: "Артист, название издания или оба" }),
  ).toHaveValue(suggested);
  expect(
    screen.getByRole("button", { name: "Заменить запрос тегами файла" }),
  ).toHaveAccessibleDescription("Другой артист Другой альбом");
  expect(localSearch).toHaveBeenCalledOnce();
  expect(musicBrainzSearch).toHaveBeenCalledOnce();

  queryClient.clear();
});
