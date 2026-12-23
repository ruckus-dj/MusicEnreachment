//go:build integration

package persistence_test

import (
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	mbprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLocalProviderUnhydratedMusicBrainzRecordingsPostgreSQL(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	localRepo := local.NewRepository(db)
	mbRepo := mbprovider.NewRecordingRepository(db, persistence.CatalogMusicBrainzSource)
	repository := persistence.NewLocalProviderRepository(db, localRepo, mbRepo)

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	musicBrainzProviderID := uuid.New()
	exec(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, musicBrainzProviderID)
	localProviderID := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	unhydratedID, hydratedID, localID, unknownID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	key := uuid.NewString()
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES
		(?,?,'unhydrated-key',''), (?,?,?,'Hydrated recording'), (?,?,?,'')`,
		unhydratedID, musicBrainzProviderID, hydratedID, musicBrainzProviderID, key, localID, localProviderID, key)

	keys, err := repository.UnhydratedMusicBrainzRecordings(ctx,
		[]uuid.UUID{unhydratedID, hydratedID, localID, unknownID})
	if err != nil {
		t.Fatal(err)
	}
	want := []persistence.LocalProviderRecordingIdentity{{ProviderID: musicBrainzProviderID, ProviderKey: "unhydrated-key"}}
	if !slices.Equal(keys, want) {
		t.Fatalf("unhydrated recordings = %v, want %v", keys, want)
	}

	keys, err = repository.UnhydratedMusicBrainzRecordings(ctx, []uuid.UUID{localID})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("local recording returned MusicBrainz hydration candidates: %v", keys)
	}
	if keys, err := repository.UnhydratedMusicBrainzRecordings(ctx, nil); err != nil || len(keys) != 0 {
		t.Fatalf("empty selection = %v err=%v", keys, err)
	}

	sourceID, artistKey := uuid.New(), uuid.NewString()
	localArtist, mbArtist := uuid.New(), uuid.New()
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('musicbrainz_mode','self_hosted'), ('musicbrainz_base_url','https://example.test'),
		('musicbrainz_config_identity','test') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'test','https://example.test/ws/2','test')`, sourceID, musicBrainzProviderID)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES
		(?,?,?,'Local canonical'), (?,?,?,'MB canonical')`,
		localArtist, localProviderID, artistKey, mbArtist, musicBrainzProviderID, artistKey)
	exec(`UPDATE provider_recording SET title='A local',metadata=jsonb_build_object(
		'duration_ms',123456,'tags',jsonb_build_array('tag'),'genres',jsonb_build_array('genre'),
		'credits',jsonb_build_array(
		jsonb_build_object('artist_id',?::text,'credit_name','Alias','join_phrase',' & '),
		jsonb_build_object('artist_id',?::text))) WHERE id=?`, localArtist, mbArtist, localID)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,authority,fetch_order,fields,field_evidence)
		VALUES (?,?,'recording',?,'B accepted',3,1,jsonb_build_object('artist-credit',jsonb_build_array(
			jsonb_build_object('name','Guest','joinphrase',' feat. '),
			jsonb_build_object('name','Alias','joinphrase',' & ','artist',jsonb_build_object('id',?::text,'name','Nested')),
			jsonb_build_object('joinphrase',' / ','artist',jsonb_build_object('id',?::text,'name','Embedded')),
			jsonb_build_object('artist',jsonb_build_object('id',?::text)))),
			'{"artist-credit":{"authority":3,"fetch_order":1}}')`, sourceID, musicBrainzProviderID, key, artistKey, artistKey, artistKey)
	const mbCaption = "Guest feat. Alias & Embedded / MB canonical"

	// Equal provider keys do not imply a shared library identity.
	boundRecording, boundArtist := uuid.New(), uuid.New()
	exec(`INSERT INTO local_recording(id) VALUES (?)`, boundRecording)
	exec(`INSERT INTO local_artist(id) VALUES (?)`, boundArtist)
	exec(testpostgres.ManualBindingSQL("recording", 1), musicBrainzProviderID, hydratedID, boundRecording)
	exec(testpostgres.ManualBindingSQL("artist", 1), musicBrainzProviderID, mbArtist, boundArtist)

	cases := []struct {
		code                         string
		repo                         domain.RecordingRepository
		id, other, provider, binding uuid.UUID
		title                        string
		baseSQL                      uint32
	}{
		{"local", localRepo, localID, hydratedID, localProviderID, uuid.Nil, "A local", 1},
		{"musicbrainz", mbRepo, hydratedID, localID, musicBrainzProviderID, boundRecording, "B accepted", 3},
	}
	for _, tc := range cases {
		before := db.DBStats().Queries
		rec, err := tc.repo.ReadRecording(ctx, tc.id, domain.Raise)
		if err != nil {
			t.Fatal(err)
		}
		if got := db.DBStats().Queries - before; got != tc.baseSQL {
			t.Fatalf("%s Raise: %d SQL, want %d", tc.code, got, tc.baseSQL)
		}
		if _, err := rec.ArtistCredits(); !errors.Is(err, domain.ErrNotLoaded) {
			t.Fatalf("%s unloaded credits: %v", tc.code, err)
		}
		if got := db.DBStats().Queries - before; got != tc.baseSQL {
			t.Fatalf("%s unloaded access queried the database", tc.code)
		}
		before = db.DBStats().Queries
		rec, err = tc.repo.ReadRecording(ctx, tc.id, domain.SelectIn)
		if err != nil {
			t.Fatal(err)
		}
		if rec.ID() != tc.id || rec.Key() != (domain.CatalogKey{ProviderID: tc.provider, Key: key}) || rec.LocalID() != tc.binding || rec.Title() != tc.title {
			t.Fatalf("%s recording: %v %v %v %q", tc.code, rec.ID(), rec.Key(), rec.LocalID(), rec.Title())
		}
		if got := db.DBStats().Queries - before; got != tc.baseSQL+1 {
			t.Fatalf("%s SelectIn: %d SQL, want %d", tc.code, got, tc.baseSQL+1)
		}
		credits, err := rec.ArtistCredits()
		if err != nil || len(credits) < 2 {
			t.Fatalf("%s credits: %+v, err=%v", tc.code, credits, err)
		}
		first := credits[0]
		// The same catalog artist can appear under different names in one credit.
		wantNames := []string{"MB canonical"}
		if tc.code == "local" {
			a := first.Artist
			if first.Name != "Alias" || first.JoinPhrase != " & " || a == nil || a.ID() != localArtist || a.Name() != "Local canonical" ||
				a.Key() != (domain.CatalogKey{ProviderID: localProviderID, Key: artistKey}) || a.LocalID() != uuid.Nil || a.ProviderCode() != "local" {
				t.Fatalf("local credit: %+v", first)
			}
		} else {
			if first.Name != "Guest" || first.JoinPhrase != " feat. " || (first.Artist != nil &&
				(first.Artist.ID() != uuid.Nil || first.Artist.Key().Key != "" || first.Artist.LocalID() != uuid.Nil)) {
				t.Fatalf("unidentified guest: %+v", first)
			}
			wantNames = []string{"Alias", "Embedded", "MB canonical"}
			if len(credits) != 4 || credits[1].Name != "Alias" || credits[1].EmbeddedName != "Nested" ||
				credits[2].Name != "" || credits[2].EmbeddedName != "Embedded" || credits[3].Name != "" || credits[3].EmbeddedName != "" {
				t.Fatalf("MusicBrainz source names: %+v", credits)
			}
		}
		if len(credits) != len(wantNames)+1 || credits[len(credits)-1].JoinPhrase != "" {
			t.Fatalf("%s credit sequence: %+v", tc.code, credits)
		}
		for i, name := range wantNames {
			credit := credits[i+1]
			a := credit.Artist
			if credit.DisplayName() != name || a == nil || a.ID() != mbArtist || a.Name() != "MB canonical" ||
				a.Key() != (domain.CatalogKey{ProviderID: musicBrainzProviderID, Key: artistKey}) || a.LocalID() != boundArtist || a.ProviderCode() != "musicbrainz" {
				t.Fatalf("%s credit %d: %+v, artist=%+v, want display %q", tc.code, i+1, credit, a, name)
			}
		}
		if _, err := rec.ArtistCredits(); err != nil {
			t.Fatal(err)
		}
		if got := db.DBStats().Queries - before; got != tc.baseSQL+1 {
			t.Fatalf("%s loaded access queried the database", tc.code)
		}
		before = db.DBStats().Queries
		if _, err := tc.repo.ReadRecording(ctx, tc.other, domain.SelectIn); !errors.Is(err, sql.ErrNoRows) || db.DBStats().Queries-before != tc.baseSQL {
			t.Fatalf("%s foreign recording: %v, SQL=%d", tc.code, err, db.DBStats().Queries-before)
		}
	}

	before := db.DBStats().Queries
	item, err := repository.Read(ctx, "recording", localID)
	wantCredits := []catalogdb.Credit{
		{ArtistID: localArtist, ProviderID: localProviderID, ProviderCode: "local", ArtistName: "Local canonical", Name: "Alias", JoinPhrase: " & "},
		{ArtistID: mbArtist, ProviderID: musicBrainzProviderID, ProviderCode: "musicbrainz", ArtistName: "MB canonical"},
	}
	if err != nil || item.ArtistCredit != "Alias & MB canonical" || !slices.Equal(item.Credits, wantCredits) || db.DBStats().Queries-before != 2 {
		t.Fatalf("local read = %+v, err=%v, SQL=%d", item, err, db.DBStats().Queries-before)
	}
	if item.DurationMS == nil || *item.DurationMS != 123456 || !slices.Equal(item.Tags, []string{"tag"}) || string(item.Genres) != `["genre"]` {
		t.Fatalf("local recording metadata: %+v", item)
	}
	for _, tc := range []struct {
		filter  string
		queries uint32
		ids     []uuid.UUID
	}{
		{"local", 5, []uuid.UUID{localID}},
		{"musicbrainz", 5, []uuid.UUID{hydratedID}},
		{"all", 6, []uuid.UUID{localID, hydratedID}},
	} {
		before = db.DBStats().Queries
		page, err := repository.List(ctx, "recordings", "", tc.filter, 10, 0)
		if err != nil || page.Total != len(tc.ids) || len(page.Items) != len(tc.ids) || db.DBStats().Queries-before != tc.queries {
			t.Fatalf("%s page = %+v, err=%v, SQL=%d want %d", tc.filter, page, err, db.DBStats().Queries-before, tc.queries)
		}
		for i, id := range tc.ids {
			row := page.Items[i]
			if row.ID != id || row.ProviderKey != key {
				t.Fatalf("%s row %d: %+v", tc.filter, i, row)
			}
			if id == localID {
				if row.Title != "A local" || row.ProviderID != localProviderID || row.ArtistCredit != "Alias & MB canonical" || !slices.Equal(row.Credits, wantCredits) {
					t.Fatalf("local row: %+v", row)
				}
			} else if row.Title != "B accepted" || row.ProviderID != musicBrainzProviderID || row.ArtistCredit != mbCaption || len(row.Credits) != 0 {
				t.Fatalf("external row: %+v", row)
			}
		}
	}

	localOnly := persistence.NewLocalProviderRepository(db, localRepo)
	if _, err := localOnly.List(ctx, "recordings", "", "all", 10, 0); err == nil {
		t.Fatal("mixed recording page accepted an unregistered provider")
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("duplicate recording reader registration succeeded")
			}
		}()
		persistence.NewLocalProviderRepository(db, localRepo, mbRepo, mbRepo)
	}()

	// Additional recordings on the same page must reuse both artist queries.
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title,metadata)
		SELECT ?,provider_id,'another','C local',metadata FROM provider_recording WHERE id=?`, uuid.New(), localID)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,authority,fetch_order,fields,field_evidence)
		SELECT provider_source_id,provider_id,entity_kind,'unhydrated-key','D accepted',authority,fetch_order,fields,field_evidence
		FROM provider_source_entity WHERE provider_source_id=? AND provider_key=?`, sourceID, key)
	before = db.DBStats().Queries
	page, err := repository.List(ctx, "recordings", "", "all", 10, 0)
	if err != nil || len(page.Items) != 4 || page.Items[2].ArtistCredit != "Alias & MB canonical" ||
		page.Items[3].ArtistCredit != mbCaption || db.DBStats().Queries-before != 6 {
		t.Fatalf("batch = %+v, err=%v, SQL=%d", page, err, db.DBStats().Queries-before)
	}

	releaseID, emptyID := uuid.New(), uuid.New()
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title,metadata) VALUES
		(?,?,'edition','A edition','{"release_group_title":"Group"}'),(?,?,'empty','B empty','{}')`,
		releaseID, localProviderID, emptyID, localProviderID)
	exec(`INSERT INTO provider_release_artist_credit(provider_id,release_id,position,artist_id,credit_name,name_join_phrase)
		VALUES (?,?,1,?,'',''),(?,?,0,?,'Alias',' & ')`, localProviderID, releaseID, mbArtist, localProviderID, releaseID, localArtist)
	first, second := uuid.New(), uuid.New()
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number,metadata)
		VALUES (?,?,?,?,1,0,'B1','{"title_override":"Encore","duration_override_ms":42000}'),(?,?,?,?,0,0,'A1','{}')`,
		second, localProviderID, releaseID, localID, first, localProviderID, releaseID, localID)

	before = db.DBStats().Queries
	bare, err := localRepo.ReadRelease(ctx, releaseID, domain.ReleaseProfile{})
	if err != nil {
		t.Fatal(err)
	}
	_, groupErr := bare.Group()
	_, creditsErr := bare.ArtistCredits()
	_, tracksErr := bare.Tracks()
	if !errors.Is(groupErr, domain.ErrNotLoaded) || !errors.Is(creditsErr, domain.ErrNotLoaded) ||
		!errors.Is(tracksErr, domain.ErrNotLoaded) || db.DBStats().Queries-before != 1 {
		t.Fatalf("Raise: group=%v credits=%v tracks=%v SQL=%d", groupErr, creditsErr, tracksErr, db.DBStats().Queries-before)
	}
	before = db.DBStats().Queries
	partial, err := localRepo.ReadRelease(ctx, releaseID, domain.ReleaseProfile{Tracks: domain.SelectIn})
	if err != nil {
		t.Fatal(err)
	}
	tracks, err := partial.Tracks()
	if err != nil || len(tracks) != 2 {
		t.Fatalf("tracks: %v, %v", tracks, err)
	}
	if _, err := tracks[0].Recording(); !errors.Is(err, domain.ErrNotLoaded) || db.DBStats().Queries-before != 2 {
		t.Fatalf("unloaded recording: %v, SQL=%d", err, db.DBStats().Queries-before)
	}
	for _, id := range []uuid.UUID{emptyID, releaseID} {
		before = db.DBStats().Queries
		edition, err := localRepo.ReadRelease(ctx, id, domain.ReleaseEdit())
		if err != nil {
			t.Fatal(err)
		}
		group, groupErr := edition.Group()
		credits, creditsErr := edition.ArtistCredits()
		tracks, tracksErr := edition.Tracks()
		if groupErr != nil || creditsErr != nil || tracksErr != nil {
			t.Fatalf("edit: group=%v credits=%v tracks=%v", groupErr, creditsErr, tracksErr)
		}
		if id == emptyID {
			if group != nil || len(credits) != 0 || len(tracks) != 0 {
				t.Fatalf("empty release: %v %v %v", group, credits, tracks)
			}
		} else {
			if group == nil || group.Title() != "Group" || len(credits) != 2 || credits[0].Artist.ID() != localArtist ||
				credits[0].Name != "Alias" || credits[0].JoinPhrase != " & " || credits[1].Artist.ID() != mbArtist || credits[1].DisplayName() != "MB canonical" {
				t.Fatalf("group=%v credits=%+v", group, credits)
			}
			if len(tracks) != 2 {
				t.Fatalf("tracks=%v", tracks)
			}
			for i, track := range tracks {
				pos := track.Position()
				if track.ID() != []uuid.UUID{first, second}[i] || pos.Medium != i || pos.Ordinal != 0 || pos.DisplayedNumber != []string{"A1", "B1"}[i] {
					t.Fatalf("track %d: %s %+v", i, track.ID(), pos)
				}
				rec, err := track.Recording()
				if err != nil || rec == nil || rec.ID() != localID || rec.Title() != "A local" || rec.Metadata().DurationMS == nil || *rec.Metadata().DurationMS != 123456 {
					t.Fatalf("recording %d: %+v, %v", i, rec, err)
				}
			}
			a, b := tracks[0].Overrides(), tracks[1].Overrides()
			if a.Title != nil || a.DurationMS != nil || b.Title == nil || *b.Title != "Encore" || b.DurationMS == nil || *b.DurationMS != 42000 {
				t.Fatalf("position overrides: %+v %+v", a, b)
			}
		}
		if got := db.DBStats().Queries - before; got != 3 {
			t.Fatalf("edit %s: SQL=%d, want 3", id, got)
		}
	}
	for _, limit := range []int{1, 2} {
		before = db.DBStats().Queries
		page, err := repository.List(ctx, "releases", "", "local", limit, 0)
		if err != nil || len(page.Items) != limit || page.Total != 2 || db.DBStats().Queries-before != 5 {
			t.Fatalf("release page limit=%d: %+v err=%v SQL=%d", limit, page, err, db.DBStats().Queries-before)
		}
		if edition := page.Items[0].Edition; edition == nil || edition.TrackCount != 2 || edition.ArtistCredit != "Alias & MB canonical" {
			t.Fatalf("release summary: %+v", edition)
		}
		if limit == 2 {
			if empty := page.Items[1].Edition; empty == nil || empty.TrackCount != 0 || empty.ArtistCredit != "" {
				t.Fatalf("empty release summary: %+v", empty)
			}
		}
	}
	// The Local editor joins stored recording facts even when the configured
	// MusicBrainz source has a different title for the same recording.
	exec(`UPDATE provider_recording SET metadata='{"duration_ms":234567}' WHERE id=?`, hydratedID)
	exec(`UPDATE provider_release_track SET recording_id=? WHERE id=?`, hydratedID, second)
	before = db.DBStats().Queries
	mixed, err := localRepo.ReadRelease(ctx, releaseID, domain.ReleaseEdit())
	if err != nil {
		t.Fatal(err)
	}
	tracks, err = mixed.Tracks()
	if err != nil || len(tracks) != 2 {
		t.Fatalf("mixed tracks: %v, %v", tracks, err)
	}
	external, err := tracks[1].Recording()
	if err != nil || external == nil {
		t.Fatalf("external recording: %v, %v", external, err)
	}
	if _, isLocal := external.(*local.Recording); isLocal || external.ID() != hydratedID ||
		external.Key() != (domain.CatalogKey{ProviderID: musicBrainzProviderID, Key: key}) ||
		external.LocalID() != boundRecording || external.Title() != "Hydrated recording" ||
		external.Metadata().DurationMS == nil || *external.Metadata().DurationMS != 234567 ||
		mixed.RecordingProviderCode(external.Key().ProviderID) != "musicbrainz" {
		t.Fatalf("joined MusicBrainz recording: %T %+v", external, external)
	}
	if _, err := external.ArtistCredits(); !errors.Is(err, domain.ErrNotLoaded) || db.DBStats().Queries-before != 3 {
		t.Fatalf("joined recording credits: err=%v SQL=%d", err, db.DBStats().Queries-before)
	}

	exec(`UPDATE provider_release_track SET metadata='{"duration_override_ms":"bad"}' WHERE id=?`, second)
	if _, err := localRepo.ReadRelease(ctx, releaseID, domain.ReleaseEdit()); err == nil || errors.Is(err, domain.ErrNotLoaded) {
		t.Fatalf("invalid track duration: %v", err)
	}

	// Without field evidence the source credit is not an accepted fact.
	exec(`UPDATE provider_source_entity SET field_evidence='{}' WHERE provider_source_id=? AND provider_key=?`, sourceID, key)
	exec(`UPDATE provider_recording SET metadata='{}' WHERE id=?`, localID)
	for _, tc := range cases {
		before = db.DBStats().Queries
		rec, err := tc.repo.ReadRecording(ctx, tc.id, domain.SelectIn)
		if err != nil {
			t.Fatal(err)
		}
		credits, err := rec.ArtistCredits()
		if err != nil || len(credits) != 0 || db.DBStats().Queries-before != tc.baseSQL {
			t.Fatalf("%s empty credits = %+v, err=%v, SQL=%d", tc.code, credits, err, db.DBStats().Queries-before)
		}
	}
	exec(`UPDATE provider_recording SET metadata='{"credits":false}' WHERE id=?`, localID)
	before = db.DBStats().Queries
	rec, err := localRepo.ReadRecording(ctx, localID, domain.Raise)
	if err != nil || rec.Title() != "A local" {
		t.Fatalf("Raise with malformed credits: %v, err=%v", rec, err)
	}
	if _, err := rec.ArtistCredits(); !errors.Is(err, domain.ErrNotLoaded) || db.DBStats().Queries-before != 1 {
		t.Fatalf("malformed unloaded credits: err=%v, SQL=%d", err, db.DBStats().Queries-before)
	}
	before = db.DBStats().Queries
	if _, err := localRepo.ReadRecording(ctx, localID, domain.SelectIn); err == nil || db.DBStats().Queries-before != 1 {
		t.Fatalf("malformed SelectIn credits: err=%v, SQL=%d", err, db.DBStats().Queries-before)
	}
}
