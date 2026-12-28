import type {
  CatalogMatchCandidate,
  CatalogMatchDraft,
  CatalogMatchPosition,
  CatalogMatchRecording,
  LibraryReleaseDetailResponse,
  MetadataSourceKey,
} from "../../api/generated/client.schemas";
import type {
  PairImpact,
  RecordingKey,
  ReleaseRematchPosition,
} from "../../ui/features/library/ReleaseRematchView";
import { isUuid } from "./libraryRoute";
import { identityId } from "./recordingIdentityPreview";

const nil = "00000000-0000-0000-0000-000000000000";

export function requireMatch(value: unknown): asserts value {
  if (!value) throw new Error("Unexpected catalog match response");
}

export function matchToken(value: unknown): value is string {
  return typeof value === "string" && /^[0-9a-f]{64}$/.test(value);
}

function recording(
  value: CatalogMatchRecording | null,
): RecordingKey | undefined {
  if (value === null) return;
  const { namespace, id, label } = value;
  requireMatch(
    (namespace === "musicbrainz" || namespace === "local") && identityId(id),
  );
  return { namespace, id, label };
}

function source(value: MetadataSourceKey | null, gap = false) {
  if (value === null) return null;
  const { provider, provider_release_id, provider_track_id } = value;
  requireMatch(
    provider &&
      identityId(provider_release_id) &&
      (identityId(provider_track_id) || (gap && isUuid(provider_track_id))),
  );
  return [provider, provider_release_id, provider_track_id].join(" · ");
}

function label(row: { medium: number; position: number; title: string }) {
  requireMatch(
    Number.isInteger(row.medium) &&
      row.medium > 0 &&
      Number.isInteger(row.position) &&
      row.position > 0 &&
      typeof row.title === "string",
  );
  return `${row.medium}.${row.position} · ${row.title}`;
}

export function changedPair({ before, after }: CatalogMatchPosition) {
  return (
    after !== null &&
    (before?.provider !== after.provider ||
      before.provider_release_id !== after.provider_release_id ||
      before.provider_track_id !== after.provider_track_id)
  );
}

export function matchCounts(plan: CatalogMatchCandidate) {
  return {
    changed: plan.positions.filter(changedPair).length,
    new_manual: plan.positions.filter(
      (row) =>
        row.assignment_after === "manual" && row.assignment_before !== "manual",
    ).length,
  };
}

export function validateMatch(
  plan: CatalogMatchCandidate,
  release: LibraryReleaseDetailResponse,
  draft: CatalogMatchDraft,
  candidate: boolean,
) {
  const { positions, targets, blockers, threshold } = plan;
  const tracks = new Map(release.tracks?.map((t) => [t.id, t]));
  requireMatch(
    plan.release_id === release.id &&
      plan.provider === draft.provider &&
      plan.edition_id === draft.edition_id &&
      identityId(plan.edition_id) &&
      (plan.before_edition === null || identityId(plan.before_edition)) &&
      Array.isArray(positions) &&
      positions.length &&
      positions.length === tracks.size &&
      Array.isArray(targets) &&
      Array.isArray(blockers) &&
      Number.isFinite(threshold) &&
      threshold >= 0 &&
      threshold <= 1 &&
      typeof plan.needs_approval === "boolean",
  );
  const choices = new Map(
    targets.map((target) => [target.provider_track_id, target]),
  );
  requireMatch(choices.size === targets.length);
  for (const target of targets) {
    requireMatch(identityId(target.provider_track_id));
    recording(target.recording);
    label(target);
  }
  for (const blocker of blockers)
    requireMatch(
      (blocker.position_id === nil || tracks.has(blocker.position_id)) &&
        typeof blocker.code === "string" &&
        blocker.code,
    );
  const pairs = new Map(draft.pairs.map((pair) => [pair.position_id, pair]));
  const used = new Set<string>();
  for (const row of positions) {
    const { position_id: id, after, before, effects, pending_source } = row;
    const track = tracks.get(id);
    requireMatch(
      identityId(id) &&
        track &&
        track.medium === row.medium &&
        track.position === row.position &&
        row.published === Boolean(track.publication?.generation) &&
        ((row.recording_id === track.recording_id &&
          identityId(row.recording_id)) ||
          (track.recording_id === null && row.recording_id === nil)),
    );
    tracks.delete(id);
    label(row);
    requireMatch(
      [
        row.pending,
        row.pending_proven,
        row.weak,
        row.explicit,
        row.recording_bound,
        row.origin_unknown,
        row.needs_approval,
      ].every((v) => typeof v === "boolean"),
    );
    const album = source(row.album, true);
    const pin = source(row.pin, true);
    const pending = source(pending_source);
    source(row.current);
    source(before);
    source(after);
    requireMatch(!before || before.provider === draft.provider);
    requireMatch(row.pending || !pending);
    requireMatch(
      !row.pending_proven ||
        (row.pending && row.published && pending && pending === (pin ?? album)),
    );
    const effect = row.published ? "unchanged" : "unpublished";
    requireMatch(
      [effects.tags, effects.path, effects.file].every(
        (v) => v === effect || (blockers.length && v === "blocked"),
      ),
    );
    const current = recording(row.current_recording);
    const proposed = recording(row.proposed_recording);
    const comparison =
      current && proposed && current.namespace === proposed.namespace
        ? current.id === proposed.id
          ? "same"
          : "different"
        : "unknown";
    requireMatch(row.comparison === comparison);
    const pair = pairs.get(id);
    if (!candidate)
      requireMatch(
        pair?.provider_track_id === after?.provider_track_id &&
          (pair?.explicit ?? false) === row.explicit,
      );
    if (after) {
      const target = choices.get(after.provider_track_id);
      requireMatch(
        target &&
          after.provider === draft.provider &&
          after.provider_release_id === draft.edition_id &&
          target.recording?.id === proposed?.id &&
          target.recording?.namespace === proposed?.namespace &&
          (row.score === null ||
            (Number.isFinite(row.score) && row.score >= 0 && row.score <= 1)) &&
          row.weak === (row.score === null || row.score < threshold),
      );
      if (!blockers.length)
        requireMatch(
          !used.has(after.provider_track_id) && (!row.weak || row.explicit),
        );
      used.add(after.provider_track_id);
    } else requireMatch(blockers.length && !row.explicit && !proposed);
    requireMatch(
      before
        ? row.assignment_before === "manual" ||
            row.assignment_before === "automatic"
        : row.assignment_before === null,
    );
    requireMatch(
      row.assignment_after ===
        (!after
          ? null
          : changedPair(row) || row.explicit
            ? "manual"
            : row.assignment_before),
    );
    if (!blockers.length) {
      requireMatch(
        !before || before.provider_release_id === plan.before_edition,
      );
      requireMatch(!row.pending || row.pending_proven);
      requireMatch(
        !changedPair(row) ||
          row.assignment_before !== "manual" ||
          row.needs_approval,
      );
      if (row.published) {
        requireMatch(
          identityId((row.pin ?? row.album)?.provider_track_id) &&
            row.relative_path === track.publication?.relative_path &&
            row.origin_unknown === (row.current === null),
        );
      } else requireMatch(!row.current && !row.origin_unknown);
    }
  }
  requireMatch(
    plan.needs_approval === positions.some((row) => row.needs_approval),
  );
}

// The UI flags pairs that still require an explicit assignment. Replacing
// previous manual work is a separate, plan-wide acknowledgement.
function needsAssignment(
  plan: CatalogMatchCandidate,
  row: CatalogMatchPosition,
) {
  return plan.blockers.some(
    (item) =>
      item.position_id === row.position_id && item.code === "explicit_required",
  );
}

export function matchPositions(
  plan: CatalogMatchCandidate,
  draft: CatalogMatchDraft,
): ReleaseRematchPosition[] {
  const choices = plan.targets.map((target) => ({
    id: target.provider_track_id,
    label: label(target),
  }));
  const selected = new Map(draft.pairs.map((p) => [p.position_id, p]));
  return plan.positions.map((row) => ({
    id: row.position_id,
    label: label(row),
    published: row.published,
    selectedTargetId: selected.get(row.position_id)?.provider_track_id,
    canAssignManual: true,
    needsApproval:
      !selected.get(row.position_id)?.explicit && needsAssignment(plan, row),
    choices,
  }));
}

export function pairImpact(
  plan: CatalogMatchCandidate,
  row: CatalogMatchPosition,
): PairImpact {
  return {
    id: row.position_id,
    label: label(row),
    recording_id: row.recording_id,
    before:
      row.before?.provider_release_id === plan.edition_id
        ? row.before.provider_track_id
        : source(row.before),
    after: row.after?.provider_track_id ?? null,
    assignmentBefore: row.assignment_before,
    assignmentAfter: row.assignment_after,
    album: source(row.album, true),
    pin: source(row.pin, true) ?? undefined,
    current: source(row.current) ?? undefined,
    originUnknown: row.origin_unknown,
    pending: row.pending,
    pending_proven: row.pending_proven,
    pending_source: row.pending_source,
    pendingLabel: source(row.pending_source) ?? undefined,
    needsApproval: needsAssignment(plan, row),
    effects: row.effects,
    recordingBound: row.recording_bound,
    weak: row.weak,
    currentRecording: recording(row.current_recording),
    proposedRecording: recording(row.proposed_recording),
    comparison: row.comparison,
    path: row.relative_path || undefined,
  };
}
