//go:build integration

package persistence

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingLocalRecheckPreflightObservesPositionsWithoutCurrentPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}

	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	provider, providerRelease, incumbentProviderRelease, providerSource := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	incumbentRelease, destinationRelease, track := uuid.New(), uuid.New(), uuid.New()
	incumbent, destinationZero, destinationAbsent := uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, provider)
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Destination')`,
		providerRelease, provider, providerRelease.String())
	exec(`WITH releases AS (
			INSERT INTO local_release(id,title) VALUES (?,'Incumbent'),(?,'Destination') RETURNING id
		), artist AS (
			INSERT INTO local_artist(id,name) VALUES (?,'Artist') RETURNING id,name
		)
		INSERT INTO release_artist(release_id,position,artist_id,name)
		SELECT releases.id,0,artist.id,artist.name FROM releases CROSS JOIN artist`, incumbentRelease, destinationRelease, uuid.New())
	exec(`INSERT INTO local_track(id,title) VALUES (?,'Track')`, track)
	exec(`WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,medium,position) VALUES (?,?,?,0,0),(?,?,?,0,0),(?,?,?,1,0) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`,
		incumbent, incumbentRelease, track, destinationZero, destinationRelease, track, destinationAbsent, destinationRelease, track)
	exec(`INSERT INTO publication_reconciliation_request(output_epoch,position_id,requested_generation,reconciled_generation)
		VALUES (?,?,7,7),(?,?,0,0)`, epoch, incumbent, epoch, destinationZero)

	operation := uuid.New()
	target := MatchingLocalRecheckTarget{ID: uuid.New(), Next: time.Now().UTC().Truncate(time.Microsecond)}
	variant := domain.MediaVariantID{1}
	snapshot := matchingLocalRecheckSnapshot{
		Version: 1, LocalApplyOperationID: operation, ProviderReleaseID: incumbentProviderRelease, LocalReleaseID: incumbentRelease,
		Sources: []matchingLocalRecheckSnapshotSource{{ReleaseTrackID: incumbent, MediaVariantID: variant, Capture: IncomingGroupingCapture{VariantID: &variant, MediaVariantID: &variant}}},
	}
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,started_at,finished_at)
		VALUES (?,'matching_apply_v1','succeeded','succeeded','{}'::jsonb,1,now(),now())`, operation)
	exec(`INSERT INTO matching_local_recheck(id,local_apply_operation_id,state,next_recheck_at,incumbent_snapshot)
		VALUES (?,?,'waiting',?,?::jsonb)`, target.ID, operation, target.Next, string(mustJSON(snapshot)))

	repo := NewIncomingMatchCandidateRepository(db)
	decision := MatchingLayoutDecision{Status: MatchingLayoutDecisionSelected, ProviderReleaseID: &providerRelease}
	assertPreflight := func(release uuid.UUID, slots map[MatchingRecheckSlot]uuid.UUID, generations map[uuid.UUID]int64) {
		t.Helper()
		got, err := repo.ReadMatchingLocalRecheckPublicationCandidates(ctx, target, decision, providerSource)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Candidates) != 0 || got.Observation.Epoch != epoch ||
			got.Observation.DestinationLocalReleaseID != release ||
			!maps.Equal(got.Observation.DestinationSlots, slots) || !maps.Equal(got.Observation.Generations, generations) {
			t.Fatalf("preflight = %+v, want no candidates, epoch %s, release %s, slots %v, generations %v",
				got, epoch, release, slots, generations)
		}
	}
	assertPreflight(uuid.Nil, nil, map[uuid.UUID]int64{incumbent: 7})
	exec(testpostgres.ManualBindingSQL("release", 1),
		provider, providerRelease, destinationRelease)
	assertPreflight(destinationRelease, map[MatchingRecheckSlot]uuid.UUID{
		{Medium: 0, Position: 0}: destinationZero,
		{Medium: 1, Position: 0}: destinationAbsent,
	}, map[uuid.UUID]int64{
		incumbent:         7,
		destinationZero:   0,
		destinationAbsent: absentPublicationRequestGeneration,
	})

	// Use the same positions to test the first-publication fence. A CURRENT
	// on any position protects the entire album, even without track_source.
	guard := func(release uuid.UUID, source domain.MediaVariantID) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return err
			}
			return guardMatchingFirstPublication(ctx, tx, provider, release, []domain.MediaVariantID{source})
		})
	}
	if err := guard(providerRelease, variant); err != nil {
		t.Fatalf("unpublished destination: %v", err)
	}
	seedBindingReconciliationCurrent(t, NewSetupManagerRepository(db), epoch, destinationAbsent, uuid.New())
	if err := guard(providerRelease, variant); !errors.Is(err, ErrMatchingAlbumReview) {
		t.Fatalf("published destination: %v", err)
	}
	var publishedSource domain.MediaVariantID
	if err := db.NewRaw(`SELECT source_sha256 FROM track_publication WHERE position_id=?`, destinationAbsent).Scan(ctx, &publishedSource); err != nil {
		t.Fatal(err)
	}
	if err := guard(uuid.New(), publishedSource); !errors.Is(err, ErrMatchingAlbumReview) {
		t.Fatalf("published source with a new destination: %v", err)
	}

	// Changing selected on an existing link takes no FK lock on local_track.
	// Probe the actual row from another connection while the guard is held.
	link := uuid.New()
	exec(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method)
		VALUES (?,?,?,false,true,'manual')`, link, track, publishedSource)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := guardMatchingAlbumAuthority(ctx, tx, []uuid.UUID{destinationRelease}); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, `SELECT id FROM track_source WHERE id=? FOR NO KEY UPDATE NOWAIT`, link)
		if deliverydiagnostic.SQLStateOf(err) != "55P03" {
			t.Errorf("concurrent selection should be locked, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
