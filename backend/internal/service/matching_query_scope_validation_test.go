package service

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestValidateMatchingPlanQueryScope(t *testing.T) {
	evaluation, scope := matchingQueryScopeFixture(t)
	if err := validateMatchingPlanQueryScope(scope, evaluation); err != nil {
		t.Fatalf("valid scope rejected: %v", err)
	}

	t.Run("rejects members swapped across groups", func(t *testing.T) {
		evaluation, scope := matchingQueryScopeFixture(t)
		// Swap group evidence while preserving each group's current member set.
		// The overall selected-member count and global membership remain unchanged.
		evaluation.Groups[0].Evidence, evaluation.Groups[1].Evidence = evaluation.Groups[1].Evidence, evaluation.Groups[0].Evidence
		if err := validateMatchingPlanQueryScope(scope, evaluation); err == nil {
			t.Fatal("expected cross-group member swap to be rejected")
		}
	})

	t.Run("rejects omitted query revision", func(t *testing.T) {
		evaluation, scope := matchingQueryScopeFixture(t)
		delete(evaluation.Provider.CacheRevisions, "recording-1")
		if err := validateMatchingPlanQueryScope(scope, evaluation); err == nil {
			t.Fatal("expected omitted query revision to be rejected")
		}
	})

	t.Run("rejects substituted query revision key", func(t *testing.T) {
		evaluation, scope := matchingQueryScopeFixture(t)
		revision := evaluation.Provider.CacheRevisions["recording-1"]
		delete(evaluation.Provider.CacheRevisions, "recording-1")
		evaluation.Provider.CacheRevisions["unadmitted-query"] = revision
		if err := validateMatchingPlanQueryScope(scope, evaluation); err == nil {
			t.Fatal("expected substituted query revision key to be rejected")
		}
	})
}

func matchingQueryScopeFixture(t *testing.T) (persistence.IncomingMatchEvaluation, MatchingEvaluationQueryScope) {
	t.Helper()
	memberIDs := []domain.MediaVariantID{{1}, {2}, {3}, {4}}
	groupIDs := []uuid.UUID{uuid.New(), uuid.New()}
	scope := MatchingEvaluationQueryScope{
		ReleaseKeysByFile: make(map[domain.MediaVariantID][]string, len(memberIDs)),
		SearchKeysByFile:  make(map[domain.MediaVariantID]MatchingSearchKeys, len(memberIDs)),
	}
	revisions := make(map[string]*string, len(memberIDs)*2)
	releases := make([]string, 0, len(memberIDs))
	groups := make([]persistence.IncomingMatchGroupEvaluation, 0, len(groupIDs))
	for groupIndex, groupID := range groupIDs {
		start := groupIndex * 2
		members := []persistence.IncomingMatchMemberFence{{FileMemberID: memberIDs[start]}, {FileMemberID: memberIDs[start+1]}}
		evidenceFiles := make([]struct {
			FileMemberID      domain.MediaVariantID `json:"file_member_id"`
			ReleaseQueryKey   string                `json:"release_query_key"`
			RecordingQueryKey string                `json:"recording_query_key"`
		}, 0, len(members))
		for offset, member := range members {
			ordinal := start + offset
			suffix := strconv.Itoa(ordinal + 1)
			releaseKey := "release-" + suffix
			recordingKey := "recording-" + suffix
			providerReleaseKey := "provider-release-" + suffix
			releases = append(releases, providerReleaseKey)
			scope.ReleaseKeysByFile[member.FileMemberID] = []string{providerReleaseKey}
			scope.SearchKeysByFile[member.FileMemberID] = MatchingSearchKeys{Release: releaseKey, Recording: recordingKey}
			revision := "revision"
			revisions[releaseKey] = &revision
			revisions[recordingKey] = &revision
			evidenceFiles = append(evidenceFiles, struct {
				FileMemberID      domain.MediaVariantID `json:"file_member_id"`
				ReleaseQueryKey   string                `json:"release_query_key"`
				RecordingQueryKey string                `json:"recording_query_key"`
			}{FileMemberID: member.FileMemberID, ReleaseQueryKey: releaseKey, RecordingQueryKey: recordingKey})
		}
		evidence, err := json.Marshal(struct {
			Files any `json:"files"`
		}{Files: evidenceFiles})
		if err != nil {
			t.Fatal(err)
		}
		groups = append(groups, persistence.IncomingMatchGroupEvaluation{GroupID: groupID, GroupRevision: "group-revision", Members: members, Evidence: evidence})
	}
	// A requested cache miss still has an explicit key in the fence, with a nil
	// revision representing the missing cache row.
	revisions["recording-4"] = nil
	providerID, sourceID := uuid.New(), uuid.New()
	return persistence.IncomingMatchEvaluation{
		Provider: persistence.IncomingMatchProviderFence{
			ProviderID: providerID, ProviderSourceID: sourceID, CacheKey: "release-1", CacheRevision: revisions["release-1"],
			CacheRevisions: revisions, ReleaseKeys: releases,
		},
		Groups: groups,
	}, scope
}
