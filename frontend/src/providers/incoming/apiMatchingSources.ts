import type {
  IncomingFileResponse,
  SourceLocationDetailResponse,
} from "../../api/generated/client.schemas";
import type { MatchingSourceInspection } from "../../ui/features/matching/MatchingSourceReview";
import { readSourceTrackOrder } from "../../ui/features/matching/sourceFileOrder";
import { sourceLocationHref } from "../../ui/features/sources/sourcesRoute";

type ProposalFile = {
  raw_tags?: Record<string, string[] | null>;
};

type TagValues = Record<string, readonly string[] | null> | undefined;

export function readIncomingSourceTrackOrder(tags: TagValues) {
  const result: Record<string, readonly string[]> = {};
  for (const [key, values] of Object.entries(tags ?? {})) {
    if (values != null) result[key] = values;
  }
  return readSourceTrackOrder(result);
}

/**
 * Last segment of an incoming relative path. Directory-only values and
 * separators are ignored so sorting never falls back to a whole path.
 */
export function incomingSourceFileName(path: string | undefined) {
  const segments =
    path
      ?.trim()
      .split(/[\\/]+/)
      .filter(Boolean) ?? [];
  const name = segments.at(-1);
  return name && name !== "." && name !== ".." ? name : undefined;
}

function readableTag(tags: TagValues, keys: readonly string[]) {
  for (const key of keys) {
    const value = tags?.[key]?.find((item) => item.trim())?.trim();
    if (value) return value;
  }
  return undefined;
}

function trimCapturedTag(text: string) {
  // Match the source grouping rules, including Unicode NEXT LINE.
  return text.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, "");
}

function normalizedTags(...sets: ProposalFile["raw_tags"][]) {
  return Object.fromEntries(
    sets.flatMap((tags) =>
      Object.entries(tags ?? {}).map(
        ([key, values]) =>
          [
            trimCapturedTag(key).toUpperCase(),
            values?.map(trimCapturedTag) ?? null,
          ] as const,
      ),
    ),
  );
}

export function matchingSourceLocation(file?: IncomingFileResponse) {
  return (
    file?.locations?.find(
      ({ root_id, location_id }) => root_id && location_id,
    ) ?? file?.locations?.[0]
  );
}

export function matchingSourceDetails(
  source: MatchingSourceInspection,
  location: ReturnType<typeof matchingSourceLocation>,
  analysis?: SourceLocationDetailResponse,
): MatchingSourceInspection {
  if (!location) return source;
  const { root_id, location_id, relative_path } = location;
  const root = location.configured_path || location.inventory_path;
  const container = analysis?.result?.container;
  const streams = analysis?.result?.streams;
  const stream = streams?.[0];
  return {
    ...source,
    path:
      root && relative_path
        ? `${root.replace(/[\\/]+$/, "")}/${relative_path}`
        : source.path,
    analysisHref:
      root_id && location_id
        ? sourceLocationHref(root_id, location_id)
        : undefined,
    format:
      container?.long_name ||
      container?.name ||
      streams?.find(({ codec_name }) => codec_name)?.codec_name,
    durationMs:
      container?.duration_ms ??
      streams?.find(({ duration_ms }) => duration_ms != null)?.duration_ms,
    sampleRateHz: stream?.sample_rate_hz,
    bitsPerSample: stream?.bits_per_sample,
    channels: stream?.channels,
    sizeBytes: analysis?.size_bytes ?? location.size_bytes,
  };
}

export function isMatchingCompilation(
  sources: readonly MatchingSourceInspection[],
) {
  return sources.some(
    ({ tags }) =>
      /^(1|true|yes)$/i.test(
        readableTag(tags, ["COMPILATION", "TCMP"]) ?? "",
      ) ||
      /^(various artists|разные исполнители)$/i.test(
        readableTag(tags, ["ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST"]) ??
          "",
      ) ||
      (tags?.MUSICBRAINZ_ALBUMARTISTID ?? []).some(
        (id) =>
          id.trim().toLowerCase() === "89ad4ac3-39f7-470e-963a-56509c546377",
      ),
  );
}

export function apiMatchingSources(
  memberIds: readonly string[],
  files: readonly IncomingFileResponse[],
  proposal: ReadonlyMap<string, ProposalFile>,
  fallbackLabel: string,
) {
  const filesById = new Map(files.map((file) => [file.variant_id, file]));
  function getSource(
    memberId: string,
    index: number,
  ): MatchingSourceInspection {
    const file = filesById.get(memberId);
    const path = matchingSourceLocation(file)?.relative_path || undefined;
    const savedTags = proposal.get(memberId)?.raw_tags;
    const rawTags = normalizedTags(savedTags, file?.tags);
    const displayTags = file?.display_tags
      ? normalizedTags(file.display_tags)
      : undefined;
    const tags = { ...rawTags, ...displayTags };
    const tag = (...keys: string[]) =>
      readableTag(displayTags, keys) ?? readableTag(rawTags, keys);
    const title = tag("TITLE");
    const artist = tag("ARTIST");
    /*
     * The saved capture is authoritative for both positions; a field it does
     * not contain falls back to the current incoming tags.
     */
    const savedOrder = readIncomingSourceTrackOrder(savedTags);
    const incomingOrder = readIncomingSourceTrackOrder(file?.tags);
    return {
      id: memberId,
      label:
        path ||
        [title, artist].filter(Boolean).join(" · ") ||
        `${fallbackLabel} ${Math.max(0, index) + 1}`,
      music: {
        title,
        artist,
        album: tag("ALBUM"),
        date: tag("DATE", "YEAR", "ALBUMDATE"),
      },
      tags,
      rawTags: file?.tags ?? savedTags,
      displayTags: file?.display_tags ?? undefined,
      path,
      fileName: incomingSourceFileName(path),
      discNumber: savedOrder.discNumber ?? incomingOrder.discNumber,
      trackNumber: savedOrder.trackNumber ?? incomingOrder.trackNumber,
    };
  }
  return {
    label: (memberId: string, index: number) =>
      getSource(memberId, index).label,
    sources: memberIds.map(getSource),
  };
}
