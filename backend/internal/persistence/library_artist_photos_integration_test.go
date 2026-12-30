//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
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
	if _, err := db.NewRaw(testpostgres.ManualBindingSQL("artist", 2),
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

	// The detached photo demand must survive pruning and retain a negative
	// outcome independent of River history or an in-process negative cache.
	registry := settings.New(NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://provider.invalid"); err != nil {
		t.Fatal(err)
	}
	cfg, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source, err := NewProviderCacheRepository(db).ResolveMusicBrainzSource(ctx, cfg.BaseURL+"/ws/2", cfg.Identity)
	if err != nil {
		t.Fatal(err)
	}
	link := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Linked');
		INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Linked')`,
		args.ArtistID, link, source.ProviderID, args.ArtistMBID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(testpostgres.ManualBindingSQL("artist", 1), source.ProviderID, link, args.ArtistID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	claim := func(id int64) context.Context {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp() WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		row, err := client.JobGet(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		work, err := WithMediaDelivery(ctx, db, client, row)
		if err != nil {
			t.Fatal(err)
		}
		return work
	}
	work := claim(ids[0])
	policy, err := registry.GetMediaPolicy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := MediaPolicy(work, policy.ArtistImages); err != nil {
		t.Fatal(err)
	}
	if err := DeferMediaLookup(work, source.ID, cfg.Identity, "artist", args.ArtistMBID, time.Now()); !errors.Is(err, ErrMediaHandoff) {
		t.Fatalf("photo handoff: %v", err)
	}
	var op uuid.UUID
	var attempt int
	if err := db.NewRaw(`SELECT mb_operation_id,mb_attempt FROM library_artwork_delivery WHERE river_job_id=?`, ids[0]).
		Scan(ctx, &op, &attempt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, ids[0]); err != nil {
		t.Fatal(err)
	}
	admit()
	if err := repository.RecoverLibraryArtworkDeliveries(ctx, ids[0], client); err != nil {
		t.Fatal(err)
	}
	var live int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND state='available'`, args.Kind()).Scan(ctx, &live); err != nil || live != 0 {
		t.Fatalf("photo was executable before outcome: %d, %v", live, err)
	}
	for range 2 {
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return ResolveMediaLookupTx(ctx, tx, client, op, attempt, "failure", "")
		}); err != nil {
			t.Fatal(err)
		}
	}
	var next int64
	if err := db.NewRaw(`SELECT river_job_id FROM library_artwork_delivery WHERE mb_operation_id=? AND mb_attempt=?`,
		op, attempt).Scan(ctx, &next); err != nil || next == ids[0] {
		t.Fatalf("photo successor: %d, %v", next, err)
	}
	for range 2 {
		resumed := claim(next)
		if raw, handled, err := MediaLookupResult(resumed, cfg.Identity, "artist", args.ArtistMBID); err != nil || !handled || raw != nil {
			t.Fatalf("negative lookup lost: %t, %v", handled, err)
		}
		if _, _, err := MediaLookupResult(resumed, cfg.Identity, "artist", uuid.NewString()); !errors.Is(err, ErrCoverFrontStale) {
			t.Fatalf("foreign artist consumed receipt: %v", err)
		}
	}
}
