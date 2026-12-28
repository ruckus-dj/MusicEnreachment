//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestMatchingRecheckProtectionPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := prepareBoundPublicationProvider(t, preparePublicationResultFixture(t))
	db := fixture.f.db
	choice, err := readMetadataEdition(ctx, db, fixture.release, fixture.position)
	if err != nil || choice.ProviderTrackID == uuid.Nil {
		t.Fatalf("missing initial pair: %+v, %v", choice, err)
	}
	if err := fixture.repo.SetMetadataEdition(ctx, fixture.release, uuid.Nil, choice.ProviderReleaseID); err != nil {
		t.Fatal(err)
	}
	recordingID, artistID := uuid.New(), uuid.New()
	exec := func(t *testing.T, tx bun.IDB, query string, args ...any) {
		t.Helper()
		if _, err := tx.NewRaw(query, args...).Exec(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error {
		exec(t, tx, `INSERT INTO local_recording(id) VALUES (?)`, recordingID)
		exec(t, tx, `UPDATE release_track SET recording_id=? WHERE id=?`, recordingID, fixture.position)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO local_artist(id, name) VALUES (?, 'Artist')`, artistID)
	exec(t, db, `INSERT INTO track_artist(track_id, position, artist_id, name)
		SELECT track_id, 0, ?, 'Original credit' FROM release_track WHERE id=?`, artistID, fixture.position)

	trackMetadata := func(t *testing.T, tx bun.Tx, metadata string) {
		t.Helper()
		exec(t, tx, `UPDATE local_track SET metadata=metadata || ?::jsonb, metadata_revision=metadata_revision+1
			WHERE id=(SELECT track_id FROM release_track WHERE id=?)`, metadata, fixture.position)
	}
	creditName := func(t *testing.T, tx bun.Tx, name string) {
		t.Helper()
		exec(t, tx, `UPDATE track_artist SET name=?
			WHERE track_id=(SELECT track_id FROM release_track WHERE id=?)`, name, fixture.position)
	}
	read := func(t *testing.T, tx bun.Tx) string {
		t.Helper()
		digest, err := readMatchingRecheckProtection(t.Context(), tx, fixture.release, fixture.position)
		if err != nil {
			t.Fatal(err)
		}
		if decoded, err := hex.DecodeString(digest); err != nil || len(decoded) != 32 {
			t.Fatalf("digest = %q, want hex-encoded SHA256", digest)
		}
		return digest
	}
	begin := func(t *testing.T) bun.Tx {
		t.Helper()
		// The parent context remains live during subtest cleanup.
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
				t.Error(err)
			}
		})
		return tx
	}
	if err := db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(_ context.Context, tx bun.Tx) error {
		if first, second := read(t, tx), read(t, tx); first != second {
			t.Fatalf("unchanged protection differs: %s vs %s", first, second)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	const manualTitle = `{"local_metadata":{"version":1,"scope":"track","desired":{"title":{
		"state":"value","value":"Manual","authority":"manual","provenance":{"kind":"manual"}}}}}`
	const manualGenre = `{"local_metadata":{"version":1,"scope":"track","desired":{"genre":{
		"state":"value","value":[{"id":"00000000-0000-4000-8000-000000000001","source_name":"jazz","name":"Jazz"}],
		"authority":"manual","provenance":{"kind":"manual"}}}}}`
	const explicitGenreEmpty = `{"local_metadata":{"version":1,"scope":"track","desired":{"genre":{
		"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}}}}}`
	const manualCredit = `{"manual_matching_override":{"authority":"manual","method":"manual_matching",
		"artist_overrides":["Original credit"]}}`

	for _, tt := range []struct {
		name   string
		setup  string
		mutate func(*testing.T, bun.Tx)
		stable bool
	}{
		{
			name: "provider binding changes",
			mutate: func(t *testing.T, tx bun.Tx) {
				exec(t, tx, `UPDATE provider_local_release SET method='automatic',decision_origin='matching'
					WHERE local_release_id=?`, fixture.release)
				exec(t, tx, `DELETE FROM provider_local_track
					WHERE local_track_id=(SELECT track_id FROM release_track WHERE id=?)`, fixture.position)
				got, err := readMetadataEdition(ctx, tx, fixture.release, fixture.position)
				if err != nil || !got.Pinned || got.ProviderTrackID != choice.ProviderTrackID {
					t.Fatalf("lost accepted pair after detach: %+v, %v", got, err)
				}
			},
			stable: true,
		},
		{
			name: "automatic owner data and unprotected credits change",
			mutate: func(t *testing.T, tx bun.Tx) {
				trackMetadata(t, tx, `{"local_metadata":{"version":1,"scope":"track","desired":{"title":{
					"state":"value","value":"Automatic","authority":"automatic","provenance":{"kind":"provider"}}}}}`)
				exec(t, tx, `UPDATE local_track SET title='New automatic title'
					WHERE id=(SELECT track_id FROM release_track WHERE id=?)`, fixture.position)
				creditName(t, tx, "Automatic credit")
			},
			stable: true,
		},
		{
			name:  "manual title value changes",
			setup: manualTitle,
			mutate: func(t *testing.T, tx bun.Tx) {
				trackMetadata(t, tx, `{"local_metadata":{"version":1,"scope":"track","desired":{"title":{
					"state":"value","value":"Changed","authority":"manual","provenance":{"kind":"manual"}}}}}`)
			},
		},
		{
			name: "manual absence differs from missing",
			mutate: func(t *testing.T, tx bun.Tx) {
				trackMetadata(t, tx, `{"local_metadata":{"version":1,"scope":"track","desired":{"title":{
					"state":"absent","authority":"manual","provenance":{"kind":"manual"}}}}}`)
			},
		},
		{
			name:  "genre explicit empty differs from genre value",
			setup: manualGenre,
			mutate: func(t *testing.T, tx bun.Tx) {
				trackMetadata(t, tx, explicitGenreEmpty)
			},
		},
		{
			name:  "genre moves from track to position",
			setup: manualGenre,
			mutate: func(t *testing.T, tx bun.Tx) {
				exec(t, tx, `UPDATE release_track p SET metadata=jsonb_set(t.metadata,'{local_metadata,scope}','"position"')
					FROM local_track t WHERE t.id=p.track_id AND p.id=?`, fixture.position)
				exec(t, tx, `UPDATE local_track SET metadata=metadata-'local_metadata'
					WHERE id=(SELECT track_id FROM release_track WHERE id=?)`, fixture.position)
			},
		},
		{
			name: "manual title override added",
			mutate: func(t *testing.T, tx bun.Tx) {
				trackMetadata(t, tx, `{"manual_matching_override":{"title_override":""}}`)
			},
		},
		{
			name:  "materialized manual credit changes",
			setup: manualCredit,
			mutate: func(t *testing.T, tx bun.Tx) {
				creditName(t, tx, "Changed manual credit")
			},
		},
		{
			name: "track owner swap with identical desired values",
			mutate: func(t *testing.T, tx bun.Tx) {
				newTrack := uuid.New()
				exec(t, tx, `INSERT INTO local_track(id, metadata)
					SELECT ?, t.metadata FROM local_track t JOIN release_track p ON p.track_id=t.id WHERE p.id=?`,
					newTrack, fixture.position)
				exec(t, tx, `UPDATE release_track SET track_id=? WHERE id=?`, newTrack, fixture.position)
				if err := syncMetadataPositions(ctx, tx, nil, []uuid.UUID{fixture.position}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "recording owner swap",
			mutate: func(t *testing.T, tx bun.Tx) {
				newRecording := uuid.New()
				exec(t, tx, `INSERT INTO local_recording(id) VALUES (?)`, newRecording)
				exec(t, tx, `UPDATE release_track SET recording_id=? WHERE id=?`, newRecording, fixture.position)
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tx := begin(t)
			if tt.setup != "" {
				trackMetadata(t, tx, tt.setup)
			}
			before := read(t, tx)
			tt.mutate(t, tx)
			after := read(t, tx)
			if (before == after) != tt.stable {
				t.Fatalf("digest stability = %v, want %v (%s -> %s)", before == after, tt.stable, before, after)
			}
		})
	}

	t.Run("fails closed on mismatched owners", func(t *testing.T) {
		tx := begin(t)
		unrelatedRelease := uuid.New()
		exec(t, tx, `INSERT INTO local_release(id) VALUES (?)`, unrelatedRelease)
		if digest, err := readMatchingRecheckProtection(ctx, tx, unrelatedRelease, fixture.position); err == nil || digest != "" {
			t.Fatalf("mismatched release and position: digest=%q, err=%v", digest, err)
		}
		trackMetadata(t, tx, `{"local_metadata":{"version":1,"scope":"release","desired":{}}}`)
		if digest, err := readMatchingRecheckProtection(ctx, tx, fixture.release, fixture.position); err == nil || digest != "" {
			t.Fatalf("mismatched envelope scope: digest=%q, err=%v", digest, err)
		}
	})
}
