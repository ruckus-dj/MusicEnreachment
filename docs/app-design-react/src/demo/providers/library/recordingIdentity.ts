import { createUUID } from "../../../ui/createUUID";
import type {
  IdentityIntent,
  IdentityPosition,
  IdentityPreview,
  Recording,
  Source,
} from "../../../ui/features/library/RecordingIdentity";
import {
  type DemoPublicationCatalog,
  planDemoPublication,
} from "../publication/libraryPublicationDemo";
import { fixturePublicationDestination } from "../publication/publicationOutput";
import {
  type CatalogArtist,
  type OriginalRelease,
  type OriginalTrack,
  originalArtists,
  originalFiles,
  trackNumberLabel,
} from "./catalogData";
import {
  canonicalRecordingId,
  compareRecording,
  importedAlternative,
  type LocalItems,
  ownsRecording,
  providerRecording,
  recordingBound,
  type SourceMap,
  sourceReference,
} from "./sourceMaps";

type Field = "recordingId" | "localRecordingId";
type Choice = {
  id: string;
  label: string;
  receiptLabel: { ru: string; en: string };
  track: OriginalTrack;
  field: Field;
  next: string;
  provider: string;
  current: Recording;
  target: Recording;
};

export function identityChoices(
  album: OriginalRelease,
  ru: boolean,
  items?: LocalItems,
) {
  const choices: Choice[] = [];
  for (const track of album.tracks) {
    for (const field of ["recordingId", "localRecordingId"] as const) {
      const old = track[field];
      if (!old || !track.libraryRecordingId) continue;
      const local = field === "localRecordingId";
      const provider = local ? "Local" : "MusicBrainz";
      const namespace = local ? "local" : "musicbrainz";
      const previous = track.manualRecordingBindings?.[field];
      const title = track.recordingTitle || track.title;
      const localRows =
        items?.recordings.filter((r) => r.provider === "Local") ?? [];
      // The preview compares catalogue titles. Only presentation adds the demo hint.
      const catalogueTitle = (id: string) =>
        local ? (localRows.find((r) => r.id === id)?.title ?? "") : title;
      const describe = (id: string, russian: boolean) =>
        !local && id.startsWith("alternate/")
          ? title + (russian ? " (другая запись)" : " (alternate recording)")
          : catalogueTitle(id);
      const alternate = "alternate/" + album.id + "/" + track.id;
      const targets = previous
        ? [previous]
        : local
          ? localRows.filter((r) => r.id !== old).map((r) => r.id)
          : [
              canonicalRecordingId(alternate)
                ? alternate
                : importedAlternative(old),
            ];
      for (const next of targets) {
        if (!next) continue;
        const canonical = (id: string) =>
          local
            ? localRows.filter((r) => r.id === id).length === 1
              ? id
              : undefined
            : canonicalRecordingId(id);
        const a = canonical(old);
        const b = canonical(next);
        if (!a || !b || a === b) continue;
        const current: Recording = {
          namespace,
          id: a,
          label: catalogueTitle(old),
        };
        const target: Recording = {
          namespace,
          id: b,
          label: catalogueTitle(next),
        };
        const label = (russian: boolean) =>
          [
            provider,
            trackNumberLabel(album, track),
            describe(old, russian) + " → " + describe(next, russian),
          ].join(" · ");
        const receiptLabel = { ru: label(true), en: label(false) };
        choices.push({
          id: local ? JSON.stringify([track.id, provider, b]) : track.id,
          label: ru ? receiptLabel.ru : receiptLabel.en,
          receiptLabel,
          track,
          field,
          provider,
          current,
          target,
          next,
        });
      }
    }
  }
  const first = choices[0];
  const other = choices.find(
    (c) => c.field === first.field && c.current.id !== first.current.id,
  );
  if (other)
    choices.push({
      ...first,
      id: JSON.stringify(["occupied", first.id]),
      label: first.current.label + " → " + other.current.label,
      next: other.track[other.field] ?? "",
      target: other.current,
    });
  return choices;
}

export function replaceBinding(track: OriginalTrack, choice: Choice) {
  const { field, next, provider } = choice;
  return {
    ...track,
    [field]: next,
    manualRecordingBindings: {
      ...track.manualRecordingBindings,
      [field]: track[field] ?? undefined,
    },
    recordingProviderLinks: track.recordingProviderLinks?.map((link) =>
      link.provider.toLowerCase() === provider.toLowerCase()
        ? { ...link, id: next }
        : link,
    ),
  };
}

type Context = {
  publicationCatalog?: () => DemoPublicationCatalog;
  publicationActive?: (releaseId: string, positionId: string) => boolean;
  artists?: CatalogArtist[];
  unsupported?: boolean;
  localItems?: LocalItems;
  maps: (
    release: OriginalRelease,
    provider: string,
  ) => {
    active: SourceMap;
    album: SourceMap;
    pins: Record<string, SourceMap>;
    pending?: Record<string, SourceMap>;
    held: boolean;
    heldPositions?: readonly string[];
  };
};
const nil = "00000000-0000-0000-0000-000000000000";
// Only the recording-identity transport uses these aliases. Domain keys and
// numeric publication versions remain unchanged for the other workflows.
const aliases = new Map<string, string>();
export function identityId(kind: string, key: string) {
  if (!key.trim()) return nil;
  if (/^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/i.test(key)) return key;
  const name = JSON.stringify([kind, key]);
  const id = aliases.get(name) ?? createUUID();
  aliases.set(name, id);
  return id;
}

export function identityIntent(
  release: string,
  choice: Choice,
): IdentityIntent {
  const provider = choice.current.namespace;
  return {
    release_id: identityId("release", release),
    recording_id: identityId(
      "recording",
      choice.track.libraryRecordingId ?? "",
    ),
    provider,
    current_id: identityId(provider, choice.current.id),
    target_id: identityId(provider, choice.target.id),
  };
}

function sourceDTO(source: Source | null) {
  if (!source) return null;
  const provider = source.provider.toLowerCase();
  return {
    provider,
    edition_id: identityId(provider + "/edition", source.edition_id),
    provider_track_id: identityId(
      provider + "/track",
      source.provider_track_id,
    ),
  };
}

export function identityPlan(
  releaseId: string,
  releases: OriginalRelease[],
  selected: Choice,
  catalogs: string[],
  context: Context,
  proven: (map: SourceMap, id: string) => boolean,
  manualConflict: boolean,
) {
  const { current, target, track: original, provider, field, next } = selected;
  const recordingId = original.libraryRecordingId;
  const manual =
    !!original.manualRecordingBindings?.[field] ||
    !!original.recordingProviderLinks?.some(
      (link) => link.provider.toLowerCase() === current.namespace,
    );
  const positions: IdentityPosition[] = [];
  const blockers: IdentityPreview["blockers"] = [];
  const block = (code: string, release_id = nil, position_id = nil) => {
    if (
      !blockers.some(
        (b) =>
          b.code === code &&
          b.release_id === release_id &&
          b.position_id === position_id,
      )
    )
      blockers.push({ code, release_id, position_id });
  };
  if (!catalogs.includes(provider)) block("source_unavailable");
  if (manualConflict) block("manual_conflict");
  if (!recordingId || !original[field] || current.id === target.id)
    block("binding_changed");
  const claims = new Map<string, number>();
  for (const r of releases)
    for (const t of r.tracks) {
      if (t.published)
        claims.set(t.published.path, (claims.get(t.published.path) ?? 0) + 1);
      if (ownsRecording(t, field, next)) block("target_owned");
    }
  const scope = releases.flatMap((r) =>
    r.tracks
      .filter((t) => recordingId && t.libraryRecordingId === recordingId)
      .map((t) => ({ release_id: r.id, position_id: t.id })),
  );
  const catalog = context.publicationCatalog?.();
  function projections(library: OriginalRelease[]) {
    const rows = planDemoPublication(
      {
        files: originalFiles,
        artists: context.artists ?? originalArtists,
        destination: fixturePublicationDestination,
        inventoryVersion: 0,
        ...catalog,
        releases: library,
        publicationSource:
          catalog?.publicationSource ??
          ((release, track) => {
            const maps = context.maps(release, provider);
            const map = maps.pins[track.id] ?? maps.album;
            return sourceReference(
              map,
              track,
              map.epoch ?? 1,
              context.localItems,
            );
          }),
      },
      scope,
    );
    return new Map(rows.map((row) => [row.position_id, row]));
  }
  const beforeRows = projections(releases);
  const afterRows = projections(
    releases.map((release) => ({
      ...release,
      tracks: release.tracks.map((track) =>
        recordingId && track.libraryRecordingId === recordingId
          ? replaceBinding(track, selected)
          : track,
      ),
    })),
  );
  for (const release of releases) {
    const maps = context.maps(release, provider);
    for (const track of release.tracks) {
      const id = track.id;
      const pin = maps.pins[id];
      const effective = pin ?? maps.album;
      const pending = maps.pending?.[id];
      const source = (map?: SourceMap): Source | null => {
        const pair = map?.positions[id];
        return map && pair
          ? {
              provider: map.provider,
              edition_id: map.edition,
              provider_track_id: pair,
            }
          : null;
      };
      const rec = (map: SourceMap) => {
        const pair = source(map);
        return (
          pair &&
          providerRecording(
            pair.provider,
            pair.edition_id,
            pair.provider_track_id,
            context.localItems,
          )
        );
      };
      if (!recordingId || track.libraryRecordingId !== recordingId) {
        const dependencies = [
          maps.active,
          maps.album,
          pin,
          pending,
          context.maps(release, provider === "Local" ? "MusicBrainz" : "Local")
            .active,
        ];
        if (
          ownsRecording(track, field, current.id) ||
          dependencies.some((map) => {
            const r = map && rec(map);
            return (
              r &&
              r.namespace === current.namespace &&
              (r.id === current.id || r.id === target.id)
            );
          })
        )
          block("foreign_position", release.id, id);
        continue;
      }
      const forbid = (code: string) => block(code, release.id, id);
      const before = compareRecording(track, current, context.localItems);
      if (
        before.comparison !== "same" ||
        !track[field] ||
        !!track.manualRecordingBindings?.[field] !==
          !!original.manualRecordingBindings?.[field]
      )
        forbid("binding_changed");
      const p = track.published;
      const ref = p?.sourceReference;
      const epoch = ref ? ref.epoch : p?.initialSnapshot?.output_epoch;
      const generation = ref ? ref.generation : p?.initialSnapshot?.generation;
      const path = p?.path?.startsWith("/srv/music/")
        ? p.path.slice("/srv/music/".length)
        : null;
      const unknown = !!p && (!ref || !!p.originUnknown);
      const valid =
        !!track.libraryTrackId &&
        !!id &&
        !!release.id &&
        Number.isSafeInteger(track.medium ?? 1) &&
        (track.medium ?? 1) > 0 &&
        Number.isSafeInteger(track.mediumPosition ?? track.position) &&
        (track.mediumPosition ?? track.position) > 0 &&
        (!maps.active.edition
          ? maps.active.positions[id] === null
          : proven(maps.active, id)) &&
        [maps.album, pin, pending].every((map) => !map || proven(map, id)) &&
        (p === null ||
          (!!p &&
            !!path &&
            !!p.tags &&
            !Array.isArray(p.tags) &&
            Object.values(p.tags).every(
              (v) => Array.isArray(v) && v.every((x) => typeof x === "string"),
            ) &&
            Number.isSafeInteger(epoch) &&
            (epoch ?? 0) > 0 &&
            Number.isSafeInteger(generation) &&
            (generation ?? 0) > 0 &&
            (!ref ||
              (proven(ref.map, id) &&
                ref.pair === ref.map.positions[id] &&
                ref.epoch === (ref.map.epoch ?? 1) &&
                (unknown || !!ref.pair)))));
      if (!valid) forbid("missing_snapshot");
      if (p && (claims.get(p.path) ?? 0) > 1) forbid("path_conflict");
      const held =
        maps.held &&
        (!maps.heldPositions?.length || maps.heldPositions.includes(id));
      const active = context.publicationActive?.(release.id, id);
      if (active) forbid("active_publication");
      if (held) forbid("review_pending");
      if (pending) forbid("pending_unverified");
      const recording = rec(effective);
      const after = replaceBinding(track, selected);
      const was = recordingBound(track, effective, context.localItems);
      const will = recordingBound(after, effective, context.localItems);
      const pair = source(effective);
      const project = (rows: typeof beforeRows, bound: boolean) => {
        const row = rows.get(id);
        const output = row?.output;
        const reference = output?.sourceReference;
        if (
          !valid ||
          context.unsupported ||
          !output ||
          row?.path_clash ||
          !reference ||
          reference.map.revision !== effective.revision ||
          reference.pair !== effective.positions[id] ||
          reference.recordingBound !== bound ||
          (p && output.path !== p.path) ||
          (pair && !recording)
        )
          return null;
        return { tags: output.tags, relative_path: path };
      };
      const previous = project(beforeRows, was);
      const future = project(afterRows, will);
      const projectable = !!previous && !!future;
      if (!projectable) forbid("projection_unverified");
      positions.push({
        release_id: release.id,
        position_id: id,
        recording_id: recordingId,
        track_id: track.libraryTrackId ?? "",
        medium: track.medium ?? 1,
        position: track.mediumPosition ?? track.position,
        live: source(maps.active),
        album: source(maps.album),
        pin: source(pin),
        effective: pair,
        published: p !== null,
        origin_unknown: unknown,
        current:
          p && epoch && generation && path
            ? {
                output_epoch: identityId("epoch", String(epoch)),
                generation: identityId(
                  "generation",
                  JSON.stringify([id, epoch, generation]),
                ),
                relative_path: path,
                tags: p.tags,
                source: unknown ? null : source(ref?.map),
              }
            : null,
        pending: !!pending,
        pending_proven: !pending,
        pending_source: source(pending),
        provider_recording:
          recording && recording.namespace !== "library"
            ? {
                namespace: recording.namespace,
                id: recording.id,
                label: recording.label ?? recording.id,
              }
            : null,
        recording_bound_before: was,
        recording_bound_after: will,
        effects: {
          complete: projectable,
          file:
            !projectable || pending || held || active
              ? "blocked"
              : p
                ? "unchanged"
                : "unpublished",
          before: previous,
          after: future,
        },
      });
    }
  }
  positions.sort(
    (a, b) =>
      a.release_id.localeCompare(b.release_id) ||
      a.medium - b.medium ||
      a.position - b.position ||
      a.position_id.localeCompare(b.position_id),
  );
  const affected_positions = new Set(positions.map((p) => p.position_id)).size;
  const affected_releases = new Set(positions.map((p) => p.release_id)).size;
  if (!affected_positions || positions.length !== affected_positions)
    block("missing_snapshot");
  const intent = identityIntent(releaseId, selected);
  if (!current.label.trim() || !target.label.trim()) block("target_unverified");
  for (const row of positions) {
    if (row.provider_recording && !row.provider_recording.label.trim())
      block("missing_snapshot", row.release_id, row.position_id);
  }
  const plan: IdentityPreview = {
    ...intent,
    current: { ...current, id: intent.current_id },
    target: { ...target, id: intent.target_id },
    method_before: manual ? "manual" : "automatic",
    needs_approval: manual,
    positions: positions.map((row) => ({
      ...row,
      release_id: identityId("release", row.release_id),
      position_id: identityId("position", row.position_id),
      track_id: identityId("track", row.track_id),
      recording_id: identityId("recording", row.recording_id),
      live: sourceDTO(row.live),
      album: sourceDTO(row.album),
      pin: sourceDTO(row.pin),
      effective: sourceDTO(row.effective),
      pending_source: sourceDTO(row.pending_source),
      current: row.current && {
        ...row.current,
        source: sourceDTO(row.current.source),
      },
      provider_recording: row.provider_recording && {
        ...row.provider_recording,
        id: identityId(
          row.provider_recording.namespace,
          row.provider_recording.id,
        ),
      },
    })),
    blockers: blockers.map((b) => ({
      code: b.code,
      release_id: identityId("release", b.release_id),
      position_id: identityId("position", b.position_id),
    })),
    affected_positions,
    affected_releases,
    complete: !blockers.some((b) =>
      [
        "missing_snapshot",
        "projection_unverified",
        "pending_unverified",
      ].includes(b.code),
    ),
  };
  return plan;
}
