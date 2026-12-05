import { describe, expect, it } from "vitest";
import { musicBrainzIssueText } from "./musicBrainzIssue";

describe("musicBrainzIssueText", () => {
  it("shows entity-specific not-found and replacement notices without inventing actions", () => {
    const issue = { status: "not_found", observed_at: "2026-01-01T00:00:00Z" };
    expect(musicBrainzIssueText("en", "artist", issue)).toBe(
      "MusicBrainz could not find this artist. Existing links and files are unchanged.",
    );
    expect(
      musicBrainzIssueText("en", "recording", {
        ...issue,
        status: "replacement_pending",
        replacement_mbid: "replacement-id",
      }),
    ).toBe(
      "MusicBrainz reports a replacement for this recording (replacement-id), but it has not been applied. Existing links and files are unchanged.",
    );
    expect(musicBrainzIssueText("ru", "recording", issue)).toContain(
      "эту запись",
    );
    expect(musicBrainzIssueText("en", "artist", undefined)).toBeUndefined();
  });
});
