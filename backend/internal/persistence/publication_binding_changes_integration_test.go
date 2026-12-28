//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestReadPublicationBindingPositionsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	_, source := seedMusicBrainzMergeSource(t, ctx, db)
	provider := source.ProviderID
	exec := musicBrainzMergeTestExec(t, ctx, db)
	other := uuid.New()
	exec(`INSERT INTO provider(id,code) VALUES (?,'other')`, other)

	localArtist, release, otherRelease, recording := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	releaseCredit := uuid.New()
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'local'),(?,'release credit')`, localArtist, releaseCredit)
	exec(`WITH created AS (INSERT INTO local_release(id,title) VALUES (?,'local'),(?,'other') RETURNING id)
		INSERT INTO release_artist(release_id,position,artist_id) SELECT id,0,?::uuid FROM created`, release, otherRelease, releaseCredit)
	mainTrack, siblingTrack, sharedTrack, unrelatedTrack := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	main, sibling, shared, unrelated := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO local_track(id,title) VALUES (?,'main'),(?,'sibling'),(?,'shared'),(?,'unrelated')`,
		mainTrack, siblingTrack, sharedTrack, unrelatedTrack)
	exec(`WITH created AS (INSERT INTO local_recording(id,title) VALUES (?,'local') RETURNING id), fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,recording_id,position,primary_artist_id)
		VALUES (?,?,?,(SELECT id FROM created),0,NULL),(?,?,?,NULL,1,NULL),
		(?,?,?,(SELECT id FROM created),0,?),(?,?,?,NULL,1,NULL) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`,
		recording, main, release, mainTrack, sibling, release, siblingTrack,
		shared, otherRelease, sharedTrack, localArtist, unrelated, otherRelease, unrelatedTrack)

	providerRelease, providerTrack, providerRecording, canonicalRecording := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	releaseKey, recordingKey, canonicalRecordingKey := uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'provider')`,
		providerRelease, provider, releaseKey)
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'old'),(?,?,?,'canonical')`,
		providerRecording, provider, recordingKey, canonicalRecording, provider, canonicalRecordingKey)
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		VALUES (?,?,?,?,0,0,'1')`, providerTrack, provider, providerRelease, providerRecording)
	exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,
		medium,position,displayed_number,authority,fetch_order) VALUES (?,?,?,?,?,0,0,'1',3,1)`,
		source.ID, provider, providerTrack, providerRelease, providerRecording)
	exec(testpostgres.ManualBindingSQL("release", 1), provider, providerRelease, release)
	exec(testpostgres.ManualBindingSQL("track", 1), provider, providerTrack, mainTrack)

	providerArtist, releaseArtist, recordingArtist, embeddedArtist := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	artistKey, predecessorKey, recordingArtistKey, embeddedArtistKey := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name)
		VALUES (?,?,?,'canonical'),(?,?,?,'preceding release credit'),(?,?,?,'recording credit'),(?,?,?,'embedded credit')`,
		providerArtist, provider, artistKey, releaseArtist, provider, predecessorKey,
		recordingArtist, provider, recordingArtistKey, embeddedArtist, provider, embeddedArtistKey)
	exec(testpostgres.AliasSQL(`INSERT INTO musicbrainz_accepted_alias
		(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
		VALUES (?,'artist',?,?,?,?,?,1),(?,'recording',?,?,?,?,?,1)`),
		provider, predecessorKey, artistKey, artistKey, source.ID, source.ConfigurationIdentity,
		provider, recordingKey, canonicalRecordingKey, canonicalRecordingKey, source.ID, source.ConfigurationIdentity)
	exec(`INSERT INTO provider_source_release_artist_credit
		(provider_source_id,provider_id,release_id,position,artist_id,authority,fetch_order)
		VALUES (?,?,?,0,?,3,1)`, source.ID, provider, providerRelease, releaseArtist)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,fields,field_evidence,authority,fetch_order)
		VALUES (?,?,'recording',?,
			jsonb_build_object('artist-credit',jsonb_build_array(jsonb_build_object('artist',jsonb_build_object('id',?::text)))),
			'{"artist-credit":{}}',3,1)`, source.ID, provider, recordingKey, recordingArtistKey)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,fields,field_evidence,authority,fetch_order)
		VALUES (?,?,'release',?,jsonb_build_object('normalized_tracks',jsonb_build_array(jsonb_build_object(
			'medium',0,'position',0,'recording_provider_key',?::text,
			'recording',jsonb_build_object('artist-credit',jsonb_build_array(jsonb_build_object('artist',jsonb_build_object('id',?::text))))
		))), '{"normalized_tracks":{}}',3,1)`, source.ID, provider, releaseKey, recordingKey, embeddedArtistKey)

	localCredit := uuid.New()
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'credited')`, localCredit)
	exec(`INSERT INTO track_artist(track_id,position,artist_id) VALUES (?,0,?)`, siblingTrack, localCredit)
	exec(`INSERT INTO recording_artist(recording_id,position,artist_id) VALUES (?,0,?)`, recording, localCredit)

	for _, tt := range []struct {
		name, kind string
		provider   uuid.UUID
		local      []uuid.UUID
		entities   []uuid.UUID
		want       []uuid.UUID
	}{
		{name: "both old and new release owners", kind: "release", provider: provider,
			local: []uuid.UUID{otherRelease}, entities: []uuid.UUID{providerRelease}, want: []uuid.UUID{main, sibling, shared, unrelated}},
		{name: "provider track", kind: "track", provider: provider,
			entities: []uuid.UUID{providerTrack}, want: []uuid.UUID{main}},
		{name: "shared recording with empty recording binding", kind: "recording", provider: provider,
			local: []uuid.UUID{recording}, want: []uuid.UUID{main, shared}},
		{name: "provider recording predecessor", kind: "recording", provider: provider,
			entities: []uuid.UUID{canonicalRecording}, want: []uuid.UUID{main}},
		{name: "primaries and provider-only predecessor credits", kind: "artist", provider: provider,
			local: []uuid.UUID{localArtist}, entities: []uuid.UUID{providerArtist}, want: []uuid.UUID{main, sibling, shared}},
		{name: "provider-only recording credit affects only its position", kind: "artist", provider: provider,
			entities: []uuid.UUID{recordingArtist}, want: []uuid.UUID{main}},
		{name: "embedded recording credit affects only its position", kind: "artist", provider: provider,
			entities: []uuid.UUID{embeddedArtist}, want: []uuid.UUID{main}},
		{name: "local track and shared recording credits", kind: "artist", provider: provider,
			local: []uuid.UUID{localCredit}, want: []uuid.UUID{main, sibling, shared}},
		{name: "other provider does not inherit foreign dependencies", kind: "artist", provider: other,
			local: []uuid.UUID{localArtist}, entities: []uuid.UUID{providerArtist}, want: []uuid.UUID{shared}},
		{name: "no inputs", kind: "release", provider: provider},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// A read-only transaction rejects row-locking queries as well as writes.
			err := db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
				got, err := readPublicationBindingPositions(ctx, tx, tt.kind, tt.provider, tt.local, tt.entities)
				if err != nil {
					return err
				}
				slices.SortFunc(tt.want, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
				if !slices.Equal(got, tt.want) {
					t.Errorf("affected positions = %v, want %v", got, tt.want)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}

	// A predecessor is a dependency, but the publication reader still
	// requires the exact recording referenced by the accepted source track.
	exec(testpostgres.ManualBindingSQL("recording", 1), provider, canonicalRecording, recording)
	if err := NewSetupManagerRepository(db).SetMetadataEdition(ctx, release, uuid.Nil, providerRelease, provider); err != nil {
		t.Fatal(err)
	}
	var rows []catalogMatchRow
	if err := db.NewRaw(catalogMatchRowsSQL, provider, provider, source.ID, localProviderID, release).Scan(ctx, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].PositionID != main || rows[0].BoundMBKey != canonicalRecordingKey.String() || rows[0].RecordingBound {
		t.Fatalf("alias granted recording authority: %+v", rows)
	}
}

func TestLocalRecordingArtistBindingPositionsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	localArtist, releaseArtist, providerArtist := uuid.New(), uuid.New(), uuid.New()
	release, otherRelease, providerRelease := uuid.New(), uuid.New(), uuid.New()
	track, siblingTrack, providerTrack, providerSiblingTrack := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	position, sibling, otherPosition := uuid.New(), uuid.New(), uuid.New()
	recording, foreignRecording, foreignProvider := uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'binding owner'),(?,'release credit')`, localArtist, releaseArtist)
	exec(`WITH created AS (INSERT INTO local_release(id,title) VALUES (?,'exact'),(?,'other edition') RETURNING id)
		INSERT INTO release_artist(release_id,position,artist_id) SELECT id,0,?::uuid FROM created`, release, otherRelease, releaseArtist)
	exec(`INSERT INTO local_track(id,title) VALUES (?,'exact'),(?,'sibling')`, track, siblingTrack)
	exec(`WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0),(?,?,?,1),(?,?,?,0) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`,
		position, release, track, sibling, release, siblingTrack, otherPosition, otherRelease, track)
	exec(`INSERT INTO provider(id,code) VALUES (?,'other')`, foreignProvider)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'metadata-only artist')`,
		providerArtist, localProviderID, providerArtist.String())
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'edition')`,
		providerRelease, localProviderID, providerRelease.String())
	for _, row := range []struct{ id, provider uuid.UUID }{
		{id: recording, provider: localProviderID}, {id: foreignRecording, provider: foreignProvider},
	} {
		exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title,metadata)
			VALUES (?,?,?,'recording',jsonb_build_object('credits',jsonb_build_array(jsonb_build_object('artist_id',?::text))))`,
			row.id, row.provider, row.id.String(), providerArtist)
	}
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		VALUES (?,?,?,?,0,0,'1'),(?,?,?,?,0,1,'2')`,
		providerTrack, localProviderID, providerRelease, recording,
		providerSiblingTrack, localProviderID, providerRelease, foreignRecording)
	exec(testpostgres.ManualBindingSQL("release", 1), localProviderID, providerRelease, release)
	exec(testpostgres.ManualBindingSQL("track", 2), localProviderID, providerTrack, track, localProviderID, providerSiblingTrack, siblingTrack)

	assertPosition := func(t *testing.T, bound bool) {
		t.Helper()
		err := db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
			got, err := readPublicationBindingPositions(ctx, tx, "artist", localProviderID,
				[]uuid.UUID{localArtist}, []uuid.UUID{providerArtist})
			if err != nil {
				return err
			}
			if !slices.Equal(got, []uuid.UUID{position}) {
				t.Errorf("affected positions = %v, want only %v", got, position)
			}
			genres, err := readFirstPublicationLocalProviderGenres(ctx, tx, release, position, nil)
			if err != nil {
				return err
			}
			if genres == nil || len(genres.Artists) != 1 {
				t.Fatalf("want one artist in linked Local genres, got %+v", genres)
			}
			owner := genres.Artists[0].LocalArtistID
			if (owner != nil) != bound || (owner != nil && *owner != localArtist) {
				t.Errorf("linked owner = %v, want bound=%v to %v", owner, bound, localArtist)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	assertPosition(t, false)
	exec(testpostgres.ManualBindingSQL("artist", 1), localProviderID, providerArtist, localArtist)
	assertPosition(t, true)
	exec(`DELETE FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`, localProviderID, providerArtist)
	assertPosition(t, false)

	// The same Local track survives a recording move. Read its overrides
	// and recording credits through the actual joins on both sides.
	owner, target := uuid.New(), uuid.New()
	exec(`INSERT INTO local_recording(id,title) VALUES (?,'Owner');
		UPDATE release_track SET recording_id=? WHERE id=?;
		UPDATE provider_release_track SET metadata='{"title_override":"Position","duration_override_ms":123}' WHERE id=?;
		INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Target')`,
		owner, owner, position, providerTrack, target, localProviderID, target.String())
	exec(testpostgres.ManualBindingSQL("recording", 1), localProviderID, recording, owner)
	if err := db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		choice := metadataEdition{Code: "local", ProviderID: localProviderID, ProviderReleaseID: providerRelease, ProviderTrackID: providerTrack}
		for _, bound := range []bool{true, false} {
			if !bound {
				choice.binding = &recordingBindingView{providerID: localProviderID, localID: owner, entityID: target}
			}
			facts, err := readFirstPublicationLocalProviderFacts(ctx, tx, release, position, choice)
			if err != nil {
				return err
			}
			genres, err := readFirstPublicationLocalProviderGenres(ctx, tx, release, position, facts, choice)
			if err != nil {
				return err
			}
			if facts.RecordingBound != bound || facts.TrackTitle != "Position" || facts.TrackLengthMS == nil || *facts.TrackLengthMS != 123 ||
				facts.PairRecording == nil || facts.PairRecording.ID != recording || genres == nil ||
				(facts.RecordingTitle != "") != bound || (len(facts.PositionCredits) != 0) != bound || (len(genres.Artists) != 0) != bound {
				t.Errorf("Local fallback bound=%v: %+v, genres %+v", bound, facts, genres)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRequestPublicationBindingChangesPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	release, track, otherTrack, position, already := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	artist := uuid.New()
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, artist)
	exec(`WITH created AS (INSERT INTO local_release(id,title) VALUES (?,'release') RETURNING id)
		INSERT INTO release_artist(release_id,position,artist_id) SELECT id,0,?::uuid FROM created`, release, artist)
	exec(`INSERT INTO local_track(id,title) VALUES (?,'track'),(?,'already requested')`, track, otherTrack)
	exec(`WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0),(?,?,?,1) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`,
		position, release, track, already, release, otherTrack)

	injected := errors.New("roll back binding change")
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := requestPublicationBindingChanges(ctx, tx, []uuid.UUID{position}, nil); err != nil {
			return err
		}
		return injected
	}); !errors.Is(err, injected) {
		t.Fatalf("rolled-back request: %v", err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := requestPublicationBindingChanges(ctx, tx, []uuid.UUID{position, already, position}, []uuid.UUID{already}); err != nil {
			return err
		}
		return requestPublicationBindingChanges(ctx, tx, []uuid.UUID{position}, []uuid.UUID{position})
	}); err != nil {
		t.Fatal(err)
	}
	var generation int64
	var pending bool
	if err := db.NewRaw(`SELECT r.requested_generation,r.requires_current FROM publication_reconciliation_request r
		JOIN publication_namespace_state s ON s.output_epoch=r.output_epoch AND s.singleton
		JOIN publication_reconciliation_dirty_scope d ON (d.output_epoch,d.position_id,d.generation)=(r.output_epoch,r.position_id,r.requested_generation)
		WHERE r.position_id=? AND d.scope='binding_change'`, position).Scan(ctx, &generation, &pending); err != nil {
		t.Fatal(err)
	}
	if generation != 1 || !pending {
		t.Errorf("generation = %d, requires CURRENT = %v; want 1, true", generation, pending)
	}
	var excluded int
	if err := db.NewRaw(`SELECT count(*) FROM publication_reconciliation_request WHERE position_id=?`, already).Scan(ctx, &excluded); err != nil {
		t.Fatal(err)
	}
	if excluded != 0 {
		t.Errorf("already-requested position received %d new requests", excluded)
	}
}
