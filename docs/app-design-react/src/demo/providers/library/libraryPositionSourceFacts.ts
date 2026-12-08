import type { LibraryRowAudio } from "../../../ui/features/library/libraryRowFacts";
import type { OriginalTrack, SourceFile, SourceFiles } from "./catalogData";

export function selectedSourceAudio(
  source: SourceFile | undefined,
): LibraryRowAudio | null {
  return source
    ? {
        bitsPerSample: source.bits,
        sampleRateHz: source.sampleRate,
        bitRate: source.bitrate,
      }
    : null;
}

/** Unique linked source variants, never one entry per location. */
export function sourceVariantIds(
  track: Pick<OriginalTrack, "sourceId" | "sourceIds">,
): string[] {
  return [
    ...new Set([
      ...(track.sourceIds ?? []),
      ...(track.sourceId ? [track.sourceId] : []),
    ]),
  ];
}

/**
 * Provider-facing source facts shared by the release overview and expanded
 * album positions. Availability requires an inventory location, not merely a
 * publication record; measurements describe only the selected source.
 */
export function libraryPositionSourceFacts(
  track: Pick<OriginalTrack, "sourceId" | "sourceIds">,
  files: SourceFiles,
  availableSourceIds?: ReadonlySet<string>,
) {
  const ids = sourceVariantIds(track);
  return {
    sourceCount: ids.length,
    availableSourceCount: ids.filter((id) =>
      availableSourceIds
        ? availableSourceIds.has(id)
        : Boolean(files[id]?.available && files[id]?.locations?.length),
    ).length,
    audio: selectedSourceAudio(
      track.sourceId ? files[track.sourceId] : undefined,
    ),
  };
}
