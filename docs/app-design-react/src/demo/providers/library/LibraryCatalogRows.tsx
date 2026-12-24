import type {
  LibraryAlbumCredit,
  LibraryAlbumDetail,
  LibraryAlbumRow,
} from "../../../ui/features/library/LibraryAlbumListView";
import type { LibraryAlbumPosition } from "../../../ui/features/library/LibraryAlbumPositionsView";
import type { LibraryArtistCard } from "../../../ui/features/library/LibraryArtistCards";
import type {
  LibraryCatalogAlbumModel,
  LibraryCatalogArtistModel,
  LibraryCatalogTrackResults,
} from "../../../ui/features/library/LibraryCatalogResults";
import type {
  LibraryTrackCredit,
  LibraryTrackRow,
} from "../../../ui/features/library/LibraryTrackListView";
import {
  libraryArtistAddressHref,
  libraryPositionHref,
} from "../../../ui/features/library/libraryDetailRoute";
import {
  type LibraryRowsMessage,
  libraryRowsMessage,
} from "../../../ui/features/library/libraryRowsMessages";
import { albumCoverSample } from "./albumCoverSamples";
import { artistPhotoSample } from "./artistPhotoSamples";
import { releaseHref } from "./artistReleaseRoute";
import { availabilityRowClass, type CatalogFilter } from "./availabilityRows";
import type {
  CatalogArtist,
  OriginalRelease,
  OriginalTrack,
  SourceFiles,
} from "./catalogData";
import {
  effectiveRecordingTitle,
  originalArtistName,
  originalProviders,
  sameEdition,
  trackNumberFacts,
} from "./catalogData";
import type { AbsentCatalogGroup } from "./catalogViewModel";
import { demoMissingEditionSource } from "./LibraryMissingEditionDemo";
import type { LibraryAlbumEntry } from "./libraryCatalogPage";
import {
  libraryPositionSourceFacts,
  selectedSourceAudio,
  sourceVariantIds,
} from "./libraryPositionSourceFacts";
import {
  demoMusicBrainzEntityId,
  musicBrainzEntityHref,
  releaseMusicBrainzHref,
} from "./musicBrainzLinks";

type CatalogTrack = Omit<OriginalTrack, "published"> & {
  published: boolean | OriginalTrack["published"];
};
type Release = Omit<OriginalRelease, "tracks"> & { tracks: CatalogTrack[] };
type AlbumEntry =
  | { kind: "release"; release: Release }
  | { kind: "missing"; group: AbsentCatalogGroup };
interface LibraryCatalogRowsProps {
  artists: CatalogArtist[];
  releases: Release[];
  missingCounts: Map<string, number>;
  hasAudio: (track: Release["tracks"][number]) => boolean;
  files: SourceFiles;
  /** Host-resolved source availability, excluding stale inventory. */
  availableSourceIds?: ReadonlySet<string>;
  filter?: CatalogFilter;
  /** Ordered, page-sliced album entries; local releases and absent groups. */
  albumEntries?: readonly LibraryAlbumEntry[];
  expanded: string | null;
  /** Accepted demo setting, resolved to the website base for source links. */
  musicBrainzBaseURL?: string;
}
function artistCardModels(
  locale: "en" | "ru",
  musicBrainzBaseURL: string,
  artists: CatalogArtist[],
  releases: Release[],
  missingCounts: Map<string, number>,
  hasAudio: (track: Release["tracks"][number]) => boolean,
) {
  const rows: LibraryArtistCard[] = artists.map((artist) => {
    const own = releases.filter(
      (release) =>
        release.artistId === artist.id ||
        release.credits?.some((credit) => credit.artistId === artist.id),
    );
    const ownTracks = own.flatMap((release) => release.tracks);
    const missingEditionCount = missingCounts.get(artist.id);
    return {
      id: artist.id,
      name: artist.name,
      href: libraryArtistAddressHref(artist.id),
      monogram: artist.name.slice(0, 1),
      palette: artist.color || "clay",
      genres: artist.genre ? [artist.genre] : [],
      photo: artistPhotoSample(artist.id, locale),
      releaseCount: own.length + (missingEditionCount ?? 0),
      missingEditionCount,
      positionCount: ownTracks.length,
      availableCount: ownTracks.filter(hasAudio).length,
      publishedCount: ownTracks.filter((track) => Boolean(track.published))
        .length,
      providerHref: musicBrainzEntityHref(
        musicBrainzBaseURL,
        "artist",
        demoMusicBrainzEntityId("artist", artist.id),
      ),
    };
  });
  return rows;
}

export function libraryCatalogArtistResults({
  locale,
  musicBrainzBaseURL = "",
  artists,
  releases,
  missingCounts,
  hasAudio,
}: Pick<
  LibraryCatalogRowsProps,
  "artists" | "releases" | "missingCounts" | "hasAudio"
> & {
  locale: "en" | "ru";
  musicBrainzBaseURL?: string;
}): LibraryCatalogArtistModel {
  const rows = artistCardModels(
    locale,
    musicBrainzBaseURL,
    artists,
    releases,
    missingCounts,
    hasAudio,
  );
  return { artists: rows };
}

export function libraryCatalogTrackResults({
  locale,
  musicBrainzBaseURL = "",
  artists,
  releases,
  hasAudio,
  files,
  filter = "all",
}: Pick<
  LibraryCatalogRowsProps,
  "artists" | "releases" | "hasAudio" | "files" | "filter"
> & {
  locale: "en" | "ru";
  musicBrainzBaseURL?: string;
}): LibraryCatalogTrackResults {
  const tracks = releases.flatMap((release) =>
    release.tracks.map((track) => ({ release, track })),
  );
  const rows: LibraryTrackRow[] = tracks.map(({ release, track }) => {
    const ids = sourceVariantIds(track);
    const selectedFile = track.sourceId ? files[track.sourceId] : undefined;
    const sourceCodec = selectedFile?.codec ?? null;
    const pub =
      track.published && typeof track.published === "object"
        ? track.published
        : null;
    const rowClass = availabilityRowClass(
      track as OriginalTrack,
      filter,
      hasAudio,
    );
    const filterState: LibraryTrackRow["filterState"] =
      rowClass === "filter-match"
        ? "match"
        : rowClass === "filter-muted"
          ? "muted"
          : undefined;
    // A persisted source with an unknown codec is still selected; only
    // the codec fact is omitted, never downgraded to "unselected".
    const sourceSelection: LibraryTrackRow["sourceSelection"] = sourceCodec
      ? undefined
      : track.sourceId
        ? undefined
        : ids.length > 0
          ? "unselected"
          : "missing";
    const credits: LibraryTrackCredit[] = track.recordingCredits?.length
      ? track.recordingCredits.map((credit) => ({
          name:
            credit.creditName ||
            (credit.artistId
              ? artists.find((artist) => artist.id === credit.artistId)?.name
              : undefined) ||
            "",
          ...(credit.artistId
            ? { href: libraryArtistAddressHref(credit.artistId) }
            : {}),
          joinPhrase: credit.joinPhrase,
        }))
      : [{ name: originalArtistName(track.artistId, artists) }];
    return {
      id: track.id,
      title: track.title,
      durationMs:
        track.duration === null ? null : Math.round(track.duration) * 1000,
      href: libraryPositionHref(release.id, track.id),
      releaseTitle: release.title,
      releaseHref: releaseHref(release.id),
      releaseSubtitle: `${originalArtistName(release.artistId, artists)} · ${release.year}`,
      recordingTitle: track.recordingScalarIntent?.title
        ? effectiveRecordingTitle(track)
        : track.recordingTitle,
      credits,
      positionNumber: trackNumberFacts(release, track),
      medium: {
        title: release.media?.[(track.medium || 1) - 1]?.title,
        number: track.medium || undefined,
      },
      hasAudio: hasAudio(track),
      variantCount: ids.length,
      published: Boolean(track.published),
      sourceCodec,
      ...(sourceSelection ? { sourceSelection } : {}),
      audio: selectedSourceAudio(selectedFile),
      paths: ids
        .map((id) => files[id]?.path || files[id]?.name)
        .filter((path): path is string => Boolean(path)),
      ...(pub
        ? {
            publicationContainer: pub.container,
            publicationCodec: pub.codec,
            tagsTitle: pub.tags.TITLE?.join(", ") || track.title,
          }
        : {}),
      tagsHref: libraryPositionHref(release.id, track.id),
      providerHref: musicBrainzEntityHref(
        musicBrainzBaseURL,
        "recording",
        demoMusicBrainzEntityId("recording", track.recordingId),
      ),
      ...(filterState ? { filterState } : {}),
      selectionReleaseId: release.id,
    };
  });
  return {
    rows,
    label: libraryRowsMessage(locale, "tracksTable"),
  };
}

type LibraryCatalogAlbumRowsData = Pick<
  LibraryCatalogRowsProps,
  | "artists"
  | "releases"
  | "hasAudio"
  | "files"
  | "availableSourceIds"
  | "filter"
  | "albumEntries"
  | "expanded"
  | "musicBrainzBaseURL"
> & { locale: "en" | "ru" };

/**
 * Project one requested expanded album into the portable album outlet.
 */
export function libraryCatalogAlbumResults({
  locale,
  musicBrainzBaseURL = "",
  artists,
  releases,
  hasAudio,
  files,
  availableSourceIds,
  filter = "all",
  albumEntries,
  expanded,
}: LibraryCatalogAlbumRowsData): LibraryCatalogAlbumModel {
  const m = (
    key: LibraryRowsMessage,
    values?: Record<string, string | number>,
  ) => libraryRowsMessage(locale, key, values);
  const positionsFor = (release: Release): LibraryAlbumPosition[] =>
    release.tracks.map((track) => {
      const ids = sourceVariantIds(track);
      const source = track.sourceId ? files[track.sourceId] : undefined;
      const published =
        track.published && typeof track.published === "object"
          ? track.published
          : null;
      const rowClass = availabilityRowClass(
        track as OriginalTrack,
        filter,
        hasAudio,
      );
      const filterState: LibraryAlbumPosition["filterState"] =
        rowClass === "filter-match"
          ? "match"
          : rowClass === "filter-muted"
            ? "muted"
            : undefined;
      const publication: LibraryAlbumPosition["publication"] = published
        ? {
            state: "published",
            container: published.container,
            codec: published.codec,
            matchingConfidence: published.matchingConfidence,
            title: published.tags.TITLE?.join(", ") || track.title,
          }
        : { state: "not-published" };
      const sourceSelection: LibraryAlbumPosition["sourceSelection"] =
        track.sourceId ? undefined : ids.length > 0 ? "unselected" : "missing";
      return {
        id: track.id,
        positionNumber: trackNumberFacts(release, track),
        title: track.title,
        recordingHref: libraryPositionHref(release.id, track.id),
        tagsHref: libraryPositionHref(release.id, track.id),
        artist: originalArtistName(track.artistId, artists),
        recordingTitle: track.recordingScalarIntent?.title
          ? effectiveRecordingTitle(track)
          : track.recordingTitle,
        durationMs:
          track.duration === null ? null : Math.round(track.duration) * 1000,
        ...libraryPositionSourceFacts(track, files, availableSourceIds),
        sourceLabel: source?.codec ?? null,
        ...(sourceSelection ? { sourceSelection } : {}),
        paths: ids
          .map((id) => files[id]?.path || files[id]?.name)
          .filter((path): path is string => Boolean(path)),
        publication,
        isNewRecording: !track.recordingId,
        ...(filterState ? { filterState } : {}),
      };
    });
  const albumListEntries: AlbumEntry[] =
    albumEntries?.map(
      (entry): AlbumEntry =>
        entry.kind === "release"
          ? { kind: "release", release: entry.release }
          : { kind: "missing", group: entry.group },
    ) ?? releases.map((release): AlbumEntry => ({ kind: "release", release }));
  const artistName = (id: string | null | undefined) => {
    if (!id) return null;
    return artists.find((artist) => artist.id === id)?.name ?? null;
  };
  const artistCredit = (
    id: string | null | undefined,
    fallbackName?: string | null,
  ) => {
    const name = fallbackName || artistName(id);
    if (!name) return null;
    return {
      name,
      ...(id ? { href: libraryArtistAddressHref(id) } : {}),
      joinPhrase: null,
    };
  };
  const releaseCredits = (release: Release): LibraryAlbumCredit[] => {
    const sourceCredits = release.credits ?? [];
    const explicit = sourceCredits.flatMap((credit, index) => {
      const entry = artistCredit(
        credit.artistId,
        credit.credit || credit.name || null,
      );
      return entry
        ? [
            {
              ...entry,
              joinPhrase:
                credit.joinPhrase ??
                (index < sourceCredits.length - 1 ? ", " : ""),
            },
          ]
        : [];
    });
    if (explicit.length) return explicit;
    const fallback = artistCredit(release.artistId);
    return fallback ? [fallback] : [];
  };
  const albums: LibraryAlbumRow[] = albumListEntries.map(
    (entry): LibraryAlbumRow => {
      if (entry.kind === "release") {
        const release = entry.release;
        const provider = originalProviders.find((item) =>
          sameEdition(release, item),
        );
        const credits = releaseCredits(release);
        return {
          id: release.id,
          title: release.title,
          coverSrc: albumCoverSample(release.id),
          href: releaseHref(release.id),
          artist: credits.length ? undefined : m("artistNotSpecified"),
          artistCredits: credits,
          date: release.year || m("dateNotSpecified"),
          editionNote: `${release.country || m("local")} · ${release.catalog || "—"}`,
          positionCount: release.tracks.length,
          sourceCount: release.tracks.filter(
            (track) => sourceVariantIds(track).length > 0,
          ).length,
          availableCount: release.tracks.filter(hasAudio).length,
          providerPositionCount: provider?.tracks.length ?? null,
          publishedCount: release.tracks.filter((track) =>
            Boolean(track.published),
          ).length,
          publicationCoverage: {
            total: release.tracks.length,
            complete:
              Boolean(provider?.tracks.length) &&
              provider?.tracks.length === release.tracks.length,
          },
          provider:
            release.provider &&
            release.provider !== "MusicBrainz" &&
            release.provider !== "Local"
              ? { name: release.provider }
              : provider
                ? "musicbrainz"
                : "local",
          providerHref: releaseMusicBrainzHref(musicBrainzBaseURL, release),
          selectionReleaseId: release.id,
        };
      }
      const group = entry.group;
      const credit = artistCredit(group.artistId);
      return {
        id: `provider:${group.groupId || group.id}`,
        title: group.title,
        href: null,
        missing: true,
        artist: credit?.name ?? m("artistNotSpecified"),
        artistCredits: credit ? [credit] : [],
        date: null,
        editionNote: null,
        positionCount: null,
        sourceCount: null,
        availableCount: null,
        providerPositionCount: null,
        publishedCount: null,
        provider: "musicbrainz",
        providerHref: musicBrainzEntityHref(
          musicBrainzBaseURL,
          "release-group",
          demoMusicBrainzEntityId("release-group", group.groupId || group.id),
        ),
        selection: null,
      };
    },
  );
  const expandedEntry = albumListEntries.find((entry) => {
    if (entry.kind === "release") return entry.release.id === expanded;
    return `provider:${entry.group.groupId || entry.group.id}` === expanded;
  });
  const detail: LibraryAlbumDetail | null = !expandedEntry
    ? null
    : expandedEntry.kind === "release"
      ? {
          kind: "positions" as const,
          releaseTitle: expandedEntry.release.title,
          positions: positionsFor(expandedEntry.release),
          releaseSelectionScope: {
            kind: "release",
            id: expandedEntry.release.id,
          },
        }
      : (() => {
          const group = expandedEntry.group;
          const credit = artistCredit(group.artistId);
          return {
            kind: "missing-edition" as const,
            chooser: demoMissingEditionSource(group.id, group.editions),
            groupTitle: group.title,
            originalReleaseDate: null,
            credits: credit ? [credit] : undefined,
          };
        })();
  return {
    albums,
    detail,
  };
}
