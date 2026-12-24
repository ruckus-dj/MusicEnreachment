package service

import (
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

const TypedFallbackQueryPlanVersion = policy.TypedFallbackQueryPlanVersion

type TypedFallbackQueryPlan = policy.TypedFallbackQueryPlan
type TypedFallbackQueryStage = policy.TypedFallbackQueryStage

type IncomingMatchingFallbackTarget = mbcatalog.FallbackTarget
type IncomingMatchingReconcileTarget = mbcatalog.ArtistTarget

func PlanIncomingMatchingReconcile(snapshot persistence.IncomingMatchingReconcileSnapshot) (mbcatalog.InitialPlan, error) {
	groups := append([]persistence.IncomingMatchingReconcileGroup(nil), snapshot.Groups...)
	sort.Slice(groups, func(i, j int) bool { return groups[i].Group.ID.String() < groups[j].Group.ID.String() })
	plan := mbcatalog.InitialPlan{Artists: []mbcatalog.ArtistTarget{}, Fallbacks: []mbcatalog.FallbackTarget{}}
	for _, group := range groups {
		if group.Authority.Mode != "automatic" || group.Group.ID == uuid.Nil || group.Group.Revision == "" || len(group.Group.UnreadyMembers) > 0 {
			continue
		}
		captures := flattenReconcileCaptures(group)
		if len(captures) == 0 || !matchingGroupAudioReady(captures) {
			continue
		}
		if _, err := incomingFilesFromCaptures(captures); err != nil {
			return mbcatalog.InitialPlan{}, fmt.Errorf("select incoming matching metadata captures: %w", err)
		}
		if err := plan.AddGroup(group.Group.ID, group.Group.Revision, persistence.MatchingMembersFromCaptures(captures)); err != nil {
			return mbcatalog.InitialPlan{}, err
		}
	}
	return plan, nil
}

func flattenReconcileCaptures(group persistence.IncomingMatchingReconcileGroup) []persistence.IncomingGroupingCapture {
	members := append([]domain.IncomingMemberID(nil), group.Group.Members...)
	sort.Slice(members, func(i, j int) bool { return members[i].String() < members[j].String() })
	captures := make([]persistence.IncomingGroupingCapture, 0)
	for _, member := range members {
		before := len(captures)
		for _, capture := range group.MemberCaptures[member] {
			if incomingCaptureReady(capture) {
				captures = append(captures, capture)
			}
		}
		if len(captures) == before {
			return nil
		}
	}
	return captures
}

func escapeLucenePhrase(value string) string {
	var escaped strings.Builder
	for _, character := range value {
		if strings.ContainsRune(`+-&|!(){}[]^"~*?:\\/`, character) {
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(character)
	}
	return escaped.String()
}
