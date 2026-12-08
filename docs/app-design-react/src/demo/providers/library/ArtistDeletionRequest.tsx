import { catalogueMessage } from "../../../ui/features/library/catalogueMessages";
import type { LibraryPreparedDeletionSource } from "../../../ui/features/library/LibraryDeletionControlOutlet";
import type { CatalogArtist, OriginalRelease } from "./catalogData";
import {
  artistCoartistWarnings,
  buildDeletionPreview,
  type DeletionOperation,
  publicationOutputs,
  trackLabel,
} from "./DeletionRequest";

export function artistDeletionPlan(
  artistId: string,
  artists: CatalogArtist[],
  releases: OriginalRelease[],
  locale: "en" | "ru" = "ru",
) {
  const artist = artists.find((item) => item.id === artistId);
  if (!artist) return null;

  const owned = releases.filter((release) => release.artistId === artistId);
  const tracks = owned.flatMap((release) => release.tracks);
  const retainedRecordingIds = new Set(
    releases
      .filter((release) => release.artistId !== artistId)
      .flatMap((release) => release.tracks.map((track) => track.recordingId)),
  );
  const removedRecordingIds = new Set(
    tracks.flatMap(({ recordingId }) =>
      recordingId && !retainedRecordingIds.has(recordingId)
        ? [recordingId]
        : [],
    ),
  );
  const paths = tracks.flatMap(({ published }) =>
    published ? [published.path] : [],
  );

  return {
    kind: "artist" as const,
    libraryArtistId: artistId,
    libraryReleaseIds: owned.map((release) => release.id),
    libraryTrackIds: tracks.map((track) => track.id),
    target: artist.name,
    scope: catalogueMessage(locale, "deleteArtistScope"),
    publications: paths.length,
    paths,
    removedRecordings: removedRecordingIds.size,
    owned,
  };
}

type ArtistDeletionModelInput = {
  locale: "en" | "ru";
  artistId: string;
  artists: CatalogArtist[];
  releases: OriginalRelease[];
  onQueue?: (operation: DeletionOperation) => void;
};

export function artistDeletionSource({
  artistId,
  artists,
  releases,
  onQueue,
  locale,
}: ArtistDeletionModelInput): LibraryPreparedDeletionSource | null {
  if (!onQueue) return null;
  const plan = artistDeletionPlan(artistId, artists, releases, locale);
  if (!plan) return null;
  const m = (key: Parameters<typeof catalogueMessage>[1]) =>
    catalogueMessage(locale, key);
  return {
    key: artistId,
    trigger: { label: m("deleteArtist") },
    prepare: () => {
      const { owned, removedRecordings, ...operation } = plan;
      const warnings = artistCoartistWarnings(
        artistId,
        plan.target,
        owned,
        artists,
      );
      return {
        targetLabel: plan.target,
        scope: plan.scope,
        confirm: () => {
          onQueue(operation);
          return "queued";
        },
        preview: buildDeletionPreview({
          locale,
          title: plan.target,
          positions: plan.libraryTrackIds.length,
          files: plan.publications,
          recordings: removedRecordings,
          outputs: publicationOutputs(owned, plan.paths),
          positionRows: owned.flatMap((release) =>
            release.tracks.map((track) => ({
              id: track.id,
              label: trackLabel(release, track),
            })),
          ),
          artistReleases: {
            title: m("deletionArtistReleases"),
            items: owned.map(({ id, title }) => ({
              id,
              label: title,
            })),
          },
          coartistWarnings: warnings.length
            ? {
                title: m("deletionCoartistWarnings"),
                namesLabel: m("deletionCoartistNames"),
                items: warnings,
              }
            : undefined,
        }),
      };
    },
  };
}
