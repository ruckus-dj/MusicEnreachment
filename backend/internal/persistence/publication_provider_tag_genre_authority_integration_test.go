//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationProviderTagRecordingArtistGenreAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := preparePendingGraphFixture(t)
	assertAcceptedRefreshWakesPendingGraph(t, ctx, fixture)
	artists, recordingID := seedProviderTagGenreAuthority(t, ctx, fixture)
	artistMetadata := `{"disambiguation":"local identity","local_metadata":{"version":1,"scope":"artist","desired":{"sort_name":{"state":"value","value":"Artist, Local","authority":"manual","provenance":{"kind":"manual"}}}}}`
	if _, err := fixture.f.db.NewRaw(`UPDATE local_artist SET metadata=?::jsonb,metadata_revision=metadata_revision+1 WHERE id=?`, artistMetadata, artists[0]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.f.db.NewRaw(`UPDATE provider_artist SET metadata='{"disambiguation":"provider identity"}'::jsonb WHERE id=(SELECT provider_artist_id FROM provider_local_artist WHERE provider_id=? AND local_artist_id=?)`, fixture.source.ProviderID, artists[0]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	providerContext := readProviderGenreAuthorityContext(t, ctx, fixture)
	const artistKey = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	if len(providerContext.ArtistFacts) != 1 || providerContext.ArtistFacts[0].Name != "local artist" || localArtistSortName(providerContext.ArtistFacts, artistKey) != "Artist, Local" {
		t.Fatalf("bound provider artist facts = %+v, want local artist name and sort metadata", providerContext.ArtistFacts)
	}
	disambiguation, present, err := providerArtistMetadataString(providerContext.ArtistFacts, artistKey, "disambiguation")
	if err != nil || !present || disambiguation != "provider identity" {
		t.Fatalf("provider artist metadata fallback = %q, present %v, error %v", disambiguation, present, err)
	}
	var trackID uuid.UUID
	if err := fixture.f.db.NewRaw(`SELECT track_id FROM release_track WHERE id=?`, fixture.position).Scan(ctx, &trackID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.f.db.NewRaw(`INSERT INTO track_artist(track_id,position,artist_id,name,name_join_phrase) VALUES(?,0,?,'credit','')`, trackID, artists[0]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := fixture.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		credits, err := firstPublicationEditionCredits(ctx, tx, "track_artist", "track_id", trackID, "musicbrainz")
		if err != nil {
			return err
		}
		if len(credits) != 1 || credits[0].ArtistName != "local artist" || credits[0].SortName != "Artist, Local" || credits[0].MetadataRevision <= 0 || credits[0].Disambiguation != "local identity" {
			return errors.New("first publication credit omitted bound local name, sort, revision, or disambiguation")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name       string
		metadata   string
		wantGenres []string
	}{
		{
			name:       "manual value overrides provider genres",
			metadata:   genreArtistMetadata(`{"state":"value","value":[{"id":"00000000-0000-4000-8000-000000000002","source_name":"manual","name":"Manual"}],"authority":"manual","provenance":{"kind":"manual"}}`),
			wantGenres: []string{"Manual"},
		},
		{
			name:       "explicit empty clears current genre",
			metadata:   genreArtistMetadata(`{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}}`),
			wantGenres: []string{},
		},
		{
			name:       "absent falls back to accepted provider genre",
			metadata:   genreArtistMetadata(`{"state":"absent","authority":"manual","provenance":{"kind":"manual"}}`),
			wantGenres: []string{"Provider Artist"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := fixture.f.db.NewRaw(`UPDATE local_artist SET metadata=?::jsonb, metadata_revision=metadata_revision+1 WHERE id=?`, test.metadata, artists[0]).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			snapshot := readProviderGenreAuthorityContext(t, ctx, fixture)
			if !snapshot.RecordingBound || len(snapshot.GenreArtists) != 2 {
				t.Fatalf("recording artist snapshot: recording bound %v, artists %d", snapshot.RecordingBound, len(snapshot.GenreArtists))
			}
			input := providerGenreAuthorityInput(t, snapshot)
			if err := validateProviderGenreAuthorityInput(ctx, fixture, input); err != nil {
				t.Fatalf("validate accepted provider authority baseline: %v", err)
			}
			got := input.DesiredTags["GENRE"]
			if !reflect.DeepEqual(got, test.wantGenres) {
				t.Fatalf("projected genre = %#v, want %#v", got, test.wantGenres)
			}
		})
	}

	// An explicit empty on one artist must not suppress a nonempty genre from
	// another recording artist.
	if _, err := fixture.f.db.NewRaw(`UPDATE local_artist SET metadata=?::jsonb, metadata_revision=metadata_revision+1 WHERE id=?`, genreArtistMetadata(`{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}}`), artists[0]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.f.db.NewRaw(`UPDATE local_artist SET metadata=?::jsonb, metadata_revision=metadata_revision+1 WHERE id=?`, genreArtistMetadata(`{"state":"value","value":[{"id":"00000000-0000-4000-8000-000000000003","source_name":"other","name":"Other"}],"authority":"manual","provenance":{"kind":"manual"}}`), artists[1]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	mixed := providerGenreAuthorityInput(t, readProviderGenreAuthorityContext(t, ctx, fixture))
	if !reflect.DeepEqual(mixed.DesiredTags["GENRE"], []string{"Other"}) {
		t.Fatalf("mixed artist genre result = %#v, want [Other]", mixed.DesiredTags["GENRE"])
	}

	// Capture a valid contract, then prove both a local metadata revision/content
	// change and a credit-order change invalidate its provider authority.
	if _, err := fixture.f.db.NewRaw(`UPDATE local_artist SET metadata='{}'::jsonb, metadata_revision=metadata_revision+1 WHERE id=?`, artists[1]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	captured := providerGenreAuthorityInput(t, readProviderGenreAuthorityContext(t, ctx, fixture))
	if err := validateProviderGenreAuthorityInput(ctx, fixture, captured); err != nil {
		t.Fatalf("valid artist authority baseline rejected: %v", err)
	}
	if _, err := fixture.f.db.NewRaw(`UPDATE local_artist SET metadata=?::jsonb, metadata_revision=metadata_revision+1 WHERE id=?`, genreArtistMetadata(`{"state":"value","value":[{"id":"00000000-0000-4000-8000-000000000004","source_name":"changed","name":"Changed"}],"authority":"manual","provenance":{"kind":"manual"}}`), artists[0]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := validateProviderGenreAuthorityInput(ctx, fixture, captured); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("changed artist metadata authority error = %v, want admission conflict", err)
	}

	captured = providerGenreAuthorityInput(t, readProviderGenreAuthorityContext(t, ctx, fixture))
	if err := validateProviderGenreAuthorityInput(ctx, fixture, captured); err != nil {
		t.Fatalf("refreshed artist authority baseline rejected: %v", err)
	}
	if _, err := fixture.f.db.NewRaw(`DELETE FROM recording_artist WHERE recording_id=?`, recordingID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.f.db.NewRaw(`INSERT INTO recording_artist(recording_id,position,artist_id,name) VALUES (?,0,?,'credit'), (?,1,?,'credit')`, recordingID, artists[1], recordingID, artists[0]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := validateProviderGenreAuthorityInput(ctx, fixture, captured); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("changed artist credit order authority error = %v, want admission conflict", err)
	}
	if _, err := fixture.f.db.NewRaw(`DELETE FROM provider_local_artist WHERE provider_id=? AND local_artist_id=?`, fixture.source.ProviderID, artists[0]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	withoutArtistBinding := readProviderGenreAuthorityContext(t, ctx, fixture)
	if len(withoutArtistBinding.ArtistFacts) != 0 {
		t.Fatalf("provider artist facts without a local binding = %+v, want none", withoutArtistBinding.ArtistFacts)
	}
}

func TestReadFirstPublicationProviderGenresUsesCurrentSourceAndBindingsPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := preparePendingGraphFixture(t)
	assertAcceptedRefreshWakesPendingGraph(t, ctx, fixture)
	for name, value := range map[string]string{
		"musicbrainz_mode":            "custom",
		"musicbrainz_base_url":        pendingGraphMusicBrainzWebsite,
		"musicbrainz_config_identity": pendingGraphTestIdentity,
	} {
		if _, err := fixture.f.db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value) VALUES(?,?) ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, name, value).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}

	var snapshot *PublicationProviderTagContext
	if err := fixture.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		snapshot, err = readFirstPublicationProviderGenres(ctx, tx, fixture.release, fixture.position)
		return err
	}); err != nil {
		t.Fatalf("read first-publication genres with real provider bindings: %v", err)
	}
	if snapshot == nil || snapshot.Source.ID != fixture.source.ID || snapshot.Position.ID == uuid.Nil {
		t.Fatalf("bound first-publication provider context = %+v", snapshot)
	}

	// A stored accepted release disambiguation contributes to ALBUM; it is
	// never projected as an ALBUMVERSION override.
	if _, err := fixture.f.db.NewRaw(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{disambiguation}','"Deluxe Edition"'::jsonb,true), field_evidence=field_evidence || '{"disambiguation":{"authority":4,"fetch_order":2}}'::jsonb WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source.ID, fixture.releaseKey).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	assertFirstPublicationProviderAlbum(t, ctx, fixture, fixture.release, []string{"Refreshed provider release (Deluxe Edition)"})
	// An empty stored value leaves ALBUM unchanged.
	if _, err := fixture.f.db.NewRaw(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{disambiguation}','""'::jsonb,true) WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source.ID, fixture.releaseKey).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	assertFirstPublicationProviderAlbum(t, ctx, fixture, fixture.release, []string{"Refreshed provider release"})
	// Without stored evidence the value is not accepted even when it remains.
	if _, err := fixture.f.db.NewRaw(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{disambiguation}','"Deluxe Edition"'::jsonb,true), field_evidence=field_evidence-'disambiguation' WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source.ID, fixture.releaseKey).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	assertFirstPublicationProviderAlbum(t, ctx, fixture, fixture.release, []string{"Refreshed provider release"})
	// A release without an accepted provider binding keeps the base title too.
	assertFirstPublicationProviderAlbum(t, ctx, fixture, uuid.New(), []string{"Release"})

	assertRefreshedRecordingGenreAuthority(t, fixture)

	if _, err := fixture.f.db.NewRaw(`DELETE FROM provider_local_track WHERE provider_id=? AND local_track_id=(SELECT track_id FROM release_track WHERE id=?)`, fixture.source.ProviderID, fixture.position).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot = nil
	if err := fixture.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		snapshot, err = readFirstPublicationProviderGenres(ctx, tx, fixture.release, fixture.position)
		return err
	}); err != nil {
		t.Fatalf("read first-publication genres without a current provider track binding: %v", err)
	}
	if snapshot != nil {
		t.Fatalf("provider context without a current binding = %+v, want nil", snapshot)
	}
}

func assertRefreshedRecordingGenreAuthority(t *testing.T, fixture pendingGraphFixture) {
	t.Helper()
	ctx := t.Context()
	db := fixture.f.db
	seedProviderTagGenreAuthority(t, ctx, fixture)
	// B is bound before the accepted recording switches from A to B.
	now := time.Now().UTC().Truncate(time.Microsecond)
	accept := func(key string, payload json.RawMessage, graph ProviderGraph) {
		t.Helper()
		ticket, err := fixture.cache.BeginRefresh(ctx, fixture.source.ID, key, pendingGraphTestIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if err := fixture.cache.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: now, Payload: payload, Graph: graph,
		}); err != nil {
			t.Fatal(err)
		}
	}
	key := uuid.NewString()
	artist := ProviderArtist{ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:artist:"+key)), ProviderKey: key, Name: "B"}
	acceptGenre := func(name string) {
		t.Helper()
		raw := json.RawMessage(`{"id":"` + key + `","name":"B","sort-name":"B","genres":[{"id":"00000000-0000-4000-8000-000000000002","name":"` + name + `"}]}`)
		artist.RawSource = raw
		accept("artist-lookup:"+key, raw, ProviderGraph{Artists: []ProviderArtist{artist}, Entities: []ProviderSourceEntity{{
			Kind: "artist", ProviderKey: key, Name: "B", Fields: raw, RawSource: raw, Authority: 3, Complete: true,
			FieldEvidence: map[string]catalogdb.FieldEvidence{"genres": {Authority: 3}, "name": {Authority: 3}},
		}}})
	}
	acceptGenre("new genre")
	owner := uuid.New()
	manual := genreArtistMetadata(`{"state":"value","value":[{"id":"00000000-0000-4000-8000-000000000003","source_name":"manual","name":"Manual"}],"authority":"manual","provenance":{"kind":"manual"}}`)
	if _, err := db.ExecContext(ctx, `INSERT INTO local_artist(id,name,metadata) VALUES (?, 'B', ?::jsonb)`, owner, manual); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, testpostgres.ManualBindingSQL("artist", 1), fixture.source.ProviderID, artist.ID, owner); err != nil {
		t.Fatal(err)
	}
	// Changing the recording credit also requires confirmation against CURRENT.
	if _, err := db.ExecContext(ctx, `INSERT INTO media_metadata_result(id,winning_result_id,source_sha256,observed_tags,provenance,observed_at)
		SELECT ?,?,source_sha256,'{"ARTIST":["B"]}','{}',now() FROM track_publication WHERE position_id=?`,
		uuid.New(), uuid.New(), fixture.position); err != nil {
		t.Fatal(err)
	}
	scored := 0
	fixture.cache.SetPublicationMatchingScorer(func(_ IncomingGroupingCapture, provider PublicationProviderTagContext) (*float64, error) {
		scored++
		if credits := provider.Position.ScoringCredits; len(credits) != 1 || credits[0].DisplayName() != "B" {
			t.Fatalf("refreshed recording credits = %+v", credits)
		}
		return new(1.0), nil
	})
	recording := pendingGraphAuthorityGraph(t).Recordings[0]
	raw := json.RawMessage(`{"id":"` + recording.ProviderKey + `","title":"Recording","artist-credit":[{"name":"B","artist":{"id":"` + key + `","name":"B"}}],"releases":[]}`)
	recording.Title, recording.RawSource = "Recording", raw
	accept("recording-lookup:"+recording.ProviderKey, raw, ProviderGraph{Recordings: []ProviderRecording{recording}, Entities: []ProviderSourceEntity{{
		Kind: "recording", ProviderKey: recording.ProviderKey, Name: "Recording", Fields: raw, RawSource: raw, Authority: 3, Complete: true,
		FieldEvidence: map[string]catalogdb.FieldEvidence{DirectRecordingLookupEvidence: {Authority: 3}, "artist-credit": {Authority: 3}},
	}}})
	if scored != 1 {
		t.Fatalf("recording comparisons = %d", scored)
	}
	// The refresh must use B's existing edit while computing the persisted delta.
	var genre string
	if err := db.NewRaw(`SELECT provider_delta->'after_tags'->'GENRE'->>0 FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=?`, fixture.guard.OutputEpoch, fixture.position,
		musicbrainzMetadataReconciliationScope).Scan(ctx, &genre); err != nil || genre != "Manual" {
		t.Fatalf("refreshed artist genre = %q, want Manual: %v", genre, err)
	}
	clear := genreArtistMetadata(`{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}}`)
	if _, err := db.ExecContext(ctx, `UPDATE local_artist SET metadata=?::jsonb, metadata_revision=metadata_revision+1 WHERE id=?`, clear, owner); err != nil {
		t.Fatal(err)
	}
	first := func() LibraryFirstPublicationContext {
		t.Helper()
		result := LibraryFirstPublicationContext{MetadataEdition: "musicbrainz", ArtistMetadataRevisions: make(map[string]int64)}
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return resolveFirstPublicationGenres(ctx, tx, &result, fixture.release, fixture.position)
		}); err != nil {
			t.Fatal(err)
		}
		if result.ResolvedOptionalFields["genre"].Field.State != librarymetadata.StateExplicitEmpty {
			t.Fatalf("first publication ignored B's clear: %v", result.ProviderGenres)
		}
		return result
	}
	before := first()
	snapshot := readProviderGenreAuthorityContext(t, ctx, fixture)
	input := providerGenreAuthorityInput(t, snapshot)
	provider := input.ProviderTags
	if !reflect.DeepEqual(provider.Patch["GENRE"], []string{}) {
		t.Fatalf("expected GENRE clear, got %v", provider.Patch)
	}
	provider.Patch = map[string][]string{"GENRE": {}}
	var err error
	input.DesiredTags, err = publication.ApplyProviderTagPatch(provider.Current.Tags, provider.Patch, provider.ProtectedKeys)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := snapshot.RefreshGenreArtistDigest(provider.Patch)
	if err != nil {
		t.Fatal(err)
	}
	provider.Refresh = &PublicationProviderTagRefresh{
		ReleaseKey: snapshot.Release.ProviderKey, TrackKey: snapshot.Position.ID.String(),
		TargetRelativePath: input.Rewrite.RelativePath, DeltaDigest: snapshot.Digest, GenreArtistDigest: digest,
	}
	if err := validateProviderGenreAuthorityInput(ctx, fixture, input); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE local_artist SET metadata_revision=metadata_revision+1 WHERE id=?`, owner); err != nil {
		t.Fatal(err)
	}
	after := first()
	if before.GenreArtistDigest == after.GenreArtistDigest || after.ArtistMetadataRevisions[owner.String()] != before.ArtistMetadataRevisions[owner.String()]+1 {
		t.Fatal("first publication missed B's revision")
	}
	if err := validateProviderGenreAuthorityInput(ctx, fixture, input); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("stale GENRE refresh accepted: %v", err)
	}

	// With the override removed, only B's genre changes. A second CURRENT
	// has no dependency on B and must not receive a reconciliation request.
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(`UPDATE local_artist SET metadata=metadata-'local_metadata',metadata_revision=metadata_revision+1 WHERE id=?`, owner)
	other, otherAlbum := uuid.New(), seedReleaseCoverRelease(t, db, ctx)
	exec(`INSERT INTO release_medium(release_id,medium) VALUES (?,1)`, otherAlbum)
	exec(`WITH track AS (INSERT INTO local_track(id) VALUES (gen_random_uuid()) RETURNING id)
		INSERT INTO release_track(id,release_id,track_id,medium,position) SELECT ?,?,id,1,1 FROM track`,
		other, otherAlbum)
	seedBindingReconciliationCurrent(t, fixture.repo, fixture.guard.OutputEpoch, other, uuid.New())
	const revisions = `SELECT jsonb_object_agg(entity_kind,content_revision) FROM provider_source_entity
		WHERE provider_source_id=? AND entity_kind IN ('release','recording')`
	var generation int64
	var unchanged string
	if err := db.NewRaw(`SELECT requested_generation,(`+revisions+`)::text FROM publication_reconciliation_request
		WHERE output_epoch=? AND position_id=?`, fixture.source.ID, fixture.guard.OutputEpoch, fixture.position).Scan(ctx, &generation, &unchanged); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		now = now.Add(time.Hour)
		acceptGenre("jazz")
		var ok bool
		err := db.NewRaw(`SELECT r.requested_generation=? AND d.provider_delta#>'{after_tags,GENRE}'='["Jazz"]'::jsonb
			AND (`+revisions+`)=?::jsonb
			AND NOT EXISTS (SELECT FROM publication_reconciliation_request WHERE output_epoch=r.output_epoch AND position_id=?)
			AND EXISTS (SELECT FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='artist'
				AND provider_key=? AND last_successful_check_at=?)
			FROM publication_reconciliation_request r JOIN publication_reconciliation_dirty_scope d USING (output_epoch,position_id)
			WHERE r.output_epoch=? AND r.position_id=? AND d.scope=?`, generation+1, fixture.source.ID, unchanged, other, fixture.source.ID, key, now,
			fixture.guard.OutputEpoch, fixture.position, musicbrainzMetadataReconciliationScope).Scan(ctx, &ok)
		if err != nil || !ok || scored != 1 {
			t.Fatalf("artist-only refresh at %v: targeted Jazz update=%v comparisons=%d err=%v", now, ok, scored, err)
		}
	}
}

func assertFirstPublicationProviderAlbum(t *testing.T, ctx context.Context, fixture pendingGraphFixture, releaseID uuid.UUID, want []string) {
	t.Helper()
	result := &LibraryFirstPublicationContext{Tags: publication.TagProjectionInput{
		Release: publication.ReleaseTags{
			Title:   "Release",
			Artist:  []librarymetadata.ArtistCredit{{ArtistName: "Artist", CreditName: "Artist"}},
			Desired: &librarymetadata.Envelope{Version: 1, Scope: librarymetadata.ScopeRelease, Desired: map[string]librarymetadata.FieldValue{}},
		},
		Position: publication.PositionTags{
			Title:  "Track",
			Artist: []librarymetadata.ArtistCredit{{ArtistName: "Artist", CreditName: "Artist"}},
		},
	}}
	if err := fixture.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		choice, err := readMetadataEdition(ctx, tx, releaseID, uuid.Nil)
		if err != nil {
			return err
		}
		return readFirstPublicationProviderRelease(ctx, tx, releaseID, uuid.Nil, 0, 0, nil, result, choice)
	}); err != nil {
		t.Fatalf("read first publication provider release: %v", err)
	}
	if result.providerFacts.ReleaseTitle != "" {
		result.Tags.Release.Title = result.providerFacts.ReleaseTitle
	}
	projection, err := publication.ProjectTags(result.Tags)
	if err != nil {
		t.Fatalf("project first publication provider tags: %v", err)
	}
	if !reflect.DeepEqual(projection.Tags["ALBUM"], want) {
		t.Fatalf("projected album = %#v, want %#v", projection.Tags["ALBUM"], want)
	}
	if version, present := projection.Tags["ALBUMVERSION"]; present {
		t.Fatalf("provider release disambiguation leaked into ALBUMVERSION: %#v", version)
	}
}

func seedProviderTagGenreAuthority(t *testing.T, ctx context.Context, fixture pendingGraphFixture) ([2]uuid.UUID, uuid.UUID) {
	t.Helper()
	const artistKey = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const recordingKey = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	artists := [2]uuid.UUID{uuid.New(), uuid.New()}
	recordingID := uuid.New()
	var providerRecordingID uuid.UUID
	if err := fixture.f.db.NewRaw(`SELECT id FROM provider_recording WHERE provider_id=? AND provider_key=?`, fixture.source.ProviderID, recordingKey).Scan(ctx, &providerRecordingID); err != nil {
		t.Fatal(err)
	}
	if err := fixture.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO local_recording(id,title) VALUES (?,'recording')`, recordingID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(testpostgres.ManualBindingSQL("recording", 1), fixture.source.ProviderID, providerRecordingID, recordingID).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`UPDATE release_track SET recording_id=? WHERE id=?`, recordingID, fixture.position).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for index, artistID := range artists {
		if _, err := fixture.f.db.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?,?)`, artistID, "local artist").Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.f.db.NewRaw(`INSERT INTO recording_artist(recording_id,position,artist_id,name) VALUES (?,?,?,?)`, recordingID, index, artistID, "credit").Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var providerArtistID uuid.UUID
	if err := fixture.f.db.NewRaw(`SELECT id FROM provider_artist WHERE provider_id=? AND provider_key=?`, fixture.source.ProviderID, artistKey).Scan(ctx, &providerArtistID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.f.db.NewRaw(testpostgres.ManualBindingSQL("artist", 1), fixture.source.ProviderID, providerArtistID, artists[0]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	artistFields := `[{"id":"00000000-0000-4000-8000-000000000001","name":"Provider Artist"}]`
	if _, err := fixture.f.db.NewRaw(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{genres}',?::jsonb,true), field_evidence=field_evidence || '{"genres":{"authority":3}}'::jsonb WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, artistFields, fixture.source.ID, artistKey).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	credits := `[{"name":"Artist","joinphrase":"","artist":{"id":"` + artistKey + `"}}]`
	recordingFields := `{"artist-credit":` + credits + `}`
	recordingEvidence := `{"artist-credit":{"authority":3},"__direct_recording_lookup":{"authority":3,"fetch_order":2}}`
	// Strict provider scoping writes recording source entities only from a direct
	// recording lookup. Release/search refresh no longer materializes this row, so
	// the fixture must create and mark the projection itself.
	if _, err := fixture.f.db.NewRaw(`INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,raw_source,authority,complete,fetch_order)
		VALUES (?,?,'recording',?,'Recording',?::jsonb,?::jsonb,'{}'::jsonb,3,true,2)
		ON CONFLICT (provider_source_id,entity_kind,provider_key) DO UPDATE SET
			name=EXCLUDED.name,fields=EXCLUDED.fields,field_evidence=EXCLUDED.field_evidence,complete=true`,
		fixture.source.ID, fixture.source.ProviderID, recordingKey, recordingFields, recordingEvidence).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	return artists, recordingID
}

func readProviderGenreAuthorityContext(t *testing.T, ctx context.Context, fixture pendingGraphFixture) *PublicationProviderTagContext {
	t.Helper()
	var snapshot *PublicationProviderTagContext
	if err := fixture.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return readPublicationProviderTagContextForPositionTx(ctx, tx, fixture.release, fixture.position, fixture.source.Endpoint, pendingGraphTestIdentity, &snapshot)
	}); err != nil {
		t.Fatal(err)
	}
	if snapshot == nil {
		t.Fatal("provider genre context is missing")
	}
	return snapshot
}

func providerGenreAuthorityInput(t *testing.T, snapshot *PublicationProviderTagContext) PublicationInputs {
	t.Helper()
	input := publicationProviderTagFixture(t)
	input.ProviderTags.Current.Tags["GENRE"] = []string{"Current Genre"}
	patch, err := BuildPublicationProviderCanonicalTagPatch(*snapshot)
	if err != nil {
		t.Fatal(err)
	}
	protection, err := BuildPublicationProviderTagProtection(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	input.ProviderTags.ProviderSourceID = snapshot.Source.ID
	input.ProviderTags.Endpoint = snapshot.Source.Endpoint
	input.ProviderTags.ConfigurationIdentity = snapshot.Source.ConfigurationIdentity
	input.ProviderTags.AuthorityRevision = snapshot.Digest
	input.ProviderTags.Patch = patch
	input.ProviderTags.ProtectedKeys = protection.Keys
	input.DesiredTags, err = publication.ApplyProviderTagPatch(input.ProviderTags.Current.Tags, patch, protection.Keys)
	if err != nil {
		t.Fatal(err)
	}
	if err := input.Validate(); err != nil {
		t.Fatalf("validate provider genre contract: %v", err)
	}
	return input
}

func validateProviderGenreAuthorityInput(ctx context.Context, fixture pendingGraphFixture, input PublicationInputs) error {
	return fixture.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return checkPublicationProviderTagAuthority(ctx, tx, fixture.release, fixture.position, input)
	})
}

func genreArtistMetadata(field string) string {
	return `{"local_metadata":{"version":1,"scope":"artist","desired":{"genre":` + field + `}}}`
}
