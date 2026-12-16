import type { MatchingBoardProps } from "../../ui/features/matching/MatchingBoard";
import type { MatchingBoardSource } from "../../ui/features/matching/MatchingBoardSourceLabel";
import { readSourceTrackOrder } from "../../ui/features/matching/sourceFileOrder";
import {
  type Assignment,
  type IncomingFiles,
  sourceIds,
  usableFile,
} from "../providers/incoming/incomingModel";
import {
  type OriginalRelease,
  trackNumberLabel,
} from "../providers/library/catalogData";

export function fixtureMatchingSources(
  memberIds: readonly string[],
  files: IncomingFiles,
): MatchingBoardSource[] {
  return memberIds.map((id) => {
    const file = files[id];
    const tag = (...keys: string[]) =>
      keys
        .flatMap((key) => file?.tags[key] ?? [])
        .map((value) => value.trim())
        .find(Boolean);
    return file
      ? {
          id,
          label: file.name,
          path: file.locations?.[0]?.path || file.path,
          fileName: file.name,
          durationMs: file.duration * 1000,
          ...readSourceTrackOrder(file.tags),
          music: {
            title: tag("TITLE"),
            artist: tag("ARTIST", "ALBUMARTIST"),
            album: tag("ALBUM"),
            date: tag("DATE", "YEAR", "ALBUMDATE"),
          },
          available: usableFile(file),
        }
      : { id, label: id };
  });
}

export function fixtureMatchingBoard(
  groupId: string,
  memberIds: readonly string[],
  target: OriginalRelease,
  files: IncomingFiles,
  assignments: Record<string, Assignment>,
  artistName?: (id: string) => string | undefined,
) {
  const positions = target.tracks.map((track) => ({
    track_id: track.id,
    medium: (track.medium ?? 1) - 1,
    position: (track.mediumPosition ?? track.position) - 1,
    displayed_number: trackNumberLabel(target, track),
    title: track.title,
    artist:
      track.recordingCredits
        ?.map(({ creditName, joinPhrase }) => `${creditName}${joinPhrase}`)
        .join("")
        .trim() || (track.artistId ? artistName?.(track.artistId) : undefined),
    durationMs: track.duration == null ? undefined : track.duration * 1000,
  }));
  const media = new Map<number, number[]>();
  for (const { medium, position } of positions) {
    const numbers = media.get(medium);
    if (numbers) numbers.push(position);
    else media.set(medium, [position]);
  }
  return {
    groupId,
    release: {
      release_id: target.id,
      provider_release_id: target.providerId ?? target.id,
      title: target.title,
      tracklist_complete:
        positions.length > 0 &&
        [...media.values()].every((numbers) =>
          numbers
            .sort((a, b) => a - b)
            .every((position, index) => position === index),
        ),
      positions,
    },
    members: memberIds,
    sources: fixtureMatchingSources(memberIds, files),
    associations: Object.fromEntries(
      Object.entries(assignments).map(([trackId, assignment]) => [
        trackId,
        sourceIds(assignment),
      ]),
    ),
  } satisfies Pick<
    MatchingBoardProps,
    "groupId" | "release" | "members" | "sources" | "associations"
  >;
}
