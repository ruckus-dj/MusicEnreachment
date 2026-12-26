import { expect, it } from "vitest";
import type { MatchingReview } from "../../api/generated/client.schemas";
import {
  applyAssignmentDraft,
  savedAutomaticAssignments,
} from "./savedAutomaticAssignments";

it("prefills only the current preview of the requested edition", () => {
  const review = {
    group_id: "group",
    evaluated: true,
    proposal_available: true,
    authority_mode: "automatic",
    authority_revision: 1,
    members: ["file"],
    candidates: [],
    current_linked_manual_media_source_ids: [],
    releases: [
      {
        provider_release_id: "release",
        release_id: "provider:release",
        title: "Album",
        tracklist_complete: true,
        suggested_assignments: [
          { file_member_id: "file", provider_track_id: "track" },
        ],
        positions: [
          {
            track_id: "track",
            displayed_number: "1",
            medium: 0,
            position: 0,
            recording_id: "recording",
            title: "Track",
          },
        ],
      },
    ],
    automatic_assignment: {
      provider_release_id: "previous",
      assignments: [{ file_member_id: "file", provider_track_id: "track" }],
    },
  } satisfies MatchingReview;
  expect(savedAutomaticAssignments(review, "release")).toEqual({
    file: "track",
  });
  expect(savedAutomaticAssignments(review, "different")).toEqual({});
  expect(
    savedAutomaticAssignments(
      { ...review, proposal_available: false },
      "release",
    ),
  ).toEqual({});
  expect(
    savedAutomaticAssignments(
      {
        ...review,
        releases: review.releases.map((release) => ({
          ...release,
          suggested_assignments: [],
        })),
        automatic_assignment: {
          provider_release_id: "release",
          assignments: [{ file_member_id: "file", provider_track_id: "track" }],
        },
      },
      "release",
    ),
  ).toEqual({});
});

it("keeps a removed target free until the explicit track returns", () => {
  const suggested = { file: "replacement" };
  const draft = { file: "original" };
  expect(
    applyAssignmentDraft(suggested, draft, new Set(["replacement"])),
  ).toEqual({});
  expect(
    applyAssignmentDraft(
      suggested,
      draft,
      new Set(["original", "replacement"]),
    ),
  ).toEqual(draft);
});
