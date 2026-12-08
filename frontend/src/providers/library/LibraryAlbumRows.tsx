import {
  getGetLibraryReleaseCoverThumbnailUrl,
  useGetLibraryRelease,
} from "../../api/generated/client";
import type {
  LibraryArtistCreditResponse,
  LibraryReleaseDetailResponse,
  LibraryReleaseItem,
  LibraryReleaseSummary,
  MissingReleaseGroupSummary,
} from "../../api/generated/client.schemas";
import type {
  LibraryAlbumCredit,
  LibraryAlbumDetail,
  LibraryAlbumRow,
} from "../../ui/features/library/LibraryAlbumListView";
import type { LibraryAlbumPosition } from "../../ui/features/library/LibraryAlbumPositionsView";
import type { LibraryCatalogAlbumModel } from "../../ui/features/library/LibraryCatalogResults";
import {
  libraryPositionHref,
  libraryReleaseHref,
} from "../../ui/features/library/libraryDetailRoute";
import { libraryPositionSourceFacts } from "./libraryPositionSourceFacts";
import { libraryArtistRouteHref } from "./libraryRoute";
import { missingReleaseGroupEditionSource } from "./MissingReleaseGroupRow";
import { musicBrainzProviderHref } from "./musicBrainzLinks";
import { exactMusicBrainzReleaseArtworkURL } from "./providerArtwork";

function creditsText(credits: LibraryArtistCreditResponse[]) {
  const names = credits
    .map(
      (credit, index) =>
        `${credit.credit_name || credit.artist_name || ""}${index < credits.length - 1 ? (credit.join_phrase ?? " ") : ""}`,
    )
    .join("");
  return names || "—";
}

function creditLinks(
  credits: LibraryArtistCreditResponse[],
): LibraryAlbumCredit[] {
  return credits.map((credit) => ({
    name: credit.credit_name || credit.artist_name || "",
    href: credit.artist_id ? libraryArtistRouteHref(credit.artist_id) : null,
    joinPhrase: credit.join_phrase,
  }));
}

interface AlbumEntry {
  row: LibraryAlbumRow;
  release?: LibraryReleaseSummary;
  group?: MissingReleaseGroupSummary;
}

function editionNote(release: LibraryReleaseSummary) {
  return (
    [
      release.edition.country,
      ...release.edition.labels,
      ...release.edition.catalog_numbers,
    ]
      .filter(Boolean)
      .join(" · ") || null
  );
}

function albumEntry(
  item: LibraryReleaseItem,
  musicBrainzBaseURL: string,
): AlbumEntry | null {
  const release = item.library_release;
  const group = item.missing_release_group;
  if (!release && !group) return null;
  const musicbrainz =
    Boolean(group) ||
    Boolean(
      release?.provider_links.some(
        (link) => link.provider_code === "musicbrainz",
      ),
    );
  const coverGeneration = release?.cover?.selected_generation;
  return {
    row: {
      id: release ? `local:${release.id}` : `provider:${group?.provider_key}`,
      title: release?.title || group?.title || "",
      href: release ? libraryReleaseHref(release.id) : null,
      missing: !release,
      artist: creditsText(release?.artists ?? group?.artists ?? []),
      date: release
        ? (release.edition.release_date ??
          release.edition.original_release_date)
        : (group?.original_release_date ?? null),
      editionNote: release ? editionNote(release) : null,
      positionCount: release?.counts.position_count ?? null,
      sourceCount: null,
      availableCount: release?.counts.available_position_count ?? null,
      providerPositionCount: release?.counts.provider_position_count ?? null,
      publishedCount: release?.counts.published_position_count ?? null,
      provider: musicbrainz ? "musicbrainz" : "local",
      providerHref: release
        ? musicBrainzProviderHref(
            musicBrainzBaseURL,
            "release",
            release.provider_links,
          )
        : musicBrainzProviderHref(musicBrainzBaseURL, "release-group", [
            {
              provider_code: group?.provider_code ?? "",
              provider_key: group?.provider_key ?? "",
            },
          ]),
      coverSrc:
        release && coverGeneration
          ? getGetLibraryReleaseCoverThumbnailUrl(release.id, coverGeneration)
          : release
            ? exactMusicBrainzReleaseArtworkURL(release.provider_links)
            : null,
      selectionReleaseId: release?.id,
    },
    release,
    group,
  };
}

function releasePositions(
  release: LibraryReleaseSummary,
  detail: LibraryReleaseDetailResponse,
): LibraryAlbumPosition[] {
  const tracks = [...(detail.tracks ?? [])].sort(
    (a, b) => a.medium - b.medium || a.position - b.position,
  );
  return tracks.map((track) => {
    const sources = track.sources ?? [];
    const paths = [
      ...new Set(
        sources.flatMap(
          (source) =>
            source.locations?.map((location) => location.relative_path) ?? [],
        ),
      ),
    ];
    const href = libraryPositionHref(release.id, track.id);
    return {
      id: track.id,
      positionNumber: {
        kind: "medium-index",
        medium: track.medium,
        position: track.position,
        displayedNumber: track.displayed_number,
      },
      title: track.title,
      recordingHref: href,
      tagsHref: href,
      artist: creditsText(track.artists ?? []),
      durationMs: track.duration_ms ?? undefined,
      ...libraryPositionSourceFacts(track),
      paths,
      publication: track.publication
        ? {
            state: "published" as const,
            container: track.publication.container,
            codec: track.publication.codec,
            matchingConfidence: track.publication.matching_confidence,
          }
        : { state: "not-published" as const },
    };
  });
}

/**
 * The UI names the expanded row; the adapter fetches detail for that row only.
 */
export function useLibraryAlbumRowsModel(
  items: LibraryReleaseItem[],
  musicBrainzBaseURL: string,
  expandedId: string | null,
): LibraryCatalogAlbumModel {
  const entries = items.flatMap((item) => {
    const entry = albumEntry(item, musicBrainzBaseURL);
    return entry ? [entry] : [];
  });
  const expandedEntry =
    entries.find((entry) => entry.row.id === expandedId) ?? null;
  const activeRelease = expandedEntry?.release;
  const activeGroup = expandedEntry?.group ?? null;
  const releaseQuery = useGetLibraryRelease(activeRelease?.id ?? "", {
    query: { enabled: Boolean(activeRelease) },
  });

  let detail: LibraryAlbumDetail | null = null;
  if (activeRelease) {
    if (releaseQuery.isLoading) {
      detail = { kind: "loading" };
    } else if (releaseQuery.isError || releaseQuery.data?.status !== 200) {
      detail = {
        kind: "error",
        onRetry: () => void releaseQuery.refetch(),
      };
    } else {
      detail = {
        kind: "positions",
        releaseTitle: activeRelease.title,
        positions: releasePositions(activeRelease, releaseQuery.data.data),
      };
    }
  } else if (activeGroup) {
    detail = {
      kind: "missing-edition",
      originalReleaseDate: activeGroup.original_release_date,
      credits: creditLinks(activeGroup.artists),
      chooser: missingReleaseGroupEditionSource(activeGroup.provider_key),
    };
  }

  return {
    albums: entries.map((entry) => entry.row),
    detail,
  };
}
