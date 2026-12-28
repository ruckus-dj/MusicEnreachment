import {
  type LibraryReleaseTrackResponse,
  RecordingIdentityBlockerCode,
  type RecordingIdentityPosition,
  type RecordingIdentityPreviewResponse,
  type RecordingIdentityProjection,
  type RecordingIdentityRecording,
} from "../../api/generated/client.schemas";
import type {
  IdentityIntent,
  IdentityPosition,
  IdentityPreview,
  Recording,
  Source,
} from "../../ui/features/library/RecordingIdentity";
import { isUuid } from "./libraryRoute";

const nil = "00000000-0000-0000-0000-000000000000";

export function identityId(value: unknown): value is string {
  return typeof value === "string" && isUuid(value) && value !== nil;
}

export function sameIntent(
  value: Omit<IdentityIntent, "provider"> & { provider: string },
  expected: IdentityIntent,
) {
  return (
    value.release_id === expected.release_id &&
    value.recording_id === expected.recording_id &&
    value.provider === expected.provider &&
    value.current_id === expected.current_id &&
    value.target_id === expected.target_id
  );
}

function valid(condition: unknown): asserts condition {
  if (!condition) throw new Error("Invalid recording identity preview");
}

function text(value: unknown) {
  return typeof value === "string" && value.trim() !== "";
}

function tags(value: RecordingIdentityProjection["tags"]) {
  valid(value && typeof value === "object" && !Array.isArray(value));
  for (const values of Object.values(value))
    valid(Array.isArray(values) && values.every((v) => typeof v === "string"));
}

function card(value: RecordingIdentityRecording, complete: boolean): Recording {
  const { namespace, id, label } = value;
  valid(namespace === "local" || namespace === "musicbrainz");
  valid(
    identityId(id) && typeof label === "string" && (!complete || text(label)),
  );
  return { namespace, id, label };
}

function sameSource(a: Source | null, b: Source | null) {
  return (
    a === b ||
    (a &&
      b &&
      a.provider === b.provider &&
      a.edition_id === b.edition_id &&
      a.provider_track_id === b.provider_track_id)
  );
}

function position(
  row: RecordingIdentityPosition,
  intent: IdentityIntent,
  complete: boolean,
): IdentityPosition {
  const { current, published, effects, pending, pending_proven } = row;
  valid(
    identityId(row.release_id) &&
      identityId(row.position_id) &&
      identityId(row.track_id) &&
      row.recording_id === intent.recording_id,
  );
  valid(
    Number.isSafeInteger(row.medium) &&
      row.medium > 0 &&
      Number.isSafeInteger(row.position) &&
      row.position > 0,
  );
  valid(
    [
      published,
      row.origin_unknown,
      pending,
      pending_proven,
      row.recording_bound_before,
      row.recording_bound_after,
      effects.complete,
    ].every((flag) => typeof flag === "boolean"),
  );
  valid(published === (current !== null));
  if (current !== null) {
    valid(
      identityId(current.generation) &&
        identityId(current.output_epoch) &&
        text(current.relative_path) &&
        row.origin_unknown === (current.source === null),
    );
    tags(current.tags);
  } else valid(!row.origin_unknown);
  for (const key of [
    row.live,
    row.album,
    row.pin,
    row.effective,
    row.pending_source,
    current === null ? null : current.source,
  ]) {
    if (key !== null)
      valid(
        (key.provider === "local" || key.provider === "musicbrainz") &&
          identityId(key.edition_id) &&
          identityId(key.provider_track_id),
      );
  }
  valid(!row.live || row.live.provider === intent.provider);
  valid(sameSource(row.pin ?? row.album, row.effective));
  valid(
    !pending_proven ||
      (pending &&
        published &&
        row.pending_source &&
        sameSource(row.pending_source, row.effective)),
  );
  valid(pending || row.pending_source === null);
  if (complete) {
    valid(effects.complete && (!pending || pending_proven));
    valid(!published || row.effective);
  }
  if (effects.complete) {
    valid(effects.file === (published ? "unchanged" : "unpublished"));
    for (const side of [effects.before, effects.after]) {
      valid(
        side &&
          (text(side.relative_path) ||
            (!published && side.relative_path === null)),
      );
      tags(side.tags);
    }
  } else {
    valid(
      effects.file === "blocked" &&
        effects.before === null &&
        effects.after === null,
    );
  }

  const recording =
    row.provider_recording === null
      ? null
      : card(row.provider_recording, complete);
  const before = row.recording_bound_before;
  const after = row.recording_bound_after;
  if (!recording) {
    valid(!before && !after && (!complete || !row.effective));
  } else {
    valid(row.effective);
    // Canonical equality alone is not evidence of an exact binding edge.
    if (recording.namespace === intent.provider) {
      valid(!before || recording.id === intent.current_id);
      valid(!after || recording.id === intent.target_id);
    } else valid(before === after);
  }
  return { ...row, provider_recording: recording };
}

export function recordingPreview(
  value: RecordingIdentityPreviewResponse,
  intent: IdentityIntent,
  tracks: LibraryReleaseTrackResponse[],
): IdentityPreview {
  const { complete, method_before, blockers, token } = value;
  valid(sameIntent(value, intent) && typeof complete === "boolean");
  valid(Array.isArray(blockers) && Array.isArray(value.positions));
  valid(
    method_before === "automatic" ||
      method_before === "manual" ||
      (method_before === "" &&
        !complete &&
        blockers.some((item) => item.code === "binding_changed")),
  );
  valid(value.needs_approval === (method_before === "manual"));
  valid(complete === (blockers.length === 0));
  valid(
    complete
      ? typeof token === "string" && /^[0-9a-f]{64}$/.test(token)
      : token === undefined,
  );
  const current = card(value.current, complete);
  const target = card(value.target, complete);
  valid(
    current.namespace === intent.provider &&
      current.id === intent.current_id &&
      target.namespace === intent.provider &&
      target.id === intent.target_id,
  );

  const local = new Map(tracks.map((track) => [track.id, track]));
  valid(local.size === tracks.length);
  const owners = new Map<string, string>();
  const coordinates = new Set<string>();
  const positions = value.positions.map((row) => {
    const item = position(row, intent, complete);
    const key = [item.release_id, item.medium, item.position].join("/");
    valid(!coordinates.has(key) && !owners.has(item.position_id));
    coordinates.add(key);
    owners.set(item.position_id, item.release_id);
    const track = local.get(item.position_id);
    if (item.release_id === intent.release_id) {
      valid(
        track &&
          track.recording_id === intent.recording_id &&
          track.local_track_id === item.track_id &&
          track.medium === item.medium &&
          track.position === item.position,
      );
      valid(track.publication?.generation === item.current?.generation);
      valid(track.publication?.relative_path === item.current?.relative_path);
      if (complete) {
        const link = track.recording_provider_links?.find(
          (entry) => entry.provider_code === intent.provider,
        );
        valid(link?.method === method_before);
      }
    } else valid(!track);
    return item;
  });
  const releases = new Set(owners.values());
  valid(
    releases.has(intent.release_id) &&
      releases.size === value.affected_releases &&
      owners.size === value.affected_positions,
  );
  for (const track of tracks)
    if (track.recording_id === intent.recording_id)
      valid(owners.get(track.id) === intent.release_id);
  for (const blocker of blockers) {
    valid(Object.values(RecordingIdentityBlockerCode).includes(blocker.code));
    valid(
      blocker.position_id === nil
        ? blocker.release_id === nil
        : identityId(blocker.position_id) &&
            identityId(blocker.release_id) &&
            owners.get(blocker.position_id) === blocker.release_id,
    );
  }
  return { ...value, ...intent, method_before, current, target, positions };
}
