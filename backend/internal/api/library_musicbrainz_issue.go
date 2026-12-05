package api

import "github.com/ruckus/MusicEnreachment/backend/internal/persistence"

func libraryMusicBrainzIssue(issue *persistence.MusicBrainzLookupIssue) *MusicBrainzLookupIssueResponse {
	if issue == nil {
		return nil
	}
	result := &MusicBrainzLookupIssueResponse{
		Status: issue.Status, ObservedAt: issue.ObservedAt, ConflictReason: issue.ConflictReason, CanRematch: issue.CanRematch,
	}
	if issue.ReplacementMBID != "" {
		result.ReplacementMBID = &issue.ReplacementMBID
	}
	return result
}
