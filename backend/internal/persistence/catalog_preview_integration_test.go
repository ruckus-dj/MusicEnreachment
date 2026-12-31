//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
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
	if err := repo.SetMetadataEdition(ctx, f.release, uuid.Nil, local, localProviderID); err != nil {
		t.Fatal(err)
	}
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
			(SELECT jsonb_agg(m ORDER BY m.decision_id,m.position_id) FROM metadata_edition_track m WHERE m.release_id=r.id),
			(SELECT jsonb_agg(p ORDER BY p.position_id) FROM track_publication p),
			(SELECT jsonb_agg(q ORDER BY q.output_epoch,q.position_id) FROM publication_reconciliation_request q),
			(SELECT jsonb_agg(g ORDER BY g.position_id) FROM metadata_source_guard g),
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
	accepted, err := readMetadataEdition(ctx, tx, f.release, f.position)
	if err != nil || accepted.ProviderReleaseID != local || accepted.ProviderTrackID == uuid.Nil || accepted.DecisionID == uuid.Nil {
		t.Fatalf("initial Local snapshot = %+v, %v", accepted, err)
	}
	write(`DELETE FROM provider_local_track WHERE binding_release_id=?`, local)
	write(`DELETE FROM provider_local_release WHERE provider_release_id=?`, local)
	write(`UPDATE provider_local_release SET method='automatic',decision_origin='matching' WHERE provider_release_id=?`, mb)
	if detached, err := readMetadataEdition(ctx, tx, f.release, f.position); err != nil || detached != accepted {
		t.Fatalf("detachment changed Local decision = %+v, %v", detached, err)
	}
	if err := lockMetadataEditionScope(ctx, tx, metadataEditionScope{
		Albums: []uuid.UUID{f.release}, Editions: []uuid.UUID{local, mb},
	}); err != nil {
		t.Fatal(err)
	}
	replaced, err := writeMetadataEdition(ctx, tx, `UPDATE metadata_edition SET decision_id=gen_random_uuid(),
		provider_id=?,provider_release_id=? WHERE decision_id=?`, f.source.ProviderID, mb, accepted.DecisionID)
	if err != nil || replaced == uuid.Nil || replaced == accepted.DecisionID {
		t.Fatalf("replace detached Local decision: %s, %v", replaced, err)
	}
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
	receipt := catalogApplyReceipt{Generation: 1, Digest: "preview", Code: "musicbrainz", OperationID: uuid.New(), ProviderReleaseID: mb, LocalReleaseID: f.release,
		Positions: map[domain.MediaVariantID]catalogPosition{member: {f.position, uuid.New()}}}
	group := uuid.New()
	write(`INSERT INTO incoming_group(id,revision) VALUES (?,?)`, group, group.String())
	write(`INSERT INTO incoming_matching_generation(group_id,requested_generation,catalog_apply_receipt) VALUES (?,1,?::jsonb)`,
		group, string(mustJSON(receipt)))
	protectedSecondary := func(run func(context.Context, bun.Tx) error) error {
		return runEditionTx(ctx, tx, nil, func(nested bun.Tx, attempt *editionAttempt) error {
			input, err := attempt.beginSecondary(ctx, nested, group, "local")
			if err != nil {
				return err
			}
			return run(input, nested)
		})
	}
	result := LocalCatalogResult{ReleaseIDs: []uuid.UUID{local}, Evidence: mustJSON(map[string]any{"evaluation_decision": map[string]any{
		"version": MatchingDecisionVersion, "group_id": group, "outcome": "unique",
		"selected_release": map[string]any{"provider_release_id": local, "provider_release_key": row.ProviderKey},
		"assignments":      []FrozenMatchingAssignment{{FileMemberID: member, ProviderTrackID: row.Tracks[0].ID, Medium: 1, Position: 1}},
	}})}
	link := func(score PublishedChangeScorer) error {
		return protectedSecondary(func(input context.Context, nested bun.Tx) error {
			return receipt.linkLocal(input, nested, group, result, score)
		})
	}
	score := func(_ context.Context, code string, album PublishedAlbum) (PublishedSearchResult, error) {
		if err := album.AdmitEdition("accepted Local"); err != nil {
			return PublishedSearchResult{}, err
		}
		if code != "local" || album.Generations[f.position] != base.guard.CandidateGeneration || album.Snapshot.Releases[0].ID != local {
			t.Fatal("late result did not score the CURRENT album and accepted edition")
		}
		return PublishedSearchResult{Target: local, Pairs: []MatchingLayoutDecisionAssignment{
			{FileMemberID: album.Positions[f.position], ProviderTrackID: row.Tracks[0].ID},
		}}, nil
	}
	// A CURRENT miss must still reach the receipt guard for an unpublished
	// member. The stored receipt does not authorize the fabricated position.
	decision, err := decodePersistedMatchingDecision(result.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	secondary := secondaryEdition{args: PublishedSearchArgs{Code: "local"}, provider: localProviderID, decision: decision}
	secondary.snapshot.Releases = layout.Releases
	unpublished := receipt
	unpublished.Positions = map[domain.MediaVariantID]catalogPosition{member: {uuid.New(), uuid.New()}}
	if err := secondary.bind(ctx, tx, unpublished, score); !errors.Is(err, ErrSecondaryCatalogBusy) {
		t.Fatalf("unguarded secondary: %v", err)
	}
	// A pending manual source choice protects the album even before
	// installing a new generation. It must win over the incoming branch.
	write("SAVEPOINT manual_source_choice")
	write(`INSERT INTO position_source_authority(position_id,mode,revision,publication_epoch,publication_generation,source_location_id,media_variant_id)
		SELECT position_id,'manual',gen_random_uuid(),epoch,generation,gen_random_uuid(),source_sha256
		FROM track_publication WHERE position_id=?
		ON CONFLICT (position_id) DO UPDATE SET mode='manual',revision=EXCLUDED.revision,
			source_location_id=EXCLUDED.source_location_id`, f.position)
	if err := secondary.bindIncoming(ctx, tx, unpublished, false, nil); !errors.Is(err, ErrMatchingAlbumReview) {
		t.Fatalf("pending manual source did not block secondary binding: %v", err)
	}
	write("ROLLBACK TO SAVEPOINT manual_source_choice")
	write("RELEASE SAVEPOINT manual_source_choice")
	misses := 0
	for _, target := range []uuid.UUID{uuid.Nil, uuid.Nil, local} {
		miss := func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
			if err := album.AdmitEdition(target.String()); err != nil {
				return PublishedSearchResult{}, err
			}
			misses++
			return PublishedSearchResult{Target: target}, nil
		}
		if err := protectedSecondary(func(input context.Context, nested bun.Tx) error {
			return secondary.bind(input, nested, unpublished, miss)
		}); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("CURRENT miss bypassed unpublished receipt validation: %v", err)
		}
	}
	if misses != 2 {
		t.Fatalf("publisher rollback repeated a negative trial: %d", misses)
	}
	// A shared track conflicts after release insertion. The savepoint
	// must leave neither a binding nor a publication request behind.
	shared := uuid.New()
	write(insertUnboundSiblingSQL, shared, f.position)
	if err := syncMetadataPositions(ctx, tx, []uuid.UUID{shared}, nil); err != nil {
		t.Fatal(err)
	}
	write(shareSiblingTrackSQL, f.position, shared)
	if err := syncMetadataPositions(ctx, tx, nil, []uuid.UUID{shared}); err != nil {
		t.Fatal(err)
	}
	unchanged := state(tx)
	if err := link(score); err != nil {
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
		if err := link(score); err != nil {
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
		if err := album.AdmitEdition("replace Local"); err != nil {
			return PublishedSearchResult{}, err
		}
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
		if err := link(noScore); err != nil {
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
			if err := link(score); err != nil {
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
	if err := link(score); err != nil {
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
	if err := link(score); err != nil || state(tx) != afterPromotion {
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
			JOIN metadata_edition_track m ON m.decision_id=e.decision_id AND m.position_id=p.position_id
			JOIN bound_metadata_pair b ON b.position_id=m.position_id AND b.provider_track_id=m.provider_track_id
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
	// Pinning the inherited Local edition changes only the decision.
	readSource := func(positions int) (MetadataSource, int) {
		t.Helper()
		hook := new(reconciliationBatchQueryCount)
		source, err := NewSetupManagerRepository(base.db.WithQueryHook(hook)).ReadMetadataSource(ctx, f.release)
		if err != nil || len(source.Tracks) != positions || hook.count == 0 {
			t.Fatalf("read %d positions: %v, %d queries, err=%v", positions, source, hook.count, err)
		}
		return source, hook.count
	}
	sourceState := func() string {
		t.Helper()
		var receipts string
		if err := base.db.NewRaw(`SELECT COALESCE(jsonb_agg(r ORDER BY request_id)::text,'')
			FROM metadata_source_receipt r`).Scan(ctx, &receipts); err != nil {
			t.Fatal(err)
		}
		return state(base.db) + receipts
	}
	// SQL owns the transaction and the frozen decision. The service tests
	// exercise the native namespace, including the collision suffix.
	plannedPath := ""
	repo.SetMetadataSourcePlanner(func(_ context.Context, _ MetadataSourceOutput, first *LibraryFirstPublicationContext, refresh *PublicationProviderTagRefresh) ([]PublicationNamespaceNode, error) {
		target := refresh.TargetRelativePath
		if first.MetadataEdition == "musicbrainz" && plannedPath != "" {
			target = plannedPath
		}
		return []PublicationNamespaceNode{{NodeKind: "file", RelativePath: target}}, nil
	})
	sourcePreview := func(position, edition uuid.UUID) MetadataSourcePreview {
		t.Helper()
		intent := MetadataSourceIntent{ReleaseID: f.release, PositionID: position, ProviderReleaseID: edition}
		p, err := repo.PreviewMetadataSource(ctx, intent)
		if err != nil || p.Intent != intent || p.Token == "" || len(p.Blockers) != 0 {
			t.Fatalf("source preview = %+v, %v", p, err)
		}
		return p
	}
	var sibling TrackPublication
	if err := base.db.NewSelect().Model(&sibling).Where("position_id=?", f.position).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	var oldTemplate []string
	if err := base.db.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`, settings.PublicationPathTemplateKey).Scan(ctx, &oldTemplate); err != nil {
		t.Fatal(err)
	}
	const installedTemplate = `album/{ALBUM_MBID_PART | "track"}.{EXT}`
	installLocal := func(position uuid.UUID, template string) (*LibraryFirstPublicationContext, map[string][]string) {
		t.Helper()
		exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES (?,?)
			ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, settings.PublicationPathTemplateKey, template)
		installed, err := repo.ReadLibraryFirstPublicationContext(ctx, f.release, position)
		if err != nil {
			t.Fatal(err)
		}
		input, tags, err := LocalReviewTagInput(installed, template)
		if err != nil || input.Refresh.TargetRelativePath != installed.Library.Current.Record.RelativePath {
			t.Fatalf("installed Local path for %v: %+v, %v", position, input.Refresh, err)
		}
		raw, err := json.Marshal(tags)
		if err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE track_publication SET actual_metadata=jsonb_set(actual_metadata,'{tags}',?::jsonb)
			WHERE position_id=?`, string(raw), position)
		return installed, tags
	}
	selectLocal := func(position, edition uuid.UUID, positions int) {
		t.Helper()
		p := sourcePreview(position, edition)
		if len(p.Affected) != 1 || p.Affected[0].PositionID != position ||
			!sameMetadataKey(p.Affected[0].Before.Effective, p.Affected[0].After.Effective) ||
			len(p.FileDiff) != 1 || p.FileDiff[0].PositionID != position || !p.FileDiff[0].OriginUnknown ||
			!p.FileDiff[0].Empty || len(p.FileDiff[0].Tags) != 0 || p.FileDiff[0].BeforePath != p.FileDiff[0].AfterPath || p.RequiresFullProjection {
			t.Fatalf("unexpected work for inherited Local = %+v", p)
		}
		id := uuid.New()
		result, err := repo.ConfirmMetadataSource(ctx, id, p.Intent, p.Token, false)
		saved, _ := readSource(positions)
		if err != nil || result.RequestID != id || result.Queued != 0 || !reflect.DeepEqual(result.Source, saved) {
			t.Fatalf("Local confirmation = %+v, %v", result, err)
		}
		for _, track := range saved.Tracks {
			if track.ID == position && (edition == uuid.Nil && track.Pinned == nil ||
				edition == local && track.Pinned != nil && *track.Pinned == local) {
				return
			}
		}
		t.Fatalf("missing Local decision on %v: %+v", position, saved)
	}
	installLocal(f.position, installedTemplate)
	beforePin := state(base.db)
	_, statements := readSource(1)
	selectLocal(f.position, local, 1)
	selectLocal(f.position, uuid.Nil, 1)
	if state(base.db) != beforePin {
		t.Fatal("pin cycle changed CURRENT, publication requests, metadata or jobs")
	}
	exec(`UPDATE track_publication SET actual_metadata=?::jsonb WHERE position_id=?`, string(sibling.ActualMetadata), f.position)
	// Keep a pending Local request on the pinned sibling. Switching the
	// album must neither replace it nor wake the pinned position again.
	first := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	exec(insertUnboundSiblingSQL, first, f.position)
	var siblingOwner uuid.UUID
	if err := base.db.NewRaw(`SELECT track_id FROM release_track WHERE id=?`, first).Scan(ctx, &siblingOwner); err != nil {
		t.Fatal(err)
	}
	siblingTrack := uuid.New()
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		SELECT ?,provider_id,release_id,recording_id,medium,position+1,'2' FROM provider_release_track WHERE release_id=?`, siblingTrack, local)
	if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := testpostgres.SeedCatalogRevisionsTx(ctx, tx); err != nil {
			return err
		}
		if err := syncMetadataPositions(ctx, tx, []uuid.UUID{first}, nil); err != nil {
			return err
		}
		if err := bindingidentity.ProvisionEntity(ctx, tx, "track", localProviderID, siblingTrack); err != nil {
			return err
		}
		_, err := writeCatalogBinding(ctx, tx, "track", bindingidentity.InsertProvisionedSQL("track",
			"VALUES (?,?,?,'manual',NULL)", ""), localProviderID, siblingTrack, siblingOwner)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeReleasePositionForTest(ctx, base.db, shareSiblingTrackSQL, f.position, first); err != nil {
		t.Fatal(err)
	}
	sharedPair, err := readMetadataEdition(ctx, base.db, f.release, first)
	if err != nil || sharedPair.ProviderTrackID != siblingTrack || sharedPair.ProviderReleaseID != local ||
		sharedPair.ScopePositionID != uuid.Nil || sharedPair.DecisionID == uuid.Nil {
		t.Fatalf("shared owner changed the accepted sibling pair: %+v, %v", sharedPair, err)
	}
	sibling.PositionID, sibling.Generation, sibling.RelativePath = first, uuid.New(), "album/pinned.flac"
	if _, err := base.db.NewInsert().Model(&sibling).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	_, count := readSource(2)
	if count != statements {
		t.Fatalf("batch read took %d queries for two positions, want %d", count, statements)
	}
	// Reconstruct each installed path from CURRENT before proposing MusicBrainz.
	// The two positions share a local track but have different installed titles.
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES (?,'album/{TRACK_NAME}.{EXT}')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, settings.PublicationPathTemplateKey)
	exec(`UPDATE track_publication SET actual_metadata=jsonb_set(actual_metadata,'{tags,TITLE}',
		jsonb_build_array(CASE WHEN position_id=? THEN 'pinned' ELSE 'track' END))
		WHERE position_id IN (?,?)`, first, first, f.position)
	staleSource := sourcePreview(f.position, mb)
	if !staleSource.RequiresFullProjection || len(staleSource.FileDiff) != 1 || staleSource.FileDiff[0].BeforePath != "album/track.flac" {
		t.Fatalf("expected a confirmable switch before the sibling pin: %+v", staleSource)
	}
	// Restore the distinct Local pair before pinning and accepting the MB album.
	if err := writeReleasePositionForTest(ctx, base.db, `UPDATE release_track SET track_id=? WHERE id=?`, siblingOwner, first); err != nil {
		t.Fatal(err)
	}
	if got, err := readMetadataEdition(ctx, base.db, f.release, first); err != nil || got != sharedPair {
		t.Fatalf("restoring the owner changed the accepted sibling pair: %+v, %v", got, err)
	}
	installLocal(first, `album/{ALBUM_MBID_PART | "pinned"}.{EXT}`)
	staleSource = sourcePreview(f.position, mb)
	selectLocal(first, local, 2)
	afterPin := sourceState()
	if _, err := repo.ConfirmMetadataSource(ctx, uuid.New(), staleSource.Intent, staleSource.Token, true); !errors.Is(err, ErrPublicationAdmissionConflict) || sourceState() != afterPin {
		t.Fatalf("stale pin after another position changed: %v", err)
	}
	exec(`UPDATE track_publication SET actual_metadata=?::jsonb WHERE position_id IN (?,?)`,
		string(sibling.ActualMetadata), first, f.position)
	if len(oldTemplate) == 0 {
		exec(`DELETE FROM app_setting WHERE setting_name=?`, settings.PublicationPathTemplateKey)
	} else {
		exec(`UPDATE app_setting SET setting_value=? WHERE setting_name=?`, oldTemplate[0], settings.PublicationPathTemplateKey)
	}
	// Run repository transactions as savepoints. Keep the two real CURRENTs,
	// the hidden album pair and the later switch guard intact for priority review.
	noScores := func(context.Context, string, PublishedAlbum) ([]CatalogMatchScore, error) { return nil, nil }
	var matchProbe ConfirmCreditProbe
	withMatch := func(run func(bun.Tx, *LibraryRepository, func(string, ...any))) {
		t.Helper()
		tx, err := base.db.WithQueryHook(&matchProbe).BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		}()
		run(tx, &LibraryRepository{db: tx, catalogMatchPath: repo.metadataPlanner}, func(query string, args ...any) {
			t.Helper()
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		})
	}
	// The second session needs committed FK parents and credits even when
	// the permutation itself is only visible inside the outer transaction.
	seedCredits := func(track, recording uuid.UUID) {
		t.Helper()
		exec(`INSERT INTO local_recording(id,title) VALUES (?,'Sibling');
			INSERT INTO recording_artist(recording_id,position,artist_id,name)
				SELECT ?,0,artist_id,name FROM release_artist WHERE release_id=? AND position=0;
			INSERT INTO track_artist(track_id,position,artist_id,name)
				SELECT ?,0,artist_id,name FROM release_artist WHERE release_id=? AND position=0`,
			recording, recording, f.release, track, f.release)
	}
	siblingRecording := uuid.New()
	seedCredits(siblingOwner, siblingRecording)
	withMatch(func(tx bun.Tx, library *LibraryRepository, write func(string, ...any)) {
		original := accepted.ProviderTrackID
		write(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method)
			SELECT gen_random_uuid(),r.track_id,p.source_sha256,true,true,'manual'
			FROM release_track r JOIN track_publication p ON p.position_id=r.id WHERE r.id=?`, first)
		// A Local track can refer to an MB recording. The sibling stays native.
		graph := pendingGraphAuthorityGraph(t)
		write(`UPDATE provider_release_track SET recording_id=? WHERE id=?`, graph.Recordings[0].ID, original)
		recording := siblingRecording
		write(`UPDATE release_track SET recording_id=? WHERE id=?`, recording, first)
		write(testpostgres.BindingSQL("recording", `SELECT provider_id,recording_id,?::uuid,'manual',NULL
			FROM provider_release_track WHERE id=?`), recording, siblingTrack)
		if err := testpostgres.SeedCatalogRevisionsTx(ctx, tx); err != nil {
			t.Fatal(err)
		}
		intent := CatalogMatchIntent{ReleaseID: f.release, Provider: "local", EditionID: local,
			Pairs: []CatalogMatchPair{{first, original, true}, {f.position, siblingTrack, true}}}
		readMatch := func() CatalogMatchPreview {
			t.Helper()
			p, err := library.PreviewCatalogMatch(ctx, intent, noScores)
			if err != nil || len(p.Positions) != 2 || p.Token == "" {
				t.Fatalf("Local match: %+v, %v", p, err)
			}
			return p
		}
		protected := func() string {
			t.Helper()
			var extra string
			if err := tx.NewRaw(`SELECT jsonb_build_array(
				(SELECT jsonb_agg(r ORDER BY r.id) FROM release_track r),
				(SELECT jsonb_agg(s ORDER BY s.id) FROM track_source s),
				(SELECT jsonb_agg(b ORDER BY b.provider_recording_id) FROM provider_local_recording b),
				(SELECT jsonb_agg(b ORDER BY b.provider_id) FROM provider_local_release b),
				(SELECT jsonb_agg(b ORDER BY b.provider_track_id) FROM provider_local_track b WHERE b.provider_id<>?))::text`,
				localProviderID).Scan(ctx, &extra); err != nil {
				t.Fatal(err)
			}
			return state(tx) + extra
		}
		before := protected()
		p := readMatch()
		a, b := p.Positions[0], p.Positions[1]
		if len(p.Blockers) != 0 || !p.NeedsApproval || !a.NeedsApproval || !b.NeedsApproval ||
			a.PositionID != f.position || b.PositionID != first || b.RecordingID != recording || !a.OriginUnknown || a.Current != nil ||
			a.RecordingBound || !b.RecordingBound || b.Comparison != "unknown" || b.CurrentRecording != nil ||
			a.ProposedRecording == nil || a.ProposedRecording.Namespace != "local" || a.ProposedRecording.ID != row.Tracks[0].Local.ID ||
			b.ProposedRecording == nil || b.ProposedRecording.Namespace != "musicbrainz" || b.ProposedRecording.ID.String() != graph.Recordings[0].ProviderKey ||
			!sameMetadataKey(a.Before, &MetadataSourceKey{"local", local, original}) ||
			!sameMetadataKey(b.Before, &MetadataSourceKey{"local", local, siblingTrack}) ||
			!sameMetadataKey(a.Album, a.Before) || !sameMetadataKey(b.Album, b.Before) || !sameMetadataKey(b.Pin, b.Before) ||
			!sameMetadataKey(a.After, b.Before) || !sameMetadataKey(b.After, a.Before) {
			t.Fatalf("Local permutation: %+v", p)
		}
		cmd := CatalogMatchConfirmation{CatalogMatchIntent: intent, RequestID: uuid.New(), Token: p.Token}
		reject := func(command CatalogMatchConfirmation, want error) {
			t.Helper()
			if _, err := library.ConfirmCatalogMatch(ctx, command, noScores); !errors.Is(err, want) || errors.Is(err, ErrCatalogPriorityBusy) {
				t.Fatalf("match error = %v, want %v", err, want)
			}
		}
		reject(cmd, ErrCatalogMatchApproval)
		cmd.AcceptManual = true
		writer, _ := beginPublicationNamespaceBlocker(t, ctx, base.db)
		if _, err := writer.ExecContext(ctx, `UPDATE provider_release_track SET displayed_number='B' WHERE id=?`, siblingTrack); err != nil {
			t.Fatal(err)
		}
		if _, err := library.ConfirmCatalogMatch(ctx, cmd, noScores); !errors.Is(err, ErrCatalogPriorityBusy) ||
			errors.Is(err, ErrCatalogMatchStale) || errors.Is(err, ErrCatalogMatchBlocked) || protected() != before {
			t.Fatalf("busy track changed match: %v", err)
		}
		if err := writer.Rollback(); err != nil {
			t.Fatal(err)
		}
		write("SAVEPOINT outside_owner")
		outside := uuid.New()
		if err := insertLocalCatalogOwner(ctx, tx, "local_track", outside, `INSERT INTO local_track(id) VALUES (?)`, outside); err != nil {
			t.Fatal(err)
		}
		if n, err := writeCatalogBinding(ctx, tx, "track", `UPDATE provider_local_track SET local_track_id=?
			WHERE provider_track_id=?`, outside, siblingTrack); err != nil || n != 1 {
			t.Fatalf("move track to outside owner: %d, %v", n, err)
		}
		reject(cmd, ErrCatalogMatchStale)
		occupied := readMatch()
		if !slices.Contains(occupied.Blockers, CatalogMatchBlocker{Code: "edition_owned"}) {
			t.Fatalf("outside track owner: %+v", occupied.Blockers)
		}
		blocked := cmd
		blocked.Token = occupied.Token
		reject(blocked, ErrCatalogMatchBlocked)
		write("ROLLBACK TO SAVEPOINT outside_owner")

		// Fail the last write, after both unique bindings have moved.
		write(`ALTER TABLE catalog_match_receipt ADD CONSTRAINT reject_match CHECK (changed=0) NOT VALID`)
		var failure *pgconn.PgError
		if _, err := library.ConfirmCatalogMatch(ctx, cmd, noScores); !errors.As(err, &failure) || failure.ConstraintName != "reject_match" ||
			protected() != before || readMatch().Token != p.Token {
			t.Fatalf("match rollback: %v", err)
		}
		write(`ALTER TABLE catalog_match_receipt DROP CONSTRAINT reject_match`)
		want := CatalogMatchReceipt{cmd.RequestID, f.release, p.Token, 2, 0}
		var got CatalogMatchReceipt
		err := matchProbe.Check(t, base.db, f.release, siblingOwner, recording, func(ctx context.Context) error {
			var err error
			got, err = library.ConfirmCatalogMatch(ctx, cmd, noScores)
			if errors.Is(err, ErrCatalogPriorityBusy) {
				if _, readErr := library.ReadCatalogMatchReceipt(ctx, f.release, cmd.RequestID); !errors.Is(readErr, sql.ErrNoRows) || readMatch().Token != p.Token {
					t.Fatalf("busy match left a receipt or changed the preview: %v", readErr)
				}
			}
			return err
		})
		if err != nil || got != want || protected() != before {
			t.Fatalf("match changed accepted state: %+v, %v", got, err)
		}
		if replay, err := library.ConfirmCatalogMatch(ctx, cmd, noScores); err != nil || replay != want || protected() != before {
			t.Fatalf("replay changed accepted state: %+v, %v", replay, err)
		}
		if got, err := library.ReadCatalogMatchReceipt(ctx, f.release, cmd.RequestID); err != nil || got != want {
			t.Fatalf("read match: %+v, %v", got, err)
		}
		if _, err := library.ReadCatalogMatchReceipt(ctx, uuid.New(), cmd.RequestID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("foreign receipt: %v", err)
		}
		cmd.AcceptManual = false
		reject(cmd, ErrCatalogMatchRequest)
		after := readMatch()
		if len(after.Blockers) != 0 || after.NeedsApproval || !after.Positions[1].RecordingBound || !sameMetadataKey(after.Positions[0].Before, a.After) ||
			!sameMetadataKey(after.Positions[1].Before, b.After) || !sameMetadataKey(after.Positions[1].Album, b.Album) {
			t.Fatalf("saved permutation: %+v", after)
		}

		// A method-only confirmation must protect the parent and the exact
		// pair without a graph move, even with a manual sibling.
		write(`UPDATE provider_local_release SET method='automatic',decision_origin='matching' WHERE provider_release_id=?`, local)
		write(`UPDATE provider_local_track SET method='automatic',decision_origin='matching' WHERE provider_track_id=?`, original)
		cmd.RequestID, cmd.Token = uuid.New(), after.Token
		reject(cmd, ErrCatalogMatchStale)
		p = readMatch()
		fixed := p.Positions[1]
		if p.NeedsApproval || fixed.AssignmentBefore == nil || *fixed.AssignmentBefore != "automatic" ||
			fixed.AssignmentAfter == nil || *fixed.AssignmentAfter != "manual" {
			t.Fatalf("promote pair: %+v", p)
		}
		source, _, err := CatalogMusicBrainzSource(ctx, tx)
		if err != nil {
			t.Fatal(err)
		}
		revisions := func() string {
			t.Helper()
			plan := catalogMatchPlan{provider: localProviderID, preview: p}
			digest, err := plan.revisions(ctx, tx, source)
			if err != nil {
				t.Fatal(err)
			}
			return digest
		}
		version := revisions()
		cmd.Token = p.Token
		want = CatalogMatchReceipt{cmd.RequestID, f.release, p.Token, 0, 1}
		for range 2 {
			if got, err := library.ConfirmCatalogMatch(ctx, cmd, noScores); err != nil || got != want {
				t.Fatalf("promotion or replay: %+v, %v", got, err)
			}
		}
		if got, err := library.ReadCatalogMatchReceipt(ctx, f.release, cmd.RequestID); err != nil || got != want {
			t.Fatalf("read promotion: %+v, %v", got, err)
		}
		saved := readMatch().Positions[1]
		if saved.AssignmentBefore == nil || *saved.AssignmentBefore != "manual" || !sameMetadataKey(saved.Before, fixed.Before) ||
			protected() != before || revisions() != version {
			t.Fatalf("promotion changed identity or failed to protect bindings: %+v", saved)
		}
	})
	exec(`DELETE FROM recording_artist WHERE recording_id=?;
		DELETE FROM local_recording WHERE id=?;
		DELETE FROM track_artist WHERE track_id=?`, siblingRecording, siblingRecording, siblingOwner)
	listener, err := pgx.Connect(ctx, testpostgres.URL(t, base.db))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close(ctx) }()
	if _, err := listener.Exec(ctx, "LISTEN "+PublicationReconciliationWakeChannel); err != nil {
		t.Fatal(err)
	}
	if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return requestPublicationReconciliationWith(ctx, tx, base.guard.Epoch, []uuid.UUID{first}, []string{localReviewScope})
	}); err != nil {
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
	// Force rollback after the MB request and wake have both been issued.
	exec(`ALTER TABLE catalog_priority_receipt ADD CONSTRAINT reject_priority CHECK (request_id<>?::uuid) NOT VALID`, requestID)
	beforeFailure := state(base.db)
	if _, err := repo.ConfirmCatalogPriorities(ctx, requestID, updated); err == nil || !strings.Contains(err.Error(), "reject_priority") || state(base.db) != beforeFailure {
		t.Fatalf("priority receipt failure did not roll back the switch: %v", err)
	}
	exec(`ALTER TABLE catalog_priority_receipt DROP CONSTRAINT reject_priority`)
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
		AND d.scope=? AND d.generation=q.requested_generation AND q.requested_generation=1)`, first, local, base.guard.Epoch, localReviewScope).Scan(ctx, &pinned); err != nil || !pinned {
		t.Fatalf("pinned Local request = %v, %v", pinned, err)
	}
	// Restore the single-position fixture before reversing the album choice.
	exec(`DELETE FROM publication_reconciliation_request WHERE position_id=?`, first)
	exec(`DELETE FROM track_publication WHERE position_id=?`, first)
	exec(`DELETE FROM release_track WHERE id=?`, first)
	exec(`DELETE FROM provider_local_track WHERE provider_track_id=?`, siblingTrack)
	exec(`DELETE FROM provider_release_track WHERE id=?`, siblingTrack)
	exec(`DELETE FROM local_track WHERE id=?`, siblingOwner)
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
		var other, third uuid.UUID
		if additional != nil {
			// A second CURRENT and a distinct Local track on the same edition.
			localTrack := uuid.New()
			other = uuid.New()
			must(insertLocalCatalogOwner(ctx, tx, "local_track", localTrack, `INSERT INTO local_track(id,title) VALUES (?,'Second')`, localTrack))
			_, err := writeCatalogEdges(ctx, tx, releasePositionMutation, `INSERT INTO release_track(id,release_id,track_id,medium,position)
				SELECT ?,release_id,?,medium,position+1 FROM release_track WHERE id=?`, additional.PositionID, localTrack, f.position)
			must(err)
			third = uuid.New()
			audio := uuid.New()
			must(insertLocalCatalogOwner(ctx, tx, "local_track", audio, `INSERT INTO local_track(id,title) VALUES (?,'Third')`, audio))
			_, err = writeCatalogEdges(ctx, tx, releasePositionMutation, `INSERT INTO release_track(id,release_id,track_id,medium,position)
				SELECT ?,release_id,?,medium,position+2 FROM release_track WHERE id=?`, third, audio, f.position)
			must(err)
			var fresh int
			must(tx.NewRaw(`SELECT count(*) FROM metadata_edition_fresh f JOIN metadata_edition e USING (decision_id)
				WHERE f.position_id IN (?,?) AND e.provider_release_id=?`, additional.PositionID, third, mb).Scan(ctx, &fresh))
			if fresh != 2 {
				t.Fatalf("new positions awaiting MusicBrainz assignment: %d", fresh)
			}
			const source = "second published source"
			second := PublicationAudioInput{
				MediaVariantID: sha256.Sum256([]byte(source)), SizeBytes: int64(len(source)),
				ProbeResultID: uuid.New(), AnalysisPolicyVersion: 1, FFProbeVersion: "7.1",
			}
			seedPublicationAudioEvidence(t, ctx, tx, &second)
			current := *additional
			current.SourceSHA256, current.SourceProbeResultID = second.MediaVariantID[:], &second.ProbeResultID
			must(admitMetadataEdition(ctx, tx, f.release, current.PositionID, mb, uuid.Nil))
			_, err = tx.NewInsert().Model(&current).Exec(ctx)
			must(err)
			var remaining []uuid.UUID
			must(tx.NewRaw(`SELECT position_id FROM metadata_edition_fresh WHERE position_id IN (?,?)`,
				current.PositionID, third).Scan(ctx, &remaining))
			if len(remaining) != 1 || remaining[0] != third {
				t.Fatalf("fresh positions after FIRST = %v, want only %s", remaining, third)
			}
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
			must(bindingidentity.ProvisionEntity(ctx, tx, "track", provider, other))
			n, err := writeCatalogBinding(ctx, tx, "track", bindingidentity.InsertProvisionedSQL("track",
				`SELECT ?,?,track_id,'manual',NULL FROM release_track WHERE id=?`, ""), provider, other, additional.PositionID)
			must(err)
			if n != 1 {
				t.Fatalf("occupied track writes: %d", n)
			}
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
			must(admitMetadataEdition(ctx, tx, f.release, third, mb, uuid.Nil))
			operation := uuid.New()
			write(`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,'publish_track_v1','queued','queued',
				jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'))`,
				operation, third, additional.Epoch)
			write(`INSERT INTO track_publication_attempt(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
				VALUES (?,?,?,?,'audio','queued','{}','{}')`, operation, third, additional.Epoch, uuid.New())
			var stillFresh bool
			must(tx.NewRaw(`SELECT EXISTS (SELECT FROM metadata_edition_fresh WHERE position_id=?)`, third).Scan(ctx, &stillFresh))
			if stillFresh {
				t.Fatal("queued FIRST retained the third position's freshness marker")
			}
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
	seenDecisions := make(map[uuid.UUID]bool)
	newAlbumDecision := func(edition uuid.UUID) uuid.UUID {
		t.Helper()
		choice, err := readMetadataEdition(ctx, base.db, f.release, f.position)
		if err != nil || choice.ProviderReleaseID != edition || choice.ScopePositionID != uuid.Nil ||
			choice.DecisionID == uuid.Nil || seenDecisions[choice.DecisionID] {
			t.Fatalf("expected a fresh inherited decision for %s, got %+v: %v", edition, choice, err)
		}
		seenDecisions[choice.DecisionID] = true
		return choice.DecisionID
	}
	initialDecision := newAlbumDecision(local)
	var latestDecision uuid.UUID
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
			latestDecision = newAlbumDecision(step.edition)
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
	// Returning to Local creates a new decision shared by the album and its single track.
	oldRef := `"decision_id": "` + initialDecision.String() + `"`
	newRef := `"decision_id": "` + latestDecision.String() + `"`
	if strings.Count(before, oldRef) != 2 || state(base.db) != strings.Replace(before, oldRef, newRef, 2) {
		t.Fatal("manual tag round trips did not restore the Local fixture")
	}

	// Identity still supplies full track coverage, but the endpoint has no active projection.
	exec(`UPDATE app_setting SET setting_value='https://missing.example' WHERE setting_name='musicbrainz_base_url'`)
	conflict(uuid.New(), preview(1))
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_base_url'`, pendingGraphMusicBrainzWebsite)
	updated = preview(1)
	namespace := func(file string) []PublicationNamespaceNode {
		return []PublicationNamespaceNode{
			{CanonicalKey: "album", RelativePath: "album", NodeKind: "dir", DirectoryScope: "album"},
			{CanonicalKey: file, RelativePath: file, NodeKind: "file"},
		}
	}
	replaceGeneration := func(previous uuid.UUID) uuid.UUID {
		t.Helper()
		next := uuid.New()
		if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := reservePublicationNamespace(ctx, tx, PublicationAdmission{
				PositionID: f.position, ExpectedEpoch: base.guard.Epoch, CandidateGeneration: next, NamespaceManifest: namespace("album/track.flac"),
			}); err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `WITH authority AS (
				UPDATE position_source_authority SET publication_generation=? WHERE position_id=? AND publication_generation=?
			), retired AS (
				DELETE FROM publication_namespace_reservation WHERE position_id=? AND generation=?
			) UPDATE track_publication SET generation=? WHERE position_id=? AND generation=?`,
				next, f.position, previous, f.position, previous, next, f.position, previous)
			if err != nil {
				return err
			}
			if err := requireRowsAffected(res, 1, "replace CURRENT"); err != nil {
				return err
			}
			return retireMetadataSourceGuard(ctx, tx, base.guard.Epoch, f.position, previous, uuid.Nil)
		}); err != nil {
			t.Fatal(err)
		}
		return next
	}
	generation := replaceGeneration(base.guard.CandidateGeneration)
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
	var localRecording uuid.UUID
	if err := base.db.NewRaw(`SELECT recording_id FROM provider_release_track WHERE release_id=?`, local).Scan(ctx, &localRecording); err != nil {
		t.Fatal(err)
	}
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

	// Restore both exact tracks after the missing-edge and guest-credit cases.
	exec(`UPDATE publication_namespace_state SET output_epoch=? WHERE singleton`, base.guard.Epoch)
	exec(`UPDATE provider_source_release_track SET present=true WHERE provider_source_id=? AND release_id=?`, f.source.ID, mb)
	exec(`UPDATE provider_release_track SET recording_id=? WHERE release_id=?`, localRecording, local)
	for _, code := range []string{"local", "musicbrainz"} {
		if err := repo.SetCatalogPolicy(ctx, code, 5, true); err != nil {
			t.Fatal(err)
		}
	}
	var sourceTrack uuid.UUID
	if err := base.db.NewRaw("SELECT track_id FROM release_track WHERE id=?", f.position).Scan(ctx, &sourceTrack); err != nil {
		t.Fatal(err)
	}
	sourceRecording := uuid.New()
	seedCredits(sourceTrack, sourceRecording)
	exec("UPDATE release_track SET recording_id=? WHERE id=?", sourceRecording, f.position)
	testpostgres.SeedCatalogRevisions(t, base.db)
	// Install the Local tags at the fixture's existing path. Returning to this
	// exact projection must retire the pending switch without another request.
	exec(`UPDATE provider_release SET metadata=jsonb_set(metadata,'{edition}','{"catalog_number":"LOCAL-1"}') WHERE id=?`, local)
	plannedPath = "album/aaaaaaaa [12345678].flac"
	installed, localTags := installLocal(f.position, installedTemplate)
	if err := base.db.NewRaw(`SELECT to_jsonb(p)::text FROM track_publication p WHERE position_id=?`, f.position).Scan(ctx, &current); err != nil {
		t.Fatal(err)
	}
	otherWork := func() string {
		t.Helper()
		var snapshot string
		if err := base.db.NewRaw(`SELECT jsonb_build_array(
			(SELECT count(*) FROM operation), (SELECT count(*) FROM river_job),
			(SELECT jsonb_agg(q ORDER BY output_epoch,position_id) FROM publication_reconciliation_request q
				WHERE (output_epoch,position_id)<>(?,?)),
			(SELECT jsonb_agg(d ORDER BY output_epoch,position_id,scope) FROM publication_reconciliation_dirty_scope d
				WHERE (output_epoch,position_id)<>(?,?) OR scope NOT IN (?,?)))::text`,
			base.guard.Epoch, f.position, base.guard.Epoch, f.position, localReviewScope, musicbrainzMetadataReconciliationScope).Scan(ctx, &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	var previousGeneration int64
	if err := base.db.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request
		WHERE output_epoch=? AND position_id=?`, base.guard.Epoch, f.position).Scan(ctx, &previousGeneration); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES (?,'false')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value='false'`, settings.LRCLIBEnabledKey)
	// Native lookup evidence contributes to the reviewed projection digest.
	exec(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{media}',raw_source->'media')
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, f.releaseKey)
	baseline, unrelated := sourceState(), otherWork()
	change := sourcePreview(f.position, mb)
	if len(change.FileDiff) != 1 || change.FileDiff[0].PositionID != f.position || change.FileDiff[0].Generation != generation ||
		change.FileDiff[0].Empty || !change.FileDiff[0].OriginUnknown || !change.RequiresFullProjection || sourceState() != baseline {
		t.Fatalf("expected read-only Local to MusicBrainz preview: %+v", change)
	}
	sourceID := uuid.New()
	applySource := func(consent bool) (MetadataSourceConfirmation, error) {
		return repo.ConfirmMetadataSource(ctx, sourceID, change.Intent, change.Token, consent)
	}
	if _, err := applySource(false); !errors.Is(err, ErrPublicationAdmissionConflict) || sourceState() != baseline {
		t.Fatalf("confirmation without consent changed state or returned %v", err)
	}
	plannedPath = "album/aaaaaaaa [123456789abc].flac"
	if _, err := applySource(true); !errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, ErrCatalogPriorityBusy) || sourceState() != baseline {
		t.Fatalf("changed native destination accepted: %v", err)
	}
	plannedPath = change.FileDiff[0].AfterPath
	// Fail the last INSERT after the pin and dirty scope have both been written.
	exec(`ALTER TABLE metadata_source_receipt ADD CONSTRAINT reject_switch CHECK (request_id<>?::uuid) NOT VALID`, sourceID)
	var rejected *pgconn.PgError
	if _, err := applySource(true); !errors.As(err, &rejected) || rejected.ConstraintName != "reject_switch" || sourceState() != baseline {
		t.Fatalf("receipt failure did not roll back selection and work: %v", err)
	}
	exec(`ALTER TABLE metadata_source_receipt DROP CONSTRAINT reject_switch`)
	var committed MetadataSourceConfirmation
	var sourceProbe ConfirmCreditProbe
	switchRepo := NewSetupManagerRepository(base.db.WithQueryHook(&sourceProbe))
	switchRepo.SetMetadataSourcePlanner(repo.metadataPlanner)
	err = sourceProbe.Check(t, base.db, f.release, sourceTrack, sourceRecording, func(ctx context.Context) error {
		var err error
		committed, err = switchRepo.ConfirmMetadataSource(ctx, sourceID, change.Intent, change.Token, true)
		if errors.Is(err, ErrCatalogPriorityBusy) && sourceState() != baseline {
			t.Fatal("busy switch changed selection, receipt or publication work")
		}
		return err
	})
	saved, _ := readSource(1)
	if err != nil || committed.RequestID != sourceID || committed.ReleaseID != f.release || committed.Token != change.Token ||
		committed.Queued != 1 || saved.Tracks[0].Pinned == nil || *saved.Tracks[0].Pinned != mb || !reflect.DeepEqual(committed.Source, saved) {
		t.Fatalf("committed switch = %+v, %v", committed, err)
	}
	var queued int64
	if err := base.db.NewRaw(`SELECT q.requested_generation FROM publication_reconciliation_request q
		JOIN track_publication p ON p.epoch=q.output_epoch AND p.position_id=q.position_id
		JOIN publication_reconciliation_dirty_scope d ON d.output_epoch=q.output_epoch AND d.position_id=q.position_id
		WHERE q.position_id=? AND to_jsonb(p)=?::jsonb AND d.generation=q.requested_generation
		AND d.scope=? AND d.provider_delta IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM publication_reconciliation_dirty_scope other WHERE other.scope<>d.scope
			AND other.output_epoch=q.output_epoch AND other.position_id=q.position_id
			AND (other.scope=? OR other.generation=q.requested_generation))`,
		f.position, current, musicbrainzMetadataReconciliationScope, localReviewScope).Scan(ctx, &queued); err != nil || queued != previousGeneration+1 || otherWork() != unrelated {
		t.Fatalf("expected only the MusicBrainz request and unchanged CURRENT: %d, %v", queued, err)
	}
	diff := change.FileDiff[0]
	if diff.Lyrics.State != "disabled" || diff.Lyrics.Retryable {
		t.Fatalf("disabled provider scheduled lyrics: %+v", diff.Lyrics)
	}
	if diff.BeforePath != "album/track.flac" || diff.AfterPath != "album/aaaaaaaa [12345678].flac" ||
		!slices.Equal(diff.Tags["CATALOGNUMBER"].Before, []string{"LOCAL-1"}) || !reflect.DeepEqual(diff.Tags["CATALOGNUMBER"].After, []string{}) {
		t.Fatalf("expected a move and catalog number removal: %+v", diff)
	}
	var worker PublicationInputs
	readPlan := func() MetadataSourceGuard {
		t.Helper()
		var g MetadataSourceGuard
		var raw []byte
		if err := base.db.NewRaw(`SELECT * FROM metadata_source_guard WHERE position_id=?`, f.position).Scan(ctx, &g); err != nil {
			t.Fatal(err)
		}
		if err := base.db.NewRaw(`SELECT provider_delta FROM publication_reconciliation_dirty_scope
			WHERE output_epoch=? AND position_id=? AND scope=?`, g.OutputEpoch, g.PositionID, g.Scope).Scan(ctx, &raw); err != nil {
			t.Fatal(err)
		}
		var delta PublicationMusicBrainzDelta
		if json.Unmarshal(raw, &delta) != nil || !delta.CatalogSwitch || g.Scope != musicbrainzMetadataReconciliationScope ||
			g.OutputEpoch != base.guard.Epoch || g.Generation != diff.Generation || g.TargetPath != diff.AfterPath || g.EditionID != mb ||
			delta.AfterPathTokens["ALBUM_MBID_PART"] != "aaaaaaaa" || len(delta.AfterTags) != len(diff.Tags) {
			t.Fatalf("saved plan differs from preview: %+v, %+v", g, delta)
		}
		for key, values := range diff.Tags {
			if !slices.Equal(delta.BeforeTags[key], values.Before) || !reflect.DeepEqual(delta.AfterTags[key], values.After) {
				t.Fatalf("queued %s differs from reviewed values: %+v, %+v", key, values, delta)
			}
		}
		provider := readProviderGenreAuthorityContext(t, ctx, f)
		digest, err := metadataDigest(provider.ProjectionDigest, delta.Digest(), diff.Tags, g.Lyrics)
		if err != nil || digest != g.PlanDigest || g.metadataSource() != provider.MetadataSource() {
			t.Fatalf("guard lost reviewed intent: %+v, %v", g, err)
		}
		if worker.ProviderTags == nil {
			desired, err := publication.ApplyProviderTagPatch(localTags, delta.AfterTags, nil)
			if err != nil {
				t.Fatal(err)
			}
			file := installed.Library.Current
			worker = publicationProviderTagFixture(t)
			worker.DesiredTags = desired
			worker.Rewrite = &PublicationRewriteInput{
				CurrentGeneration: generation, RelativePath: diff.BeforePath, Ownership: file.Ownership.Identity, AudioFacts: file.Audio.Facts,
			}
			tags := worker.ProviderTags
			tags.MetadataSource = provider.MetadataSource()
			tags.ReleaseKey, tags.TrackKey = delta.ReleaseKey, delta.TrackKey
			tags.CheckLyrics = true
			tags.Current = PublicationCurrentWitness{
				Generation: generation, RelativePath: diff.BeforePath, Tags: localTags, Ownership: file.Ownership.Identity,
				AudioFacts: file.Audio.Facts, Assets: file.Assets, ArtworkInventory: []PublicationArtworkWitness{},
			}
			tags.ProviderSourceID, tags.Endpoint, tags.ConfigurationIdentity = delta.ProviderSourceID, delta.Endpoint, delta.ConfigurationIdentity
			tags.AuthorityRevision, tags.Patch = provider.ProjectionDigest, delta.AfterTags
			tags.Refresh = &PublicationProviderTagRefresh{
				MetadataRequestID: g.RequestID, TargetRelativePath: g.TargetPath, DeltaDigest: delta.Digest(), CatalogSwitch: true,
				ReleaseKey: delta.ReleaseKey, TrackKey: delta.TrackKey, ObservedGeneration: queued,
				PathTemplate: delta.PathTemplate, AfterPathTokens: delta.AfterPathTokens,
			}
		}
		return g
	}
	originalGuard := readPlan()
	withMatch(func(tx bun.Tx, library *LibraryRepository, write func(string, ...any)) {
		// Detach only the live links. The pin and queued projection still own their pair.
		write(`DELETE FROM provider_local_track WHERE binding_release_id=?`, mb)
		write(`DELETE FROM provider_local_release WHERE provider_release_id=?`, mb)
		if err := testpostgres.SeedCatalogRevisionsTx(ctx, tx); err != nil {
			t.Fatal(err)
		}
		intent := CatalogMatchIntent{ReleaseID: f.release, Provider: "musicbrainz", EditionID: mb,
			Pairs: []CatalogMatchPair{{f.position, originalGuard.ProviderTrackID, true}}}
		// The no-op authority above deliberately uses an unrelated variant.
		unproven, err := library.PreviewCatalogMatch(ctx, intent, noScores)
		if err != nil || !slices.Contains(unproven.Blockers, CatalogMatchBlocker{f.position, "missing_proof"}) {
			t.Fatalf("mismatched authority: %+v, %v", unproven, err)
		}
		write(`UPDATE position_source_authority a SET media_variant_id=p.source_sha256
			FROM track_publication p WHERE a.position_id=p.position_id AND p.position_id=?`, f.position)
		before := state(tx)
		p, err := library.PreviewCatalogMatch(ctx, intent, noScores)
		if err != nil || len(p.Blockers) != 0 || p.BeforeEdition != nil || len(p.Positions) != 1 {
			t.Fatalf("detached MusicBrainz match: %+v, %v", p, err)
		}
		pos := p.Positions[0]
		if pos.Before != nil || pos.AssignmentBefore != nil || pos.AssignmentAfter == nil || *pos.AssignmentAfter != "manual" ||
			!pos.Pending || !pos.PendingProven || !sameMetadataKey(pos.PendingSource, pos.Pin) ||
			!sameMetadataKey(pos.Pin, &MetadataSourceKey{"musicbrainz", mb, originalGuard.ProviderTrackID}) ||
			pos.ProposedRecording == nil || pos.ProposedRecording.Namespace != "musicbrainz" ||
			pos.ProposedRecording.ID.String() != pendingGraphAuthorityGraph(t).Recordings[0].ProviderKey {
			t.Fatalf("pending MusicBrainz pair: %+v", pos)
		}
		cmd := CatalogMatchConfirmation{CatalogMatchIntent: intent, RequestID: uuid.New(), Token: p.Token}
		// Keep every identity and generation intact, changing only a reviewed value.
		write(`SAVEPOINT changed_delta`)
		write(`UPDATE publication_reconciliation_dirty_scope
			SET provider_delta=jsonb_set(provider_delta,'{after_tags,CATALOGNUMBER}','["OTHER"]',false)
			WHERE output_epoch=? AND position_id=? AND scope=?`, originalGuard.OutputEpoch, f.position, originalGuard.Scope)
		altered, err := library.PreviewCatalogMatch(ctx, intent, noScores)
		if err != nil || len(altered.Positions) != 1 || altered.Positions[0].PendingProven ||
			!slices.Contains(altered.Blockers, CatalogMatchBlocker{f.position, "pending_unverified"}) {
			t.Fatalf("changed pending delta: %+v, %v", altered, err)
		}
		if _, err := library.ConfirmCatalogMatch(ctx, cmd, noScores); !errors.Is(err, ErrCatalogMatchStale) {
			t.Fatalf("changed delta retained the approved token: %v", err)
		}
		blocked := cmd
		blocked.Token = altered.Token
		if _, err := library.ConfirmCatalogMatch(ctx, blocked, noScores); !errors.Is(err, ErrCatalogMatchBlocked) {
			t.Fatalf("accepted changed pending delta: %v", err)
		}
		write(`ROLLBACK TO SAVEPOINT changed_delta`)
		if got, err := library.ConfirmCatalogMatch(ctx, cmd, noScores); err != nil || got.Changed != 1 || got.NewManual != 1 || state(tx) != before {
			t.Fatalf("relink changed pending switch: %+v, %v", got, err)
		}
		write(`UPDATE metadata_source_guard SET generation=? WHERE position_id=?`, uuid.New(), f.position)
		stale, err := library.PreviewCatalogMatch(ctx, intent, noScores)
		if err != nil || !slices.Contains(stale.Blockers, CatalogMatchBlocker{f.position, "pending_unverified"}) {
			t.Fatalf("stale pending guard: %+v, %v", stale, err)
		}
		cmd.RequestID, cmd.Token = uuid.New(), stale.Token
		if _, err := library.ConfirmCatalogMatch(ctx, cmd, noScores); !errors.Is(err, ErrCatalogMatchBlocked) {
			t.Fatalf("accepted stale pending guard: %v", err)
		}
	})
	targetNodes := namespace(diff.AfterPath)
	attempt := &TrackPublicationAttempt{
		Epoch: base.guard.Epoch, PositionID: f.position, ExpectedGeneration: &generation,
		IntentKind: "rewrite", CandidateGeneration: uuid.New(),
		NamespaceManifest: mustPublicationJSON(map[string]any{"version": 1, "nodes": targetNodes}),
		FrozenInputs:      mustPublicationJSON(worker),
		PreparedLyrics:    &originalGuard.Lyrics,
		ExecutionStart:    &CurrentPublicationExecutionStart{ReleaseID: f.release},
	}
	checkWorker := func(settling bool) error {
		tx, err := base.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if settling {
			// Exercise recovery against both real reservations without leaving
			// a candidate behind for the next preview.
			if err := reservePublicationNamespace(ctx, tx, PublicationAdmission{
				PositionID: f.position, ExpectedEpoch: attempt.Epoch, CandidateGeneration: attempt.CandidateGeneration, NamespaceManifest: targetNodes,
			}); err != nil {
				return err
			}
			delivery := base.guard
			delivery.CandidateGeneration = attempt.CandidateGeneration
			ok, err := checkPreparedPublicationCandidateAuthority(ctx, tx, attempt, delivery, worker, true, true)
			if err == nil && !ok {
				return ErrPublicationAdmissionConflict
			}
			return err
		}
		// Detach only the assignment inside this rolled-back transaction.
		// Matching still observes the lost manual evidence, the guard does not.
		if _, err := tx.ExecContext(ctx, `DELETE FROM provider_local_track WHERE binding_release_id=?`, mb); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM provider_local_release WHERE provider_release_id=?`, mb); err != nil {
			return err
		}
		live := worker.Clone()
		if err := projectCurrentProviderTags(ctx, tx, attempt, f.release, diff.AfterPath, &live, nil); err != nil {
			return err
		}
		return checkMetadataGuard(ctx, tx, base.guard.Epoch, f.position, f.release, live, false)
	}
	if originalGuard.RequestID != sourceID {
		t.Fatal("missing request identity")
	}
	// Review must restore a consumed scope even when an album change
	// skips this pinned position. A second review leaves queued work alone.
	exec(`DELETE FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope=?`,
		base.guard.Epoch, f.position, musicbrainzMetadataReconciliationScope)
	if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := reconcileConfirmedAlbum(ctx, tx, f.release, albumReviewSwitch); err != nil {
			return err
		}
		return reconcileConfirmedAlbum(ctx, tx, f.release, albumReviewKeep)
	}); err != nil || readPlan() != originalGuard {
		t.Fatalf("review lost the guarded switch: %v", err)
	}
	if err := checkWorker(false); err != nil {
		t.Fatalf("recreated identical scope refused: %v", err)
	}
	tags := worker.ProviderTags
	if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return writeMusicBrainzPublicationDelta(ctx, tx, attempt.Epoch, f.position, PublicationMusicBrainzDelta{
			ProviderSourceID: tags.ProviderSourceID, Endpoint: tags.Endpoint, ConfigurationIdentity: tags.ConfigurationIdentity,
			ReleaseKey: tags.Refresh.ReleaseKey, TrackKey: tags.Refresh.TrackKey, AfterTags: map[string][]string{"TITLE": {"Other"}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkWorker(false); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("changed scope inherited the reviewed path: %v", err)
	}
	if err := checkWorker(true); err != nil {
		t.Fatalf("merged scope blocked recovery of already installed bytes: %v", err)
	}
	again := sourcePreview(f.position, mb)
	if !reflect.DeepEqual(again.FileDiff, change.FileDiff) {
		t.Fatalf("same pin lost its pending diff: %+v", again)
	}
	nextRequest := uuid.New()
	if _, err := repo.ConfirmMetadataSource(ctx, nextRequest, again.Intent, again.Token, true); err != nil || readPlan().RequestID != nextRequest {
		t.Fatalf("renew guarded pin: %v", err)
	}
	if _, err := applySource(true); err != nil || readPlan().RequestID != nextRequest {
		t.Fatalf("old receipt replaced the guard: %v", err)
	}
	if err := checkWorker(true); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("old executor could settle a new decision: %v", err)
	}
	queued += 3
	backToLocal := sourcePreview(f.position, uuid.Nil)
	if len(backToLocal.FileDiff) != 1 || !backToLocal.FileDiff[0].Empty || backToLocal.RequiresFullProjection {
		t.Fatalf("installed Local projection = %+v", backToLocal)
	}
	reverted, err := repo.ConfirmMetadataSource(ctx, uuid.New(), backToLocal.Intent, backToLocal.Token, false)
	if err != nil || reverted.Queued != 0 || len(reverted.Source.Tracks) != 1 || reverted.Source.Tracks[0].Pinned != nil {
		t.Fatalf("return to Local = %+v, %v", reverted, err)
	}
	var retired bool
	if err := base.db.NewRaw(`SELECT requested_generation=? AND reconciled_generation=requested_generation
		AND NOT EXISTS (SELECT 1 FROM metadata_source_guard)
		AND NOT EXISTS (SELECT 1 FROM publication_reconciliation_dirty_scope WHERE scope IN (?,?))
		AND to_jsonb(p)=?::jsonb FROM publication_reconciliation_request q
		JOIN track_publication p ON p.epoch=q.output_epoch AND p.position_id=q.position_id
		WHERE q.position_id=?`, queued, localReviewScope, musicbrainzMetadataReconciliationScope, current, f.position).Scan(ctx, &retired); err != nil || !retired || otherWork() != unrelated {
		t.Fatalf("empty diff left work or changed CURRENT: %v", err)
	}
	afterReturn := sourceState()
	if receipt, err := repo.ReadMetadataSourceReceipt(ctx, f.release, sourceID); err != nil || !reflect.DeepEqual(receipt, committed) {
		t.Fatalf("stored source receipt = %+v, %v", receipt, err)
	}
	if replay, err := applySource(true); err != nil || !reflect.DeepEqual(replay, committed) {
		t.Fatalf("replayed source receipt = %+v, %v", replay, err)
	}
	if _, err := applySource(false); !errors.Is(err, ErrPublicationAdmissionConflict) || sourceState() != afterReturn {
		t.Fatalf("receipt replay or changed consent overwrote the Local decision: %v", err)
	}

	// The album already selects MB, but the installed file still belongs to Local.
	exec(`UPDATE track_publication SET metadata_provider_id=?,metadata_release_id=?,metadata_track_id=? WHERE position_id=?`,
		localProviderID, local, installed.MetadataTrackID, f.position)
	if err := repo.SetMetadataEdition(ctx, f.release, uuid.Nil, mb); err != nil {
		t.Fatal(err)
	}
	switchAgain := sourcePreview(f.position, mb)
	key := &MetadataSourceKey{"musicbrainz", mb, originalGuard.ProviderTrackID}
	diff.OriginUnknown = false
	if switchAgain.Selection.Before.Pinned || !switchAgain.Selection.After.Pinned ||
		!sameMetadataKey(switchAgain.Selection.Before.Effective, key) || !sameMetadataKey(switchAgain.Selection.After.Effective, key) ||
		len(switchAgain.Affected) != 1 || !reflect.DeepEqual(switchAgain.FileDiff, []MetadataSourceFileDiff{diff}) {
		t.Fatalf("inherited MB pin missed installed Local tags or path: %+v", switchAgain)
	}
	if result, err := repo.ConfirmMetadataSource(ctx, uuid.New(), switchAgain.Intent, switchAgain.Token, true); err != nil ||
		result.Queued != 1 || readPlan().RequestID != result.RequestID {
		t.Fatalf("pin inherited MB: %+v, %v", result, err)
	}
	if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return requestPublicationReconciliationWith(ctx, tx, attempt.Epoch, []uuid.UUID{f.position}, []string{"independent"})
	}); err != nil {
		t.Fatal(err)
	}
	// A foreign replacement (e.g. cover only) leaves the pin but must
	// never let reconciliation consume the switch as an ordinary refresh.
	next := replaceGeneration(generation)
	var pending []string
	if err := base.db.NewRaw(`SELECT scope FROM publication_reconciliation_dirty_scope d
		WHERE output_epoch=? AND position_id=? AND generation>? AND NOT EXISTS (
			SELECT FROM metadata_source_guard g WHERE g.position_id=d.position_id) ORDER BY scope`, attempt.Epoch, f.position, queued).Scan(ctx, &pending); err != nil ||
		!slices.Equal(pending, []string{"independent"}) {
		t.Fatalf("foreign replacement left scopes %v, %v", pending, err)
	}
	retry := sourcePreview(f.position, mb)
	diff.Generation = next
	if !reflect.DeepEqual(retry.FileDiff, []MetadataSourceFileDiff{diff}) || retry.Token == switchAgain.Token {
		t.Fatalf("lost review after foreign replacement: %+v", retry)
	}
	if _, err := repo.ConfirmMetadataSource(ctx, uuid.New(), retry.Intent, retry.Token, true); err != nil {
		t.Fatalf("renew switch on new CURRENT: %v", err)
	}

	// Exercise the real River route, owner constraint and cleanup lock with
	// a synthetic provider answer. No filesystem or LRCLIB access is needed.
	repo.SetRiverInserter(coverArtTestWake{})
	exec(`UPDATE app_setting SET setting_value='true' WHERE setting_name=?`, settings.LRCLIBEnabledKey)
	// Give the track its own credit. ALBUMARTIST alone cannot authorize a lyrics lookup.
	exec(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{normalized_tracks,0,artist-credit}',fields->'artist-credit'),
		content_revision=content_revision+1 WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		f.source.ID, f.releaseKey)
	// This CURRENT is now known MB. Its card omits label-info.
	exec(`UPDATE track_publication SET initial_lyrics=NULL,metadata_provider_id=?,metadata_release_id=?,metadata_track_id=?,
		actual_metadata=jsonb_set(actual_metadata,'{tags,TITLE}','["Previous"]') WHERE position_id=?`,
		f.source.ProviderID, mb, originalGuard.ProviderTrackID, f.position)
	need := sourcePreview(f.position, mb)
	if _, cleared := need.FileDiff[0].Tags["CATALOGNUMBER"]; cleared || need.FileDiff[0].OriginUnknown ||
		need.FileDiff[0].AfterPath != diff.AfterPath {
		t.Fatalf("MB refresh lost the catalog number or reviewed path: %+v", need)
	}
	if need.FileDiff[0].Lyrics.State != "needsPreparation" || need.accepts(need.Token, true) {
		t.Fatalf("expected a pending lookup: %+v", need)
	}
	start := func(p MetadataSourcePreview, repeat bool) (*PublicationLyricsLookup, int64) {
		t.Helper()
		if n, err := repo.PrepareMetadataSourceLyrics(ctx, p.Intent, p.Token, repeat); err != nil || n != 1 {
			t.Fatalf("prepare: %d %v", n, err)
		}
		var job int64
		var op uuid.UUID
		if err := base.db.NewRaw(`UPDATE river_job j SET state='running',attempt=1,attempted_at=now()
			FROM operation o JOIN publication_lyrics_lookup l ON l.operation_id=o.id
			WHERE j.id=o.river_job_id AND l.position_id=? AND j.queue=? AND l.metadata_intent IS NOT NULL
			RETURNING j.id,o.id`, f.position, publication.AssetsQueue).Scan(ctx, &job, &op); err != nil {
			t.Fatal(err)
		}
		row, err := repo.ClaimPublicationLyricsLookupDelivery(ctx, op, job, 1)
		if err != nil || row == nil || row.MetadataIntent == nil || *row.MetadataIntent != p.Intent {
			t.Fatalf("claim: %+v %v", row, err)
		}
		return row, job
	}
	lyricsLookup, job := start(need, false)
	if _, err := repo.PrepareMetadataSourceLyrics(ctx, need.Intent, need.Token, false); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("replayed pending preview: %v", err)
	}
	if _, err := base.db.ExecContext(ctx, `UPDATE publication_lyrics_lookup SET association_id=? WHERE id=?`, uuid.New(), lyricsLookup.ID); err == nil {
		t.Fatal("metadata lookup accepted source authority")
	}
	if source, err := repo.ReadPublicationLyricsLookup(ctx, lyricsLookup.LookupKey); err != nil || source != nil {
		t.Fatalf("metadata intent visible to SourceRepublish: %+v %v", source, err)
	}
	exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, job)
	if err := repo.RecoverPublicationLyricsLookups(ctx, job, coverArtTestWake{}); err != nil {
		t.Fatal(err)
	}
	failed := sourcePreview(f.position, mb)
	if !failed.FileDiff[0].Lyrics.Retryable || !failed.accepts(failed.Token, true) {
		t.Fatalf("terminal job left pending: %+v", failed)
	}
	if _, err := repo.PrepareMetadataSourceLyrics(ctx, failed.Intent, failed.Token, false); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("implicit retry: %v", err)
	}
	lyricsLookup, job = start(failed, true)
	capture, err := repo.ReadMetadataLyricsRequest(ctx, lyricsLookup)
	if err != nil || capture == nil {
		t.Fatalf("capture: %+v %v", capture, err)
	}
	match := capture.Current.LyricsMatch
	if match.Title != "Track" || match.Artist != "Artist" || match.Album != "Release" {
		t.Fatalf("unexpected projected lyrics input: %+v", match)
	}
	reply := PublicationPreparedLyrics{Source: "lrclib", Mode: capture.Current.LyricsMode, Lyrics: "[00:01.00]Synthetic"}
	if match.Duration <= 0 {
		match.Duration, reply.MeasuredDuration = 145.25, 145.25
	}
	reply.SHA256, reply.LookupKey = testAssetDigest(reply.Lyrics), PublicationLyricsKey(match, reply.Mode)
	// Change authority after capture. Restoring it cannot resurrect a reply
	// that arrived while the policy was disabled.
	exec(`UPDATE app_setting SET setting_value='false' WHERE setting_name=?`, settings.LRCLIBEnabledKey)
	if err := repo.CompleteMetadataLyrics(ctx, lyricsLookup, job, 1, &reply); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE app_setting SET setting_value='true' WHERE setting_name=?`, settings.LRCLIBEnabledKey)
	renewed := sourcePreview(f.position, mb)
	if renewed.FileDiff[0].Lyrics.State != "needsPreparation" {
		t.Fatalf("stale answer survived: %+v", renewed)
	}
	lyricsLookup, job = start(renewed, false)
	for range 2 {
		if err := repo.CompleteMetadataLyrics(ctx, lyricsLookup, job, 1, &reply); err != nil {
			t.Fatal(err)
		}
	}
	ready := sourcePreview(f.position, mb)
	if ready.FileDiff[0].Lyrics.Effect != "replace" || !slices.Equal(ready.FileDiff[0].Tags["LYRICS"].After, []string{reply.Lyrics}) {
		t.Fatalf("prepared diff: %+v", ready)
	}
	if _, err := repo.ConfirmMetadataSource(ctx, uuid.New(), failed.Intent, failed.Token, true); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("accepted obsolete warning: %v", err)
	}
	id := uuid.New()
	if _, err := repo.ConfirmMetadataSource(ctx, id, ready.Intent, ready.Token, true); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE publication_lyrics_lookup SET updated_at=now()-interval '1 day' WHERE id=?`, lyricsLookup.ID)
	if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT id FROM publication_lyrics_lookup WHERE id=? FOR UPDATE`, lyricsLookup.ID); err != nil {
			return err
		}
		if err := cleanupMetadataLyrics(ctx, base.db); err != nil {
			return err
		}
		return tx.NewRaw(`SELECT id FROM publication_lyrics_lookup WHERE id=?`, lyricsLookup.ID).Scan(ctx, &lyricsLookup.ID)
	}); err != nil {
		t.Fatalf("cleanup raced confirmation: %v", err)
	}
	if err := cleanupMetadataLyrics(ctx, base.db); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ConfirmMetadataSource(ctx, id, ready.Intent, ready.Token, true); err != nil {
		t.Fatalf("replay after cleanup: %v", err)
	}
	var frozen MetadataSourceGuard
	if err := base.db.NewRaw(`SELECT g.* FROM metadata_source_guard g
		JOIN publication_reconciliation_dirty_scope d USING (output_epoch,position_id,scope)
		WHERE g.request_id=? AND d.provider_delta IS NOT NULL AND COALESCE(d.provider_delta->>'catalog_switch','false')='false'
		AND d.provider_delta#>'{after_tags,CATALOGNUMBER}' IS NULL
		AND NOT EXISTS (SELECT FROM publication_lyrics_lookup WHERE id=?)`, id, lyricsLookup.ID).Scan(ctx, &frozen); err != nil ||
		frozen.Lyrics.Lyrics != reply.Lyrics || frozen.Lyrics.LookupKey != reply.LookupKey || frozen.Lyrics.InputDigest == "" {
		t.Fatalf("lost approved lyrics after cleanup: %+v %v", frozen, err)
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
	// Use the same binding-first order as the unconditional pin writer.
	if err := lockAlbumEditionBindings(ctx, writer, f.release); err != nil {
		t.Fatal(err)
	}
	ids := []uuid.UUID{f.release}
	if err := lockMatchingAlbumRows(ctx, writer, ids); err != nil {
		t.Fatal(err)
	}
	if err := lockAlbumSelection(ctx, writer, ids); err != nil {
		t.Fatal(err)
	}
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

// ConfirmCreditProbe runs a second PostgreSQL session immediately before the
// receipt write, while the confirmation still owns all projection locks.
type ConfirmCreditProbe struct {
	AtReceipt func()
}

func (p *ConfirmCreditProbe) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if p.AtReceipt != nil && strings.HasPrefix(event.Query, "INSERT INTO ") && strings.Contains(event.Query, "_receipt") {
		p.AtReceipt()
		p.AtReceipt = nil
	}
	return ctx
}

func (*ConfirmCreditProbe) AfterQuery(context.Context, *bun.QueryEvent) {}

// Check exercises each dependency separately. An UPDATE needs the child row,
// while a new position only conflicts through the immediate FK on its parent.
func (p *ConfirmCreditProbe) Check(t *testing.T, db *bun.DB, release, track, recording uuid.UUID, confirm func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var artist uuid.UUID
	if err := db.NewRaw("SELECT artist_id FROM release_artist WHERE release_id=? AND position=0", release).Scan(ctx, &artist); err != nil {
		t.Fatal(err)
	}
	// Commit the unrelated rows first. An overbroad FOR SHARE would miss
	// uncommitted inserts, but must conflict with updates to visible rows.
	otherRelease, otherTrack, otherRecording := uuid.New(), uuid.New(), uuid.New()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(`INSERT INTO local_release(id) VALUES (?);
		INSERT INTO local_track(id) VALUES (?);
		INSERT INTO local_recording(id) VALUES (?);
		INSERT INTO release_medium(release_id,medium) VALUES (?,0);
		INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position) VALUES (?,?,?,?,0,0);
		INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,0,?);
		INSERT INTO track_artist(track_id,position,artist_id) VALUES (?,0,?);
		INSERT INTO recording_artist(recording_id,position,artist_id) VALUES (?,0,?)`,
		otherRelease, otherTrack, otherRecording, otherRelease, uuid.New(), otherRelease, otherTrack, otherRecording,
		otherRelease, artist, otherTrack, artist, otherRecording, artist)
	defer exec(`DELETE FROM release_artist WHERE release_id=?;
		DELETE FROM track_artist WHERE track_id=?;
		DELETE FROM recording_artist WHERE recording_id=?;
		DELETE FROM release_track WHERE release_id=?;
		DELETE FROM release_medium WHERE release_id=?;
		DELETE FROM local_release WHERE id=?;
		DELETE FROM local_track WHERE id=?;
		DELETE FROM local_recording WHERE id=?`,
		otherRelease, otherTrack, otherRecording, otherRelease, otherRelease, otherRelease, otherTrack, otherRecording)
	writer, _ := beginPublicationNamespaceBlocker(t, ctx, db)
	defer func() { _ = writer.Rollback() }()
	write := func(query string) {
		t.Helper()
		if _, err := writer.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	write("SET LOCAL lock_timeout='50ms'")
	type mutation struct {
		query string
		args  []any
	}
	var conflicts, updates, inserts []mutation
	for _, owner := range []struct {
		kind      string
		id, other uuid.UUID
	}{
		{"release", release, otherRelease},
		{"track", track, otherTrack},
		{"recording", recording, otherRecording},
	} {
		table, key := bun.Ident(owner.kind+"_artist"), bun.Ident(owner.kind+"_id")
		update := "UPDATE ? SET name='changed' WHERE ?=? AND position=0"
		insert := "INSERT INTO ? (?,position,artist_id) VALUES (?,1,?)"
		conflicts = append(conflicts, mutation{update, []any{table, key, owner.id}}, mutation{insert, []any{table, key, owner.id, artist}})
		updates = append(updates, mutation{update, []any{table, key, owner.other}})
		inserts = append(inserts, mutation{insert, []any{table, key, owner.other, artist}})
	}
	one := func(m mutation) {
		t.Helper()
		result, err := writer.ExecContext(ctx, m.query, m.args...)
		if err != nil {
			t.Fatalf("%s %v: %v", m.query, m.args, err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("%s %v: affected %d, %v", m.query, m.args, n, err)
		}
	}
	for _, m := range conflicts {
		write("SAVEPOINT dependency")
		one(m)
		if err := confirm(ctx); !errors.Is(err, ErrCatalogPriorityBusy) || errors.Is(err, ErrPublicationAdmissionConflict) ||
			errors.Is(err, ErrCatalogMatchStale) || errors.Is(err, ErrRecordingIdentityStale) ||
			errors.Is(err, ErrCatalogMatchBlocked) || errors.Is(err, ErrRecordingIdentityBlocked) {
			t.Fatalf("%s %v: expected only busy, got %v", m.query, m.args, err)
		}
		write("ROLLBACK TO dependency")
	}
	// Leave real DML open across confirmation to catch any remaining SHARE.
	for _, m := range updates {
		one(m)
	}
	p.AtReceipt = func() {
		for _, m := range inserts {
			one(m)
		}
		for _, m := range conflicts {
			write("SAVEPOINT protected")
			_, err := writer.ExecContext(ctx, m.query, m.args...)
			var locked *pgconn.PgError
			if !errors.As(err, &locked) || locked.Code != "55P03" {
				t.Fatalf("unprotected %s %v: %v", m.query, m.args, err)
			}
			write("ROLLBACK TO protected")
		}
	}
	err := confirm(ctx)
	if p.AtReceipt != nil {
		t.Fatalf("confirmation did not reach receipt: %v", err)
	}
	return err
}
