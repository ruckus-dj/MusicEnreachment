import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook, waitFor } from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { describe, expect, it } from "vitest";
import { server } from "../../test/server";
import { useIncomingPublicationQueue } from "./publicationQueue";

const credit = {
  artist_id: "artist-1",
  artist_name: "Arden Trio",
  credit_name: "Arden Trio",
  join_phrase: "",
};

function position(overrides = {}) {
  return {
    id: "position-1",
    release: {
      id: "release-1",
      title: "Northern Lines",
      artists: [credit],
    },
    source_variant_count: 1,
    selected_media_variant_id: "source-1",
    title: "Still Water",
    medium: 1,
    position: 1,
    displayed_number: "1",
    ...overrides,
  };
}

function track(overrides = {}) {
  return {
    id: "position-1",
    title: "Still Water",
    medium: 1,
    position: 1,
    displayed_number: "1",
    publication: null,
    sources: [
      {
        selected: true,
        locations: [
          {
            relative_path: "inbox/01-still-water.flac",
            probe_status: "audio",
          },
        ],
      },
    ],
    ...overrides,
  };
}

function release(overrides = {}) {
  return {
    id: "release-1",
    title: "Northern Lines",
    metadata: {
      local_metadata: {
        desired: { release_date: { state: "value", value: "2024-05-01" } },
      },
    },
    primary_artist: {
      effective_artist_id: "artist-1" as string | null,
      candidate_artist_ids: ["artist-1"],
    },
    artists: [credit],
    tracks: [track()],
    ...overrides,
  };
}

type Disposition = {
  position_id?: string;
  disposition: string;
  reason?: string;
  path_clash?: boolean;
};

async function build(
  disposition: Disposition | Disposition[] = [],
  options: {
    positions?: ReturnType<typeof position>[];
    release?: ReturnType<typeof release> | null;
  } = {},
) {
  const items = options.positions ?? [position()];
  server.use(
    http.get("/api/library/positions", () =>
      HttpResponse.json({ items, total: items.length }),
    ),
    http.get("/api/library/releases/release-1", () =>
      options.release === null
        ? HttpResponse.json({}, { status: 404 })
        : HttpResponse.json(options.release ?? release()),
    ),
    http.post("/api/library/publication/preview", () =>
      HttpResponse.json({
        items: [disposition].flat().map((entry) => ({
          release_id: "release-1",
          position_id: "position-1",
          ...entry,
        })),
      }),
    ),
  );
  const client = new QueryClient();
  const { result, unmount } = renderHook(
    () => useIncomingPublicationQueue(true),
    {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );
  await waitFor(() => expect(result.current.status?.kind).not.toBe("loading"));
  const snapshot = result.current;
  unmount();
  if (options.release === null) expect(snapshot.status?.kind).toBe("error");
  else expect(snapshot.status).toBeUndefined();
  return snapshot.editions;
}

describe("publication queue projection", () => {
  it("uses the planner create disposition as real manual readiness", async () => {
    const [edition] = await build({ disposition: "create" });
    expect(edition).toMatchObject({
      id: "publication-release-1",
      releaseId: "release-1",
      title: "Northern Lines",
      artist: "Arden Trio",
      year: "2024",
      reason: { code: "manualReady" },
    });
    expect(edition.nextStep).toEqual({
      kind: "track",
      href: "#/library/releases/release-1/positions/position-1?tab=publication&from=publication-queue",
    });
    expect(edition.tracks[0]).toEqual({
      id: "position-1",
      number: "1",
      title: "Still Water",
      href: "#/library/releases/release-1/positions/position-1?tab=publication&from=publication-queue",
      source: "inbox/01-still-water.flac",
    });
  });

  it("keeps source selection as an attention reason with a track action", async () => {
    const [edition] = await build({
      disposition: "blocked",
      reason: "source_selection_required",
    });
    expect(edition.reason).toEqual({
      code: "sourceNeedsSelection",
      trackId: "position-1",
      trackTitle: "Still Water",
    });
    expect(edition.tracks[0].attention).toBe("sourceNeedsSelection");
    expect(edition.tracks[0].nextStep).toEqual({
      kind: "track",
      href: "#/library/releases/release-1/positions/position-1?tab=publication&from=publication-queue",
    });
  });

  it("does not turn an unavailable path into an unsafe filename claim", async () => {
    const [edition] = await build({
      disposition: "blocked",
      reason: "publication_path_unavailable",
    });
    expect(edition.reason).toEqual({
      code: "publicationBlocked",
      trackId: "position-1",
      trackTitle: "Still Water",
    });
    expect(edition.tracks[0].attention).toBe("publicationBlocked");
  });

  it("never treats a path clash as ready", async () => {
    const [edition] = await build({ disposition: "create", path_clash: true });
    expect(edition.reason).toEqual({
      code: "publicationBlocked",
      trackId: "position-1",
      trackTitle: "Still Water",
    });
    expect(edition.tracks[0].attention).toBe("publicationBlocked");
  });

  it.each([
    ["missing_audio", "audioUnavailable"],
    ["publication_attempt_active", "publicationBlocked"],
  ] as const)("maps %s to %s", async (reason, attention) => {
    const [edition] = await build({ disposition: "blocked", reason });
    expect(edition.reason.code).toBe(attention);
    expect(edition.tracks[0].attention).toBe(attention);
  });

  it("treats a missing preview as blocked rather than ready", async () => {
    const editions = await build();
    expect(editions[0].reason).toEqual({
      code: "publicationBlocked",
      trackId: "position-1",
      trackTitle: "Still Water",
    });
  });

  it("offers the missing primary artist when the planner cannot render the path", async () => {
    const [edition] = await build(
      { disposition: "blocked", reason: "publication_path_unavailable" },
      {
        release: release({
          primary_artist: {
            effective_artist_id: null,
            candidate_artist_ids: ["artist-1"],
          },
        }),
      },
    );
    expect(edition.reason).toEqual({ code: "missingPrimaryArtist" });
    expect(edition.artist).toBe("");
    expect(edition.nextStep).toEqual({
      kind: "primaryArtist",
      href: "#/library/releases/release-1?resolve=primary-artist&position=position-1",
    });

    const [ready] = await build(
      { disposition: "create" },
      {
        release: release({
          primary_artist: {
            effective_artist_id: null,
            candidate_artist_ids: [],
          },
        }),
      },
    );
    expect(ready.reason).toEqual({ code: "manualReady" });
  });

  it("does not offer an artist picker if there is no candidate", async () => {
    const [edition] = await build(
      { disposition: "blocked", reason: "publication_path_unavailable" },
      {
        release: release({
          primary_artist: {
            effective_artist_id: null,
            candidate_artist_ids: [],
          },
        }),
      },
    );
    expect(edition.reason.code).toBe("publicationBlocked");
    expect(edition.nextStep.kind).toBe("track");
  });

  it.each([
    "update",
    "unchanged",
  ])("excludes positions that the planner now observes as current (%s)", async (disposition) =>
    expect(await build({ disposition })).toEqual([]));

  it("points the edition action at the attention track, not the first track", async () => {
    const second = track({
      id: "position-2",
      title: "Second",
      position: 2,
      displayed_number: "2",
    });
    const [edition] = await build(
      [
        { disposition: "create" },
        {
          position_id: "position-2",
          disposition: "blocked",
          reason: "publication_context_blocked",
        },
      ],
      {
        positions: [
          position(),
          position({
            id: "position-2",
            title: "Second",
            position: 2,
            displayed_number: "2",
          }),
        ],
        release: release({ tracks: [track(), second] }),
      },
    );
    expect(edition.reason).toEqual({
      code: "publicationBlocked",
      trackId: "position-2",
      trackTitle: "Second",
    });
    expect(edition.nextStep).toEqual({
      kind: "track",
      href: "#/library/releases/release-1/positions/position-2?tab=publication&from=publication-queue",
    });
  });

  it("does not present an arbitrary linked variant as the selected source", async () => {
    const [edition] = await build(
      { disposition: "blocked", reason: "source_selection_required" },
      {
        release: release({
          tracks: [
            track({
              sources: [
                {
                  selected: false,
                  locations: [
                    {
                      relative_path: "inbox/unselected.flac",
                      probe_status: "audio",
                    },
                  ],
                },
              ],
            }),
          ],
        }),
      },
    );
    expect(edition.tracks[0].source).toBeUndefined();
    expect(edition.reason.code).toBe("sourceNeedsSelection");
  });

  it("keeps real one-based track numbers", async () => {
    const [edition] = await build(
      { disposition: "create" },
      {
        positions: [
          position({ position: 2, displayed_number: "", title: "Second" }),
        ],
        release: release({
          tracks: [
            track({ position: 2, displayed_number: "", title: "Second" }),
          ],
        }),
      },
    );
    expect(edition.tracks[0].number).toBe("2");
  });

  it("excludes positions without a linked source and tracks that are already current", async () => {
    expect(
      await build(
        { disposition: "create" },
        { positions: [position({ source_variant_count: 0 })] },
      ),
    ).toEqual([]);
    expect(
      await build(
        { disposition: "create" },
        {
          release: release({
            tracks: [track({ publication: { epoch: "e" } })],
          }),
        },
      ),
    ).toEqual([]);
  });

  it("does not project an edition when release detail cannot be read", async () => {
    expect(await build({ disposition: "create" }, { release: null })).toEqual(
      [],
    );
  });
});
