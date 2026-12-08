import { useMemo, useState } from "react";
import type {
  ArtistMetadataCardProps,
  ArtistMetadataValues,
} from "../../../ui/features/library/ArtistMetadataCard";
import type {
  ArtistDeletionAction,
  ArtistEditionModel,
  ArtistHeadingModel,
  ArtistMissingGroupModel,
  ArtistReleaseRowModel,
  LibraryArtistPageData,
} from "../../../ui/features/library/ArtistScreenView";
import {
  type CatalogueMessage,
  catalogueMessage,
} from "../../../ui/features/library/catalogueMessages";
import { libraryPositionHref } from "../../../ui/features/library/libraryDetailRoute";
import { libraryFilterFor } from "../../../ui/features/library/libraryRouteState";
import type { LibraryArtistRequest } from "../../../ui/features/library/useLibraryArtistRouteState";
import { useI18n } from "../demoPreferences";
import { genreCatalog as demoGenres } from "../genres/catalogue";
import { artistDeletionSource } from "./ArtistDeletionRequest";
import { albumCoverSample } from "./albumCoverSamples";
import { artistPhotoSample } from "./artistPhotoSamples";
import { releaseHref } from "./artistReleaseRoute";
import { availabilityRowClass } from "./availabilityRows";
import {
  type CatalogArtist,
  catalogData,
  metadataChanged,
  type OriginalRelease,
  type OriginalTrack,
  originalArtistName,
  originalProviders,
  type SourceFiles,
  trackNumberFacts,
} from "./catalogData";
import {
  artistReleases,
  missingCatalogGroupsForAxes,
  normalizeCatalogSearch,
  releaseMatchesFilterAxes,
} from "./catalogViewModel";
import type { DeletionOperation } from "./DeletionRequest";
import { demoMissingEditionSource } from "./LibraryMissingEditionDemo";
import {
  libraryPositionSourceFacts,
  sourceVariantIds,
} from "./libraryPositionSourceFacts";
import {
  demoMusicBrainzEntityId,
  musicBrainzEntityHref,
} from "./musicBrainzLinks";

/** Live edition search matches title, release artists/credits and catalogue. */
function editionMatchesQuery(
  release: OriginalRelease,
  artists: CatalogArtist[],
  query: string,
) {
  const normalizedQuery = normalizeCatalogSearch(query);
  if (!normalizedQuery) return true;
  const creditedIds = new Set<string>();
  if (release.artistId) creditedIds.add(release.artistId);
  for (const credit of release.credits ?? [])
    if (credit.artistId) creditedIds.add(credit.artistId);
  const names = [
    ...(release.credits ?? []).flatMap((credit) => [
      credit.credit,
      credit.name,
    ]),
    ...[...creditedIds].map(
      (id) => artists.find((artist) => artist.id === id)?.name,
    ),
  ].filter((name): name is string => Boolean(name));
  return [release.title, ...names, release.catalog].some((value) =>
    normalizeCatalogSearch(value).includes(normalizedQuery),
  );
}

/** Live missing-group search matches release-group title and artist names. */
function missingGroupMatchesQuery(
  group: MissingGroup,
  artists: CatalogArtist[],
  query: string,
) {
  const normalizedQuery = normalizeCatalogSearch(query);
  if (!normalizedQuery) return true;
  const artistName = artists.find(
    (artist) => artist.id === group.artistId,
  )?.name;
  return [group.title, artistName ?? ""].some((value) =>
    normalizeCatalogSearch(value).includes(normalizedQuery),
  );
}

function genreOptions(query: string) {
  const term = query.trim().toLocaleLowerCase("en");
  if (!term) return [];
  const exact = [];
  const partial = [];
  for (const { id, name, sourceName } of demoGenres) {
    const fields = [id, name, sourceName].map((item) =>
      item.toLocaleLowerCase("en"),
    );
    const option = { id, name, source_name: sourceName };
    if (fields.includes(term)) exact.push(option);
    else if (fields.some((field) => field.includes(term))) partial.push(option);
  }
  return [...exact, ...partial];
}

type DemoLibraryArtistModelProps = {
  artists: CatalogArtist[];
  releases: OriginalRelease[];
  files: SourceFiles;
  /** Host-resolved source availability, excluding stale inventory. */
  availableSourceIds?: ReadonlySet<string>;
  onDeleteArtist?: (artistId: string) => void;
  onQueueDeletion?: (operation: DeletionOperation) => void;
  onUpdateArtist?: (artist: CatalogArtist) => void;
  genresLoaded?: boolean;
  onLoadGenres?: () => void | Promise<void>;
  musicBrainzBaseURL: string;
};

export function useDemoLibraryArtistModel(
  request: LibraryArtistRequest,
  {
    artists,
    releases,
    files,
    availableSourceIds,
    onDeleteArtist,
    onQueueDeletion,
    onUpdateArtist,
    genresLoaded = false,
    onLoadGenres,
    musicBrainzBaseURL,
  }: DemoLibraryArtistModelProps,
): LibraryArtistPageData {
  const { artistId, query, publication, availability, offset, limit } = request;
  const { locale } = useI18n();
  const deletionModel = artistDeletionSource({
    locale,
    artistId,
    artists,
    releases,
    onQueue: onQueueDeletion,
  });
  const m = (key: CatalogueMessage, values?: Record<string, string | number>) =>
    catalogueMessage(locale, key, values);
  const filter = libraryFilterFor(request);
  const [genreQuery, setGenreQuery] = useState("");
  const [localGenresLoaded, setLocalGenresLoaded] = useState(false);
  const genreSearchResults = useMemo(
    () => genreOptions(genreQuery),
    [genreQuery],
  );
  const [localArtistUpdates, setLocalArtistUpdates] = useState<
    Record<string, CatalogArtist>
  >({});
  const artist =
    localArtistUpdates[artistId] ??
    artists.find((item) => item.id === artistId);
  const ownedReleases = useMemo(
    () => artistReleases(releases, artistId),
    [artistId, releases],
  );
  const tracks = ownedReleases.flatMap((release) => release.tracks);
  const allReleases = releases;
  const hasAudio = (track: OriginalTrack) =>
    Boolean(track.published) ||
    sourceVariantIds(track).some(
      (id) => files[id]?.available && files[id]?.locations?.length,
    );
  const providerFor = (release: OriginalRelease) =>
    originalProviders.find((item) => item.id === release.providerId);
  const providerComplete = (release: OriginalRelease) => {
    const provider = providerFor(release);
    return Boolean(
      provider?.tracks.length &&
        provider.tracks.length === release.tracks.length,
    );
  };
  const filterAxes = { publication, availability };
  const visibleEditions = ownedReleases.filter(
    (release) =>
      editionMatchesQuery(release, artists, query) &&
      releaseMatchesFilterAxes(release.tracks, filterAxes, hasAudio),
  );
  const missingGroups = catalogData.absentGroups as MissingGroup[];
  const unrepresentedMissingGroups = missingGroups.filter(
    (group) =>
      group.artistId === artistId &&
      !allReleases.some(
        (release) =>
          (release as OriginalRelease & { releaseGroupId?: string })
            .releaseGroupId === group.groupId,
      ),
  );
  const visibleMissingGroups = missingCatalogGroupsForAxes(
    unrepresentedMissingGroups,
    allReleases,
    artists,
    "",
    filterAxes,
  ).filter((group) => missingGroupMatchesQuery(group, artists, query));
  if (!artist) return { locale, heading: null };
  const counts = (predicate: (track: OriginalTrack) => boolean) =>
    tracks.filter(predicate).length;
  const selectedGenres = (artist.genres ?? []).flatMap((genre) => {
    if (!genre.id) return [];
    const known = demoGenres.find((item) => item.id === genre.id);
    const name = known?.name ?? genre.name ?? genre.id;
    return [{ id: genre.id, name, source_name: known?.sourceName ?? name }];
  });
  const saveArtist = async (changes: Partial<ArtistMetadataValues>) => {
    const genre = changes.genre;
    const inherited =
      artist.genreOverride?.inherited ??
      (artist.genres ?? []).filter((item) => !item.id);
    const updated = {
      ...artist,
      ...(changes.name !== undefined ? { name: changes.name } : {}),
      ...(changes.sortName !== undefined
        ? { sortName: changes.sortName ?? undefined }
        : {}),
      ...(changes.disambiguation !== undefined
        ? { disambiguation: changes.disambiguation ?? "" }
        : {}),
      ...(changes.tags !== undefined
        ? {
            tags: changes.tags
              .split(",")
              .map((tag) => tag.trim())
              .filter(Boolean),
          }
        : {}),
      ...(genre
        ? {
            genreOverride: { state: genre.state, inherited },
            genres:
              genre.state === "explicit_empty"
                ? []
                : [
                    ...genre.value.map(({ id, name }) => ({ id, name })),
                    ...inherited,
                  ],
          }
        : {}),
    };
    if (onUpdateArtist) onUpdateArtist(updated);
    else
      setLocalArtistUpdates((current) => ({
        ...current,
        [artist.id]: updated,
      }));
  };
  const metadataValues: ArtistMetadataValues = {
    name: artist.name,
    sortName: artist.sortName ?? null,
    disambiguation: artist.disambiguation ?? null,
    tags: artist.tags?.join(", ") ?? "",
    genre: {
      state: selectedGenres.length
        ? "value"
        : (artist.genreOverride?.state ?? "absent"),
      value: selectedGenres,
    },
  };
  const heading: ArtistHeadingModel & { providerHref?: string } = {
    name: artist.name,
    disambiguation: artist.disambiguation,
    genres: artist.genres?.some((genre) => genre.name)
      ? artist.genres.flatMap((genre) => (genre.name ? [genre.name] : []))
      : artist.genreOverride?.state !== "explicit_empty" && artist.genre
        ? [artist.genre]
        : [],
    palette: artist.color,
    photo: artistPhotoSample(artist.id, locale),
    providerHref: musicBrainzEntityHref(
      musicBrainzBaseURL,
      "artist",
      demoMusicBrainzEntityId("artist", artist.id),
    ),
    count: {
      releases: ownedReleases.length + unrepresentedMissingGroups.length,
      positions: tracks.length,
      published: counts((track) => Boolean(track.published)),
      missing: unrepresentedMissingGroups.length,
      local: ownedReleases.length,
    },
    discographyComplete: artist.discographyComplete,
  };
  const deletion: ArtistDeletionAction = deletionModel
    ? { kind: "dialog", control: deletionModel }
    : {
        kind: "button",
        isDisabled: Boolean(onQueueDeletion) || !onDeleteArtist,
        onPress:
          !onQueueDeletion && onDeleteArtist
            ? () => onDeleteArtist(artist.id)
            : undefined,
      };
  const metadata: Omit<ArtistMetadataCardProps, "locale"> = {
    revision: artist.id,
    values: metadataValues,
    readOnly: [
      { id: "id", label: m("artistID"), value: artist.id },
      ...(
        (
          artist as CatalogArtist & {
            providerLinks?: {
              providerCode: string;
              providerKey: string;
            }[];
          }
        ).providerLinks ?? []
      ).map((link, index) => ({
        id: `provider-${link.providerCode}-${index}`,
        label: `ID ${link.providerCode}`,
        value: link.providerKey,
      })),
    ],
    genreCaption:
      artist.genres
        ?.map((genre) => genre.name)
        .filter(Boolean)
        .join(", ") || artist.genre,
    genreCatalog: {
      options: genreSearchResults,
      query: genreQuery,
      onQueryChange: setGenreQuery,
      loading: false,
      catalogError: "",
      onClearCatalogError: () => undefined,
      onRetryCatalog: () => undefined,
      catalogStatusLoading: false,
      catalogStatusError: "",
      bundledCatalogReady: genresLoaded || localGenresLoaded,
      onLoadBundledCatalog: () => {
        if (onLoadGenres) void onLoadGenres();
        else setLocalGenresLoaded(true);
      },
      settingsHref: "#/settings",
      onOpenCatalog: () => undefined,
      onRetryStatus: () => undefined,
    },
    onSave: saveArtist,
  };
  const editions: (ArtistEditionModel & { providerHref?: string })[] =
    visibleEditions.map((release) => {
      const durationTotal =
        release.tracks.length > 0 &&
        release.tracks.every((track) => Number.isFinite(track.duration))
          ? release.tracks.reduce(
              (sum, track) => sum + (track.duration ?? 0),
              0,
            )
          : null;
      const pubCount = release.tracks.filter((track) => track.published).length;
      const provider = providerFor(release);
      const complete = providerComplete(release);
      const changes = release.tracks.filter((track) =>
        metadataChanged(release, track, artists),
      ).length;
      const ariaLabel = `${release.title} · ${release.year} · ${release.catalog || "—"}`;
      return {
        key: release.id,
        title: release.title,
        titleHref: releaseHref(release.id),
        year: release.year,
        catalog: release.catalog,
        ariaLabel,
        artwork: {
          palette: release.color || artist.color,
          title: release.title,
          imageSrc: albumCoverSample(release.id),
        },
        durationSeconds: durationTotal,
        providerText:
          release.provider === "Local"
            ? "Local"
            : release.providerId
              ? `${release.provider || "MusicBrainz"} · ${release.providerId}`
              : m("localRelease"),
        providerHref: musicBrainzEntityHref(
          musicBrainzBaseURL,
          "release",
          demoMusicBrainzEntityId("release", release.providerId ?? release.id),
        ),
        positionCount: release.tracks.length,
        country: release.country,
        label: release.label,
        publishedCount: pubCount,
        providerTrackCount:
          complete && provider ? provider.tracks.length : null,
        metadataChangedCount: changes,
        positions: {
          state: "ready",
          tracks: release.tracks.map((track) => ({
            id: track.id,
            positionNumber: trackNumberFacts(release, track),
            title: track.title,
            href: libraryPositionHref(release.id, track.id),
            durationMs: track.duration == null ? null : track.duration * 1000,
            ...libraryPositionSourceFacts(track, files, availableSourceIds),
            publication: track.published
              ? {
                  state: "published" as const,
                  container: track.published.container,
                  codec: track.published.codec,
                }
              : { state: "not-published" as const },
            isNewRecording: !track.recordingId,
            fileEvidence: track.observedFile ?? undefined,
            metadataChanged: track.published
              ? metadataChanged(release, track, artists)
              : false,
            filterClass: availabilityRowClass(track, filter, hasAudio),
            providerHref: musicBrainzEntityHref(
              musicBrainzBaseURL,
              "recording",
              demoMusicBrainzEntityId("recording", track.recordingId),
            ),
          })),
        },
      };
    });
  const preparedMissingGroups: ArtistMissingGroupModel[] =
    visibleMissingGroups.map((group) => ({
      key: group.id,
      title: group.title,
      artistName: originalArtistName(group.artistId, artists),
      providerHref: musicBrainzEntityHref(
        musicBrainzBaseURL,
        "release-group",
        demoMusicBrainzEntityId("release-group", group.groupId),
      ),
      chooser: {
        ...demoMissingEditionSource(group.id, group.editions),
        inline: true,
      },
    }));
  const releaseRows: ArtistReleaseRowModel[] = [
    ...editions.map((edition) => ({ kind: "edition" as const, edition })),
    ...preparedMissingGroups.map((group) => ({
      kind: "missing-group" as const,
      group,
    })),
  ].sort((a, b) => {
    const aTitle = a.kind === "edition" ? a.edition.title : a.group.title;
    const bTitle = b.kind === "edition" ? b.edition.title : b.group.title;
    const normalizedA = normalizeCatalogSearch(aTitle);
    const normalizedB = normalizeCatalogSearch(bTitle);
    if (normalizedA !== normalizedB) return normalizedA < normalizedB ? -1 : 1;
    if (a.kind !== b.kind) return a.kind === "edition" ? -1 : 1;
    const aKey = a.kind === "edition" ? a.edition.key : a.group.key;
    const bKey = b.kind === "edition" ? b.edition.key : b.group.key;
    if (aKey === bKey) return 0;
    return aKey < bKey ? -1 : 1;
  });
  return {
    locale,
    heading,
    deletion,
    metadata,
    releases: {
      state: "ready",
      rows: releaseRows.slice(offset, offset + limit),
      total: releaseRows.length,
    },
  };
}

type MissingGroup = {
  id: string;
  groupId: string;
  artistId: string;
  title: string;
  editions: {
    id: string;
    year: string;
    country: string;
    format: string;
    disambiguation: string;
    titles: string[];
  }[];
};
