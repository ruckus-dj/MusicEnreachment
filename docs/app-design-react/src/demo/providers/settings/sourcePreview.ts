import type { SourcePreview } from "../../../ui/features/library/MetadataSource";
import type { LyricsMode } from "../../../ui/features/settings/ProviderOrder";
import {
  type CatalogArtist,
  effectivePublicationTags,
  effectiveReleaseYear,
  lyricsLookupKey,
  managedPublicationTagKeys,
  type OriginalRelease,
  type OriginalTrack,
  trackNumberLabel,
} from "../library/catalogData";
import { metadataKey } from "../library/commandReceipts";
import { managedDeletionObservation } from "../library/libraryDeletionModel";
import { identityId } from "../library/recordingIdentity";
import {
  canProjectTransition,
  type LocalItems,
  recordingBound,
  type SourceMap,
  sourceReference,
} from "../library/sourceMaps";

type Selection = {
  fixed?: boolean;
  albumMap?: SourceMap;
  trackMaps?: Record<string, SourceMap>;
  pendingMaps?: Record<string, SourceMap>;
  epoch?: number;
  source: string;
  pins: Record<string, string>;
  pendingSource?: Record<string, string>;
};

export const defaultLyricsProviders = ["LRCLIB", "Verse"];

type LyricsRequest = {
  position: string;
  providers: readonly string[];
  key: string;
  mode: LyricsMode;
  retry: boolean;
  duration?: number;
};

export type LyricsResult = {
  key: string;
  providerOrder: string;
  expires: number;
} & (
  | { state: "failed"; retryable: boolean }
  | { state: "absent" | "instrumental" }
  | { state: "found"; format: "plain" | "synced"; text: string }
);

// Synthetic provider outcomes. Only the explicit preparation action calls this.
export function prepareLyricsResult(
  request: LyricsRequest,
  now: number,
): LyricsResult {
  const result = {
    key: request.key,
    providerOrder: JSON.stringify(request.providers),
    expires: now + 5 * 60_000,
  };
  if (!request.providers.length || !request.duration)
    return { ...result, state: "failed", retryable: false };
  if (!request.retry) return { ...result, state: "failed", retryable: true };
  if (request.mode === "synced")
    return {
      ...result,
      state: "found",
      format: "synced",
      text: "[00:01.00] Lanterns drift beyond the northern quay.",
    };
  return {
    ...result,
    state: request.mode === "plain" ? "instrumental" : "absent",
  };
}

type LyricsInputs = {
  mode: LyricsMode;
  providers?: readonly string[];
  results: ReadonlyMap<string, LyricsResult>;
  now: number;
};

function automaticText(track: OriginalTrack) {
  const current = track.published;
  const auto = current?.automaticLyrics;
  if (
    !current ||
    !auto ||
    auto.text !== current.lyrics ||
    (track.lyrics !== undefined && track.lyrics !== current.lyrics) ||
    (auto.text && (!auto.format || !auto.key)) ||
    current.protectedTags?.includes("LYRICS") ||
    Object.hasOwn(track.recordingMetadata ?? {}, "lyrics") ||
    Object.hasOwn(track.recordingComparisonOverrides ?? {}, "lyrics") ||
    Object.hasOwn(track.positionMetadata ?? {}, "lyrics") ||
    Object.hasOwn(track.positionComparisonOverrides ?? {}, "lyrics") ||
    (track.positionScalarIntent?.lyrics?.state ?? "absent") !== "absent" ||
    (track.recordingScalarIntent?.lyrics?.state ?? "absent") !== "absent" ||
    JSON.stringify(current.tags.LYRICS ?? []) !==
      JSON.stringify(auto.text ? [auto.text] : [])
  )
    return;
  return auto;
}

// Ordinary edition switches change only release date and path. Unknown
// metadata provenance needs a complete inventory before replacing managed tags.
export function sourceImpact(
  releases: OriginalRelease[],
  release: OriginalRelease,
  before: Selection,
  after: Selection,
  editions: {
    id: string;
    positions: Set<string>;
    edition: { year?: string };
  }[],
  trackId?: string,
  unsupported = false,
  artists?: CatalogArtist[],
  lyrics: LyricsInputs = { mode: "any", results: new Map(), now: 0 },
  localItems?: LocalItems,
) {
  const rows: SourcePreview["rows"] = [];
  const hidden_album_changes: SourcePreview["hidden_album_changes"] = [];
  const providers = lyrics.providers ?? defaultLyricsProviders;
  const providerOrder = JSON.stringify(providers);
  const requests: LyricsRequest[] = [];
  let expires = Infinity;
  const occupied = new Map<string, number>();
  for (const album of releases) {
    for (const { published } of album.tracks) {
      if (published)
        occupied.set(published.path, (occupied.get(published.path) ?? 0) + 1);
    }
  }
  let updated = 0;
  const tracks = release.tracks.map((track) => {
    const { id, published } = track;
    if (trackId && id !== trackId) return track;
    const from = before.pins[id] ?? before.pendingSource?.[id] ?? before.source;
    const to = after.pins[id] ?? after.source;
    const target = editions.find((item) => item.id === to);
    const previous =
      before.trackMaps?.[id] ?? before.pendingMaps?.[id] ?? before.albumMap;
    const acceptedMap = after.trackMaps?.[id] ?? after.albumMap;
    const position_id = identityId("position", id);
    function state(selection: Selection, inherited = false) {
      const map =
        (!inherited && selection.trackMaps?.[id]) || selection.albumMap;
      const effective = metadataKey(map, id);
      const pinned = inherited ? !!selection.fixed : !!selection.pins[id];
      return { effective, pinned, saved: pinned ? effective : null };
    }
    const row: SourcePreview["rows"][number] = {
      id,
      label: trackNumberLabel(release, track) + " · " + track.title,
      change: { position_id, before: state(before), after: state(after) },
      from,
      to,
      originUnknown:
        published?.originUnknown ?? (!!published && !!track.recovered),
      tags: [],
      pair: acceptedMap && {
        before: previous?.positions[id] ?? null,
        after: acceptedMap.positions[id] ?? null,
        recordingBound: recordingBound(track, acceptedMap, localItems),
      },
    };
    rows.push(row);
    if (!trackId && after.pins[id]) {
      row.reason = "pinned";
      const inherited = (map?: SourceMap) =>
        map?.positions[id]
          ? [map.provider, map.edition, map.positions[id]].join(" · ")
          : null;
      const old = inherited(before.albumMap);
      const next = inherited(after.albumMap);
      const change = {
        position_id,
        before: state(before, true),
        after: state(after, true),
      };
      if (
        JSON.stringify(change.before.effective) !==
        JSON.stringify(change.after.effective)
      )
        hidden_album_changes.push({
          ...change,
          label: row.label,
          from: old,
          to: next,
        });
    } else if (!published) row.reason = "unpublished";
    else if (!target?.positions.has(id)) row.reason = "missing";
    if (row.reason === "pinned" || !target?.positions.has(id)) return track;
    if (
      acceptedMap &&
      !canProjectTransition(release, track, previous, acceptedMap)
    ) {
      row.reason = "pairProjection";
      return track;
    }
    // Keep CURRENT and its original lookup key even across incompatible modes.
    if (!providers.length && published && !row.reason) {
      row.lyrics = {
        state: "disabled",
        effect:
          published.lyrics || published.tags.LYRICS?.length ? "keep" : "none",
        retryable: false,
      };
    }
    if (
      from === to &&
      previous?.edition === acceptedMap?.edition &&
      previous?.year === acceptedMap?.year
    )
      return track;
    const accepted = { ...track, editionDate: target.edition.year ?? "" };
    if (!published) return accepted;
    const effective = effectivePublicationTags(release, accepted, artists);
    const complete = row.originUnknown && published.protectedTags !== undefined;
    const managed = complete
      ? new Set([
          ...managedPublicationTagKeys(
            release,
            accepted,
            effective,
            published.tags,
          ),
          ...Object.keys(effective),
        ])
      : new Set(["RELEASEDATE"]);
    const tags = { ...published.tags };
    const baseline = { ...(track.metadataBaseline ?? published.tags) };
    if (row.originUnknown && !complete) row.incomplete = true;
    for (const name of managed) {
      if (
        name === "DATE" ||
        name === "LYRICS" ||
        published.protectedTags?.includes(name)
      )
        continue;
      const previous = published.tags[name] ?? [];
      const desired = effective[name] ?? [];
      if (JSON.stringify(previous) === JSON.stringify(desired)) continue;
      row.tags.push({
        name,
        before: published.tags[name]?.slice() ?? null,
        after: desired.length ? [...desired] : null,
        removed: !desired.length,
      });
      if (desired.length) tags[name] = [...desired];
      else delete tags[name];
      baseline[name] = [...desired];
    }
    let automaticLyrics = published.automaticLyrics;
    let text = published.lyrics;
    const auto = automaticText(track);
    if (providers.length && auto && !row.incomplete) {
      const duration = [
        track.duration,
        track.recordingDuration,
        published.measuredDuration,
      ].find(
        (value): value is number =>
          typeof value === "number" && Number.isFinite(value) && value > 0,
      );
      const key = lyricsLookupKey(tags, duration, lyrics.mode);
      const position = JSON.stringify([release.id, id]);
      const saved = lyrics.results.get(position);
      const compatible = lyrics.mode === "any" || lyrics.mode === auto.format;
      if (!duration || key !== auto.key || (text && !compatible)) {
        const searchable = tags.TITLE?.[0]?.trim() && tags.ARTIST?.[0]?.trim();
        const result =
          searchable &&
          saved?.key === key &&
          saved.providerOrder === providerOrder &&
          saved.expires > lyrics.now
            ? saved
            : undefined;
        const outcome = searchable
          ? result
          : { state: "failed" as const, retryable: false };
        if (result) expires = Math.min(expires, result.expires);
        const retry = outcome?.state === "failed" && outcome.retryable;
        if (!outcome || retry)
          requests.push({
            position,
            key,
            providers,
            mode: lyrics.mode,
            retry,
            duration,
          });
        if (!outcome) {
          row.lyrics = { state: "needsPreparation", effect: "pending" };
        } else {
          if (outcome.state === "failed") {
            // A usable old answer retains its original key even after republishing.
            if (!compatible && text) {
              text = null;
              automaticLyrics = { text };
            }
          } else if (outcome.state === "found") {
            text = outcome.text;
            automaticLyrics = { text, key, format: outcome.format };
          } else {
            text = null;
            automaticLyrics = { text, key };
          }
          row.lyrics = {
            state: outcome.state,
            retryable: retry,
            effect:
              text === published.lyrics
                ? text
                  ? "keep"
                  : "none"
                : text
                  ? "replace"
                  : "remove",
          };
          if (text !== published.lyrics) {
            row.tags.push({
              name: "LYRICS",
              before: published.lyrics === null ? null : [published.lyrics],
              after: text === null ? null : [text],
              removed: !text,
            });
            if (text) tags.LYRICS = [text];
            else delete tags.LYRICS;
            baseline.LYRICS = text ? [text] : [];
          }
        }
      }
    }
    const year = effectiveReleaseYear(release, accepted);
    const path = published.path.replace(
      /\/(?:\d{4})? - (?=[^/]+\/[^/]+$)/,
      "/" + year + " - ",
    );
    if (path !== published.path) {
      row.path = { before: published.path, after: path };
      if (occupied.has(path)) row.reason = "occupied";
      occupied.set(path, 1);
    }
    if (!row.tags.length && !row.path) {
      if (automaticLyrics === published.automaticLyrics) return accepted;
      return { ...accepted, published: { ...published, automaticLyrics } };
    }
    if (
      !published.sourceId ||
      unsupported ||
      occupied.get(published.path) !== 1
    )
      row.reason = "protected";
    if (managedDeletionObservation(track.observedFile) !== "present")
      row.reason = "protected";
    updated++;
    return {
      ...accepted,
      ...(auto && text !== published.lyrics
        ? {
            lyrics: text,
            metadataBaselineExtras: {
              coverHash: track.metadataBaselineExtras
                ? track.metadataBaselineExtras.coverHash
                : published.coverHash,
              lyrics: text,
            },
          }
        : {}),
      metadataBaseline: baseline,
      published: {
        ...published,
        sourceReference:
          acceptedMap &&
          sourceReference(
            acceptedMap,
            track,
            acceptedMap.epoch ?? 1,
            localItems,
          ),
        lyrics: text,
        automaticLyrics,
        path,
        tags,
        originUnknown: row.tags.length ? false : published.originUnknown,
      },
    };
  });
  return {
    rows,
    hidden_album_changes,
    requests,
    expires,
    pendingLyrics: rows.some((row) => row.lyrics?.effect === "pending"),
    updated,
    result: { ...release, tracks },
    replacement: rows.some(
      (row) => row.originUnknown && !row.incomplete && row.tags.length > 0,
    ),
    blocked: rows.some(
      ({ incomplete, reason }) =>
        incomplete ||
        reason === "missing" ||
        reason === "pairProjection" ||
        reason === "protected" ||
        reason === "occupied",
    ),
  };
}
