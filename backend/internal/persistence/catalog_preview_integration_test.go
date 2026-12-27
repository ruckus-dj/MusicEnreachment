//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Exercise the SQL join from CURRENT to the configured source's accepted
// release tracks while the saved album edition belongs to another catalog.
func TestPreviewCatalogPrioritiesPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := preparePublicationResultFixture(t)
	repo := NewSetupManagerRepository(base.db)
	if committed, err := repo.CommitPublicationResult(ctx, base.guard, publicationResultForFixture(base)); err != nil || !committed {
		t.Fatalf("establish CURRENT publication = %v, %v", committed, err)
	}
	f := prepareBoundPublicationProvider(t, base)
	exec := musicBrainzMergeTestExec(t, ctx, base.db)
	exec(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, pendingGraphMusicBrainzWebsite)
	local := bindAlbumReviewLocalEdition(t, f)
	exec(`INSERT INTO metadata_edition(release_id,provider_id,provider_release_id,pinned,admitted)
		VALUES (?,?,?,false,true)`, f.release, localProviderID, local)
	var mb uuid.UUID
	if err := base.db.NewRaw(`SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id=? AND provider_id=?`, f.release, f.source.ProviderID).Scan(ctx, &mb); err != nil {
		t.Fatal(err)
	}

	state := func(db bun.IDB) string {
		t.Helper()
		var snapshot string
		if err := db.NewRaw(`SELECT jsonb_build_array(r.matching_review,
			(SELECT jsonb_agg(c ORDER BY c.request_id) FROM catalog_priority_receipt c),
			(SELECT jsonb_agg(e ORDER BY e.position_id) FROM metadata_edition e WHERE e.release_id=r.id),
			(SELECT jsonb_agg(p ORDER BY p.position_id) FROM track_publication p),
			(SELECT jsonb_agg(q ORDER BY q.output_epoch,q.position_id) FROM publication_reconciliation_request q),
			(SELECT jsonb_agg(d ORDER BY d.output_epoch,d.position_id,d.scope) FROM publication_reconciliation_dirty_scope d),
			(SELECT count(*) FROM operation), (SELECT count(*) FROM river_job))::text
			FROM local_release r WHERE r.id=?`, f.release).Scan(ctx, &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	read := func() (CatalogPriorityAlbum, string) {
		t.Helper()
		before := state(base.db)
		result, err := repo.PreviewCatalogPriorities(ctx)
		if err != nil || result.Token == "" || len(result.Albums) != 1 {
			t.Fatalf("preview = %+v, %v", result, err)
		}
		if state(base.db) != before {
			t.Fatal("preview changed album, publication or job state")
		}
		return result.Albums[0], result.Token
	}
	preview := func(covered int) string {
		t.Helper()
		album, token := read()
		if album.ReleaseID != f.release || album.Current == nil || album.Current.ProviderReleaseID != local ||
			album.Proposed == nil || album.Proposed.ProviderReleaseID != mb || album.Coverage == nil ||
			*album.Coverage != (CatalogPriorityCoverage{Covered: covered, Total: 1}) {
			t.Fatalf("album %v current=%+v proposed=%+v coverage=%+v reason=%s, want Local to MB with %d/1",
				album.ReleaseID, album.Current, album.Proposed, album.Coverage, album.Reason, covered)
		}
		return token
	}

	token := preview(1)
	if preview(1) != token {
		t.Fatal("unchanged preview produced a different token")
	}
	if err := repo.SetCatalogPolicy(ctx, "musicbrainz", 5, true); err != nil {
		t.Fatal(err)
	}
	updated := preview(1)
	if updated == token {
		t.Fatal("priority change with the same candidate retained the token")
	}

	conflict := func(id uuid.UUID, token string) {
		t.Helper()
		before := state(base.db)
		if _, err := repo.ConfirmCatalogPriorities(ctx, id, token); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("confirmation conflict = %v", err)
		}
		if state(base.db) != before {
			t.Fatal("rejected confirmation changed persisted state")
		}
	}
	confirm := func(id uuid.UUID, token string) {
		t.Helper()
		if result, err := repo.ConfirmCatalogPriorities(ctx, id, token); err != nil || result.Applied != 1 {
			t.Fatalf("confirmation = %+v, %v", result, err)
		}
	}
	var current string
	if err := base.db.NewRaw(`SELECT to_jsonb(p)::text FROM track_publication p WHERE position_id=?`, f.position).Scan(ctx, &current); err != nil {
		t.Fatal(err)
	}
	// The edition and dirty scope commit together. CURRENT changes only on publication.
	checkEdition := func(edition uuid.UUID, scope string) int64 {
		t.Helper()
		var requested int64
		if err := base.db.NewRaw(`SELECT q.requested_generation FROM publication_reconciliation_request q
			JOIN publication_reconciliation_dirty_scope d USING (output_epoch,position_id)
			JOIN track_publication p ON p.position_id=q.position_id AND p.epoch=q.output_epoch
			JOIN metadata_edition e ON e.release_id=? AND e.position_id IS NULL
			WHERE p.position_id=? AND to_jsonb(p)=?::jsonb AND e.admitted AND NOT e.pinned AND e.provider_release_id=?
			AND d.scope IN (?,?) GROUP BY q.requested_generation
			HAVING bool_and(d.scope=? AND d.generation=q.requested_generation AND (d.provider_delta IS NOT NULL)=?)`,
			f.release, f.position, current, edition, localReviewScope, musicbrainzMetadataReconciliationScope, scope, edition == mb).
			Scan(ctx, &requested); err != nil {
			t.Fatalf("automatic edition %v with %s and unchanged CURRENT: %v", edition, scope, err)
		}
		return requested
	}
	requestID := uuid.New()
	conflict(requestID, token)
	// UUID order makes the pinned Local position run before the MB position.
	// An invalid second CURRENT must roll back even the first request and wake.
	first := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	exec(`INSERT INTO release_track(id,release_id,track_id,medium,position)
		SELECT ?,release_id,track_id,medium,position+1 FROM release_track WHERE id=?`, first, f.position)
	var sibling TrackPublication
	if err := base.db.NewSelect().Model(&sibling).Where("position_id=?", f.position).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	sibling.PositionID, sibling.Generation, sibling.RelativePath = first, uuid.New(), "album/pinned.flac"
	if _, err := base.db.NewInsert().Model(&sibling).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetMetadataEdition(ctx, f.release, first, local); err != nil {
		t.Fatal(err)
	}
	listener, err := pgx.Connect(ctx, testpostgres.URL(t, base.db))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close(ctx) }()
	if _, err := listener.Exec(ctx, "LISTEN "+PublicationReconciliationWakeChannel); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE track_publication SET actual_metadata='{}' WHERE position_id=?`, f.position)
	_, invalid := read()
	conflict(requestID, invalid)
	exec(`UPDATE track_publication SET actual_metadata=?::jsonb WHERE position_id=?`, string(sibling.ActualMetadata), f.position)
	mixed, updated := read()
	if mixed.Reason != "change" || mixed.PinnedPositions != 1 || mixed.Coverage == nil || mixed.Coverage.Covered != 2 {
		t.Fatalf("mixed preview = %+v", mixed)
	}
	confirm(requestID, updated)
	if _, err := listener.Exec(ctx, "SELECT pg_notify($1,'done')", PublicationReconciliationWakeChannel); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	prefix := base.guard.Epoch.String() + ":"
	for _, want := range []string{prefix + first.String(), prefix + f.position.String(), "done"} {
		if wake, err := listener.WaitForNotification(wait); err != nil || wake.Payload != want {
			t.Fatalf("wake = %+v, %v, want %s", wake, err, want)
		}
	}
	var pinned bool
	if err := base.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM metadata_edition e
		JOIN publication_reconciliation_request q USING(position_id)
		JOIN publication_reconciliation_dirty_scope d USING(output_epoch,position_id)
		WHERE e.position_id=? AND e.pinned AND e.provider_release_id=? AND q.output_epoch=?
		AND d.scope=? AND d.generation=q.requested_generation)`, first, local, base.guard.Epoch, localReviewScope).Scan(ctx, &pinned); err != nil || !pinned {
		t.Fatalf("pinned Local request = %v, %v", pinned, err)
	}
	// Restore the single-position fixture before reversing the album choice.
	exec(`DELETE FROM publication_reconciliation_request WHERE position_id=?`, first)
	exec(`DELETE FROM track_publication WHERE position_id=?`, first)
	exec(`DELETE FROM release_track WHERE id=?`, first)
	mbGeneration := checkEdition(mb, musicbrainzMetadataReconciliationScope)
	if err := repo.SetCatalogPolicy(ctx, "musicbrainz", 30, true); err != nil {
		t.Fatal(err)
	}
	back, reverse := read()
	if back.Reason != "change" || back.Current == nil || back.Current.ProviderReleaseID != mb ||
		back.Proposed == nil || back.Proposed.ProviderReleaseID != local {
		t.Fatalf("expected automatic MusicBrainz to Local change: %+v", back)
	}
	conflict(requestID, reverse)
	confirm(uuid.New(), reverse)
	if checkEdition(local, localReviewScope) <= mbGeneration {
		t.Fatal("Local did not supersede the MusicBrainz request")
	}
	before := state(base.db)
	confirm(requestID, updated)
	if state(base.db) != before {
		t.Fatal("replay overwrote the newer Local decision or reconciliation work")
	}
	testCatalogCardFence(t, f)

	// Identity still supplies full track coverage, but the endpoint has no active projection.
	if err := repo.SetCatalogPolicy(ctx, "musicbrainz", 5, true); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE app_setting SET setting_value='https://missing.example' WHERE setting_name='musicbrainz_base_url'`)
	conflict(uuid.New(), preview(1))
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_base_url'`, pendingGraphMusicBrainzWebsite)
	updated = preview(1)
	generation := uuid.New()
	exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, generation, f.position)
	if preview(1) == updated {
		t.Fatal("new CURRENT generation retained the token")
	}
	exec(`UPDATE metadata_edition SET pinned=true WHERE release_id=?`, f.release)
	if pinned, _ := read(); pinned.Reason != "fixed" {
		t.Fatalf("album pin ignored: %+v", pinned)
	}
	exec(`UPDATE metadata_edition SET pinned=false WHERE release_id=?`, f.release)
	assertConcurrentCatalogPin(t, f, local, preview(1), state)
	if pinned, _ := read(); pinned.PinnedPositions != 1 || pinned.Reason != "change" {
		t.Fatalf("position pin treated as an album pin: %+v", pinned)
	}
	exec(`UPDATE provider_source_release_track SET present=false
		WHERE provider_source_id=? AND release_id=?`, f.source.ID, mb)
	preview(1) // The live Local pin outranks the missing MusicBrainz position.
	if err := repo.SetMetadataEdition(ctx, f.release, f.position, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	missing := preview(0)
	exec(`UPDATE provider_source_entity SET content_revision=content_revision+1
		WHERE provider_source_id=? AND entity_kind='artist'`, f.source.ID)
	if preview(0) == missing {
		t.Fatal("album artist revision retained the preview token")
	}

	// Only the Local edition references this MusicBrainz recording and its artist.
	recordingID, recordingKey, artistKey := uuid.New(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Guest track')`,
		recordingID, f.source.ProviderID, recordingKey)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Guest')`,
		uuid.New(), f.source.ProviderID, artistKey)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,
		fields,field_evidence,authority,fetch_order,content_revision,last_successful_check_at) VALUES
		(?,?,'recording',?,jsonb_build_object('artist-credit',jsonb_build_array(jsonb_build_object(
			'name','Guest','artist',jsonb_build_object('id',?::text,'name','Guest')))),
			'{"artist-credit":{"authority":3,"fetch_order":1}}'::jsonb ||
				jsonb_build_object(?::text,'{"authority":3,"fetch_order":1}'::jsonb),3,1,1,now()),
		(?,?,'artist',?,'{"name":"Guest"}','{"name":{"authority":3,"fetch_order":1}}',3,1,1,now())`,
		f.source.ID, f.source.ProviderID, recordingKey, artistKey, DirectRecordingLookupEvidence,
		f.source.ID, f.source.ProviderID, artistKey)
	exec(`UPDATE provider_release_track SET recording_id=? WHERE release_id=?`, recordingID, local)
	prior := preview(0)
	for _, card := range []graphIdentity{{kind: "recording", key: recordingKey}, {kind: "artist", key: artistKey}} {
		exec(`UPDATE provider_source_entity SET content_revision=content_revision+1
			WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`, f.source.ID, card.kind, card.key)
		next := preview(0)
		if next == prior {
			t.Fatalf("Local-linked MusicBrainz %s revision retained the preview token", card.kind)
		}
		prior = next
	}
	for _, code := range []string{"musicbrainz", "local"} {
		if err := repo.SetCatalogPolicy(ctx, code, 5, false); err != nil {
			t.Fatal(err)
		}
	}
	if disabled, _ := read(); disabled.Reason != "unavailable" || disabled.Current == nil || disabled.Current.ProviderReleaseID != local {
		t.Fatalf("disabled catalogs must preserve the admitted edition: %+v", disabled)
	}
	seedLocalNoopAuthority(t, ctx, base.db, base.guard.Epoch, f.position, generation)
	if manual, _ := read(); manual.Reason != "fixed" {
		t.Fatalf("manual source ignored: %+v", manual)
	}
	exec(`UPDATE publication_namespace_state SET output_epoch=? WHERE singleton`, uuid.New())
	if result, err := repo.PreviewCatalogPriorities(ctx); err != nil || len(result.Albums) != 0 {
		t.Fatalf("old epoch included: %+v, %v", result, err)
	}
}

func assertConcurrentCatalogPin(t *testing.T, f pendingGraphFixture, local uuid.UUID, token string, state func(bun.IDB) string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := f.f.db
	writer, pid := beginPublicationNamespaceBlocker(t, ctx, db)
	// No position pin exists yet. The INSERT takes FOR KEY SHARE on the binding.
	if err := pinMetadataEdition(ctx, writer, f.release, f.position, local); err != nil {
		t.Fatal(err)
	}
	want := state(writer)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := f.repo.ConfirmCatalogPriorities(ctx, uuid.New(), token)
		done <- err
	}()
	defer func() {
		cancel()
		_ = writer.Rollback()
		<-done
	}()
	waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
	var waiting bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database()
		AND ?=ANY(pg_blocking_pids(pid)) AND starts_with(query,'SELECT provider_release_id FROM provider_local_release')
		AND strpos(query,'FOR UPDATE')>0)`, pid).Scan(ctx, &waiting); err != nil || !waiting {
		t.Fatalf("confirmation waiting for the release binding = %v, %v", waiting, err)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation after concurrent position pin = %v", err)
	}
	if state(db) != want {
		t.Fatal("expected only the new position pin to commit")
	}
}
