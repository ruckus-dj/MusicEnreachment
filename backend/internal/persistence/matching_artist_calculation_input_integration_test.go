//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCurrentArtistCalculationStartReadsEffectiveValuesPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	fixture := newIncomingMatchFixture(t, ctx, db)
	repository := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	releaseID := fixture.releaseKeys[0]
	const recordingID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	const identity = "incoming-match-integration"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	if _, err := repository.ReadCurrentArtistCalculationStart(ctx, fixture.group.ID, []string{releaseID}); !errors.Is(err, persistence.ErrMatchingRecordingCardsUnavailable) {
		t.Fatalf("embedded-only recording should not admit a start: %v", err)
	}
	saveRecording := func(title, annotation string) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"id": recordingID, "title": title, "length": 201000,
			"disambiguation": annotation, "artist-credit": []any{}, "releases": []any{},
		})
		if err != nil {
			t.Fatal(err)
		}
		graph, err := service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: payload}})
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := cache.BeginRefresh(ctx, fixture.source, "recording-lookup:"+recordingID, identity)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph,
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func() persistence.CurrentArtistCalculationStart {
		t.Helper()
		start, err := repository.ReadCurrentArtistCalculationStart(ctx, fixture.group.ID, []string{releaseID})
		if err != nil {
			t.Fatal(err)
		}
		return start
	}

	// The accepted domain observation is newer than the existing embedded
	// projection. No matching run, hydration receipt or seal was created.
	saveRecording("A", "first")
	first := read()
	if first.Order <= 0 || len(first.Captures) != 2 || len(first.Locations) != 2 ||
		first.Projection.Source.ID != fixture.source || first.Witness.ActiveGroupRevision != fixture.group.Revision {
		t.Fatalf("unexpected start: %+v", first)
	}
	track := first.Materializations[0].Tracks[0]
	if track.Title != "Fixture Track" || track.RecordingTitle != "A" || track.RecordingCredits == nil || len(track.RecordingCredits) != 0 {
		t.Fatalf("did not preserve position and newer direct recording facts: %+v", track)
	}
	func() {
		holder, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback() }()
		if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_xact_lock(1297371734, 4)`); err != nil {
			t.Fatal(err)
		}
		readCtx, cancel := context.WithTimeout(ctx, analysisRaceTimeout)
		defer cancel()
		start, err := repository.ReadCurrentArtistCalculationStart(readCtx, fixture.group.ID, []string{releaseID})
		if err != nil || !reflect.DeepEqual(start.Witness, first.Witness) {
			t.Fatalf("calculate from snapshot while a legacy writer holds the source gate: %+v, %v", start.Witness, err)
		}
	}()

	saveRecording("A", "wire/metadata-only refresh")
	exec(`DELETE FROM provider_response_cache WHERE provider_source_id=?`, fixture.source)
	exec(`UPDATE media_metadata_result SET observed_tags=observed_tags || '{"GENRE":["unrelated"]}'::jsonb,
		provenance='{"unrelated":true}'::jsonb`)
	same := read()
	if same.Order <= first.Order || !reflect.DeepEqual(same.Witness, first.Witness) {
		t.Fatalf("wire-only refresh, absent cache, or unrelated tags changed witness: %+v → %+v", first.Witness, same.Witness)
	}
	nextMetadata := uuid.MustParse("10000000-0000-4000-8000-000000000001")
	exec(`WITH replacement AS (
			INSERT INTO media_metadata_result (id, observed_tags, provenance, observed_at, winning_result_id, applied_operation_id)
			SELECT ?, result.observed_tags, '{"source":"equivalent-reobservation"}'::jsonb, now(), ?, result.applied_operation_id
			FROM source_analysis_step step JOIN media_metadata_result result ON result.id=step.success_metadata_result_id
			WHERE step.step='metadata' AND step.work_id=? RETURNING id
		)
		UPDATE source_analysis_step SET success_metadata_result_id=(SELECT id FROM replacement)
		WHERE step='metadata' AND work_id=?`, nextMetadata, nextMetadata, fixture.workA, fixture.workA)
	equivalent := read()
	found := false
	for _, capture := range equivalent.Captures {
		found = found || capture.WorkID == fixture.workA && capture.CaptureAnalysisID != nil && *capture.CaptureAnalysisID == nextMetadata
	}
	if !found || !reflect.DeepEqual(equivalent.Witness, first.Witness) {
		t.Fatalf("equivalent metadata winner was not read or changed the witness: changed=%v %+v", found, equivalent.Witness)
	}

	saveRecording("B", "real graph change")
	changed := read()
	if changed.Order <= same.Order || changed.Witness.EffectiveGraphSHA256 == first.Witness.EffectiveGraphSHA256 ||
		changed.Witness.TargetSHA256 != first.Witness.TargetSHA256 || changed.Materializations[0].Tracks[0].RecordingTitle != "B" {
		t.Fatalf("changed recording did not affect just the graph witness: %+v", changed.Witness)
	}
	saveRecording("A", "true restoration")
	restored := read()
	if restored.Order <= changed.Order || !reflect.DeepEqual(restored.Witness, first.Witness) {
		t.Fatalf("A → B → A did not restore effective values: %+v → %+v", first.Witness, restored.Witness)
	}
	exec(`UPDATE provider_source_entity SET fields=fields || '{"release-group":{"primary-type":"Album"}}'::jsonb
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, releaseID)
	splitEligible := read()
	if splitEligible.Witness.EffectiveGraphSHA256 == first.Witness.EffectiveGraphSHA256 {
		t.Fatal("edition becoming eligible for the full-edition split policy did not change the graph witness")
	}
	exec(`UPDATE provider_source_entity SET fields=fields || '{"release-group":{"primary-type":" album ","disambiguation":"ignored"}}'::jsonb
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, releaseID)
	if sameSplit := read(); !reflect.DeepEqual(sameSplit.Witness, splitEligible.Witness) {
		t.Fatal("equivalent split policy changed the graph witness")
	}
	exec(`UPDATE provider_source_entity SET fields=fields - 'release-group'
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, releaseID)
	exec(`UPDATE media_metadata_result SET observed_tags=observed_tags || '{"ALBUM":["changed comparison tag"]}'::jsonb`)
	changedTarget := read()
	if changedTarget.Witness.TargetSHA256 == first.Witness.TargetSHA256 ||
		changedTarget.Witness.EffectiveGraphSHA256 != first.Witness.EffectiveGraphSHA256 {
		t.Fatalf("a relevant source tag edit did not affect just the target: %+v", changedTarget.Witness)
	}
	exec(`UPDATE media_metadata_result SET observed_tags=observed_tags || '{"ALBUM":["Fixture Album"]}'::jsonb`)
	if back := read(); !reflect.DeepEqual(back.Witness, first.Witness) {
		t.Fatalf("restoring a source tag did not restore original witness: %+v", back.Witness)
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('matching_pair_threshold','0.01')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	if newer := read(); newer.PairThreshold != 0.01 || newer.Witness.TargetSHA256 == first.Witness.TargetSHA256 ||
		newer.Witness.EffectiveGraphSHA256 != first.Witness.EffectiveGraphSHA256 {
		t.Fatalf("live pair threshold did not affect just the target: threshold=%v witness=%+v", newer.PairThreshold, newer.Witness)
	}
	empty, err := repository.ReadCurrentArtistCalculationStart(ctx, fixture.group.ID, nil)
	if err != nil || !empty.Witness.ConfirmedEmpty() ||
		empty.Witness.EffectiveGraphSHA256 == first.Witness.EffectiveGraphSHA256 {
		t.Fatalf("empty shortlist was not witnessed explicitly: %+v, %v", empty.Witness, err)
	}
	empty.Witness.EffectiveGraphSHA256 = first.Witness.EffectiveGraphSHA256
	if empty.Witness.ConfirmedEmpty() {
		t.Fatal("non-empty graph accepted as evidence of an empty shortlist")
	}
}
