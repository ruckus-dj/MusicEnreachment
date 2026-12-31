import { createUUID } from "../../../ui/createUUID";
import type { RecordingKey } from "../../../ui/features/library/ReleaseRematchView";
import type { LocalProviderState } from "../local-catalog/localProviderModel";
import {
  type OriginalRelease,
  type OriginalTrack,
  originalProviders,
  originalReleases,
} from "./catalogData";
import { demoMusicBrainzEntityId } from "./musicBrainzLinks";

export type SourceMap = Readonly<{
  provider: string;
  edition: string;
  revision: string;
  epoch?: number;
  positions: Readonly<Record<string, string | null>>;
  year?: string;
  catalog?: string;
}>;

export type SourceReference = Readonly<{
  map: SourceMap;
  pair: string | null;
  recordingBound: boolean;
  generation: number;
  epoch: number;
}>;

export function freezeMap(
  provider: string,
  edition: string,
  pairs: Record<string, string | null>,
  year?: string,
  catalog?: string,
): SourceMap {
  const positions = Object.freeze({ ...pairs });
  // Canonical content identity, independent of the order of the library rows.
  const revision = JSON.stringify([
    provider,
    edition,
    Object.keys(positions)
      .sort()
      .map((id) => [id, positions[id]]),
    year,
  ]);
  return Object.freeze({
    provider,
    edition,
    positions,
    revision,
    year,
    catalog,
  });
}

export type LocalItems = LocalProviderState["items"];

export function sourceReference(
  map: SourceMap,
  track: OriginalTrack,
  epoch: number,
  items?: LocalItems,
) {
  const pair = map.positions[track.id] ?? null;
  return Object.freeze({
    map,
    pair,
    epoch,
    recordingBound: recordingBound(track, map, items),
    generation: (track.published?.sourceReference?.generation ?? 0) + 1,
  });
}

export function editionKey(
  album: OriginalRelease,
  provider: string,
  code: string,
) {
  return code === "A" &&
    provider === (album.provider ?? "MusicBrainz") &&
    album.providerId
    ? album.providerId
    : album.id + "/" + code;
}

export function targetId(
  album: OriginalRelease,
  provider: string,
  key: string,
  track: OriginalTrack,
) {
  if (
    key === album.providerId &&
    provider === "MusicBrainz" &&
    track.providerTrackId
  )
    return track.providerTrackId;
  if (
    key === album.providerId &&
    provider === "Local" &&
    track.localProviderTrackId
  )
    return track.localProviderTrackId;
  return key + "/" + track.id;
}

// The fixture projects edition dates on the original positions only. Never
// use the mutable catalogue match as evidence for a publication.
function canProjectPair(
  album: OriginalRelease,
  track: OriginalTrack,
  map: SourceMap,
) {
  const pair = map.positions[track.id];
  if (pair === null) return !track.published;
  // These two original fixture positions have no initial binding. Allow only
  // their explicit counterparts, without filling a gap in either snapshot.
  if (
    album.id === "north" &&
    map.provider === "MusicBrainz" &&
    map.edition === "p-north"
  ) {
    if (track.id === "north-t9") return pair === "p-north-t9";
    if (track.id === "north-t10") return pair === "p-north-t10";
  }
  return !!pair && pair === targetId(album, map.provider, map.edition, track);
}

export function canProjectTransition(
  album: OriginalRelease,
  track: OriginalTrack,
  before: SourceMap | undefined,
  after: SourceMap,
) {
  if (!canProjectPair(album, track, after)) return false;
  if (!before?.positions[track.id]) return true;
  return (
    canProjectPair(album, track, before) &&
    (before.provider !== after.provider ||
      before.edition !== after.edition ||
      before.positions[track.id] === after.positions[track.id])
  );
}

const uuid =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;
const demoKeys = new Set(
  originalProviders
    .filter((album) => (album.provider ?? "MusicBrainz") === "MusicBrainz")
    .flatMap((album) =>
      album.tracks.flatMap((track) =>
        track.recordingId ? [track.recordingId] : [],
      ),
    ),
);
demoKeys.add("demo-rec-north-2-alt");
// Imported positions have no fixture position ID. Register alternatives only
// for the known catalogue recordings, never for arbitrary incoming strings.
const importedAlternatives = new Map<string, string>();
for (const key of demoKeys) {
  const id = canonicalRecordingId(key);
  if (id) importedAlternatives.set(id, "alternate/import/" + key);
}
for (const key of importedAlternatives.values()) demoKeys.add(key);

export function importedAlternative(key: string) {
  const id = canonicalRecordingId(key);
  return id && importedAlternatives.get(id);
}
for (const album of originalReleases) {
  for (const track of album.tracks) {
    if (track.recordingId && demoKeys.has(track.recordingId))
      demoKeys.add("alternate/" + album.id + "/" + track.id);
  }
}

function mb(id?: string | null): RecordingKey | undefined {
  if (!id || (!uuid.test(id) && !demoKeys.has(id))) return;
  const canonical = demoMusicBrainzEntityId("recording", id);
  if (canonical)
    return { namespace: "musicbrainz", id: canonical.toLowerCase() };
}

export function canonicalRecordingId(id: string) {
  return mb(id)?.id;
}

export function manualMB(track: OriginalTrack) {
  return (
    !!track.manualRecordingBindings?.recordingId ||
    !!track.recordingProviderLinks?.some(
      (link) => link.provider.toLowerCase() === "musicbrainz",
    )
  );
}

// Only for newly materialized positions. A provider ID never becomes a library ID.
export function initializeIdentity(
  track: OriginalTrack,
  owners: OriginalTrack[],
) {
  const field = track.localRecordingId ? "localRecordingId" : "recordingId";
  const key =
    track.localRecordingId ||
    (track.recordingId && canonicalRecordingId(track.recordingId));
  const matches = key
    ? owners.filter((owner) => ownsRecording(owner, field, key))
    : [];
  const ids = new Set(matches.map((owner) => owner.libraryRecordingId));
  const owner = ids.size === 1 ? matches[0] : undefined;
  track.libraryTrackId = createUUID();
  track.libraryRecordingId = owner?.libraryRecordingId ?? createUUID();
  if (owner?.libraryRecordingId && owner.manualRecordingBindings?.[field]) {
    track.manualRecordingBindings = {
      [field]: owner.manualRecordingBindings[field],
    };
  }
  owners.push(track);
}

export function ownsRecording(
  track: OriginalTrack,
  field: "recordingId" | "localRecordingId",
  id: string,
) {
  const provider = field === "recordingId" ? "musicbrainz" : "local";
  const keys = (track.recordingProviderLinks ?? [])
    .filter((link) => link.provider.toLowerCase() === provider)
    .map((link) => link.id);
  const native = track[field];
  if (native) keys.push(native);
  const canonical = provider === "musicbrainz" ? mb(id) : undefined;
  return keys.some(
    (key) => key === id || (canonical && mb(key)?.id === canonical.id),
  );
}

// Provider rows are independent of editable library recording identities.
// The Local edition links two MB recordings, including a different take of #2.
export function providerRecording(
  provider: string,
  edition: string,
  pair: string,
  items?: LocalItems,
): RecordingKey | undefined {
  if (provider === "Local" && items) {
    const releases = items.releases.filter(
      (r) => r.provider === "Local" && (r.key === edition || r.id === edition),
    );
    if (releases.length) {
      if (releases.length !== 1) return;
      const tracks = releases[0].tracks?.filter(
        (t) => t.id === pair || releases[0].id + "-" + t.id === pair,
      );
      if (tracks?.length !== 1) return;
      const recordings = items.recordings.filter(
        (r) => r.id === tracks[0].recordingId,
      );
      if (recordings.length !== 1) return;
      const rec = recordings[0];
      if (rec.provider === "MusicBrainz") return mb(rec.key);
      if (rec.provider === "Local" && rec.id)
        return { namespace: "local", id: rec.id };
      return;
    }
  }
  if (provider === "Local" && edition === "north/A") {
    if (pair === "north/A/north-t1") return mb("demo-rec-north-1");
    if (pair === "north/A/north-t2") return mb("demo-rec-north-2-alt");
  }
  if (provider === "MusicBrainz") {
    const sources = originalProviders.filter(
      (item) =>
        item.id === edition && (item.provider ?? "MusicBrainz") === provider,
    );
    if (sources.length) {
      const rows = sources[0].tracks.filter((item) => item.id === pair);
      return sources.length === 1 && rows.length === 1
        ? mb(rows[0].recordingId)
        : undefined;
    }
  }
  if (provider !== "Local" && provider !== "MusicBrainz") return;
  const owners = originalReleases.filter((item) =>
    ["A", "B", "EP"].some(
      (code) => editionKey(item, provider, code) === edition,
    ),
  );
  if (owners.length !== 1) return;
  const owner = owners[0];
  const rows = owner.tracks.filter(
    (item) => targetId(owner, provider, edition, item) === pair,
  );
  if (rows.length !== 1) return;
  const row = rows[0];
  if (provider === "MusicBrainz") return mb(row.recordingId);
  if (!items && edition === owner.providerId && owner.provider === "Local") {
    if (row.localRecordingId)
      return { namespace: "local", id: row.localRecordingId };
    return mb(row.recordingId);
  }
  return undefined;
}

export function compareRecording(
  track: OriginalTrack,
  proposedRecording?: RecordingKey,
  items?: LocalItems,
) {
  const namespace = proposedRecording?.namespace;
  const ids = (track.recordingProviderLinks ?? [])
    .filter((item) => item.provider.toLowerCase() === namespace)
    .map((item) => item.id);
  const native =
    namespace === "musicbrainz"
      ? track.recordingId
      : namespace === "local"
        ? track.localRecordingId
        : undefined;
  if (native) ids.push(native);
  const bindings = ids.map((id): RecordingKey | undefined => {
    if (id === track.libraryRecordingId) return;
    if (namespace === "musicbrainz") return mb(id);
    if (
      namespace === "local" &&
      (items
        ? items.recordings.filter(
            (rec) => rec.id === id && rec.provider === "Local",
          ).length === 1
        : uuid.test(id) ||
          originalReleases.some((r) =>
            r.tracks.some((t) => t.localRecordingId === id),
          ))
    )
      return { namespace, id };
  });
  const binding = bindings.every((item) => item && item.id === bindings[0]?.id)
    ? bindings[0]
    : undefined;
  const currentRecording: RecordingKey | undefined =
    binding ??
    (track.libraryRecordingId && uuid.test(track.libraryRecordingId)
      ? { namespace: "library", id: track.libraryRecordingId }
      : undefined);
  const comparison: "same" | "different" | "unknown" =
    !binding || !proposedRecording
      ? "unknown"
      : binding.id === proposedRecording.id
        ? "same"
        : "different";
  return { currentRecording, proposedRecording, comparison };
}

export function recordingBound(
  track: OriginalTrack,
  map: SourceMap,
  items?: LocalItems,
) {
  const pair = map.positions[track.id];
  return (
    !!pair &&
    compareRecording(
      track,
      providerRecording(map.provider, map.edition, pair, items),
      items,
    ).comparison === "same"
  );
}
