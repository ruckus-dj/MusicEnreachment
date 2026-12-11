//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestNewLibraryReleaseAdmitsArtistPhotoAtomicallyPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	client := newSourceRepublishRiverClient(t, ctx, db)
	artistID, unboundID, artistMBID, providerArtistID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var providerID uuid.UUID
	if err := db.NewRaw(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')
		ON CONFLICT (code) DO UPDATE SET code=EXCLUDED.code RETURNING id`, uuid.New()).Scan(ctx, &providerID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?, 'Linked Artist'), (?, 'Local Artist')`, artistID, unboundID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Linked Artist')`,
		providerArtistID, providerID, artistMBID.String()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method)
		VALUES (?,?,?,'manual')`, providerID, providerArtistID, artistID).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	releaseID := uuid.New()
	request := LibraryReleaseCreateRequest{
		ReleaseID: &releaseID, Title: "New release",
		Credits: []LibraryReleaseCreateCredit{
			{ArtistRef: LibraryReleaseCreateArtistRef{Kind: "existing", ID: artistID}, CreditName: "Linked Artist"},
			{ArtistRef: LibraryReleaseCreateArtistRef{Kind: "existing", ID: unboundID}, CreditName: "Local Artist"},
		},
	}
	injected := errors.New("injected failure after River insert")
	repo := NewLibraryRepository(db).WithArtistPhotoJobs(failAfterArtistPhotoInsert{RiverInserter: client, err: injected})
	if _, err := repo.CreateStandaloneRelease(ctx, request); !errors.Is(err, injected) {
		t.Fatalf("create release with failed queue insert: %v; want injected failure", err)
	}
	var releaseCount, photoCount int
	if err := db.NewRaw(`SELECT count(*) FROM local_release WHERE id=?`, releaseID).Scan(ctx, &releaseCount); err != nil || releaseCount != 0 {
		t.Fatalf("rolled-back release count=%d err=%v; want no release", releaseCount, err)
	}
	kind := (LibraryArtistPhotoArgs{}).Kind()
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, kind).Scan(ctx, &photoCount); err != nil || photoCount != 0 {
		t.Fatalf("rolled-back photo job count=%d err=%v; want no jobs", photoCount, err)
	}

	repo.WithArtistPhotoJobs(client)
	if _, err := repo.CreateStandaloneRelease(ctx, request); err != nil {
		t.Fatal(err)
	}
	nextRelease := uuid.New()
	request.ReleaseID = &nextRelease
	if _, err := repo.CreateStandaloneRelease(ctx, request); err != nil {
		t.Fatal(err)
	}
	var jobs []struct {
		ArtistID string
		MBID     string
		Queue    string
	}
	if err := db.NewRaw(`SELECT args->>'artist_id' AS artist_id,args->>'artist_mbid' AS mbid,queue FROM river_job WHERE kind=?`, kind).Scan(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ArtistID != artistID.String() || jobs[0].MBID != artistMBID.String() || jobs[0].Queue != LibraryArtistPhotoQueue {
		t.Fatalf("photo jobs = %+v; want one exact job, no duplicates or local-only artist", jobs)
	}
	var missing, replacement int64
	if err := db.NewRaw(`DELETE FROM river_job WHERE kind=? RETURNING id`, kind).Scan(ctx, &missing); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverLibraryArtworkDeliveries(ctx, missing, failAfterArtistPhotoInsert{RiverInserter: client, err: injected}); !errors.Is(err, injected) {
		t.Fatalf("artwork redelivery did not roll back: %v", err)
	}
	if err := repo.RecoverLibraryArtworkDeliveries(ctx, missing, client); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT j.id FROM river_job j JOIN library_artwork_delivery d ON d.river_job_id=j.id
		WHERE j.kind=? AND j.args->>'artist_id'=? AND j.args->>'artist_mbid'=?`, kind, artistID.String(), artistMBID.String()).
		Scan(ctx, &replacement); err != nil || replacement == missing {
		t.Fatalf("photo replacement id=%d after lost %d: %v", replacement, missing, err)
	}
}

type failAfterArtistPhotoInsert struct {
	RiverInserter
	err error
}

func (inserter failAfterArtistPhotoInsert) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if _, err := inserter.RiverInserter.InsertTx(ctx, tx, args, opts); err != nil {
		return nil, err
	}
	return nil, inserter.err
}
