import { useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { apiResponseError } from "../../api/client/errors";
import {
  getGetLibraryReleaseCoverImageUrl,
  useGetLibraryArtist,
  useGetLibraryArtistDetails,
  useListLibraryPositions,
  useListLibraryReleases,
} from "../../api/generated/client";
import type {
  LibraryArtistCreditResponse,
  LibraryReleaseSummary,
  MissingReleaseGroupSummary,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import type { ArtistReleasePositionsModel } from "../../ui/features/library/ArtistReleasePositionsView";
import type {
  ArtistDeletionAction,
  ArtistEditionModel,
  ArtistHeadingModel,
  ArtistMissingGroupCredit,
  ArtistMissingGroupModel,
  ArtistReleaseRowModel,
  LibraryArtistPageData,
} from "../../ui/features/library/ArtistScreenView";
import { catalogueMessage } from "../../ui/features/library/catalogueMessages";
import {
  libraryPositionHref,
  libraryReleaseHref,
} from "../../ui/features/library/libraryDetailRoute";
import type { LibraryArtistRequest } from "../../ui/features/library/useLibraryArtistRouteState";
import { useLibraryArtistMetadataCardModel } from "./LibraryArtistMetadataCard";
import { useLibraryArtistPhoto } from "./LibraryArtistPhotos";
import { useLibraryDeletionControlModel } from "./LibraryDeletionControl";
import { libraryPositionSourceFacts } from "./libraryPositionSourceFacts";
import { entityRematchOldMBID } from "./libraryReleaseRematchIdentity";
import { libraryArtistRouteHref } from "./libraryRoute";
import { missingReleaseGroupEditionSource } from "./MissingReleaseGroupRow";
import { musicBrainzIssueText } from "./musicBrainzIssue";
import {
  musicBrainzProviderHref,
  useMusicBrainzBaseURL,
} from "./musicBrainzLinks";
import { exactMusicBrainzReleaseArtworkURL } from "./providerArtwork";
import { useEntityRematch } from "./useEntityRematch";

const PAGE_SIZE = 50;

function creditNames(credits: LibraryArtistCreditResponse[]) {
  return credits
    .map(
      (credit, index) =>
        `${credit.credit_name || credit.artist_name || ""}${credit.join_phrase ?? (index < credits.length - 1 ? " " : "")}`,
    )
    .join("");
}

function creditLinks(
  credits: LibraryArtistCreditResponse[],
  unnamedArtist: string,
): ArtistMissingGroupCredit[] {
  return credits.map((credit) => ({
    name: credit.credit_name || credit.artist_name || unnamedArtist,
    href: credit.artist_id ? libraryArtistRouteHref(credit.artist_id) : null,
    joinPhrase: credit.join_phrase,
  }));
}

export function useProductionLibraryArtistModel(
  request: LibraryArtistRequest,
): LibraryArtistPageData {
  const { artistId, limit, offset, query, publication, availability } = request;
  const { locale } = useI18n();
  const copy = (
    key: Parameters<typeof catalogueMessage>[1],
    values?: Record<string, string | number>,
  ) => catalogueMessage(locale, key, values);
  const musicBrainzBaseURL = useMusicBrainzBaseURL();
  const queryClient = useQueryClient();
  const [deletedArtistId, setDeletedArtistId] = useState<string>();
  const outcome = deletedArtistId === artistId ? "artist-deleted" : undefined;
  const artistQuery = useGetLibraryArtist(artistId);
  const artistDetailsQuery = useGetLibraryArtistDetails(artistId);
  const releasesQuery = useListLibraryReleases({
    artist_id: artistId,
    limit,
    offset,
    q: query || undefined,
    publication,
    availability,
  });
  function invalidateArtistMetadata() {
    void queryClient.invalidateQueries({
      predicate: ({ queryKey }) => {
        const key = queryKey[0];
        return (
          typeof key === "string" &&
          (key.startsWith("/api/library/artists") ||
            key.startsWith("/api/library/releases") ||
            key.includes("/publication/"))
        );
      },
    });
  }
  function invalidateDeletionCatalog() {
    void queryClient.invalidateQueries({
      predicate: ({ queryKey }) => {
        const key = queryKey[0];
        if (typeof key !== "string") return false;
        return (
          key === "/api/library/artists" ||
          key.startsWith("/api/library/artists?") ||
          key.startsWith("/api/library/releases") ||
          key.startsWith("/api/library/positions") ||
          key.includes("/publication/") ||
          key.includes("/deletion/preview")
        );
      },
    });
  }
  function handleArtistDeletionSnapshot(snapshot: { state: string }) {
    if (snapshot.state !== "failed" && snapshot.state !== "succeeded") return;
    invalidateDeletionCatalog();
    if (snapshot.state === "succeeded") setDeletedArtistId(artistId);
  }
  const error =
    artistQuery.data?.status !== undefined && artistQuery.data.status !== 200
      ? apiResponseError(
          artistQuery.data,
          copy("artistLoadFailed", { status: artistQuery.data.status }),
        ).message
      : artistQuery.error instanceof Error
        ? artistQuery.error.message
        : "";
  const artist =
    artistQuery.data?.status === 200 ? artistQuery.data.data : undefined;
  const artistIssue =
    artistDetailsQuery.data?.status === 200
      ? artistDetailsQuery.data.data.musicbrainz_issue
      : undefined;
  const entityRematch = useEntityRematch(
    "artist",
    artistId,
    entityRematchOldMBID(artist?.provider_links, artistIssue),
    locale,
    async () => {
      await Promise.all([artistQuery.refetch(), artistDetailsQuery.refetch()]);
    },
  );
  const releasesError =
    releasesQuery.data?.status !== undefined &&
    releasesQuery.data.status !== 200
      ? apiResponseError(
          releasesQuery.data,
          copy("releaseLoadFailed", { status: releasesQuery.data.status }),
        ).message
      : releasesQuery.error instanceof Error
        ? releasesQuery.error.message
        : "";
  const releases =
    releasesQuery.data?.status === 200 ? releasesQuery.data.data : undefined;
  const photo = useLibraryArtistPhoto(
    artistId,
    Boolean(
      artist?.provider_links.some(
        (link) => link.provider_code === "musicbrainz",
      ),
    ),
  );

  if (!artist) {
    return {
      locale,
      outcome,
      heading: null,
      status: artistQuery.isLoading
        ? { state: "loading" }
        : error
          ? {
              state: "error",
              message: error,
              onRetry: () => void artistQuery.refetch(),
            }
          : undefined,
    };
  }

  const heading: ArtistHeadingModel = {
    name: artist.name,
    disambiguation: artist.disambiguation,
    genres: artist.genres,
    photo,
    providerHref: musicBrainzProviderHref(
      musicBrainzBaseURL,
      "artist",
      artist.provider_links,
    ),
    count: {
      releases: artist.release_count,
      positions: artist.position_count,
      published: artist.published_position_count,
      available: artist.available_position_count,
      missing: artist.missing_release_groups ?? 0,
      local: artist.release_count - (artist.missing_release_groups ?? 0),
    },
    discographyComplete: artist.discography_complete,
  };
  const deletion: ArtistDeletionAction = {
    kind: "dialog",
    control: {
      key: artistId,
      useModel: useLibraryDeletionControlModel.bind(null, {
        target: { type: "artist", artistId },
        releaseTitle: artist.name,
        onSnapshot: handleArtistDeletionSnapshot,
      }),
    },
  };

  function editionModel(
    release: LibraryReleaseSummary,
  ): ArtistEditionModel & { providerHref?: string } {
    const title = release.title.trim() ? release.title : copy("unnamedRelease");
    const date =
      release.edition.release_date ??
      release.edition.original_release_date ??
      copy("dateNotSpecified");
    const catalog = release.edition.catalog_numbers[0] ?? "";
    const generation = release.cover?.selected_generation;
    const provider = release.provider_links[0];
    return {
      key: release.id,
      title,
      titleHref: libraryReleaseHref(release.id),
      year: date,
      catalog,
      ariaLabel: `${title} · ${date} · ${catalog || "—"}`,
      artwork: {
        title,
        imageSrc: generation
          ? getGetLibraryReleaseCoverImageUrl(release.id, generation)
          : (exactMusicBrainzReleaseArtworkURL(release.provider_links) ??
            undefined),
      },
      providerText: provider
        ? `${provider.provider_code} · ${provider.provider_key}`
        : copy("localRelease"),
      providerHref: musicBrainzProviderHref(
        musicBrainzBaseURL,
        "release",
        release.provider_links,
      ),
      positionCount: release.counts.position_count,
      availableCount: release.counts.available_position_count,
      publishedCount: release.counts.published_position_count,
      country: release.edition.country ?? "",
      label: release.edition.labels[0] ?? "",
      providerTrackCount: release.counts.provider_position_count,
      metadataChangedCount: 0,
      positions: {
        key: release.id,
        useModel: useReleasePositionsModel.bind(null, release.id, locale),
      },
    };
  }

  function missingGroupModel(
    group: MissingReleaseGroupSummary,
  ): ArtistMissingGroupModel {
    return {
      key: group.provider_key,
      title: group.title.trim() ? group.title : copy("unnamedReleaseGroup"),
      artistName: creditNames(group.artists) || copy("unnamedArtist"),
      originalReleaseDate: group.original_release_date,
      providerKey: group.provider_key,
      providerHref: musicBrainzProviderHref(
        musicBrainzBaseURL,
        "release-group",
        [
          {
            provider_code: group.provider_code,
            provider_key: group.provider_key,
          },
        ],
      ),
      artistCredits: creditLinks(group.artists, copy("unnamedArtist")),
      chooser: missingReleaseGroupEditionSource(group.provider_key),
    };
  }

  const rows: ArtistReleaseRowModel[] =
    releases?.items.flatMap((item): ArtistReleaseRowModel[] => {
      if (item.kind === "library_release" && item.library_release) {
        return [
          { kind: "edition", edition: editionModel(item.library_release) },
        ];
      }
      if (item.kind === "missing_release_group" && item.missing_release_group) {
        return [
          {
            kind: "missing-group",
            group: missingGroupModel(item.missing_release_group),
          },
        ];
      }
      return [];
    }) ?? [];
  return {
    locale,
    outcome,
    heading,
    deletion,
    metadata: {
      key: artistId,
      useModel: useLibraryArtistMetadataCardModel.bind(null, {
        artistId,
        onSaved: invalidateArtistMetadata,
      }),
    },
    providerIssue: musicBrainzIssueText(
      locale,
      "artist",
      artistDetailsQuery.data?.status === 200
        ? artistDetailsQuery.data.data.musicbrainz_issue
        : undefined,
    ),
    entityRematch,
    releases: releasesQuery.isLoading
      ? { state: "loading" }
      : releasesError
        ? {
            state: "error",
            message: releasesError,
            onRetry: () => void releasesQuery.refetch(),
          }
        : { state: "ready", rows, total: releases?.total },
  };
}

function useReleasePositionsModel(
  releaseId: string,
  locale: "en" | "ru",
): ArtistReleasePositionsModel {
  const copy = (
    key: Parameters<typeof catalogueMessage>[1],
    values?: Record<string, string | number>,
  ) => catalogueMessage(locale, key, values);
  const musicBrainzBaseURL = useMusicBrainzBaseURL();
  const [offset, setOffset] = useState(0);
  const query = useListLibraryPositions({
    release_id: releaseId,
    limit: PAGE_SIZE,
    offset,
    publication: "all",
    availability: "all",
  });
  const failure =
    query.data?.status !== undefined && query.data.status !== 200
      ? apiResponseError(
          query.data,
          copy("positionLoadFailed", { status: query.data.status }),
        ).message
      : query.error instanceof Error
        ? query.error.message
        : "";
  const page = query.data?.status === 200 ? query.data.data : undefined;
  const positions = page?.items ?? [];
  // An incomplete page cannot prove that this is a single-medium edition.
  const multipleMediaPossible =
    (page?.total ?? 0) > positions.length ||
    new Set(positions.map(({ medium }) => medium)).size > 1;
  return query.isLoading
    ? { state: "loading" }
    : failure
      ? {
          state: "error",
          message: failure,
          onRetry: () => void query.refetch(),
        }
      : {
          state: "ready",
          tracks: positions.map((position) => ({
            id: position.id,
            positionNumber: {
              kind: "sequence",
              position: position.position,
              displayedNumber: position.displayed_number,
              medium: position.medium,
              multipleMedia: multipleMediaPossible,
            },
            title: position.title,
            href: libraryPositionHref(releaseId, position.id),
            durationMs: position.provider_duration_ms,
            ...libraryPositionSourceFacts(position),
            isNewRecording: !position.recording_id,
            providerHref: musicBrainzProviderHref(
              musicBrainzBaseURL,
              "recording",
              position.recording_provider_links,
            ),
            publication: position.publication
              ? {
                  state: "published",
                  codec: position.publication.audio?.codec,
                  container: position.publication.audio?.container,
                }
              : { state: "not-published" },
          })),
          pagination:
            positions.length > 0 && page && page.total > PAGE_SIZE
              ? {
                  label: copy("positionPages"),
                  status: `${offset + 1}–${Math.min(offset + PAGE_SIZE, page.total)} ${copy("of")} ${page.total}`,
                  previous: {
                    label: copy("previous"),
                    disabled: offset === 0,
                    onPress: () => setOffset(Math.max(0, offset - PAGE_SIZE)),
                  },
                  next: {
                    label: copy("next"),
                    disabled: offset + PAGE_SIZE >= page.total,
                    onPress: () => setOffset(offset + PAGE_SIZE),
                  },
                }
              : undefined,
        };
}
