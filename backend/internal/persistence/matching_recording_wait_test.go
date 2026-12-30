package persistence

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

func TestMatchingRecordingWaitState(t *testing.T) {
	t.Parallel()
	deadline := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	before, after := deadline.Add(-time.Second), deadline.Add(time.Second)
	for _, tt := range []struct {
		name        string
		now         time.Time
		lastSettle  *time.Time
		pending     bool
		failed      bool
		wantExpired bool
	}{
		{name: "before deadline", now: before, pending: true},
		{name: "at deadline with a missing card", now: deadline, pending: true, wantExpired: true},
		{name: "at deadline with timely cards", now: deadline, lastSettle: &before},
		{name: "delayed wake for timely cards", now: after, lastSettle: &before},
		{name: "late child settled before wake", now: after, lastSettle: &after, wantExpired: true},
		{name: "failed child permits terminal settlement", now: before, pending: true, failed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := matchingRecordingWaitState(tt.pending, tt.failed, deadline, tt.now, tt.lastSettle)
			want := MatchingRecordingHydrationWait{Pending: tt.pending, Failed: tt.failed, Expired: tt.wantExpired}
			if got != want {
				t.Fatalf("readiness = %+v, want %+v", got, want)
			}
		})
	}
}

func TestArtistRecordingDeadlineSurvivesBrowseAndHandoff(t *testing.T) {
	t.Parallel()
	admitted := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	want := admitted.Add(30 * time.Minute)
	claim := MatchingDeliveryClaim{RiverAttempt: 2}
	claim.RecordingDeadline = claim.artistRecordingDeadline(admitted)
	deadline := claim.artistRecordingDeadline(admitted.Add(20 * time.Minute))
	output, err := json.Marshal(MatchingRecordingHydrationWaitManifest{RecordingHydrationDeadline: &deadline})
	if err != nil {
		t.Fatal(err)
	}
	phase := currentArtistDeliveryPhase{Name: MatchingAcquisitionArtistRecordingHydration, Output: output}
	wait, err := phase.calculationWait()
	if err != nil {
		t.Fatal(err)
	}
	runID := uuid.New()
	selection := currentArtistSelection{ReleaseIDs: []string{"release"}}
	now := want.Add(-time.Second)
	drift := deliverydiagnostic.InputChange(t.Context(), ErrCurrentArtistCalculationInputsChanged, "artist_target", true, true, true)
	for used := 0; used <= currentArtistMaxInputDisplacements; used++ {
		for range 4 {
			next := reconsiderCurrentArtistDelivery(runID, selection, wait, now, artistPreScore, ErrMatchingRecordingCardsUnavailable)
			wake, ok := next.job.(MatchingEvaluationWakeArgs)
			if next.state != "waiting_provider" || !ok || wake.OperationID != runID || next.opts == nil ||
				next.opts.Queue != MatchingLocalQueue || !next.opts.ScheduledAt.Equal(now) ||
				next.phase == nil || next.phase.InputDisplacements != used || next.phase.Deadline == nil || !next.phase.Deadline.Equal(want) ||
				len(next.selection.ReleaseIDs) != 1 || next.selection.ReleaseIDs[0] != selection.ReleaseIDs[0] {
				t.Fatalf("pre-score handoff after %d displacements: %+v", used, next)
			}
			wait = *next.phase
		}
		if used == currentArtistMaxInputDisplacements {
			break
		}
		next := reconsiderCurrentArtistDelivery(runID, selection, wait, now, artistPostScore, drift)
		if next.phase == nil || next.phase.InputDisplacements != used+1 || next.phase.Deadline == nil || !next.phase.Deadline.Equal(want) ||
			next.opts == nil || !next.opts.ScheduledAt.Equal(now) {
			t.Fatalf("post-score drift after %d displacements: %+v", used, next)
		}
		wait = *next.phase
	}
	for _, tc := range []struct {
		cause  error
		reason string
	}{
		{ErrMatchingCanonicalGraphUnavailable, "dependency_pending"},
		{ErrCurrentArtistCalculationInputsChanged, "reason_unknown"},
		{drift, "inputs_changed"},
	} {
		result := reconsiderCurrentArtistDelivery(runID, selection, wait, now, artistPostScore, tc.cause)
		if result.state != "failed" || result.facts.Reason != tc.reason {
			t.Fatalf("exhausted displacement: %+v, want %s", result, tc.reason)
		}
	}
	next := reconsiderCurrentArtistDelivery(runID, selection, wait, now, artistDispatch, ErrMatchingRecordingCardsUnavailable)
	if next.opts == nil || !next.opts.ScheduledAt.Equal(want) || next.phase != nil {
		t.Fatalf("handoff wake = %+v, want %v", next.opts, want)
	}
	for _, origin := range []artistReconsideration{artistDispatch, artistPreScore, artistPostScore} {
		next := reconsiderCurrentArtistDelivery(runID, selection, wait, want, origin, drift)
		if next.state != "failed" || next.facts.Reason != "retry_window_expired" || next.job != nil {
			t.Fatalf("origin %d at deadline: %+v", origin, next)
		}
	}

	t.Run("pending artist decision belongs to one handoff", func(t *testing.T) {
		group, release, track := uuid.New(), uuid.New(), uuid.New()
		member := domain.MediaVariantID{1}
		assignment := domain.MatchingAssignment{FileMemberID: member, ProviderTrackID: track, Medium: 1, Position: 1}
		d := pendingArtistDecision{
			Version: 1, RunID: runID, GroupID: group, Attempt: 2, Authority: 3, Generation: 4, Revision: 5, Order: 1<<54 + 1,
			ArtistScoreDecision: ArtistScoreDecision{
				Key: strings.Repeat("a", 64), Outcome: "unique", GroupDecision: "selected", Reason: "qualifying edition",
				ReleaseID: &release, Assignments: []domain.MatchingAssignment{assignment},
			},
		}
		current := currentArtistDeliveryPhase{Name: MatchingAcquisitionCurrentArtistCalculation, GroupID: group, Authority: 3, Generation: 4, Revision: 5}
		current.Pending, err = json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(current.Pending, &fields) != nil || len(fields) != 15 {
			t.Fatal("unexpected pending decision envelope")
		}
		for _, k := range []string{"version", "run_id", "group_id", "attempt", "authority_revision", "generation", "phase_revision",
			"calculation_order", "recovery_version", "automatic_score_key", "group_decision", "decision_reason", "outcome", "release_id", "assignments"} {
			if fields[k] == nil {
				t.Fatalf("missing compact field %s", k)
			}
		}
		got, err := current.pendingDecision(runID, 2, selection)
		if err != nil || got == nil || got.Order != d.Order || len(got.Assignments) != 1 || got.Assignments[0] != assignment {
			t.Fatal("pending decision did not round-trip")
		}
		for k, value := range map[string]string{
			"version": "2", "run_id": `"` + uuid.NewString() + `"`, "group_id": `"` + uuid.NewString() + `"`,
			"attempt": "1", "authority_revision": "4", "generation": "5", "phase_revision": "4", "recovery_version": "1",
			"automatic_score_key": `""`, "review_proposal": "{}", "assignments": "null", "decision_reason": `"no qualifying edition"`,
		} {
			old := fields[k]
			fields[k] = json.RawMessage(value)
			current.Pending, err = json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := current.pendingDecision(runID, 2, selection); err == nil {
				t.Fatalf("accepted invalid %s", k)
			}
			if old == nil {
				delete(fields, k)
			} else {
				fields[k] = old
			}
		}
		// A newer admission alone cannot veto an unbound decision.
		current.SourceID, current.Identity = uuid.New(), "current"
		live := CurrentArtistCalculationInput{AuthorityMode: "automatic", AuthorityRevision: current.Authority}
		checkAuthority := func(g currentFallbackGeneration, cause error, want bool) {
			t.Helper()
			ok, err := current.authorized(t.Context(), bun.Tx{}, live, cause, selection, g, d.Order)
			if err != nil || ok != want {
				t.Fatalf("artist authority=%t, want %t: %v", ok, want, err)
			}
		}
		checkAuthority(currentFallbackGeneration{}, ErrMatchingTargetNeedsRefresh, true)
		checkAuthority(currentFallbackGeneration{}, ErrMatchingCanonicalGraphUnavailable, true)
		checkAuthority(currentFallbackGeneration{Committed: d.Order}, ErrMatchingTargetNeedsRefresh, false)
		live.Projection.Source.ConfigurationIdentity = "replaced"
		checkAuthority(currentFallbackGeneration{}, ErrMatchingCanonicalGraphUnavailable, false)
		live.Projection.Source = ProviderSource{ID: current.SourceID, ConfigurationIdentity: current.Identity}
		live.Witness.ReleaseIDs = selection.ReleaseIDs
		checkAuthority(currentFallbackGeneration{}, nil, true)
		current.Bound = true
		checkAuthority(currentFallbackGeneration{CurrentRequest: true}, nil, false)
		checkAuthority(currentFallbackGeneration{Owned: true}, nil, false)
		checkAuthority(currentFallbackGeneration{Owned: true, CurrentRequest: true}, nil, true)
		live.AuthorityRevision++
		checkAuthority(currentFallbackGeneration{Owned: true, CurrentRequest: true}, ErrMatchingTargetNeedsRefresh, false)

		input := CurrentArtistCalculationInput{GroupID: group, Captures: []IncomingGroupingCapture{{VariantID: &member}},
			Projection: ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{{
				ID: release, ProviderKey: "release", Complete: true, Tracks: []catalogdb.MatchingReleaseTrack{{ID: track}},
			}}},
		}
		validate := func(a domain.MatchingAssignment) error {
			raw, err := json.Marshal(map[string]any{"evaluation_decision": map[string]any{
				"version": MatchingDecisionVersion, "group_id": group, "outcome": "unique",
				"selected_release": map[string]any{"provider_release_id": release, "provider_release_key": "release"},
				"assignments":      []domain.MatchingAssignment{a},
			}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = artistPublication(input, d.Order, CurrentArtistCalculationResult{MemberIDs: []domain.MediaVariantID{member}, Evidence: raw})
			return err
		}
		if err := validate(assignment); err != nil {
			t.Fatal(err)
		}
		for i := range 4 {
			bad := assignment
			switch i {
			case 0:
				bad.FileMemberID[0]++
			case 1:
				bad.ProviderTrackID = uuid.New()
			case 2:
				bad.Medium++
			case 3:
				bad.Position++
			}
			if validate(bad) == nil {
				t.Fatal("accepted assignment outside the live projection")
			}
		}
	})
}
