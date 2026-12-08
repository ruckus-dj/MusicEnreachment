import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { afterEach, expect, it, vi } from "vitest";
import { server } from "../../test/server";
import {
  type LibraryArtistReader,
  LibraryArtistRoute,
} from "../../ui/features/library/LibraryArtistRoute";
import { useProductionLibraryArtistModel } from "./LibraryArtistScreen";

const artistId = "123e4567-e89b-42d3-a456-426614174000";
const releaseId = "3f1c8e59-2a4b-4c7d-9e0f-1a2b3c4d5e6f";

const useArtistReader: LibraryArtistReader = (request) => ({
  page: useProductionLibraryArtistModel(request),
});

function ArtistRouteUnderTest({ artistId }: { artistId: string }) {
  return <LibraryArtistRoute artistId={artistId} useModel={useArtistReader} />;
}

const artistSummary = {
  artist_count: 1,
  release_count: 1,
  position_count: 2,
  published_position_count: 1,
};

/** Opens the collapsed details only when it is not already expanded. */
async function openArtistDetails() {
  const details = await screen.findByRole("button", { name: "Details" });
  if (details.getAttribute("aria-expanded") !== "true")
    fireEvent.click(details);
  await waitFor(() => expect(details).toHaveAttribute("aria-expanded", "true"));
  return details;
}

/** Minimal mounted surface for filter-route tests without edition fixtures. */
function artistScreenMocks(recordReleaseQuery: (url: URL) => void) {
  return [
    http.get(`*/api/library/artists/${artistId}`, () =>
      HttpResponse.json({
        id: artistId,
        name: "Artist",
        disambiguation: null,
        genres: [],
        provider_links: [],
        release_count: 1,
        position_count: 2,
        available_position_count: 1,
        published_position_count: 1,
      }),
    ),
    http.get(`*/api/library/artists/${artistId}/details`, () =>
      HttpResponse.json({
        id: artistId,
        name: "Artist",
        disambiguation: null,
        revision: 1,
        publication_applied: false,
      }),
    ),
    http.get(`*/api/library/artists/${artistId}/metadata`, () =>
      HttpResponse.json({
        revision: 1,
        envelope: {
          version: 1,
          scope: "artist",
          desired: {
            sort_name: { state: "absent" },
            genre: { state: "absent" },
          },
        },
        publication_applied: false,
        provider_genre_baseline: null,
      }),
    ),
    http.get("*/api/library/releases", ({ request }) => {
      recordReleaseQuery(new URL(request.url));
      return HttpResponse.json({
        items: [],
        total: 0,
        limit: 50,
        offset: 0,
        summary: artistSummary,
      });
    }),
  ];
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  window.location.hash = "";
});

it("shows the artist's persistent MusicBrainz issue above details", async () => {
  server.use(...artistScreenMocks(() => {}));
  server.use(
    http.get(`*/api/library/artists/${artistId}/details`, () =>
      HttpResponse.json({
        id: artistId,
        name: "Artist",
        disambiguation: null,
        revision: 1,
        publication_applied: false,
        musicbrainz_issue: {
          status: "not_found",
          can_rematch: true,
          observed_at: "2026-01-01T00:00:00Z",
        },
      }),
    ),
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <ArtistRouteUnderTest artistId={artistId} />
    </QueryClientProvider>,
  );
  expect(
    await screen.findByText(/MusicBrainz could not find this artist/),
  ).toBeVisible();
});

it("reads provider editions only when the absent release group's chooser opens", async () => {
  const groupId = "423e4567-e89b-42d3-a456-426614174003";
  let editionRequests = 0;
  server.use(...artistScreenMocks(() => {}));
  server.use(
    http.get("*/api/library/releases", () =>
      HttpResponse.json({
        items: [
          {
            kind: "missing_release_group",
            missing_release_group: {
              provider_code: "musicbrainz",
              provider_key: groupId,
              title: "Absent album",
              artists: [],
              original_release_date: null,
            },
          },
        ],
        total: 1,
        limit: 50,
        offset: 0,
        summary: artistSummary,
      }),
    ),
    http.get(`*/api/library/release-groups/${groupId}/editions`, () => {
      editionRequests += 1;
      return HttpResponse.json({ editions: [], total: 0 });
    }),
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <ArtistRouteUnderTest artistId={artistId} />
    </QueryClientProvider>,
  );

  const toggle = await screen.findByRole("button", { name: "Browse editions" });
  expect(toggle).toHaveAttribute("aria-expanded", "false");
  expect(editionRequests).toBe(0);
  fireEvent.click(toggle);
  await waitFor(() => expect(editionRequests).toBe(1));
  expect(toggle).toHaveAttribute("aria-expanded", "true");
  fireEvent.click(toggle);
  expect(toggle).toHaveAttribute("aria-expanded", "false");
});

it("saves combined artist metadata in one patch while keeping the artist release filter", async () => {
  window.location.hash = `#/library/artists/${artistId}?view=artists&availability=missing&publication=published`;
  let detailsRevision = 1;
  let artistName = "Artist";
  let metadataPatchCount = 0;
  let positionRequestCount = 0;
  server.use(
    http.get(`*/api/library/artists/${artistId}`, () =>
      HttpResponse.json({
        id: artistId,
        name: artistName,
        disambiguation: "provider band",
        genres: [],
        provider_links: [],
        release_count: 1,
        position_count: 2,
        available_position_count: 1,
        published_position_count: 1,
      }),
    ),
    http.get(`*/api/library/artists/${artistId}/details`, () =>
      HttpResponse.json({
        id: artistId,
        name: artistName,
        disambiguation: "provider band",
        revision: detailsRevision,
        publication_applied: false,
      }),
    ),
    http.get(`*/api/library/artists/${artistId}/metadata`, () =>
      HttpResponse.json({
        revision: detailsRevision,
        envelope: {
          version: 1,
          scope: "artist",
          desired: {
            sort_name: { state: "absent" },
            genre: { state: "absent" },
          },
        },
        publication_applied: false,
        provider_genre_baseline: null,
      }),
    ),
    http.patch(
      `*/api/library/artists/${artistId}/metadata`,
      async ({ request }) => {
        const body = (await request.json()) as {
          expected_revision: number;
          name?: string;
          disambiguation?: string;
          changes: {
            sort_name: { state: string; value?: string };
            genre: { state: string };
          };
        };
        expect(body).toEqual({
          expected_revision: 1,
          name: "  Local Artist  ",
          disambiguation: "",
          changes: {
            sort_name: { state: "value", value: "Artist, Sort" },
            genre: { state: "explicit_empty" },
          },
        });
        metadataPatchCount += 1;
        detailsRevision += 1;
        artistName = body.name ?? artistName;
        return HttpResponse.json({
          revision: detailsRevision,
          envelope: {
            version: 1,
            scope: "artist",
            desired: {
              sort_name: { state: "value", value: "Artist, Sort" },
              genre: { state: "explicit_empty" },
            },
          },
          publication_applied: false,
        });
      },
    ),
    http.get("*/api/library/releases", ({ request }) => {
      const url = new URL(request.url);
      expect(url.searchParams.get("artist_id")).toBe(artistId);
      expect(url.searchParams.get("availability")).toBe("missing");
      expect(url.searchParams.get("publication")).toBe("published");
      return HttpResponse.json({
        items: [
          {
            kind: "library_release",
            missing_release_group: null,
            library_release: {
              id: releaseId,
              title: "Filtered release",
              artists: [],
              edition: {
                release_date: null,
                original_release_date: null,
                country: null,
                labels: [],
                catalog_numbers: [],
              },
              provider_links: [],
              cover: null,
              counts: {
                position_count: 3,
                published_position_count: 2,
                available_position_count: 1,
                provider_position_count: 3,
              },
            },
          },
        ],
        total: 1,
        limit: 50,
        offset: 0,
        summary: {
          artist_count: 1,
          release_count: 1,
          position_count: 3,
          published_position_count: 2,
        },
      });
    }),
    http.get("*/api/library/positions", ({ request }) => {
      positionRequestCount += 1;
      const url = new URL(request.url);
      expect(url.searchParams.get("release_id")).toBe(releaseId);
      expect(url.searchParams.get("availability")).toBe("all");
      expect(url.searchParams.get("publication")).toBe("all");
      return HttpResponse.json({
        items: [
          {
            id: "position-id",
            title: "Published track",
            artists: [],
            displayed_number: "1",
            local_track_id: "track-id",
            medium: 1,
            position: 1,
            provider_duration_ms: 183000,
            publication: {
              audio: {
                alac_capabilities_verified: false,
                bit_depth: 16,
                bitrate: 320000,
                codec: "FLAC",
                container: "flac",
                lossless: true,
                sample_rate: 44100,
                stream_index: 0,
                supported_source_container: true,
              },
              epoch: "test-epoch",
              generation: "test-generation",
              matching_confidence: null,
              relative_path: "artist/release/1.flac",
              validated_at: "2026-11-22T12:00:00Z",
            },
            recording_id: null,
            release: { id: releaseId, title: "Filtered release", artists: [] },
            selected_media_variant_id: "selected-media-variant-id",
            source_variant_count: 2,
            available_source_variant_count: 1,
            source_audio: {
              bits_per_sample: 24,
              sample_rate_hz: 96000,
              bit_rate: 2304000,
            },
            audio_available: true,
          },
          {
            id: "second-position-id",
            title: "Other medium",
            artists: [],
            displayed_number: "1",
            local_track_id: "second-track-id",
            medium: 2,
            position: 1,
            provider_duration_ms: null,
            publication: null,
            recording_id: null,
            release: { id: releaseId, title: "Filtered release", artists: [] },
            selected_media_variant_id: null,
            source_variant_count: 0,
            available_source_variant_count: 0,
            audio_available: false,
          },
          {
            id: "third-position-id",
            title: "Published without source audio",
            artists: [],
            displayed_number: "2",
            local_track_id: "third-track-id",
            medium: 2,
            position: 2,
            provider_duration_ms: null,
            publication: {
              audio: {
                alac_capabilities_verified: false,
                bit_depth: 16,
                bitrate: 320000,
                codec: "MP3",
                container: "mp3",
                lossless: false,
                sample_rate: 44100,
                stream_index: 0,
                supported_source_container: true,
              },
              epoch: "test-epoch",
              generation: "test-generation",
              matching_confidence: null,
              relative_path: "artist/release/2.mp3",
              validated_at: "2026-11-22T12:00:00Z",
            },
            recording_id: null,
            release: { id: releaseId, title: "Filtered release", artists: [] },
            selected_media_variant_id: "selected-media-variant-id",
            source_variant_count: 4,
            audio_available: true,
          },
        ],
        total: 3,
        limit: 50,
        offset: 0,
        summary: {
          artist_count: 1,
          release_count: 1,
          position_count: 3,
          published_position_count: 2,
        },
      });
    }),
  );

  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <ArtistRouteUnderTest artistId={artistId} />
    </QueryClientProvider>,
  );

  await openArtistDetails();
  const metadataCard = await screen.findByRole("region", {
    name: "Artist metadata",
  });
  const editButton = within(metadataCard).getByRole("button", {
    name: "Edit",
  });
  await waitFor(() => expect(editButton).toBeEnabled());
  fireEvent.click(editButton);
  fireEvent.change(
    within(metadataCard).getByRole("textbox", { name: "Name" }),
    { target: { value: "  Local Artist  " } },
  );
  fireEvent.change(
    within(metadataCard).getByRole("textbox", { name: "Sort name" }),
    { target: { value: "Artist, Sort" } },
  );
  fireEvent.change(
    within(metadataCard).getByRole("textbox", { name: "Disambiguation" }),
    { target: { value: "" } },
  );
  fireEvent.click(
    within(metadataCard).getByRole("button", { name: "Clear genres" }),
  );
  fireEvent.click(within(metadataCard).getByRole("button", { name: "Save" }));

  const heading = await screen.findByRole("heading", {
    name: "Local Artist",
    level: 1,
  });
  expect(heading).toBeVisible();
  expect(heading.textContent).toBe("  Local Artist  ");
  expect(metadataPatchCount).toBe(1);
  await waitFor(() =>
    expect(
      within(metadataCard).getByRole("button", { name: "Edit" }),
    ).toBeEnabled(),
  );

  expect(positionRequestCount).toBe(0);
  fireEvent.click(
    await screen.findByRole("button", { name: /^Show positions:/ }),
  );
  const tracks = await screen.findByRole("table");
  expect(positionRequestCount).toBeGreaterThan(0);
  const row = within(tracks).getByRole("row", { name: /Published track/ });
  expect(
    within(row).getByRole("link", { name: "Published track" }),
  ).toHaveAttribute(
    "href",
    `#/library/releases/${releaseId}/positions/position-id`,
  );
  expect(within(row).getByText("3:03", { exact: true })).toBeVisible();
  const cells = within(row).getAllByRole("cell");
  expect(cells[0]).toHaveTextContent(/^1\.1$/);
  expect(cells[2]).toHaveTextContent("24 bit · 96 kHz · 2304000 bit/s");
  expect(within(cells[3]).getByText("1/2")).toBeVisible();
  expect(cells[4]).toHaveTextContent(/^flac · FLAC$/);
  expect(within(row).queryByRole("checkbox")).not.toBeInTheDocument();
  const missingRow = within(tracks).getByRole("row", {
    name: /2\.1 Other medium/,
  });
  expect(missingRow).toHaveTextContent("Not published");
  expect(within(missingRow).getAllByRole("cell")[2]).toHaveTextContent(/^—$/);
  const publishedWithoutSourceAudio = within(tracks).getByRole("row", {
    name: /2\.2 Published without source audio/,
  });
  const publishedWithoutSourceAudioCells = within(
    publishedWithoutSourceAudio,
  ).getAllByRole("cell");
  expect(publishedWithoutSourceAudioCells[2]).toHaveTextContent(/^—$/);
  expect(
    within(publishedWithoutSourceAudioCells[3]).getByText("—/4"),
  ).toBeVisible();
  expect(publishedWithoutSourceAudioCells[4]).toHaveTextContent(/^mp3 · MP3$/);
});

it("binds the exact artist portrait and MusicBrainz object links", async () => {
  window.location.hash = `#/library/artists/${artistId}?view=artists&publication=all&availability=all`;
  const groupId = "223e4567-e89b-42d3-a456-426614174001";
  const recordingId = "323e4567-e89b-42d3-a456-426614174002";
  const photoURL = "https://upload.wikimedia.org/artist-linked.jpg";
  server.use(
    http.get(`*/api/library/artists/${artistId}`, () =>
      HttpResponse.json({
        id: artistId,
        name: "Linked Artist",
        disambiguation: null,
        genres: [],
        provider_links: [
          {
            method: "direct",
            provider_code: "musicbrainz",
            provider_key: artistId,
          },
        ],
        release_count: 1,
        position_count: 1,
        available_position_count: 1,
        published_position_count: 0,
      }),
    ),
    http.get(`*/api/library/artists/${artistId}/photo`, () =>
      HttpResponse.json({
        photo: {
          image_url: photoURL,
          source_url: "https://commons.wikimedia.org/wiki/File:Artist.jpg",
          author: "Jane Doe",
          license: "CC BY-SA 4.0",
          license_url: "https://creativecommons.org/licenses/by-sa/4.0/",
        },
      }),
    ),
    http.get("*/api/library/releases", () =>
      HttpResponse.json({
        items: [
          {
            kind: "library_release",
            missing_release_group: null,
            library_release: {
              id: releaseId,
              title: "Linked release",
              artists: [],
              edition: {
                release_date: null,
                original_release_date: null,
                country: null,
                labels: [],
                catalog_numbers: [],
              },
              provider_links: [
                {
                  method: "direct",
                  provider_code: "musicbrainz",
                  provider_key: releaseId,
                },
              ],
              cover: null,
              counts: {
                position_count: 1,
                published_position_count: 0,
                available_position_count: 1,
                provider_position_count: 1,
              },
            },
          },
          {
            kind: "missing_release_group",
            library_release: null,
            missing_release_group: {
              provider_code: "musicbrainz",
              provider_key: groupId,
              title: "Linked group",
              artists: [],
              original_release_date: null,
            },
          },
        ],
        total: 2,
        limit: 50,
        offset: 0,
        summary: artistSummary,
      }),
    ),
    http.get("*/api/library/positions", () =>
      HttpResponse.json({
        items: [
          {
            id: recordingId,
            title: "Linked track",
            artists: [],
            displayed_number: "1",
            local_track_id: "local-track",
            medium: 1,
            position: 1,
            provider_duration_ms: null,
            publication: null,
            recording_id: recordingId,
            recording_provider_links: [
              {
                method: "direct",
                provider_code: "musicbrainz",
                provider_key: recordingId,
              },
            ],
            release: {
              id: releaseId,
              title: "Linked release",
              artists: [],
            },
            selected_media_variant_id: null,
            source_variant_count: 0,
            audio_available: true,
          },
        ],
        total: 1,
        limit: 50,
        offset: 0,
        summary: artistSummary,
      }),
    ),
    ...artistScreenMocks(() => undefined),
  );

  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <ArtistRouteUnderTest artistId={artistId} />
    </QueryClientProvider>,
  );

  const heading = await screen.findByRole("heading", {
    name: "Linked Artist",
    level: 1,
  });
  await waitFor(() =>
    expect(document.querySelector(`img[src="${photoURL}"]`)).not.toBeNull(),
  );
  const header = heading.closest("header");
  if (!header) throw new Error("missing artist heading");
  expect(
    within(header).getByRole("link", { name: "MusicBrainz" }),
  ).toHaveAttribute("href", `https://musicbrainz.org/artist/${artistId}`);
  expect(
    document.querySelector(
      `a[href="https://musicbrainz.org/release/${releaseId}"]`,
    ),
  ).not.toBeNull();
  expect(
    document.querySelector(
      `a[href="https://musicbrainz.org/release-group/${groupId}"]`,
    ),
  ).not.toBeNull();

  fireEvent.click(
    await screen.findByRole("button", { name: /^Show positions:/ }),
  );
  await waitFor(() =>
    expect(
      document.querySelector(
        `a[href="https://musicbrainz.org/recording/${recordingId}"]`,
      ),
    ).not.toBeNull(),
  );
});

it("keeps both canonical filter axes from a mixed deep link and removes only the touched one", async () => {
  window.location.hash = `#/library/artists/${artistId}?view=artists&publication=published&availability=missing`;
  const releaseQueries: string[] = [];
  server.use(
    ...artistScreenMocks((url) =>
      releaseQueries.push(
        `${url.searchParams.get("publication")}/${url.searchParams.get("availability")}`,
      ),
    ),
  );

  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <ArtistRouteUnderTest artistId={artistId} />
    </QueryClientProvider>,
  );

  await screen.findByRole("heading", { name: "Artist", level: 1 });
  const filters = screen.getByRole("grid", { name: "Active filters" });
  expect(within(filters).getByRole("row", { name: /Published/ })).toBeVisible();
  expect(
    within(filters).getByRole("row", { name: /Missing audio/ }),
  ).toBeVisible();
  await waitFor(() => expect(releaseQueries.at(-1)).toBe("published/missing"));

  fireEvent.click(
    within(within(filters).getByRole("row", { name: /Published/ })).getByRole(
      "button",
    ),
  );

  await waitFor(() =>
    expect(window.location.hash).toContain("publication=all"),
  );
  expect(window.location.hash).toContain("availability=missing");
  await waitFor(() => expect(releaseQueries.at(-1)).toBe("all/missing"));
  expect(
    within(filters).queryByRole("row", { name: /Published/ }),
  ).not.toBeInTheDocument();
  expect(
    within(filters).getByRole("row", { name: /Missing audio/ }),
  ).toBeVisible();
});

it("clears search and both filter axes atomically when resetting an artist", async () => {
  window.location.hash = `#/library/artists/${artistId}?view=artists&q=rock&publication=published&availability=missing`;
  const releaseQueries: string[] = [];
  server.use(...artistScreenMocks((url) => releaseQueries.push(url.search)));

  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <ArtistRouteUnderTest artistId={artistId} />
    </QueryClientProvider>,
  );

  await screen.findByRole("heading", { name: "Artist", level: 1 });
  const search = screen.getByRole("searchbox");
  expect(search).toHaveValue("rock");
  fireEvent.change(search, { target: { value: "jazz" } });

  fireEvent.click(screen.getByRole("button", { name: "Reset all" }));

  await waitFor(() => expect(window.location.hash).not.toContain("q="));
  expect(window.location.hash).toContain("publication=all");
  expect(window.location.hash).toContain("availability=all");
  await waitFor(() => expect(search).toHaveValue(""));

  // The cancelled debounce must not write the superseded query afterwards.
  await new Promise((resolve) => window.setTimeout(resolve, 350));
  expect(window.location.hash).not.toContain("q=");
  expect(window.location.hash).not.toContain("q=jazz");
  await waitFor(() => expect(releaseQueries.at(-1)).not.toContain("q="));
});

it("reads the committed release offset and keeps the query in page and Back links", async () => {
  const search =
    "view=albums&q=rock&publication=published&availability=missing";
  window.location.hash = `#/library/artists/${artistId}?${search}&offset=50`;
  const releaseQueries: URLSearchParams[] = [];
  server.use(
    ...artistScreenMocks((url) => releaseQueries.push(url.searchParams)),
  );

  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <ArtistRouteUnderTest artistId={artistId} />
    </QueryClientProvider>,
  );

  const pagination = await screen.findByRole("navigation", {
    name: "Release pages",
  });
  const previous = within(pagination).getByRole("link", { name: "Previous" });
  expect(previous).toHaveAttribute(
    "href",
    `#/library/artists/${artistId}?${search}`,
  );
  expect(screen.getByRole("link", { name: "Back to library" })).toHaveAttribute(
    "href",
    `#/library?${search}&offset=50`,
  );
  expect(Object.fromEntries(releaseQueries.at(-1) ?? [])).toMatchObject({
    artist_id: artistId,
    q: "rock",
    publication: "published",
    availability: "missing",
    limit: "50",
    offset: "50",
  });

  window.location.hash = previous.getAttribute("href") ?? "";
  await waitFor(() => expect(releaseQueries.at(-1)?.get("offset")).toBe("0"));
  await waitFor(() =>
    expect(
      screen.queryByRole("navigation", { name: "Release pages" }),
    ).toBeNull(),
  );
});

it("preserves a conflicting draft and refreshes a reopened artist after a late save", async () => {
  const otherArtistId = "123e4567-e89b-42d3-a456-426614174001";
  let detailsRevision = 1;
  let detailsName = "Artist";
  const detailsDisambiguation: string | null = null;
  let deferNextSave = false;
  let resolveLatePatch!: (response: Response) => void;
  let signalLatePatchStarted!: () => void;
  const latePatchStarted = new Promise<void>((resolve) => {
    signalLatePatchStarted = resolve;
  });
  server.use(
    http.get("*/api/library/artists/:id", ({ params }) =>
      HttpResponse.json({
        id: params.id,
        name: params.id === artistId ? detailsName : "Second Artist",
        disambiguation: params.id === artistId ? detailsDisambiguation : null,
        genres: [],
        provider_links: [],
        release_count: 0,
        position_count: 0,
        available_position_count: 0,
        published_position_count: 0,
      }),
    ),
    http.get("*/api/library/artists/:id/details", ({ params }) =>
      HttpResponse.json(
        params.id === artistId
          ? {
              id: artistId,
              name: detailsName,
              disambiguation: detailsDisambiguation,
              revision: detailsRevision,
              publication_applied: false,
            }
          : {
              id: otherArtistId,
              name: "Second Artist",
              disambiguation: null,
              revision: 1,
              publication_applied: false,
            },
      ),
    ),
    http.get("*/api/library/artists/:id/metadata", ({ params }) =>
      HttpResponse.json({
        revision: params.id === artistId ? detailsRevision : 1,
        envelope: {
          version: 1,
          scope: "artist",
          desired: {
            sort_name: { state: "absent" },
            genre: { state: "absent" },
          },
        },
        publication_applied: false,
        provider_genre_baseline: null,
      }),
    ),
    http.patch("*/api/library/artists/:id/metadata", async ({ request }) => {
      const body = (await request.json()) as {
        expected_revision: number;
        name?: string;
        disambiguation?: string;
      };
      if (deferNextSave) {
        expect(body.expected_revision).toBe(2);
        deferNextSave = false;
        signalLatePatchStarted();
        return new Promise<Response>((resolve) => {
          resolveLatePatch = resolve;
        });
      }
      expect(body).toEqual({
        expected_revision: 1,
        name: "My raw draft",
        disambiguation: "My raw disambiguation",
      });
      detailsRevision = 2;
      detailsName = "Remote Artist";
      return HttpResponse.json({ detail: "stale revision" }, { status: 409 });
    }),
    http.get("*/api/library/releases", () =>
      HttpResponse.json({
        items: [],
        total: 0,
        limit: 50,
        offset: 0,
        summary: {
          artist_count: 0,
          release_count: 0,
          position_count: 0,
          published_position_count: 0,
        },
      }),
    ),
  );

  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const renderScreen = (id: string) => (
    <QueryClientProvider client={client}>
      <ArtistRouteUnderTest artistId={id} />
    </QueryClientProvider>
  );
  const rendered = render(renderScreen(artistId));
  await openArtistDetails();
  const card = await screen.findByRole("region", { name: "Artist metadata" });
  const edit = within(card).getByRole("button", { name: "Edit" });
  await waitFor(() => expect(edit).toBeEnabled());
  fireEvent.click(edit);
  fireEvent.change(within(card).getByRole("textbox", { name: "Name" }), {
    target: { value: "My raw draft" },
  });
  fireEvent.change(
    within(card).getByRole("textbox", { name: "Disambiguation" }),
    { target: { value: "My raw disambiguation" } },
  );
  fireEvent.click(within(card).getByRole("button", { name: "Save" }));
  expect(await within(card).findByRole("alert")).toHaveTextContent(
    "Your draft is preserved",
  );
  await waitFor(() =>
    expect(within(card).getByRole("button", { name: "Save" })).toBeEnabled(),
  );
  expect(within(card).getByRole("textbox", { name: "Name" })).toHaveValue(
    "My raw draft",
  );
  expect(
    within(card).getByRole("textbox", { name: "Disambiguation" }),
  ).toHaveValue("My raw disambiguation");

  fireEvent.keyDown(within(card).getByRole("textbox", { name: "Name" }), {
    key: "Escape",
  });
  expect(
    screen.queryByRole("textbox", { name: "Name" }),
  ).not.toBeInTheDocument();
  expect(within(card).getByText("Remote Artist")).toBeVisible();
  expect(
    screen.getByRole("heading", { name: "Artist", level: 1 }),
  ).toBeVisible();

  deferNextSave = true;
  fireEvent.click(within(card).getByRole("button", { name: "Edit" }));
  fireEvent.change(within(card).getByRole("textbox", { name: "Name" }), {
    target: { value: "Late stale save" },
  });
  fireEvent.click(within(card).getByRole("button", { name: "Save" }));
  await latePatchStarted;

  window.location.hash = `#/library/artists/${otherArtistId}`;
  rendered.rerender(renderScreen(otherArtistId));
  expect(
    await screen.findByRole("heading", { name: "Second Artist", level: 1 }),
  ).toBeVisible();
  const secondDetails = await screen.findByRole("button", {
    name: "Details",
  });
  await waitFor(() =>
    expect(secondDetails).toHaveAttribute("aria-expanded", "false"),
  );

  window.location.hash = `#/library/artists/${artistId}`;
  rendered.rerender(renderScreen(artistId));
  const reopenedDetails = await screen.findByRole("button", {
    name: "Details",
  });
  await waitFor(() =>
    expect(reopenedDetails).toHaveAttribute("aria-expanded", "false"),
  );
  fireEvent.click(reopenedDetails);
  await waitFor(() =>
    expect(reopenedDetails).toHaveAttribute("aria-expanded", "true"),
  );
  const reopened = within(
    await screen.findByRole("region", { name: "Artist metadata" }),
  );
  expect(reopened.getByText("Remote Artist")).toBeVisible();
  detailsRevision = 3;
  detailsName = "Late stale save";
  resolveLatePatch(
    HttpResponse.json({
      revision: 3,
      envelope: {
        version: 1,
        scope: "artist",
        desired: {
          sort_name: { state: "absent" },
          genre: { state: "absent" },
        },
      },
      publication_applied: false,
    }),
  );
  expect(await reopened.findByText("Late stale save")).toBeVisible();
  expect(
    await screen.findByRole("heading", { name: "Late stale save", level: 1 }),
  ).toBeVisible();
});
