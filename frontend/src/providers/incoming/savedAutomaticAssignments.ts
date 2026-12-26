import type { MatchingReview } from "../../api/generated/client.schemas";

// Only the live server preview may prefill a selected edition.
export function savedAutomaticAssignments(
  review: MatchingReview | undefined,
  releaseId: string,
): Readonly<Record<string, string>> {
  if (!review?.evaluated || !review.proposal_available || !releaseId) return {};

  const release = review.releases?.find(
    (item) => item.provider_release_id === releaseId,
  );
  if (!release) return {};
  const members = new Set(review.members);
  const tracks = new Set(release.positions?.map((item) => item.track_id));
  const assigned = new Map<string, string>();
  for (const {
    file_member_id,
    provider_track_id,
  } of release.suggested_assignments ?? []) {
    if (
      !members.has(file_member_id) ||
      !tracks.has(provider_track_id) ||
      assigned.has(file_member_id)
    )
      return {};
    assigned.set(file_member_id, provider_track_id);
  }
  return Object.fromEntries(assigned);
}

// An empty or missing target is still an explicit decision. Keep it in the
// draft so a later suggestion cannot silently replace it.
export function applyAssignmentDraft(
  suggested: Readonly<Record<string, string>>,
  draft: Readonly<Record<string, string>> | undefined,
  tracks: ReadonlySet<string>,
) {
  const merged = { ...suggested };
  for (const [member, track] of Object.entries(draft ?? {})) {
    if (track && tracks.has(track)) merged[member] = track;
    else delete merged[member];
  }
  return merged;
}
