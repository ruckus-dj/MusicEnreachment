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
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	mbprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLocalProviderUnhydratedMusicBrainzRecordingsPostgreSQL(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	localRepo := local.NewRecordingRepository(db)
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
	wantCredits := []persistence.LocalProviderCredit{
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
