//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

var errEnrichmentInsert = errors.New("injected enrichment insert failure")

type failSecondEnrichmentInsert struct {
	RiverInserter
	calls   int
	firstID int64
}

func (inserter *failSecondEnrichmentInsert) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	inserter.calls++
	if inserter.calls == 2 {
		return nil, errEnrichmentInsert
	}
	result, err := inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
	if err == nil {
		inserter.firstID = result.Job.ID
	}
	return result, err
}

type enrichmentInsertFinalDuplicate struct {
	RiverInserter
	jobID int64
}

func (inserter *enrichmentInsertFinalDuplicate) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	first, err := inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return nil, err
	}
	inserter.jobID = first.Job.ID
	if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=max_attempts,attempted_at=now() WHERE id=$1`, inserter.jobID); err != nil {
		return nil, err
	}
	return inserter.RiverInserter.InsertTx(ctx, tx, args, opts)
}

func TestProviderCatalogEnrichmentDispatchRollsBackPagePostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	const release = "10000000-0000-4000-8000-000000000001"
	const fields = `{"normalized_tracks":[{"recording_provider_key":"20000000-0000-4000-8000-000000000001"},{"recording_provider_key":"20000000-0000-4000-8000-000000000002"},{"recording_provider_key":"20000000-0000-4000-8000-000000000003"}]}`
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,fields,field_evidence,authority,complete,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'release',?,?::jsonb,'{"__tracks":{"authority":3,"fetch_order":1},"normalized_tracks":{"authority":3,"fetch_order":1}}',3,true,1,1,now())`,
		source.ID, provider.ID, release, fields); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_musicbrainz_enrichment
		(provider_source_id,configuration_identity,predecessor_kind,predecessor_mbid,content_revision)
		VALUES (?,'config','release',?,1)`, source.ID, release); err != nil {
		t.Fatal(err)
	}
	failing := &failSecondEnrichmentInsert{RiverInserter: client}
	n, err := repo.DispatchMusicBrainzEnrichmentPage(ctx, failing, source, 2)
	if n != 0 || !errors.Is(err, errEnrichmentInsert) || failing.calls != 2 || failing.firstID == 0 {
		t.Fatalf("failed dispatch: inserted=%d calls=%d first job=%d err=%v", n, failing.calls, failing.firstID, err)
	}
	var offset, jobs, predecessors int
	var settled bool
	if err := db.NewRaw(`SELECT next_offset, settled_at IS NOT NULL FROM provider_musicbrainz_enrichment
		WHERE provider_source_id=? AND predecessor_kind='release' AND predecessor_mbid=? AND content_revision=1`, source.ID, release).Scan(ctx, &offset, &settled); err != nil || offset != 0 || settled {
		t.Fatalf("rolled-back intent: offset=%d settled=%v err=%v", offset, settled, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=? AND complete AND content_revision=1 AND fields=?::jsonb`, source.ID, release, fields).Scan(ctx, &predecessors); err != nil || predecessors != 1 {
		t.Fatalf("accepted predecessor count=%d err=%v", predecessors, err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, (MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &jobs); err != nil || jobs != 0 {
		t.Fatalf("rolled-back jobs=%d err=%v", jobs, err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 2 {
		t.Fatalf("retry dispatch: inserted=%d err=%v", n, err)
	}
	if err := db.NewRaw(`SELECT next_offset, settled_at IS NOT NULL FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID).Scan(ctx, &offset, &settled); err != nil || offset != 2 || settled {
		t.Fatalf("retried intent: offset=%d settled=%v err=%v", offset, settled, err)
	}
	var keys []string
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=? ORDER BY args->>'mbid'`, (MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &keys); err != nil || fmt.Sprint(keys) != "[20000000-0000-4000-8000-000000000001 20000000-0000-4000-8000-000000000002]" {
		t.Fatalf("retried page keys=%v err=%v", keys, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE kind=?`, (MusicBrainzCatalogEntityArgs{}).Kind()); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 1 {
		t.Fatalf("final dispatch: inserted=%d err=%v", n, err)
	}
	if err := db.NewRaw(`SELECT next_offset, settled_at IS NOT NULL FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID).Scan(ctx, &offset, &settled); err != nil || offset != 3 || !settled {
		t.Fatalf("final intent: offset=%d settled=%v err=%v", offset, settled, err)
	}
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=? AND state='available'`, (MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &keys); err != nil || fmt.Sprint(keys) != "[20000000-0000-4000-8000-000000000003]" {
		t.Fatalf("final page keys=%v err=%v", keys, err)
	}
	var lostJobID int64
	if err := db.NewRaw(`DELETE FROM river_job WHERE kind=? AND state='available' RETURNING id`,
		(MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &lostJobID); err != nil {
		t.Fatal(err)
	}
	finalDuplicate := &enrichmentInsertFinalDuplicate{RiverInserter: client}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, finalDuplicate, source, 2)
	if err != nil || n != 0 || finalDuplicate.jobID == 0 {
		t.Fatalf("race with a final attempt: inserted=%d competing job=%d err=%v", n, finalDuplicate.jobID, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, finalDuplicate.jobID); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 1 {
		t.Fatalf("recover deleted delivery from the settled cursor: inserted=%d err=%v", n, err)
	}
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=? AND state='available' AND id<>?`,
		(MusicBrainzCatalogEntityArgs{}).Kind(), lostJobID).Scan(ctx, &keys); err != nil || fmt.Sprint(keys) != "[20000000-0000-4000-8000-000000000003]" {
		t.Fatalf("recovered keys=%v err=%v", keys, err)
	}

	// A newer predecessor request must redeliver the entity after discard
	// without sacrificing the failed delivery's history.
	prior := MusicBrainzCatalogEntityArgs{SourceID: source.ID, ConfigurationIdentity: "config", EntityKind: "recording", MBID: "20000000-0000-4000-8000-000000000004"}
	opts := prior.InsertOpts()
	old, err := client.Insert(ctx, prior, &opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=max_attempts,attempted_at=now() WHERE id=?`, old.Job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET fields=?::jsonb,content_revision=2
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		fmt.Sprintf(`{"normalized_tracks":[{"recording_provider_key":"%s"}]}`, prior.MBID), source.ID, release); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET content_revision=2,next_offset=0,settled_at=NULL
		WHERE provider_source_id=? AND predecessor_kind='release' AND predecessor_mbid=?`, source.ID, release); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 3)
	if err != nil || n != 0 {
		t.Fatalf("new request during last attempt: inserted=%d err=%v", n, err)
	}
	if err := db.NewRaw(`SELECT next_offset, settled_at IS NOT NULL FROM provider_musicbrainz_enrichment
		WHERE provider_source_id=? AND predecessor_kind='release' AND predecessor_mbid=?`, source.ID, release).
		Scan(ctx, &offset, &settled); err != nil || offset != 0 || settled {
		t.Fatalf("request during final attempt lost: offset=%d settled=%v err=%v", offset, settled, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, old.Job.ID); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 1 {
		t.Fatalf("new request after discard: inserted=%d err=%v", n, err)
	}
	var oldDiscarded, newAvailable bool
	if err := db.NewRaw(`SELECT bool_or(id=? AND state='discarded'), bool_or(id<>? AND state='available')
		FROM river_job WHERE kind=? AND args->>'mbid'=?`, old.Job.ID, old.Job.ID, prior.Kind(), prior.MBID).
		Scan(ctx, &oldDiscarded, &newAvailable); err != nil || !oldDiscarded || !newAvailable {
		t.Fatalf("old delivery retained=%v, replacement available=%v: %v", oldDiscarded, newAvailable, err)
	}
}

func TestProviderCatalogEnrichmentReconcilesBoundedAcceptedData(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	release := "10000000-0000-4000-8000-000000000001"
	recording := "20000000-0000-4000-8000-000000000001"
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,'config','30000000-0000-4000-8000-000000000001',1,now(),?::jsonb,'[{}]',1,now())`,
		source.ID, provider.ID, fmt.Sprintf(`["%s"]`, release)); err != nil {
		t.Fatal(err)
	}
	fields := fmt.Sprintf(`{"media":[{"tracks":[{"recording":{"id":"%[1]s"}}]}],"normalized_tracks":[{"recording_provider_key":"%[1]s"}]}`, recording)
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,fields,field_evidence,authority,complete,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'release',?,?::jsonb,'{"__tracks":{"authority":3,"fetch_order":1},"media":{"authority":3,"fetch_order":1},"normalized_tracks":{"authority":3,"fetch_order":1}}',3,true,1,1,now())`,
		source.ID, provider.ID, release, fields); err != nil {
		t.Fatal(err)
	}
	// Accepted data alone is not an implicit authorization to start work.
	n, err := repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 0 {
		t.Fatalf("without intent: inserted %d: %v", n, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_musicbrainz_enrichment
		(provider_source_id,configuration_identity,predecessor_kind,predecessor_mbid,content_revision)
		VALUES (?,'config','discography','30000000-0000-4000-8000-000000000001',1),
		       (?,'config','release',?,1)`, source.ID, source.ID, release); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 1 {
		t.Fatalf("first scan: inserted %d: %v", n, err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2)
	if err != nil || n != 0 {
		t.Fatalf("repeat scan: inserted %d: %v", n, err)
	}
	var mbid string
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=?`, (MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &mbid); err != nil || mbid != recording {
		t.Fatalf("job mbid %q: %v", mbid, err)
	}
	// A saturated budget may skip the existing duplicate, but must not advance
	// past the next missing recording.
	second := "20000000-0000-4000-8000-000000000002"
	updated := fmt.Sprintf(`{"media":[{"tracks":[{"recording":{"id":"%[1]s"}},{"recording":{"id":"%[2]s"}}]}],
		"normalized_tracks":[{"recording_provider_key":"%[1]s"},{"recording_provider_key":"%[2]s"}]}`, recording, second)
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET fields=?::jsonb,content_revision=2 WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, updated, source.ID, release); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET content_revision=2,next_offset=0,settled_at=NULL WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 1)
	if err != nil || n != 0 {
		t.Fatalf("saturated scan: inserted %d: %v", n, err)
	}
	var offset int
	if err := db.NewRaw(`SELECT next_offset FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='release'`, source.ID).Scan(ctx, &offset); err != nil || offset != 1 {
		t.Fatalf("saturated cursor = %d: %v", offset, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE kind=?`, (MusicBrainzCatalogEntityArgs{}).Kind()); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 1)
	if err != nil || n != 1 {
		t.Fatalf("resumed scan: inserted %d: %v", n, err)
	}
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=? AND state='available'`, (MusicBrainzCatalogEntityArgs{}).Kind()).Scan(ctx, &mbid); err != nil || mbid != second {
		t.Fatalf("resumed job mbid %q: %v", mbid, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography SET release_count=70, content_revision=2,
		release_mbids=(SELECT jsonb_agg('10000000-0000-4000-8000-' || lpad(n::text,12,'0') ORDER BY n) FROM generate_series(1,70) n),
		release_hints=(SELECT jsonb_agg('{}'::jsonb ORDER BY n) FROM generate_series(1,70) n)
		WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET content_revision=2,next_offset=0,settled_at=NULL WHERE provider_source_id=? AND predecessor_kind='discography'`, source.ID); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 64)
	if err != nil || n != 63 {
		t.Fatalf("bounded page: inserted %d: %v", n, err)
	}
	if err := db.NewRaw(`SELECT next_offset FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='discography'`, source.ID).Scan(ctx, &offset); err != nil || offset != 64 {
		t.Fatalf("bounded cursor = %d: %v", offset, err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 64)
	if err != nil || n != 1 {
		t.Fatalf("remaining budget: inserted %d: %v", n, err)
	}
	if err := db.NewRaw(`SELECT next_offset FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='discography'`, source.ID).Scan(ctx, &offset); err != nil || offset != 65 {
		t.Fatalf("budget cursor = %d: %v", offset, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist_discography SET content_revision=3 WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	n, err = repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 64)
	if err != nil || n != 0 {
		t.Fatalf("stale predecessor: inserted %d: %v", n, err)
	}
	var settled bool
	if err := db.NewRaw(`SELECT settled_at IS NOT NULL FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_kind='discography'`, source.ID).Scan(ctx, &settled); err != nil || !settled {
		t.Fatalf("stale intent settled = %v: %v", settled, err)
	}
	source.ConfigurationIdentity = "stale"
	if _, err := repo.DispatchMusicBrainzEnrichmentPage(ctx, client, source, 2); err == nil {
		t.Fatal("stale configuration accepted")
	}
}
