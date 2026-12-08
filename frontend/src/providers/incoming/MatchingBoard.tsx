import type { MatchingReviewCandidate } from "../../api/generated/client.schemas";
import type { MatchingWorkspaceRelease } from "../../ui/features/matching/types";

/**
 * Project saved candidate edges for exactly one release into the board's
 * member-to-track score map. Scores are real saved [0, 1] values; missing or
 * out-of-range values are omitted rather than inferred.
 */
export function matchingBoardScoresFromCandidates(
  candidates: readonly MatchingReviewCandidate[] | null | undefined,
  release: MatchingWorkspaceRelease,
): Readonly<Record<string, Readonly<Record<string, number>>>> {
  const tracks = new Set(
    (release.positions ?? []).map((position) => position.track_id),
  );
  const releaseIds = new Set([release.provider_release_id, release.release_id]);
  const scores: Record<string, Record<string, number>> = {};
  for (const candidate of candidates ?? []) {
    if (!releaseIds.has(candidate.release_id)) continue;
    for (const position of candidate.positions ?? []) {
      if (!tracks.has(position.track_id)) continue;
      const confidence = position.assignment_confidence;
      if (
        typeof confidence !== "number" ||
        !Number.isFinite(confidence) ||
        confidence < 0 ||
        confidence > 1
      ) {
        continue;
      }
      let memberScores = scores[candidate.file_member_id];
      if (!memberScores) {
        memberScores = {};
        scores[candidate.file_member_id] = memberScores;
      }
      const existing = memberScores[position.track_id];
      memberScores[position.track_id] =
        existing === undefined ? confidence : Math.max(existing, confidence);
    }
  }
  return scores;
}
