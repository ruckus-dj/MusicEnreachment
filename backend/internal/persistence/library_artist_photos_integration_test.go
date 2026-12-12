//go:build integration

package persistence

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestReadLibraryArtistPhotoBindingPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	repository := NewLibraryRepository(db)

	missingID := uuid.New()
	missing, err := repository.ReadLibraryArtistPhotoBinding(ctx, missingID)
	if err != nil {
		t.Fatal(err)
	}
	if missing.ArtistExists || len(missing.ProviderKeys) != 0 {
		t.Fatalf("missing artist binding = %#v", missing)
	}

	unlinkedID := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO local_artist(id,name,metadata) VALUES (?,?, '{}')`, unlinkedID, "Unlinked").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	unlinked, err := repository.ReadLibraryArtistPhotoBinding(ctx, unlinkedID)
	if err != nil {
		t.Fatal(err)
	}
	if !unlinked.ArtistExists || len(unlinked.ProviderKeys) != 0 {
		t.Fatalf("unlinked artist binding = %#v", unlinked)
	}

	providerID, otherProviderID := uuid.New(), uuid.New()
	artistID, providerArtistID, otherArtistID := uuid.New(), uuid.New(), uuid.New()
	mbid := uuid.NewString()
	if _, err := db.NewRaw(`INSERT INTO provider(id,code) VALUES (?, 'musicbrainz'), (?, 'other')`, providerID, otherProviderID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO local_artist(id,name,metadata) VALUES (?,?, '{}')`, artistID, "Linked").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?, 'Artist'), (?,?,?, 'Other')`,
		providerArtistID, providerID, mbid, otherArtistID, otherProviderID, uuid.NewString()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method) VALUES (?,?,?, 'manual'), (?,?,?, 'manual')`,
		providerID, providerArtistID, artistID, otherProviderID, otherArtistID, artistID).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	linked, err := repository.ReadLibraryArtistPhotoBinding(ctx, artistID)
	if err != nil {
		t.Fatal(err)
	}
	if !linked.ArtistExists || len(linked.ProviderKeys) != 1 || linked.ProviderKeys[0] != mbid {
		t.Fatalf("linked artist binding = %#v", linked)
	}
}

func TestLibraryArtistPhotoAdmissionAfterSkippedDeliveryPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	args := LibraryArtistPhotoArgs{ArtistID: uuid.New(), ArtistMBID: uuid.NewString()}
	admit := func() {
		t.Helper()
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return insertLibraryArtistPhotoJobTx(ctx, tx, client, args)
		}); err != nil {
			t.Fatal(err)
		}
	}
	admit()
	// A worker can finish without producing a photo, e.g. when a relink
	// invalidates the exact binding and it later changes back.
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE kind=?`, args.Kind()); err != nil {
		t.Fatal(err)
	}
	admit()
	admit()
	var completed, available int
	if err := db.NewRaw(`SELECT count(*) FILTER (WHERE state='completed'), count(*) FILTER (WHERE state='available')
		FROM river_job WHERE kind=? AND args->>'artist_id'=?`, args.Kind(), args.ArtistID.String()).
		Scan(ctx, &completed, &available); err != nil || completed != 1 || available != 1 {
		t.Fatalf("completed=%d available=%d, want one of each: %v", completed, available, err)
	}
	var lastID int64
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=max_attempts,attempted_at=now()
		WHERE kind=? AND state='available' RETURNING id`, args.Kind()).Scan(ctx, &lastID); err != nil {
		t.Fatal(err)
	}
	admit()
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, lastID); err != nil {
		t.Fatal(err)
	}
	repository := NewLibraryRepository(db)
	if err := repository.RecoverLibraryArtworkDeliveries(ctx, lastID, client); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	if err := db.NewRaw(`SELECT river_job_id FROM library_artwork_delivery d JOIN river_job j ON j.id=d.river_job_id
		WHERE j.state='available' AND j.kind=?`, args.Kind()).Scan(ctx, &ids); err != nil || len(ids) != 1 || ids[0] <= lastID {
		t.Fatalf("new request failed to renew final photo delivery: %v, %v", ids, err)
	}
}
