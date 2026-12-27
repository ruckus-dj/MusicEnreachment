//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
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
		if err := db.NewRaw(`SELECT jsonb_build_array(r.matching_review,r.metadata,r.metadata_revision,
			(SELECT to_jsonb(pos) FROM release_track pos WHERE pos.id=?),
			(SELECT jsonb_agg(c ORDER BY c.request_id) FROM catalog_priority_receipt c),
			(SELECT jsonb_agg(e ORDER BY e.position_id) FROM metadata_edition e WHERE e.release_id=r.id),
			(SELECT jsonb_agg(p ORDER BY p.position_id) FROM track_publication p),
			(SELECT jsonb_agg(q ORDER BY q.output_epoch,q.position_id) FROM publication_reconciliation_request q),
			(SELECT jsonb_agg(d ORDER BY d.output_epoch,d.position_id,d.scope) FROM publication_reconciliation_dirty_scope d),
			(SELECT count(*) FROM operation), (SELECT count(*) FROM river_job))::text
			FROM local_release r WHERE r.id=?`, f.position, f.release).Scan(ctx, &snapshot); err != nil {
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

	// Exercise the actual CURRENT joins and savepoint without changing the
	// manual fixture used below. The fresh score names a different member.
	tx, err := base.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		t.Fatal(err)
	}
	write := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	write(`DELETE FROM provider_local_track WHERE binding_release_id=?`, local)
	write(`DELETE FROM provider_local_release WHERE provider_release_id=?`, local)
	write(`UPDATE provider_local_release SET method='automatic',decision_origin='matching' WHERE provider_release_id=?`, mb)
	write(`INSERT INTO metadata_edition(release_id,provider_id,provider_release_id,pinned,admitted) VALUES (?,?,?,false,true)`, f.release, f.source.ProviderID, mb)
	write(`INSERT INTO media_metadata_result(id,winning_result_id,source_sha256,observed_tags,provenance,observed_at)
		SELECT ?,?,source_sha256,'{"TITLE":["Local track"]}','{}',now() FROM track_publication WHERE position_id=?`, uuid.New(), uuid.New(), f.position)
	// Local.Save provisioned provider_track. The publication fixture inserted
	// local_track via raw SQL, so seed track_binding before the first link.
	if err := testpostgres.SeedCatalogRevisionsTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := lockPublishedCatalog(ctx, tx, PublishedSearchArgs{Code: "local"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := lockMatchingLocalCatalogEvidenceTx(ctx, tx, []uuid.UUID{local}, false); err != nil {
		t.Fatal(err)
	}
	layout, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, []uuid.UUID{local})
	if err != nil {
		t.Fatal(err)
	}
	row := layout.Releases[0]
	member := domain.MediaVariantID{9}
	receipt := catalogApplyReceipt{Code: "musicbrainz", OperationID: uuid.New(), ProviderReleaseID: mb, LocalReleaseID: f.release,
		Positions: map[domain.MediaVariantID]catalogPosition{member: {f.position, uuid.New()}}}
	group := uuid.New()
	result := LocalCatalogResult{ReleaseIDs: []uuid.UUID{local}, Evidence: mustJSON(map[string]any{"evaluation_decision": map[string]any{
		"version": MatchingDecisionVersion, "group_id": group, "outcome": "unique",
		"selected_release": map[string]any{"provider_release_id": local, "provider_release_key": row.ProviderKey},
		"assignments":      []FrozenMatchingAssignment{{FileMemberID: member, ProviderTrackID: row.Tracks[0].ID, Medium: 1, Position: 1}},
	}})}
	score := func(_ context.Context, code string, album PublishedAlbum) (PublishedSearchResult, error) {
		if code != "local" || album.Generations[f.position] != base.guard.CandidateGeneration || album.Snapshot.Releases[0].ID != local {
			t.Fatal("late result did not score the CURRENT album and accepted edition")
		}
		return PublishedSearchResult{Target: local, Pairs: []MatchingLayoutDecisionAssignment{
			{FileMemberID: album.Positions[f.position], ProviderTrackID: row.Tracks[0].ID},
		}}, nil
	}
	// A CURRENT miss must still reach the receipt guard for an unpublished
	// member. This synthetic group has no generation authorizing the write.
	decision, err := decodePersistedMatchingDecision(result.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	secondary := secondaryEdition{args: PublishedSearchArgs{Code: "local"}, provider: localProviderID, decision: decision}
	secondary.snapshot.Releases = layout.Releases
	unpublished := receipt
	unpublished.Positions = map[domain.MediaVariantID]catalogPosition{member: {uuid.New(), uuid.New()}}
	for _, target := range []uuid.UUID{uuid.Nil, local} {
		miss := func(context.Context, string, PublishedAlbum) (PublishedSearchResult, error) {
			return PublishedSearchResult{Target: target}, nil
		}
		if err := secondary.bind(ctx, tx, unpublished, miss); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("CURRENT miss bypassed unpublished receipt validation: %v", err)
		}
	}
	// A shared track conflicts after release insertion. The savepoint
	// must leave neither a binding nor a publication request behind.
	shared := uuid.New()
	write(`INSERT INTO release_track(id,release_id,track_id,medium,position)
		SELECT ?,release_id,track_id,medium,position+1 FROM release_track WHERE id=?`, shared, f.position)
	unchanged := state(tx)
	if err := receipt.linkLocal(ctx, tx, group, result, score); err != nil {
		t.Fatal(err)
	}
	var linked bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM provider_local_release WHERE provider_release_id=?)`, local).Scan(ctx, &linked); err != nil || linked || state(tx) != unchanged {
		t.Fatalf("shared track left a partial secondary binding: %v, %v", linked, err)
	}
	write(`DELETE FROM release_track WHERE id=?`, shared)
	unchanged = state(tx)
	for _, fill := range []bool{false, true} {
		if fill {
			write(`DELETE FROM provider_local_track WHERE binding_release_id=?`, local)
		}
		if err := receipt.linkLocal(ctx, tx, group, result, score); err != nil {
			t.Fatal(err)
		}
		source, err := readMetadataSource(ctx, tx, f.release)
		if err != nil || len(source.Tracks) != 1 || len(source.Tracks[0].Choices) != 2 ||
			source.Tracks[0].Choices[0].Covered != 1 || source.Tracks[0].Choices[1].Covered != 1 || state(tx) != unchanged {
			t.Fatalf("CURRENT secondary binding fill=%v: %+v, %v", fill, source, err)
		}
	}
	// Review a new Local edition while MusicBrainz still supplies CURRENT.
	// Roll back just this branch so promotion below starts with the original pair.
	write(`SAVEPOINT before_replacement`)
	second, secondTrack := uuid.New(), uuid.New()
	write(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Second edition')`,
		second, localProviderID, second.String())
	write(`INSERT INTO provider_release_artist_credit(provider_id,release_id,position,artist_id)
		SELECT provider_id,?,position,artist_id FROM provider_release_artist_credit WHERE release_id=? AND present`, second, local)
	write(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		SELECT ?,provider_id,?,recording_id,medium,position,displayed_number FROM provider_release_track WHERE id=?`,
		secondTrack, second, row.Tracks[0].ID)
	if err := testpostgres.SeedCatalogRevisionsTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := requestPublishedLocalChanges(ctx, tx, second); err != nil {
		t.Fatal(err)
	}
	reviewAt := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	changes := PublishedSearchArgs{Code: "local", ReleaseID: f.release, LocalChanges: true, DeliveryID: uuid.New()}
	write(`UPDATE catalog_search_schedule SET delivery_id=?,retry_after=? WHERE release_id=? AND code='local'`,
		changes.DeliveryID, reviewAt.Add(time.Minute), f.release)
	cache := ProviderCacheRepository{db: tx}
	replace := func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
		if album.CurrentKey != row.ProviderKey || len(album.Snapshot.Releases) != 2 {
			return PublishedSearchResult{}, errors.New("Local review did not compare the incumbent and new edition")
		}
		return PublishedSearchResult{Target: second, Pairs: []MatchingLayoutDecisionAssignment{
			{FileMemberID: album.Positions[f.position], ProviderTrackID: secondTrack},
		}}, nil
	}
	if err := cache.ReviewPublishedLocalChanges(ctx, changes, reviewAt, replace); err != nil {
		t.Fatal(err)
	}
	assertReplacement := func() {
		t.Helper()
		var intact bool
		if err := tx.NewRaw(`SELECT b.provider_release_id=? AND p.provider_track_id=?
			AND s.delivery_id IS NULL AND s.retry_after IS NULL AND s.pending_local_editions='{}'::jsonb
			AND s.edition_event IS NULL
			FROM provider_local_release b JOIN release_track r ON r.release_id=b.local_release_id
			JOIN provider_local_track p ON p.provider_id=b.provider_id AND p.binding_release_id=b.provider_release_id
				AND p.local_track_id=r.track_id
			JOIN catalog_search_schedule s ON s.release_id=r.release_id AND s.code='local'
			WHERE r.id=? AND b.provider_id=?`, second, secondTrack, f.position, localProviderID).Scan(ctx, &intact); err != nil || !intact || state(tx) != unchanged {
			t.Fatalf("Local replacement, delivery or publication state changed unexpectedly: %v, %v", intact, err)
		}
	}
	assertReplacement()
	noScore := func(context.Context, string, PublishedAlbum) (PublishedSearchResult, error) {
		return PublishedSearchResult{}, errors.New("stale Local answer rescored an occupied edition")
	}
	// Both late delivery and replay still name the displaced edition.
	for range 2 {
		if err := receipt.linkLocal(ctx, tx, group, result, noScore); err != nil {
			t.Fatal(err)
		}
		assertReplacement()
	}
	write(`ROLLBACK TO SAVEPOINT before_replacement`)

	// A fresh pair can now promote Local. Replay the original MusicBrainz receipt.
	write(`INSERT INTO catalog_policy(code,priority,enabled) VALUES ('local',5,true)`)
	write(`DELETE FROM provider_local_track WHERE binding_release_id=?`, local)
	// Either pin blocks promotion, but the missing Local pair must still be stored.
	bindings := func() (string, string) {
		t.Helper()
		var protected, pair string
		if err := tx.NewRaw(`SELECT jsonb_build_array(
			(SELECT jsonb_agg(b ORDER BY b.provider_id,b.provider_release_id) FROM provider_local_release b),
			(SELECT jsonb_agg(b ORDER BY b.provider_id,b.provider_track_id) FROM provider_local_track b
				WHERE (b.provider_id,b.provider_track_id)<>(?,?)))::text,
			COALESCE((SELECT to_jsonb(b)::text FROM provider_local_track b JOIN release_track r ON r.track_id=b.local_track_id
				WHERE r.id=? AND b.provider_id=? AND b.provider_track_id=? AND b.binding_release_id=?
					AND b.method='automatic' AND b.decision_origin='matching'),'')`,
			localProviderID, row.Tracks[0].ID, f.position, localProviderID, row.Tracks[0].ID, local).Scan(ctx, &protected, &pair); err != nil {
			t.Fatal(err)
		}
		return protected, pair
	}
	for _, position := range []uuid.UUID{uuid.Nil, f.position} {
		write(`SAVEPOINT pinned_musicbrainz`)
		if err := pinMetadataEdition(ctx, tx, f.release, position, mb); err != nil {
			t.Fatal(err)
		}
		before := state(tx)
		protected, pair := bindings()
		if pair != "" {
			t.Fatalf("Local pair already present before delivery with MusicBrainz pin %v", position)
		}
		for attempt := range 2 {
			if err := receipt.linkLocal(ctx, tx, group, result, score); err != nil {
				t.Fatal(err)
			}
			after, linkedPair := bindings()
			if linkedPair == "" || attempt == 1 && linkedPair != pair {
				t.Fatalf("MusicBrainz pin %v, attempt %d: missing or changed automatic Local pair", position, attempt+1)
			}
			if after != protected || state(tx) != before {
				t.Fatalf("MusicBrainz pin %v, attempt %d: changed protected bindings, edition, review, CURRENT or work", position, attempt+1)
			}
			pair = linkedPair
		}
		write(`ROLLBACK TO SAVEPOINT pinned_musicbrainz`)
		write(`RELEASE SAVEPOINT pinned_musicbrainz`)
	}
	if err := receipt.linkLocal(ctx, tx, group, result, score); err != nil {
		t.Fatal(err)
	}
	var promoted bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM metadata_edition e
		JOIN release_track r ON r.release_id=e.release_id
		JOIN publication_reconciliation_dirty_scope d ON d.position_id=r.id
		WHERE e.position_id IS NULL AND e.provider_release_id=? AND r.id=? AND d.output_epoch=? AND d.scope=?)`,
		local, f.position, base.guard.Epoch, localReviewScope).Scan(ctx, &promoted); err != nil || !promoted {
		t.Fatalf("late Local promotion = %v, %v", promoted, err)
	}
	afterPromotion := state(tx)
	if err := receipt.linkLocal(ctx, tx, group, result, score); err != nil || state(tx) != afterPromotion {
		t.Fatalf("replay after Local promotion changed publication or job state: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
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
	checkEditionIn := func(db bun.IDB, edition uuid.UUID, scope string) int64 {
		t.Helper()
		var requested int64
		if err := db.NewRaw(`SELECT q.requested_generation FROM publication_reconciliation_request q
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
	checkEdition := func(edition uuid.UUID, scope string) int64 {
		t.Helper()
		return checkEditionIn(base.db, edition, scope)
	}

	requestID := uuid.New()
	conflict(requestID, token)
	// An explicit pin only changes the decision, even for published tracks.
	readSource := func(positions int) (MetadataSource, int) {
		t.Helper()
		hook := new(reconciliationBatchQueryCount)
		source, err := NewSetupManagerRepository(base.db.WithQueryHook(hook)).ReadMetadataSource(ctx, f.release)
		if err != nil || len(source.Tracks) != positions || hook.count == 0 {
			t.Fatalf("read %d positions: %v, %d queries, err=%v", positions, source, hook.count, err)
		}
		return source, hook.count
	}
	beforePin := state(base.db)
	single, statements := readSource(1)
	if err := repo.SetMetadataEditionIfCurrent(ctx, f.release, f.position, mb, single.Token); err != nil {
		t.Fatal(err)
	}
	pinnedSource, _ := readSource(1)
	if err := repo.SetMetadataEditionIfCurrent(ctx, f.release, f.position, uuid.Nil, pinnedSource.Token); err != nil {
		t.Fatal(err)
	}
	if state(base.db) != beforePin {
		t.Fatal("pin cycle changed CURRENT, publication requests, metadata or jobs")
	}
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
	pair, count := readSource(2)
	if count != statements {
		t.Fatalf("batch read took %d queries for two positions, want %d", count, statements)
	}
	if err := repo.SetMetadataEditionIfCurrent(ctx, f.release, first, local, pair.Token); err != nil {
		t.Fatal(err)
	}
	afterPin := state(base.db)
	if err := repo.SetMetadataEditionIfCurrent(ctx, f.release, f.position, mb, pair.Token); !errors.Is(err, ErrPublicationAdmissionConflict) || state(base.db) != afterPin {
		t.Fatalf("stale pin after another position changed: %v", err)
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
	// Exercise the actual binding write, saved choice and dirty scope in the
	// same snapshot. Roll back so explicit confirmation still sees its token.
	discover := func(edition uuid.UUID, scope string, additional *TrackPublication) {
		t.Helper()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		tx, err := base.db.BeginTx(ctx, nil)
		must(err)
		defer func() { must(tx.Rollback()) }()
		must(AcquireOutputAdmissionGate(ctx, tx))
		args := PublishedSearchArgs{ReleaseID: f.release, Code: "local"}
		provider := localProviderID
		if edition == mb {
			args.Code, provider = "musicbrainz", f.source.ProviderID
			args.SourceID, args.ConfigurationIdentity = f.source.ID, f.source.ConfigurationIdentity
		}
		must(lockPublishedCatalog(ctx, tx, args, nil))
		write := func(query string, values ...any) {
			t.Helper()
			_, err := tx.ExecContext(ctx, query, values...)
			must(err)
		}
		var track uuid.UUID
		must(tx.NewRaw(`SELECT provider_track_id FROM provider_local_track WHERE binding_release_id=?`, edition).Scan(ctx, &track))
		tracks := map[uuid.UUID]uuid.UUID{f.position: track}
		write(`DELETE FROM provider_local_track WHERE provider_track_id=?`, track)
		write(`DELETE FROM provider_local_release WHERE provider_release_id=?`, edition)
		var other uuid.UUID
		if additional != nil {
			// A second CURRENT and a distinct Local track on the same edition.
			localTrack := uuid.New()
			other = uuid.New()
			write(`INSERT INTO local_track(id,title) VALUES (?,'Second')`, localTrack)
			write(`INSERT INTO release_track(id,release_id,track_id,medium,position)
				SELECT ?,release_id,?,medium,position+1 FROM release_track WHERE id=?`, additional.PositionID, localTrack, f.position)
			const source = "second published source"
			second := PublicationAudioInput{
				MediaVariantID: sha256.Sum256([]byte(source)), SizeBytes: int64(len(source)),
				ProbeResultID: uuid.New(), AnalysisPolicyVersion: 1, FFProbeVersion: "7.1",
			}
			seedPublicationAudioEvidence(t, ctx, tx, &second)
			current := *additional
			current.SourceSHA256, current.SourceProbeResultID = second.MediaVariantID[:], &second.ProbeResultID
			_, err := tx.NewInsert().Model(&current).Exec(ctx)
			must(err)
			write(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
				SELECT ?,provider_id,release_id,recording_id,medium,position+1,'2' FROM provider_release_track WHERE id=?`, other, track)
			// Read both original variants through the same probe and metadata
			// joins used by published search before accepting the complete score.
			write(`INSERT INTO media_metadata_result(id,winning_result_id,source_sha256,observed_tags,provenance,observed_at)
				SELECT gen_random_uuid(),gen_random_uuid(),source_sha256,jsonb_build_object('TITLE',jsonb_build_array(t.title)),'{}',now()
				FROM track_publication p JOIN release_track r ON r.id=p.position_id JOIN local_track t ON t.id=r.track_id
				WHERE r.release_id=?`, f.release)
		}
		must(testpostgres.SeedCatalogRevisionsTx(ctx, tx))
		must(lockPublishedDestination(ctx, tx, f.release, provider, edition))
		before := state(tx)
		must(insertPublishedBindings(ctx, tx, args, provider, edition, tracks))
		if additional != nil {
			var retained bool
			must(tx.NewRaw(`SELECT EXISTS (SELECT FROM provider_local_track b JOIN release_track r ON r.track_id=b.local_track_id
				WHERE r.id=? AND b.binding_release_id=? AND b.provider_track_id=?)`, f.position, edition, track).Scan(ctx, &retained))
			if !retained || state(tx) != before {
				t.Fatal("partial discovery lost the pair or changed review, edition or publication work")
			}
			args.EditionEvent = uuid.New()
			album, err := readPublishedCurrent(ctx, tx, f.release)
			must(err)
			result := PublishedSearchResult{Target: edition, Pairs: []MatchingLayoutDecisionAssignment{
				{FileMemberID: album.Positions[f.position], ProviderTrackID: track},
				{FileMemberID: album.Positions[additional.PositionID], ProviderTrackID: other},
			}}
			// Route every complete score through bindingTargets, including conflicts.
			apply := func(ctx context.Context, tx bun.Tx) error {
				return addPublishedBindings(ctx, tx, args, provider, album, result)
			}
			// If another writer filled the gap, the event itself cannot switch.
			write("SAVEPOINT occupied")
			write(testpostgres.BindingSQL("track", `SELECT ?,?,track_id,'manual',NULL FROM release_track WHERE id=?`),
				provider, other, additional.PositionID)
			must(apply(ctx, tx))
			if state(tx) != before {
				t.Fatal("full score without a new binding triggered a switch")
			}
			write("ROLLBACK TO SAVEPOINT occupied")

			// A full score cannot replace an occupied pair. Keep the new
			// second link, flag the first and leave the admitted edition alone.
			write("SAVEPOINT mismatch")
			result.Pairs[0].ProviderTrackID = uuid.New()
			must(apply(ctx, tx))
			var blocked bool
			must(tx.NewRaw(`SELECT matching_review->>'reason'='replacement_blocked'
				AND matching_review->'sources'->>?::text IS NOT NULL
				AND EXISTS (SELECT FROM metadata_edition WHERE release_id=? AND position_id IS NULL AND provider_release_id=?)
				AND (SELECT count(*) FROM provider_local_track WHERE binding_release_id=? AND provider_track_id IN (?,?))=2
				FROM local_release WHERE id=?`, f.position, f.release, mb, edition, track, other, f.release).Scan(ctx, &blocked))
			if !blocked {
				t.Fatal("occupied pair conflict did not retain both links and the original choice for review")
			}
			write("ROLLBACK TO SAVEPOINT mismatch")
			result.Pairs[0].ProviderTrackID = track

			// A first publication outside CURRENT still freezes the album.
			third, audio, operation := uuid.New(), uuid.New(), uuid.New()
			write(`INSERT INTO local_track(id,title) VALUES (?,'Third')`, audio)
			write(`INSERT INTO release_track(id,release_id,track_id,medium,position)
				SELECT ?,release_id,?,medium,position+2 FROM release_track WHERE id=?`, third, audio, f.position)
			write(`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,'publish_track_v1','queued','queued',
				jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'))`,
				operation, third, additional.Epoch)
			write(`INSERT INTO track_publication_attempt(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
				VALUES (?,?,?,?,'audio','queued','{}','{}')`, operation, third, additional.Epoch, uuid.New())
			must(lockPublishedDestination(ctx, tx, f.release, provider, edition))
			pending := state(tx)
			err = tx.RunInTx(ctx, nil, apply)
			if !errors.Is(err, ErrIncomingMatchConflict) || secondaryConflict(err) || state(tx) != pending {
				t.Fatalf("first publication did not defer the complete switch: %v", err)
			}
			write(`DELETE FROM track_publication_attempt WHERE operation_id=?`, operation)
			must(apply(ctx, tx))
			var queued bool
			must(tx.NewRaw(`SELECT EXISTS (SELECT FROM publication_reconciliation_dirty_scope
				WHERE output_epoch=? AND position_id=? AND scope=?)`, additional.Epoch, additional.PositionID, scope).Scan(ctx, &queued))
			if !queued {
				t.Fatal("completion did not schedule the second CURRENT")
			}
		}
		checkEditionIn(tx, edition, scope)
	}
	discover(local, localReviewScope, &sibling)
	conflict(requestID, reverse)
	confirm(uuid.New(), reverse)
	localGeneration := checkEdition(local, localReviewScope)
	if localGeneration <= mbGeneration {
		t.Fatal("Local did not supersede the MusicBrainz request")
	}
	before := state(base.db)
	confirm(requestID, updated)
	if state(base.db) != before {
		t.Fatal("replay overwrote the newer Local decision or reconciliation work")
	}
	testCatalogCardFence(t, f)

	// Both projections must keep the published manual title while replacing or clearing GENRE.
	var original, originalRelease string
	var revision, releaseRevision int64
	if err := base.db.NewRaw(`SELECT p.metadata::text,p.metadata_revision,r.metadata::text,r.metadata_revision
		FROM release_track p JOIN local_release r ON r.id=p.release_id WHERE p.id=?`, f.position).
		Scan(ctx, &original, &revision, &originalRelease, &releaseRevision); err != nil {
		t.Fatal(err)
	}
	const title = "Manual album"
	releaseFields := map[string]librarymetadata.FieldValue{
		"title":            librarymetadata.ManualFieldValue(librarymetadata.StateValue, title, true),
		"content_advisory": librarymetadata.ManualFieldValue(librarymetadata.StateValue, "clean", true),
	}
	setRelease := func() string {
		t.Helper()
		data, err := json.Marshal(resolutionEnvelope(librarymetadata.ScopeRelease, releaseFields))
		if err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE local_release SET metadata=jsonb_set(metadata,'{local_metadata}',?::jsonb),
			metadata_revision=metadata_revision+1 WHERE id=?`, string(data), f.release)
		return string(data)
	}
	releaseEnvelope := setRelease()
	if err := base.db.NewRaw(`UPDATE track_publication p SET actual_metadata=jsonb_set(actual_metadata,'{tags}',
		(actual_metadata->'tags') || '{"GENRE":["Old"],"TITLE":["Manual track"],"ITUNESADVISORY":["2"],"CATALOGNUMBER":["LOCAL-1"],"X-USER":["keep"]}'::jsonb
		|| jsonb_build_object('ALBUM',jsonb_build_array(?::text)))
		WHERE position_id=? RETURNING to_jsonb(p)::text`, title, f.position).Scan(ctx, &current); err != nil {
		t.Fatal(err)
	}
	var genreRequests []uuid.UUID
	for _, tc := range []struct {
		field librarymetadata.FieldValue
		want  []string
	}{
		{resolutionExplicitEmpty(), []string{}},
		{resolutionGenreValue("Jazz", "Ambient"), []string{"Jazz", "Ambient"}},
	} {
		envelope, err := json.Marshal(resolutionEnvelope(librarymetadata.ScopePosition, map[string]librarymetadata.FieldValue{
			"genre": tc.field,
			"title": librarymetadata.ManualFieldValue(librarymetadata.StateValue, "Manual track", true),
		}))
		if err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE release_track SET metadata=jsonb_set(metadata,'{local_metadata}',?::jsonb),
			metadata_revision=metadata_revision+1 WHERE id=?`, string(envelope), f.position)
		for _, step := range []struct {
			priority int
			edition  uuid.UUID
			scope    string
		}{{5, mb, musicbrainzMetadataReconciliationScope}, {30, local, localReviewScope}} {
			if err := repo.SetCatalogPolicy(ctx, "musicbrainz", step.priority, true); err != nil {
				t.Fatal(err)
			}
			// Exercise one automatic switch per direction, with a manual clear
			// on MusicBrainz and a manual value on Local.
			if step.edition == mb && len(tc.want) == 0 || step.edition == local && len(tc.want) != 0 {
				discover(step.edition, step.scope, nil)
			}
			album, stale := read()
			if album.Reason != "change" || album.PinnedPositions != 0 || album.Proposed == nil || album.Proposed.ProviderReleaseID != step.edition {
				t.Fatalf("manual position GENRE %s, expected automatic switch to %s: %+v", tc.field.State, step.scope, album)
			}
			exec(`UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`, f.position)
			conflict(uuid.New(), stale)
			_, fresh := read()
			id := uuid.New()
			confirm(id, fresh)
			genreRequests = append(genreRequests, id)
			generation := checkEdition(step.edition, step.scope)
			assertCatalogManualTags(t, f, generation, step.scope, title, tc.want)
			var preserved bool
			if err := base.db.NewRaw(`SELECT p.metadata->'local_metadata'=?::jsonb AND r.metadata->'local_metadata'=?::jsonb
				FROM release_track p JOIN local_release r ON r.id=p.release_id WHERE p.id=?`,
				string(envelope), releaseEnvelope, f.position).Scan(ctx, &preserved); err != nil || !preserved {
				t.Fatalf("%s changed manual ALBUM or GENRE %s: %v", step.scope, tc.field.State, err)
			}
		}
	}
	if err := repo.SetCatalogPolicy(ctx, "musicbrainz", 5, true); err != nil {
		t.Fatal(err)
	}
	expectFixed := func(reason string) string {
		t.Helper()
		fixed, token := read()
		if fixed.Reason != "fixed" || fixed.Current == nil || fixed.Current.ProviderReleaseID != local || fixed.Proposed != nil {
			t.Fatalf("%s allowed MusicBrainz switch: %+v", reason, fixed)
		}
		return token
	}
	conflicting := uuid.NewString()
	exec(`UPDATE track_publication SET actual_metadata=jsonb_set(actual_metadata,'{tags,MUSICBRAINZ_ALBUMID}',
		jsonb_build_array(?::text)) WHERE position_id=?`, conflicting, f.position)
	releaseFields["release_mbid"] = librarymetadata.ManualFieldValue(librarymetadata.StateValue, conflicting, true)
	setRelease()
	expectFixed("incompatible manual release_mbid")
	exec(`UPDATE track_publication SET actual_metadata=actual_metadata #- '{tags,MUSICBRAINZ_ALBUMID}' WHERE position_id=?`, f.position)
	exec(`UPDATE local_release SET metadata=?::jsonb,metadata_revision=? WHERE id=?`, originalRelease, releaseRevision, f.release)

	// The position wins GENRE resolution. Identical ordered genres on CURRENT and
	// both owners must not hide the loss of the recording's MusicBrainz binding.
	var owner uuid.UUID
	if err := base.db.NewRaw(`INSERT INTO local_recording(id,metadata)
		SELECT gen_random_uuid(),jsonb_set(metadata,'{local_metadata,scope}','"recording"')
		FROM release_track WHERE id=? AND metadata#>>'{local_metadata,desired,genre,value,0,name}'='Jazz'
		RETURNING id`, f.position).Scan(ctx, &owner); err != nil {
		t.Fatalf("copy manual genres from position to recording: %v", err)
	}
	exec(`UPDATE track_publication SET actual_metadata=jsonb_set(actual_metadata,'{tags,GENRE}','["Jazz","Ambient"]')
		WHERE position_id=?`, f.position)
	exec(`UPDATE release_track SET recording_id=? WHERE id=?`, owner, f.position)
	exec(testpostgres.BindingSQL("recording", `SELECT provider_id,recording_id,?::uuid,'manual',NULL
		FROM provider_release_track WHERE release_id=? AND present
		UNION ALL SELECT provider_id,recording_id,?::uuid,'manual',NULL FROM provider_source_release_track
		WHERE provider_source_id=? AND release_id=? AND present`), owner, local, owner, f.source.ID, mb)
	bound := preview(1)
	exec(`DELETE FROM provider_local_recording WHERE local_recording_id=? AND provider_id=?`, owner, f.source.ProviderID)
	if expectFixed("missing MusicBrainz recording binding with matching manual GENRE") == bound {
		t.Fatal("lost recording binding retained the preview token")
	}
	conflict(uuid.New(), bound)
	exec(`DELETE FROM provider_local_recording WHERE local_recording_id=?`, owner)
	exec(`UPDATE release_track SET recording_id=NULL,metadata=?::jsonb,metadata_revision=? WHERE id=?`, original, revision, f.position)
	exec(`DELETE FROM local_recording WHERE id=?`, owner)
	exec(`UPDATE track_publication SET actual_metadata=?::jsonb WHERE position_id=?`, string(sibling.ActualMetadata), f.position)
	exec(`DELETE FROM catalog_priority_receipt WHERE request_id IN (?)`, bun.List(genreRequests))
	exec(`UPDATE publication_reconciliation_dirty_scope SET generation=? WHERE output_epoch=? AND position_id=? AND scope=?`,
		localGeneration, base.guard.Epoch, f.position, localReviewScope)
	exec(`UPDATE publication_reconciliation_request SET requested_generation=? WHERE output_epoch=? AND position_id=?`,
		localGeneration, base.guard.Epoch, f.position)
	if state(base.db) != before {
		t.Fatal("manual tag round trips did not restore the Local fixture")
	}

	// Identity still supplies full track coverage, but the endpoint has no active projection.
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

func assertCatalogManualTags(t *testing.T, f pendingGraphFixture, generation int64, scope, title string, want []string) {
	t.Helper()
	ctx := t.Context()
	first, err := f.repo.ReadLibraryFirstPublicationContext(ctx, f.release, f.position)
	if err != nil || first == nil || first.Library == nil || first.Library.Current == nil {
		t.Fatalf("read CURRENT for %s: %v", scope, err)
	}
	tags := first.Library.Current.Metadata.Tags
	if !slices.Equal(tags["GENRE"], []string{"Old"}) || !slices.Equal(tags["ALBUM"], []string{title}) {
		t.Fatalf("CURRENT GENRE = %v, ALBUM = %v, want Old and %q", tags["GENRE"], tags["ALBUM"], title)
	}
	var desired map[string][]string
	if scope == localReviewScope {
		_, desired, err = LocalReviewTagInput(first, *settings.DefaultRuntimeSettingsExpected().PublicationPathTemplate)
	} else {
		guard := PendingPublicationUpdate{OutputEpoch: f.f.guard.Epoch, PositionID: f.position, ObservedGeneration: generation}
		var delta *PublicationMusicBrainzDelta
		readErr := f.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			var err error
			delta, err = readPublicationMusicBrainzDeltaTx(ctx, tx, guard)
			return err
		})
		if readErr != nil || delta == nil || !delta.CatalogSwitch || delta.AfterTags["CATALOGNUMBER"] == nil ||
			len(delta.AfterTags["CATALOGNUMBER"]) != 0 {
			t.Fatalf("saved catalog switch delta = %+v, error = %v", delta, readErr)
		}
		protection, protectionErr := BuildPublicationProviderTagProtection(readProviderGenreAuthorityContext(t, ctx, f))
		if protectionErr != nil {
			t.Fatal(protectionErr)
		}
		desired, err = publication.ApplyProviderTagPatch(tags, delta.AfterTags, protection.Keys)
	}
	if err != nil || desired["GENRE"] == nil || !slices.Equal(desired["GENRE"], want) {
		t.Fatalf("%s desired GENRE = %v, want %v: %v", scope, desired["GENRE"], want, err)
	}
	if !slices.Equal(desired["X-USER"], []string{"keep"}) {
		t.Fatalf("%s changed user tags: %v", scope, desired)
	}
	if !slices.Equal(desired["TITLE"], []string{"Manual track"}) || !slices.Equal(desired["ITUNESADVISORY"], []string{"2"}) {
		t.Fatalf("%s TITLE=%v ITUNESADVISORY=%v", scope, desired["TITLE"], desired["ITUNESADVISORY"])
	}
	if !slices.Equal(desired["ALBUM"], []string{title}) {
		t.Fatalf("%s desired ALBUM = %v, want %q", scope, desired["ALBUM"], title)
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
