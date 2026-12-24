//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCanonicalMatchingSnapshotDependencies(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "canonical-snapshot", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	releaseKey := "10000000-0000-4000-8000-000000000001"
	recordingKey := "10000000-0000-4000-8000-000000000002"
	releaseID, recordingID, trackID := uuid.New(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Registry release')`, releaseID, provider.ID, releaseKey)
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Registry recording')`, recordingID, provider.ID, recordingKey)
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number) VALUES (?,?,?,?,0,0,'1')`, trackID, provider.ID, releaseID, recordingID)
	exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,medium,position,displayed_number,authority,fetch_order) VALUES (?,?,?,?,?,0,0,'1',3,1)`, source.ID, provider.ID, trackID, releaseID, recordingID)
	fields := `{"title":"Canonical release","artist-credit":[],"normalized_artist_credits":[],"media":[{}],"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"` + recordingKey + `","recording":{"title":"Embedded track"}}]}`
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at) VALUES (?,?,'release',?,'Canonical release',?::jsonb,'{"__tracks":{"authority":3,"fetch_order":1}}',3,1,true,1,now())`, source.ID, provider.ID, releaseKey, fields)
	// A provisional recording must not leak into the canonical track.
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,authority,fetch_order) VALUES (?,?,'recording',?,'Provisional','{"title":"Provisional"}',1,1)`, source.ID, provider.ID, recordingKey)
	snapshot, err := repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Releases[0].Tracks[0].TrackTitle; got != "Embedded track" {
		t.Fatalf("track title = %q", got)
	}
	deps := snapshot.CanonicalDependencies
	if deps == nil || len(deps.Entities) != 2 || !deps.Entities[0].Absent || deps.Entities[0].MBID != recordingKey || deps.Entities[1].MBID != releaseKey {
		t.Fatalf("dependencies = %+v", deps)
	}
	validate := func() error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return validateMatchingCanonicalDependenciesTx(ctx, tx, *deps)
		})
	}
	if err := validate(); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE provider_source_entity SET name='Direct',fields='{"title":"Direct"}',field_evidence='{"__direct_recording_lookup":{"authority":3,"fetch_order":2}}',content_revision=1,last_successful_check_at=now() WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, source.ID, recordingKey)
	if err := validate(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("new direct recording did not invalidate absence: %v", err)
	}
	before := db.DBStats().Queries
	snapshot, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if err != nil || snapshot.Releases[0].Tracks[0].TrackTitle != "Direct" {
		t.Fatalf("direct recording: %+v, %v", snapshot, err)
	}
	oneRecordingSQL := db.DBStats().Queries - before
	otherID, otherKey := uuid.New(), uuid.NewString()
	pregap, last := uuid.New(), uuid.New()
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Other registry')`, otherID, provider.ID, otherKey)
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		VALUES (?,?,?,?,1,1,'B7'),(?,?,?,?,1,0,'Hidden')`, last, provider.ID, releaseID, otherID, pregap, provider.ID, releaseID, recordingID)
	exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,medium,position,displayed_number,authority,fetch_order)
		SELECT ?,provider_id,id,release_id,recording_id,medium,position,displayed_number,3,1 FROM provider_release_track WHERE id IN (?,?)`, source.ID, last, pregap)
	const groupKey = "10000000-0000-4000-8000-000000000003"
	fields = `{"title":"Canonical release","artist-credit":[],"normalized_artist_credits":[],
		"release-group":{"id":"` + groupKey + `","title":"Group"},"media":[{"position":1},{"position":4}],
		"normalized_tracks":[
			{"medium":0,"position":0,"recording_provider_key":"` + recordingKey + `","recording":{"title":"Embedded track"}},
			{"medium":1,"position":0,"musicbrainz_position":0,"recording_provider_key":"` + recordingKey + `","title":"Intro","length":42000,"artist-credit":[],"recording":{"title":"Embedded track"}},
			{"medium":1,"position":1,"musicbrainz_position":7,"recording_provider_key":"` + otherKey + `","recording":{"title":"Other embedded"}}]}`
	exec(`UPDATE provider_source_entity SET fields=?::jsonb,content_revision=2,
		field_evidence=field_evidence || '{"release-group":{"authority":3,"fetch_order":1}}'::jsonb
		WHERE provider_source_id=? AND entity_kind='release'`, fields, source.ID)
	before = db.DBStats().Queries
	snapshot, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if err != nil {
		t.Fatal(err)
	}
	withGroup := domain.ReleaseMatching()
	withGroup.Group = domain.Joined
	releases, err := musicbrainz.ReleaseRepository{}.LoadReleases(provider.ID, snapshot.Releases, withGroup)
	if err != nil || len(releases) != 1 {
		t.Fatalf("matching releases=%v err=%v", releases, err)
	}
	group, err := releases[0].Group()
	if err != nil || group == nil || group.Title() != "Group" || group.Key() != (domain.CatalogKey{ProviderID: provider.ID, Key: groupKey}) {
		t.Fatalf("release group=%v err=%v", group, err)
	}
	if credits, err := releases[0].ArtistCredits(); err != nil || len(credits) != 0 {
		t.Fatalf("empty release credits=%v err=%v", credits, err)
	}
	tracks, err := releases[0].Tracks()
	if err != nil || len(tracks) != 3 {
		t.Fatalf("tracks=%v err=%v", tracks, err)
	}
	for i, want := range []struct {
		id                            uuid.UUID
		medium, ordinal, disc, number int
		label, key                    string
	}{
		{trackID, 0, 0, 1, -1, "1", recordingKey},
		{pregap, 1, 0, 4, 0, "Hidden", recordingKey},
		{last, 1, 1, 4, 7, "B7", otherKey},
	} {
		pos := tracks[i].Position()
		if tracks[i].ID() != want.id || pos.Medium != want.medium || pos.Ordinal != want.ordinal || pos.DisplayedNumber != want.label ||
			pos.DiscNumber == nil || *pos.DiscNumber != want.disc || (pos.Number == nil) != (want.number < 0) || pos.Number != nil && *pos.Number != want.number {
			t.Fatalf("track %d: %s %+v, want %+v", i, tracks[i].ID(), pos, want)
		}
		rec, err := tracks[i].Recording()
		if err != nil || rec == nil || rec.Key() != (domain.CatalogKey{ProviderID: provider.ID, Key: want.key}) || want.key == recordingKey && rec.Title() != "Direct" {
			t.Fatalf("track %d recording=%v err=%v", i, rec, err)
		}
	}
	original, intro := tracks[0].Overrides(), tracks[1].Overrides()
	if original.ReleaseLengthMS != nil || original.ArtistNames != nil || intro.Title == nil || *intro.Title != "Intro" ||
		intro.ReleaseLengthMS == nil || *intro.ReleaseLengthMS != 42000 || intro.ArtistNames == nil || len(*intro.ArtistNames) != 0 {
		t.Fatalf("shared recording overrides: original=%+v intro=%+v", original, intro)
	}
	if got := db.DBStats().Queries - before; got != oneRecordingSQL {
		t.Fatalf("canonical SQL: one recording=%d, two recordings across three positions=%d", oneRecordingSQL, got)
	}

	t.Logf("canonical SQL for one and two recordings: %d", oneRecordingSQL)

	// The accepted position now names a different recording. Even without
	// loading the recording object we must check its key before using facts.
	exec(`UPDATE provider_source_entity SET fields=jsonb_set(fields,
		'{normalized_tracks,1,recording_provider_key}',to_jsonb(?::text))
		WHERE provider_source_id=? AND entity_kind='release'`, otherKey, source.ID)
	profile := domain.ReleaseProfile{Tracks: domain.SelectIn}
	var rows []catalogdb.MatchingRelease
	before = db.DBStats().Queries
	if err := readMatchingReleasesWithProfile(ctx, db, source.ID, provider.ID, []string{releaseKey}, &rows, profile); err != nil {
		t.Fatal(err)
	}
	partial, err := musicbrainz.ReleaseRepository{}.LoadReleases(provider.ID, rows, profile)
	if err != nil || len(partial) != 1 {
		t.Fatalf("partial release=%v err=%v", partial, err)
	}
	tracks, err = partial[0].Tracks()
	if err != nil || len(tracks) != 3 {
		t.Fatalf("partial tracks=%v err=%v", tracks, err)
	}
	if tracks[1].Position().Number != nil || tracks[1].Overrides().ReleaseLengthMS != nil {
		t.Fatal("partial profile borrowed position facts from another recording")
	}
	_, groupErr := partial[0].Group()
	_, creditErr := partial[0].ArtistCredits()
	_, recordingErr := tracks[0].Recording()
	if !errors.Is(groupErr, domain.ErrNotLoaded) || !errors.Is(creditErr, domain.ErrNotLoaded) ||
		!errors.Is(recordingErr, domain.ErrNotLoaded) || db.DBStats().Queries-before != 2 {
		t.Fatalf("partial group=%v credits=%v recording=%v SQL=%d", groupErr, creditErr, recordingErr, db.DBStats().Queries-before)
	}

	exec(`UPDATE provider_source_entity SET fields=?::jsonb WHERE provider_source_id=? AND entity_kind='release'`, fields, source.ID)
	exec(`UPDATE provider_source_entity SET field_evidence='{}' WHERE provider_source_id=? AND entity_kind='recording'`, source.ID)
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || err.Error() != `canonical recording "`+recordingKey+`" is not direct` {
		t.Fatalf("non-direct recording: %v", err)
	}
	exec(`UPDATE provider_source_entity SET field_evidence='{"__direct_recording_lookup":{"authority":3,"fetch_order":2}}' WHERE provider_source_id=? AND entity_kind='recording'`, source.ID)
	exec(`UPDATE provider_source_entity SET fields='{"title":"Sparse"}' WHERE provider_source_id=? AND entity_kind='release'`, source.ID)
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || err.Error() != `canonical matching release "`+releaseKey+`" is missing or incomplete` {
		t.Fatalf("sparse release: %v", err)
	}
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{"10000000-0000-4000-8000-000000000099"}, nil)
	if !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("missing release: %v", err)
	}
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, "https://missing.example/ws/2", "config", nil, nil)
	if !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("missing source scope: %v", err)
	}
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{"invalid"}, nil)
	if err == nil || errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("invalid key classified as unavailable: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(cancelled, source.Endpoint, "config", nil, nil)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("cancelled database read classified as unavailable: %v", err)
	}
	exec(`ALTER TABLE provider_source_entity RENAME TO provider_source_entity_unavailable`)
	_, err = repo.GetCanonicalMusicBrainzMatchingSnapshot(ctx, source.Endpoint, "config", []string{releaseKey}, nil)
	if err == nil || errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("database error classified as unavailable: %v", err)
	}
}
