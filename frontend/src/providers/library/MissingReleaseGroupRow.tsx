import {
  useGetLibraryReleaseGroupEditionTracks,
  useListLibraryReleaseGroupEditions,
} from "../../api/generated/client";
import type {
  LibraryArtistCreditResponse,
  LibraryReleaseGroupEditionResponse,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import { catalogueMessage } from "../../ui/features/library/catalogueMessages";
import type { LibraryMissingEditionSource } from "../../ui/features/library/useLibraryMissingEdition";
import { isUuid } from "./libraryRoute";
import { providerReleaseFrontArtworkURL } from "./providerArtwork";

function creditNames(credits: LibraryArtistCreditResponse[]) {
  return credits
    .map((credit, index) => {
      const name = credit.credit_name || credit.artist_name || "";
      return `${name}${credit.join_phrase ?? (index < credits.length - 1 ? " " : "")}`;
    })
    .join("");
}

function editionLabel(
  edition: LibraryReleaseGroupEditionResponse,
  unknownTitle: string,
) {
  const details = [
    creditNames(edition.artists),
    edition.edition.release_date ?? edition.edition.original_release_date,
    edition.edition.country,
    ...edition.edition.labels,
    ...edition.edition.catalog_numbers,
    edition.edition.disambiguation,
    edition.provider_key,
  ]
    .filter(Boolean)
    .join(" · ");
  return `${edition.title || unknownTitle}${details ? ` — ${details}` : ""}`;
}

function responseError(query: {
  data?: { status: number; data?: unknown };
  error?: unknown;
}): string | null {
  const response = query.data;
  if (response?.status !== undefined && response.status !== 200) {
    const body = response.data;
    return typeof body === "object" &&
      body !== null &&
      "detail" in body &&
      typeof body.detail === "string"
      ? body.detail
      : "";
  }
  return query.error instanceof Error ? query.error.message : null;
}

const useEditionPage: LibraryMissingEditionSource["useEditionPage"] = ({
  groupKey,
  offset,
  limit,
  enabled,
}) => {
  const { locale } = useI18n();
  const query = useListLibraryReleaseGroupEditions(
    groupKey,
    { limit, offset },
    { query: { enabled } },
  );
  const page = query.data?.status === 200 ? query.data.data : undefined;
  const error = responseError(query);
  return {
    status: query.isLoading
      ? "loading"
      : error !== null
        ? "error"
        : page?.total === 0
          ? "empty"
          : "ready",
    error,
    retry: () => void query.refetch(),
    total: page?.total,
    editions: (page?.editions ?? []).map((edition) => ({
      key: edition.provider_key,
      label: editionLabel(edition, catalogueMessage(locale, "unnamedEdition")),
      trackCount: edition.track_count,
      imageSrc: isUuid(edition.provider_key)
        ? providerReleaseFrontArtworkURL(edition.provider_key)
        : null,
    })),
  };
};

const useEditionTracks: LibraryMissingEditionSource["useEditionTracks"] = ({
  groupKey,
  editionKey,
}) => {
  const query = useGetLibraryReleaseGroupEditionTracks(
    groupKey,
    editionKey ?? "",
    {
      query: {
        enabled: editionKey !== null,
        queryKey: [
          "/api/library/release-groups",
          groupKey,
          "editions",
          editionKey ?? "",
          "tracks",
        ],
      },
    },
  );
  const trackList = query.data?.status === 200 ? query.data.data : undefined;
  const error = responseError(query);
  return {
    status: query.isLoading ? "loading" : error !== null ? "error" : "ready",
    error,
    retry: () => void query.refetch(),
    tracks:
      editionKey && trackList
        ? {
            complete: trackList.complete,
            trackCount: trackList.track_count,
            tracks: trackList.tracks.map((track) => ({
              key: `${track.medium}:${track.position}`,
              title: track.title,
              positionLabel: `${track.medium}.${track.number}`,
              recordingTitle: track.recording_title,
              durationMs: track.duration_ms,
            })),
          }
        : null,
  };
};

export function missingReleaseGroupEditionSource(
  key: string,
): LibraryMissingEditionSource {
  return { key, useEditionPage, useEditionTracks };
}
