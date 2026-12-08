import type {
  LibrarySelectedPublication,
  LibrarySelectionData,
  LibrarySelectionMember,
  LibrarySelectionMembership,
} from "../../../ui/features/library/LibrarySelectionWorkspace";
import type { Locale } from "../../../ui/i18n/types";
import type { OriginalRelease, OriginalTrack } from "./catalogData";
import {
  type DeletionOperation,
  publicationSelectionPlan,
} from "./DeletionRequest";
import { libraryDeletionDemoNotice } from "./libraryDeletionDemoMessages";

function positionFor(release: OriginalRelease, track: OriginalTrack) {
  return {
    release_id: release.id,
    position_id: track.id,
    release_title: release.title,
    title: track.title,
  };
}

function releaseArtistIds(release: OriginalRelease) {
  return [
    release.artistId,
    ...(release.credits ?? []).map((credit) => credit.artistId),
  ].filter((id): id is string => Boolean(id));
}

function members(
  releases: readonly OriginalRelease[],
  includesPosition: (track: OriginalTrack) => boolean,
): LibrarySelectionMember[] {
  return releases.flatMap((release) => {
    const artist_ids = releaseArtistIds(release);
    return release.tracks.filter(includesPosition).map((track) => ({
      ...positionFor(release, track),
      artist_ids,
    }));
  });
}

export function demoCatalogSelection(
  visiblePositionIds: ReadonlySet<string>,
  releases: readonly OriginalRelease[],
): LibrarySelectionMembership {
  return {
    kind: "ready",
    positions: members(releases, (track) => visiblePositionIds.has(track.id)),
  };
}

export function demoArtistSelection(
  artistId: string,
  releases: readonly OriginalRelease[],
): LibrarySelectionMembership {
  return {
    kind: "ready",
    positions: members(
      releases.filter((release) =>
        releaseArtistIds(release).includes(artistId),
      ),
      () => true,
    ),
  };
}

export function demoLibrarySelectionData({
  releases,
  locale,
  preview,
  queueDeletion,
}: {
  releases: OriginalRelease[];
  locale: Locale;
  preview: LibrarySelectionData["preview"];
  queueDeletion?: (operation: DeletionOperation) => void;
}): LibrarySelectionData {
  const inventory = releases.flatMap((release) =>
    release.tracks.map((track) => positionFor(release, track)),
  );
  const publications = releases.flatMap((release) =>
    release.tracks.flatMap((track) =>
      track.published
        ? [
            {
              ...positionFor(release, track),
              position: track.position,
              path: track.published.path,
            },
          ]
        : [],
    ),
  );
  return {
    inventory,
    preview,
    deletion: queueDeletion
      ? {
          publications,
          notice: libraryDeletionDemoNotice(locale),
          execute: (confirmed: readonly LibrarySelectedPublication[]) => {
            const tracks = confirmed.flatMap((target) => {
              const release = releases.find(
                ({ id }) => id === target.release_id,
              );
              const track = release?.tracks.find(
                ({ id }) => id === target.position_id,
              );
              return track?.published?.path === target.path ? [track] : [];
            });
            if (!tracks.length) return;
            queueDeletion(publicationSelectionPlan(tracks, releases));
            return "queued";
          },
        }
      : undefined,
  };
}
