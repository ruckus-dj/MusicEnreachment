//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCollectionFoundationLinksCreditsAndTrackSourcesWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()

	artist := uuid.New()
	localTrack := uuid.New()
	providerA, providerB := uuid.New(), uuid.New()
	providerArtistA, providerArtistB := uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?, 'Artist')`, artist); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?, 'Track')`, localTrack); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO track_artist(track_id,position,artist_id) VALUES (?,0,?),(?,1,?)`, localTrack, artist, localTrack, artist); err != nil {
		t.Fatalf("insert repeated ordered credits: %v", err)
	}
	for index, id := range []uuid.UUID{providerA, providerB} {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider(id,code) VALUES (?,?)`, id, []string{"provider-a", "provider-b"}[index]); err != nil {
			t.Fatal(err)
		}
	}
	for index, item := range []struct{ provider, artist uuid.UUID }{{providerA, providerArtistA}, {providerB, providerArtistB}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,?)`, item.artist, item.provider, []string{"a", "b"}[index], "Artist"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, testpostgres.ManualBindingSQL("artist", 1), item.provider, item.artist, artist); err != nil {
			t.Fatalf("map provider artist within provider: %v", err)
		}
	}
	if _, err := db.ExecContext(ctx, testpostgres.BindingSQL("artist", `VALUES (?,? ,?,'manual',NULL)`), providerA, providerArtistB, artist); err == nil {
		t.Fatal("provider identity link accepted another provider's artist ID")
	}
	origin := "matching"
	repository := newCollectionTestRepository(db)
	if err := repository.upsertProviderIdentityLink(ctx, "artist", collectionTestProviderIdentityLink{
		ProviderID: providerA, ProviderEntityID: providerArtistA, LocalEntityID: artist,
		Method: "automatic", DecisionOrigin: &origin,
	}); err == nil {
		t.Fatal("automatic provider mapping replaced manual mapping")
	}
	var credits int
	if err := db.NewRaw(`SELECT count(*) FROM track_artist WHERE track_id=? AND artist_id=?`, localTrack, artist).Scan(ctx, &credits); err != nil || credits != 2 {
		t.Fatalf("repeated ordered credits = %d, %v; want 2", credits, err)
	}

	variantWithoutProbe, secondVariant := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))), domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	// A decision can reference a variant without a probe.
	if _, err := db.ExecContext(ctx, `INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,123,now(),'SHA-256')`, variantWithoutProbe); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm,sha256_applied_operation_id) VALUES (?,123,now(),'SHA-256',?)`, secondVariant, uuid.New()); err != nil {
		t.Fatalf("insert SHA-enabled media variant: %v", err)
	}
	if err := repository.upsertTrackSourceDecision(ctx, collectionTestTrackSourceDecision{
		TrackID: localTrack, MediaVariantID: variantWithoutProbe, Method: "manual", Compatible: true,
		Metadata: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("associate variant without probe: %v", err)
	}
	secondTrack := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'Second track')`, secondTrack); err != nil {
		t.Fatal(err)
	}
	if err := repository.upsertTrackSourceDecision(ctx, collectionTestTrackSourceDecision{
		TrackID: secondTrack, MediaVariantID: variantWithoutProbe, Method: "manual", Compatible: true,
		Metadata: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("associate one variant to multiple tracks: %v", err)
	}
	if err := repository.upsertTrackSourceDecision(ctx, collectionTestTrackSourceDecision{
		TrackID: localTrack, MediaVariantID: variantWithoutProbe, Method: "automatic", DecisionOrigin: &origin,
		Selected: true, Compatible: true, Metadata: json.RawMessage(`{}`),
	}); err == nil {
		t.Fatal("automatic update replaced manual decision")
	}
	if err := repository.removeTrackSourceDecision(ctx, localTrack, variantWithoutProbe, "automatic"); err == nil {
		t.Fatal("automatic removal deleted manual decision")
	}
	if err := repository.upsertTrackSourceDecision(ctx, collectionTestTrackSourceDecision{
		TrackID: localTrack, MediaVariantID: secondVariant, Method: "manual", Compatible: true,
		Metadata: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("associate SHA-enabled variant: %v", err)
	}
	var selected int
	if err := db.NewRaw(`SELECT count(*) FROM track_source WHERE track_id=? AND selected`, localTrack).Scan(ctx, &selected); err != nil || selected != 0 {
		t.Fatalf("new associations selected by default = %d, %v; want none", selected, err)
	}
	if err := repository.upsertTrackSourceDecision(ctx, collectionTestTrackSourceDecision{
		TrackID: localTrack, MediaVariantID: secondVariant, Method: "manual", Selected: true, Compatible: true,
		Metadata: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := repository.upsertTrackSourceDecision(ctx, collectionTestTrackSourceDecision{
		TrackID: localTrack, MediaVariantID: variantWithoutProbe, Method: "manual", Selected: true, Compatible: true,
		Metadata: json.RawMessage(`{}`),
	}); err == nil {
		t.Fatal("multiple selected sources for one track succeeded")
	}
	if err := db.NewRaw(`SELECT count(*) FROM track_source WHERE track_id=? AND selected`, localTrack).Scan(ctx, &selected); err != nil || selected != 1 {
		t.Fatalf("selected source after failed replacement = %d, %v; want prior selection retained", selected, err)
	}
}

type collectionProviderFixtures struct {
	manualProvider    uuid.UUID
	automaticProvider uuid.UUID

	localArtistFirst, localArtistSecond       uuid.UUID
	localReleaseFirst, localReleaseSecond     uuid.UUID
	localRecordingFirst, localRecordingSecond uuid.UUID
	localTrackFirst, localTrackSecond         uuid.UUID

	manualArtist, manualRelease, manualRecording, manualTrack             uuid.UUID
	automaticArtist, automaticRelease, automaticRecording, automaticTrack uuid.UUID

	mediaVariant domain.MediaVariantID
}

// seedCollectionProviderFixtures materializes one provider entity of every
// supported kind for two providers, plus two local rows of every local kind.
// Manual decisions use manualProvider; automatic decisions use
// automaticProvider, so local rows may be reused without tripping the
// per-provider local uniqueness constraint.
func seedCollectionProviderFixtures(t *testing.T, db *bun.DB) collectionProviderFixtures {
	t.Helper()
	ctx := context.Background()
	fixtures := collectionProviderFixtures{
		manualProvider:       uuid.New(),
		automaticProvider:    uuid.New(),
		localArtistFirst:     uuid.New(),
		localArtistSecond:    uuid.New(),
		localReleaseFirst:    uuid.New(),
		localReleaseSecond:   uuid.New(),
		localRecordingFirst:  uuid.New(),
		localRecordingSecond: uuid.New(),
		localTrackFirst:      uuid.New(),
		localTrackSecond:     uuid.New(),
		manualArtist:         uuid.New(),
		manualRelease:        uuid.New(),
		manualRecording:      uuid.New(),
		manualTrack:          uuid.New(),
		automaticArtist:      uuid.New(),
		automaticRelease:     uuid.New(),
		automaticRecording:   uuid.New(),
		automaticTrack:       uuid.New(),
		mediaVariant:         domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString()))),
	}
	for index, provider := range []uuid.UUID{fixtures.manualProvider, fixtures.automaticProvider} {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider(id,code) VALUES (?,?)`, provider, []string{"provider-manual", "provider-automatic"}[index]); err != nil {
			t.Fatalf("insert provider: %v", err)
		}
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for index, id := range []uuid.UUID{fixtures.localArtistFirst, fixtures.localArtistSecond} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,?)`, id, []string{"First artist", "Second artist"}[index]); err != nil {
				return err
			}
		}
		for index, id := range []uuid.UUID{fixtures.localReleaseFirst, fixtures.localReleaseSecond} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,?)`, id, []string{"First release", "Second release"}[index]); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,?,'')`, id, []uuid.UUID{fixtures.localArtistFirst, fixtures.localArtistSecond}[index], []string{"First artist", "Second artist"}[index]); err != nil {
				return err
			}
		}
		for index, id := range []uuid.UUID{fixtures.localRecordingFirst, fixtures.localRecordingSecond} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_recording(id,title) VALUES (?,?)`, id, []string{"First recording", "Second recording"}[index]); err != nil {
				return err
			}
		}
		for index, id := range []uuid.UUID{fixtures.localTrackFirst, fixtures.localTrackSecond} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,?)`, id, []string{"First track", "Second track"}[index]); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,recording_id,position,medium,displayed_number) VALUES (?,?,?,?,0,1,'1') RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, uuid.New(), []uuid.UUID{fixtures.localReleaseFirst, fixtures.localReleaseSecond}[index], id, []uuid.UUID{fixtures.localRecordingFirst, fixtures.localRecordingSecond}[index]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("insert local library graph: %v", err)
	}
	artistKey, releaseKey, recordingKey := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, entities := range []struct {
		provider  uuid.UUID
		artist    uuid.UUID
		release   uuid.UUID
		recording uuid.UUID
		track     uuid.UUID
	}{
		{fixtures.manualProvider, fixtures.manualArtist, fixtures.manualRelease, fixtures.manualRecording, fixtures.manualTrack},
		{fixtures.automaticProvider, fixtures.automaticArtist, fixtures.automaticRelease, fixtures.automaticRecording, fixtures.automaticTrack},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?, 'Artist')`, entities.artist, entities.provider, artistKey); err != nil {
			t.Fatalf("insert provider artist: %v", err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?, 'Release')`, entities.release, entities.provider, releaseKey); err != nil {
			t.Fatalf("insert provider release: %v", err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?, 'Recording')`, entities.recording, entities.provider, recordingKey); err != nil {
			t.Fatalf("insert provider recording: %v", err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number) VALUES (?,?,?,?,1,1,'1')`, entities.track, entities.provider, entities.release, entities.recording); err != nil {
			t.Fatalf("insert provider release track: %v", err)
		}
	}
	// Identity only: every probe column stays NULL, so the all-or-none probe
	// group holds without fabricating an ffprobe result for a decision fixture.
	if _, err := db.ExecContext(ctx, `INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,123,now(),'SHA-256')`, fixtures.mediaVariant); err != nil {
		t.Fatalf("insert media variant: %v", err)
	}
	return fixtures
}

// TestCollectionFoundationProviderIdentityLinkWritesWithPostgreSQL exercises the
// successful insert and conflict-update paths for every supported entity kind,
// which the manual-replacement rejection case never reaches.
func TestCollectionFoundationProviderIdentityLinkWritesWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	fixtures := seedCollectionProviderFixtures(t, db)
	repository := newCollectionTestRepository(db)
	origin := "matching"

	manual := []struct {
		kind          string
		providerID    uuid.UUID
		first, second uuid.UUID
	}{
		{"artist", fixtures.manualArtist, fixtures.localArtistFirst, fixtures.localArtistSecond},
		{"release", fixtures.manualRelease, fixtures.localReleaseFirst, fixtures.localReleaseSecond},
		{"recording", fixtures.manualRecording, fixtures.localRecordingFirst, fixtures.localRecordingSecond},
		{"track", fixtures.manualTrack, fixtures.localTrackFirst, fixtures.localTrackSecond},
	}
	for _, testCase := range manual {
		if err := repository.upsertProviderIdentityLink(ctx, testCase.kind, collectionTestProviderIdentityLink{
			ProviderID: fixtures.manualProvider, ProviderEntityID: testCase.providerID, LocalEntityID: testCase.first, Method: "manual",
		}); err != nil {
			t.Fatalf("%s: insert manual provider link: %v", testCase.kind, err)
		}
		if err := repository.upsertProviderIdentityLink(ctx, testCase.kind, collectionTestProviderIdentityLink{
			ProviderID: fixtures.manualProvider, ProviderEntityID: testCase.providerID, LocalEntityID: testCase.second, Method: "manual",
		}); err != nil {
			t.Fatalf("%s: update manual provider link: %v", testCase.kind, err)
		}
	}

	automatic := []struct {
		kind          string
		providerID    uuid.UUID
		first, second uuid.UUID
	}{
		{"artist", fixtures.automaticArtist, fixtures.localArtistFirst, fixtures.localArtistSecond},
		{"release", fixtures.automaticRelease, fixtures.localReleaseFirst, fixtures.localReleaseSecond},
		{"recording", fixtures.automaticRecording, fixtures.localRecordingFirst, fixtures.localRecordingSecond},
		{"track", fixtures.automaticTrack, fixtures.localTrackFirst, fixtures.localTrackSecond},
	}
	// Keep the first catalog's new bindings uncommitted while the second
	// catalog claims the same local owners with identical external keys.
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	artist, release, recording, track := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, row := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Other')", []any{artist, fixtures.manualProvider, uuid.NewString()}},
		{"INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Other')", []any{release, fixtures.manualProvider, uuid.NewString()}},
		{"INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Other')", []any{recording, fixtures.manualProvider, uuid.NewString()}},
		{"INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number) VALUES (?,?,?,?,1,1,'1')", []any{track, fixtures.manualProvider, release, recording}},
	} {
		if _, err := writer.ExecContext(ctx, row.query, row.args...); err != nil {
			t.Fatal(err)
		}
	}
	other := map[string]uuid.UUID{"artist": artist, "release": release, "recording": recording, "track": track}
	for _, tc := range manual {
		if _, err := writer.ExecContext(ctx, testpostgres.MoveBindingSQL(tc.kind, ",local_"+tc.kind+"_id=?", "provider_id=? AND local_"+tc.kind+"_id=?"), tc.providerID, tc.first, fixtures.manualProvider, tc.second); err != nil {
			t.Fatal(err)
		}
	}
	for _, testCase := range automatic {
		if err := repository.upsertProviderIdentityLink(ctx, testCase.kind, collectionTestProviderIdentityLink{
			ProviderID: fixtures.automaticProvider, ProviderEntityID: testCase.providerID, LocalEntityID: testCase.first, Method: "automatic", DecisionOrigin: &origin,
		}); err != nil {
			t.Fatalf("%s: insert automatic provider link: %v", testCase.kind, err)
		}
		if err := repository.upsertProviderIdentityLink(ctx, testCase.kind, collectionTestProviderIdentityLink{
			ProviderID: fixtures.automaticProvider, ProviderEntityID: testCase.providerID, LocalEntityID: testCase.second, Method: "automatic", DecisionOrigin: &origin,
		}); err != nil {
			t.Fatalf("%s: update automatic provider link: %v", testCase.kind, err)
		}
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range manual {
		for _, conflict := range []struct{ entity, owner uuid.UUID }{
			{tc.providerID, tc.second}, {other[tc.kind], tc.first},
		} {
			_, err := db.ExecContext(ctx, testpostgres.ManualBindingSQL(tc.kind, 1), fixtures.manualProvider, conflict.entity, conflict.owner)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
				t.Fatalf("%s binding %s -> %s: want unique violation, got %v", tc.kind, conflict.entity, conflict.owner, err)
			}
		}
	}
}

// TestCollectionFoundationDecisionConstraintsWithPostgreSQL inserts rows directly
// to prove the database, not only the fixture helper, enforces the decision origin
// invariant: an automatic decision must carry the decision origin and a manual
// decision must not carry one. A NULL decision origin must not slip past the
// automatic branch of the CHECK.
func TestCollectionFoundationDecisionConstraintsWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	fixtures := seedCollectionProviderFixtures(t, db)

	automaticWithoutOrigin := []struct {
		table string
		query string
		args  []any
	}{
		{"provider_local_artist", testpostgres.BindingSQL("artist", `VALUES (?,?,?,'automatic',NULL)`), []any{fixtures.manualProvider, fixtures.manualArtist, fixtures.localArtistFirst}},
		{"provider_local_release", testpostgres.BindingSQL("release", `VALUES (?,?,?,'automatic',NULL)`), []any{fixtures.manualProvider, fixtures.manualRelease, fixtures.localReleaseFirst}},
		{"provider_local_recording", testpostgres.BindingSQL("recording", `VALUES (?,?,?,'automatic',NULL)`), []any{fixtures.manualProvider, fixtures.manualRecording, fixtures.localRecordingFirst}},
		{"provider_local_track", testpostgres.BindingSQL("track", `VALUES (?,?,?,'automatic',NULL)`), []any{fixtures.manualProvider, fixtures.manualTrack, fixtures.localTrackFirst}},
		{"track_source", `INSERT INTO track_source(id,track_id,media_variant_id,decision_method,decision_origin) VALUES (?,?,?,'automatic',NULL)`, []any{uuid.New(), fixtures.localTrackFirst, fixtures.mediaVariant}},
	}
	for _, testCase := range automaticWithoutOrigin {
		if _, err := db.ExecContext(ctx, testCase.query, testCase.args...); err == nil {
			t.Fatalf("%s accepted an automatic decision with no decision origin", testCase.table)
		}
	}

	manualWithOrigin := []struct {
		table string
		query string
		args  []any
	}{
		{"provider_local_artist", testpostgres.BindingSQL("artist", `VALUES (?,?,?,'manual','matching')`), []any{fixtures.manualProvider, fixtures.manualArtist, fixtures.localArtistFirst}},
		{"provider_local_release", testpostgres.BindingSQL("release", `VALUES (?,?,?,'manual','matching')`), []any{fixtures.manualProvider, fixtures.manualRelease, fixtures.localReleaseFirst}},
		{"provider_local_recording", testpostgres.BindingSQL("recording", `VALUES (?,?,?,'manual','matching')`), []any{fixtures.manualProvider, fixtures.manualRecording, fixtures.localRecordingFirst}},
		{"provider_local_track", testpostgres.BindingSQL("track", `VALUES (?,?,?,'manual','matching')`), []any{fixtures.manualProvider, fixtures.manualTrack, fixtures.localTrackFirst}},
		{"track_source", `INSERT INTO track_source(id,track_id,media_variant_id,decision_method,decision_origin) VALUES (?,?,?,'manual','matching')`, []any{uuid.New(), fixtures.localTrackFirst, fixtures.mediaVariant}},
	}
	for _, testCase := range manualWithOrigin {
		if _, err := db.ExecContext(ctx, testCase.query, testCase.args...); err == nil {
			t.Fatalf("%s accepted a manual decision with a decision origin", testCase.table)
		}
	}

	manual := []struct {
		table string
		query string
		args  []any
	}{
		{"provider_local_artist", testpostgres.ManualBindingSQL("artist", 1), []any{fixtures.manualProvider, fixtures.manualArtist, fixtures.localArtistFirst}},
		{"provider_local_release", testpostgres.ManualBindingSQL("release", 1), []any{fixtures.manualProvider, fixtures.manualRelease, fixtures.localReleaseFirst}},
		{"provider_local_recording", testpostgres.ManualBindingSQL("recording", 1), []any{fixtures.manualProvider, fixtures.manualRecording, fixtures.localRecordingFirst}},
		{"provider_local_track", testpostgres.ManualBindingSQL("track", 1), []any{fixtures.manualProvider, fixtures.manualTrack, fixtures.localTrackFirst}},
		{"track_source", `INSERT INTO track_source(id,track_id,media_variant_id,decision_method) VALUES (?,?,?,'manual')`, []any{uuid.New(), fixtures.localTrackFirst, fixtures.mediaVariant}},
	}
	for _, testCase := range manual {
		if _, err := db.ExecContext(ctx, testCase.query, testCase.args...); err != nil {
			t.Fatalf("%s rejected a manual decision with no decision origin: %v", testCase.table, err)
		}
	}
}

func TestCollectionAutomaticDecisionOrigin(t *testing.T) {
	for _, origin := range []string{"matching", "local_fallback"} {
		if err := validateCollectionTestDecision("automatic", &origin); err != nil {
			t.Fatalf("fixture rejected origin %q: %v", origin, err)
		}
	}
	for _, origin := range []string{"", " ", "unknown", " matching "} {
		if err := validateCollectionTestDecision("automatic", &origin); err == nil {
			t.Fatalf("fixture accepted invalid origin %q", origin)
		}
	}
}
