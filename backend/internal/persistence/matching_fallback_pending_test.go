package persistence

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func TestPendingScoreDecisionRoute(t *testing.T) {
	run, group, job := uuid.New(), uuid.New(), int64(11)
	d := pendingArtistDecision{
		ArtistScoreDecision: ArtistScoreDecision{
			Key: strings.Repeat("a", 64), Outcome: "infeasible", GroupDecision: "review",
			Reason: "no qualifying edition", Assignments: []domain.MatchingAssignment{},
		},
		RunID: run, GroupID: group, Version: 1, Generation: 2, Revision: 3, Order: 4, Attempt: 1,
	}
	selection := currentArtistSelection{ReleaseIDs: []string{uuid.NewString()}}
	artist := currentArtistDeliveryPhase{Name: MatchingAcquisitionCurrentArtistCalculation, GroupID: group, Generation: 2, Revision: 3}
	route := currentFallbackCalculationRoute{
		Phase: MatchingAcquisitionCurrentFallbackCalculation, CurrentJob: &job,
		GroupID: group, Generation: 2, Revision: 3, Attempt: 1,
	}
	check := func(wantArtist, wantFallback bool) {
		t.Helper()
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		artist.Pending, route.Pending = raw, raw
		if _, err := artist.pendingDecision(run, 1, selection); (err == nil) != wantArtist {
			t.Fatalf("artist accepted=%t: %v", !wantArtist, err)
		}
		if _, err := route.decodeDecision(run); (err == nil) != wantFallback {
			t.Fatalf("fallback accepted=%t: %v", !wantFallback, err)
		}
	}
	check(true, false)
	d.Fallback = true
	check(false, false)
	d.ReservationJob = job
	check(false, true)
	job++
	check(false, false)
	route.Phase = MatchingAcquisitionCurrentFallbackWait
	check(false, true)
	d.Revision++
	check(false, false)
}
