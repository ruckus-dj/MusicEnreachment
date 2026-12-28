//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	mbprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Test the SQL snapshot used by both the release screen and confirmation.
// A stale confirmation must not clear a newer review or change a pin.
func TestAlbumReviewConfirmationPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := preparePublicationResultFixture(t)
	repo := NewSetupManagerRepository(base.db)
	if committed, err := repo.CommitPublicationResult(ctx, base.guard, publicationResultForFixture(base)); err != nil || !committed {
		t.Fatalf("establish CURRENT publication = %v, %v", committed, err)
	}
	seedLocalNoopAuthority(t, ctx, base.db, base.guard.Epoch, base.guard.ExpectedPositionID, base.guard.CandidateGeneration)
	f := prepareBoundPublicationProvider(t, base)
	if _, err := base.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, pendingGraphMusicBrainzWebsite); err != nil {
		t.Fatal(err)
	}
	checkPublishedEditionMove(t, f)
	readReview := func() *AlbumReview {
		t.Helper()
		var review *AlbumReview
		err := f.f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			var err error
			review, err = readAlbumReview(ctx, tx, f.release)
			return err
		})
		if err != nil || review == nil || review.Reason != "track_missing" || len(review.PositionIDs) != 1 || review.PositionIDs[0] != f.position {
			t.Fatalf("read album review = %+v, %v", review, err)
		}
		return review
	}
	record := func() *AlbumReview {
		t.Helper()
		if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return recordAlbumReview(ctx, tx, f.release, "track_missing")
		}); err != nil {
			t.Fatal(err)
		}
		return readReview()
	}
	old, beforeRefresh := record(), record()
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, old.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("stale confirmation = %v", err)
	}
	if _, err := base.db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=content_revision+1
 WHERE provider_source_id=? AND entity_kind='artist'`, f.source.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, beforeRefresh.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation after artist revision = %v", err)
	}
	setTracksPresent := func(present bool) {
		t.Helper()
		if _, err := base.db.ExecContext(ctx, `UPDATE provider_source_release_track SET present=?
			WHERE provider_source_id=?`, present, f.source.ID); err != nil {
			t.Fatal(err)
		}
	}
	setTracksPresent(false)
	missing := readReview()
	if missing.Token != readReview().Token {
		t.Fatal("unstable review without active tracks")
	}
	if _, err := base.db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=content_revision+1
		WHERE provider_source_id=? AND entity_kind='artist'`, f.source.ID); err != nil {
		t.Fatal(err)
	}
	if missing.Token == readReview().Token {
		t.Fatal("album artist revision lost without active tracks")
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, missing.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("stale album artist without active tracks = %v", err)
	}
	setTracksPresent(true)
	recording := pendingGraphAuthorityGraph(t).Tracks[0].RecordingProviderKey
	unrelated := uuid.NewString()
	for _, key := range []string{recording, unrelated} {
		if _, err := base.db.ExecContext(ctx, `INSERT INTO provider_source_entity
 (provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
 VALUES (?,?,'recording',?,3,1,1,now())
 ON CONFLICT (provider_source_id,entity_kind,provider_key) DO UPDATE SET content_revision=1,last_successful_check_at=now()`, f.source.ID, f.source.ProviderID, key); err != nil {
			t.Fatal(err)
		}
	}
	priorRecording := readReview()
	for _, key := range []string{unrelated, recording} {
		if _, err := base.db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=content_revision+1
 WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, f.source.ID, key); err != nil {
			t.Fatal(err)
		}
		if same := priorRecording.Token == readReview().Token; same != (key == unrelated) {
			t.Fatalf("revision fence for %s: unchanged=%v", key, same)
		}
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, priorRecording.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("stale recording confirmation = %v", err)
	}
	beforeRefresh = readReview()
	const latest = "Latest album title"
	refreshBoundPublicationProvider(t, ctx, f, "Intermediate album title")
	refreshBoundPublicationProvider(t, ctx, f, latest)
	if err := repo.ConfirmAlbumReview(ctx, f.release, beforeRefresh.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation after provider refreshes = %v", err)
	}
	if pending, err := repo.ReadPendingPublicationUpdate(ctx, base.guard.Epoch, f.position); err != nil || pending != nil {
		t.Fatalf("pending update during review = %+v, %v", pending, err)
	}
	current := readReview()
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, current.Token, uuid.New()); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("unbound edition = %v", err)
	}
	var edition uuid.UUID
	if err := f.f.db.NewRaw(`SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id=? AND provider_id=?`, f.release, f.source.ProviderID).Scan(ctx, &edition); err != nil {
		t.Fatal(err)
	}
	// The default path template must reject an invalid CURRENT number even
	// when MusicBrainz supplies a valid target. Confirmation must roll back.
	var originalMetadata, invalidCurrent string
	if err := base.db.NewRaw(`SELECT actual_metadata::text FROM track_publication
		WHERE position_id=? AND epoch=?`, f.position, base.guard.Epoch).Scan(ctx, &originalMetadata); err != nil {
		t.Fatal(err)
	}
	if err := base.db.NewRaw(`UPDATE track_publication AS p
		SET actual_metadata=jsonb_set(actual_metadata,'{tags,TRACKNUMBER}','["A1"]')
		WHERE position_id=? AND epoch=? RETURNING to_jsonb(p)::text`, f.position, base.guard.Epoch).Scan(ctx, &invalidCurrent); err != nil {
		t.Fatal(err)
	}
	invalidReview := readReview()
	if err := repo.ConfirmAlbumReview(ctx, f.release, invalidReview.Token, edition); !errors.Is(err, ErrPublicationAdmissionConflict) || !errors.Is(err, publication.ErrInvalidValue) {
		t.Fatalf("confirmation with invalid CURRENT track number = %v", err)
	}
	if readReview().Token != invalidReview.Token {
		t.Fatal("failed confirmation changed the review or edition choice")
	}
	var unchanged, requestedWork, hasDelta bool
	if err := base.db.NewRaw(`SELECT to_jsonb(p)::text=?,
		EXISTS (SELECT 1 FROM publication_reconciliation_request
			WHERE output_epoch=p.epoch AND position_id=p.position_id),
		EXISTS (SELECT 1 FROM publication_reconciliation_dirty_scope
			WHERE output_epoch=p.epoch AND position_id=p.position_id AND provider_delta IS NOT NULL)
		FROM track_publication p WHERE p.position_id=? AND p.epoch=?`,
		invalidCurrent, f.position, base.guard.Epoch).Scan(ctx, &unchanged, &requestedWork, &hasDelta); err != nil {
		t.Fatal(err)
	}
	if !unchanged || requestedWork || hasDelta {
		t.Fatalf("failed confirmation: CURRENT unchanged=%v request=%v provider delta=%v", unchanged, requestedWork, hasDelta)
	}
	if _, err := base.db.ExecContext(ctx, `UPDATE track_publication SET actual_metadata=?::jsonb
		WHERE position_id=? AND epoch=?`, originalMetadata, f.position, base.guard.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, current.Token, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	pending, err := repo.ReadPendingPublicationUpdate(ctx, base.guard.Epoch, f.position)
	if err != nil || pending == nil {
		t.Fatalf("pending update after confirmation = %+v, %v", pending, err)
	}
	snapshot, err := repo.ReadPublicationReconciliationSnapshot(ctx, *pending)
	if err != nil || snapshot == nil || snapshot.ProviderDelta == nil || snapshot.ProviderDelta.CatalogSwitch {
		t.Fatalf("missing provider delta after confirmation: %+v, %v", snapshot, err)
	}
	if album := snapshot.ProviderDelta.AfterTags["ALBUM"]; len(album) != 1 || album[0] != latest {
		t.Fatalf("provider delta ALBUM = %v, want %q", album, latest)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, current.Token, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	var requested int64
	if err := base.db.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request
		WHERE output_epoch=? AND position_id=?`, base.guard.Epoch, f.position).Scan(ctx, &requested); err != nil || requested != pending.ObservedGeneration {
		t.Fatalf("requested_generation after retry = %d, want %d, err=%v", requested, pending.ObservedGeneration, err)
	}
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, current.Token, uuid.New()); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("different choice after confirmation = %v", err)
	}
	var cleared bool
	if err := f.f.db.NewRaw(`SELECT matching_review IS NULL FROM local_release WHERE id=?`, f.release).Scan(ctx, &cleared); err != nil || !cleared {
		t.Fatalf("review cleared = %v, %v", cleared, err)
	}
	// An artist list and a compilation list can propose the same incomplete
	// edition. Confirmation of CURRENT must survive the second delivery.
	var sha domain.MediaVariantID
	if err := base.db.NewRaw(`SELECT source_sha256 FROM track_publication WHERE position_id=? AND epoch=?`,
		f.position, base.guard.Epoch).Scan(ctx, &sha); err != nil {
		t.Fatal(err)
	}
	challenger := uuid.New()
	incumbentKey, challengerKey := uuid.NewString(), uuid.NewString()
	input := PublishedAlbum{
		Captures:   []IncomingGroupingCapture{{VariantID: &sha, CaptureAnalysisID: new(uuid.New())}},
		CurrentKey: incumbentKey, Positions: map[uuid.UUID]domain.MediaVariantID{f.position: sha},
		Snapshot: ProviderMatchingSnapshot{
			Source:   f.source,
			Releases: []catalogdb.MatchingRelease{{ProviderKey: incumbentKey, ID: uuid.New()}, {ProviderKey: challengerKey, ID: challenger}},
			CanonicalDependencies: &MatchingCanonicalDependencies{Entities: []MatchingCanonicalEntityRef{
				{Kind: "release", MBID: incumbentKey, ContentRevision: 1}, {Kind: "release", MBID: challengerKey, ContentRevision: 1},
			}},
		},
	}
	deliver := func() *AlbumReview {
		t.Helper()
		var result *AlbumReview
		if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := lockMatchingAlbumCurrent(ctx, tx, f.release); err != nil {
				return err
			}
			if err := replacePublishedEdition(ctx, tx, f.release, input, challenger, nil); err != nil {
				return err
			}
			var err error
			result, err = readAlbumReview(ctx, tx, f.release)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	blocked := deliver()
	if blocked == nil || blocked.Reason != "replacement_blocked" || len(blocked.PositionIDs) != 1 || blocked.PositionIDs[0] != f.position {
		t.Fatalf("incomplete proposal: %+v", blocked)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, blocked.Token, challenger); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("unbound winner accepted: %v", err)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, blocked.Token, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	// A second list may have a different winner. Its confirmation must not
	// discard the previous one under the same CURRENT and analysis.
	firstID := challenger
	challenger = uuid.New()
	input.Snapshot.Releases[1].ID = challenger
	secondReview := deliver()
	if secondReview == nil {
		t.Fatal("second proposal was suppressed")
	}
	for range 2 {
		if err := repo.ConfirmAlbumReview(ctx, f.release, secondReview.Token, uuid.Nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, blocked.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("old command replayed as last confirmation: %v", err)
	}
	challenger = firstID
	input.Snapshot.Releases[1].ID = challenger
	// A separate review must preserve both confirmed proposals.
	independent := record()
	if err := repo.ConfirmAlbumReview(ctx, f.release, independent.Token, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	// An unrelated open review on the middle album cannot starve the last.
	// Each delivery re-reads prior successes. Only a changed analysis may
	// reopen an identical proposal after the user confirmed CURRENT.
	middle, last := uuid.New(), uuid.New()
	attempt := 0
	run := func() error {
		attempt++
		var visited []uuid.UUID
		err := processPublishedAlbums(ctx, []uuid.UUID{f.release, middle, last}, func(id uuid.UUID) error {
			visited = append(visited, id)
			switch id {
			case middle:
				if attempt == 1 {
					return ErrIncomingMatchConflict
				}
			case f.release:
				review := deliver()
				if attempt == 1 && review != nil || attempt == 2 && (review == nil || review.Token == blocked.Token) {
					t.Fatalf("wrong decision for analysis on delivery %d: %+v", attempt, review)
				}
			}
			return nil
		})
		if !slices.Equal(visited, []uuid.UUID{f.release, middle, last}) {
			t.Fatalf("delivery %d skipped albums: %v", attempt, visited)
		}
		return err
	}
	if err := run(); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("acknowledged partial delivery: %v", err)
	}
	input.Captures[0].CaptureAnalysisID = new(uuid.New())
	if err := run(); err != nil {
		t.Fatal(err)
	}
	// A later analysis now ties CURRENT. Withdraw our proposal, while a
	// separate structural review must remain untouched on the same retry.
	challenger = uuid.Nil
	if stale := deliver(); stale != nil {
		t.Fatalf("losing proposal still blocks publication: %+v", stale)
	}
	structural := record()
	if preserved := deliver(); preserved == nil || preserved.Token != structural.Token {
		t.Fatalf("independent review was changed: %+v", preserved)
	}
	choice := record()
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, choice.Token, edition); err != nil {
		t.Fatal(err)
	}
	var pinned bool
	if err := f.f.db.NewRaw(`SELECT e.pinned AND r.matching_review IS NULL FROM local_release r
		JOIN metadata_edition e ON e.release_id=r.id AND e.position_id IS NULL
		WHERE r.id=? AND e.provider_release_id=?`, f.release, edition).Scan(ctx, &pinned); err != nil || !pinned {
		t.Fatalf("confirmed pin = %v, %v", pinned, err)
	}
	// Sending the existing album pin explicitly keeps CURRENT. The last
	// command still includes the edition ID, even after redelivery.
	challenger = firstID
	samePin := deliver()
	if samePin == nil || samePin.Reason != "replacement_blocked" {
		t.Fatalf("missing proposal under the new album pin: %+v", samePin)
	}
	for range 2 {
		if err := repo.ConfirmAlbumReview(ctx, f.release, samePin.Token, edition); err != nil {
			t.Fatal(err)
		}
		if reopened := deliver(); reopened != nil {
			t.Fatalf("unchanged album pin reopened review: %+v", reopened)
		}
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, samePin.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("explicit confirmation replayed without edition: %v", err)
	}
	if err := f.repo.SetMetadataEdition(ctx, f.release, f.position, edition); err != nil {
		t.Fatal(err)
	}
	if changed := deliver(); changed == nil || changed.Reason != "replacement_blocked" || changed.Token == samePin.Token {
		t.Fatalf("new position pin did not invalidate confirmation: %+v", changed)
	}
	challenger = uuid.Nil
	if stale := deliver(); stale != nil {
		t.Fatalf("withdrawn proposal after position pin: %+v", stale)
	}
	stale := record()
	if _, err := f.f.db.ExecContext(ctx, `UPDATE provider_source_release_track SET present=false
		WHERE provider_source_id=? AND release_id=?`, f.source.ID, edition); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, stale.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation after a track disappeared = %v", err)
	}
	if err := f.repo.ConfirmAlbumReview(ctx, f.release, record().Token, edition); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation with a missing pinned track = %v", err)
	}
	// Let the album choice replace MusicBrainz without a position override.
	if err := repo.SetMetadataEdition(ctx, f.release, f.position, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	localEdition := bindAlbumReviewLocalEdition(t, f)
	localChoice := readReview()
	// Simulate an automatic move holding the bindings. Both the explicit pin
	// and its replay must wait without holding the album row.
	confirmLocal := func() {
		t.Helper()
		move, err := base.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = move.Rollback() }()
		var pid int
		if err := move.NewRaw(`SELECT pg_backend_pid() FROM provider_local_release
			WHERE local_release_id=? AND provider_release_id=? FOR UPDATE`, f.release, localEdition).Scan(ctx, &pid); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- repo.ConfirmAlbumReview(ctx, f.release, localChoice.Token, localEdition) }()
		waitForPublicationNamespaceBlocker(t, ctx, base.db, pid, done)
		if _, err := move.ExecContext(ctx, `SELECT id FROM local_release WHERE id=? FOR UPDATE NOWAIT`, f.release); err != nil {
			t.Fatalf("confirmation locked the album before the binding: %v", err)
		}
		if err := move.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	confirmLocal()
	localPending, err := repo.ReadPendingPublicationUpdate(ctx, base.guard.Epoch, f.position)
	if err != nil || localPending == nil || localPending.ObservedGeneration <= pending.ObservedGeneration {
		t.Fatalf("pending update after switching to Local = %+v, %v", localPending, err)
	}
	confirmLocal()
	// The snapshot masks MusicBrainz deltas during Local review. Check storage too.
	var localOnly bool
	if err := base.db.NewRaw(`SELECT r.requested_generation,
		bool_or(d.scope=? AND d.generation=r.requested_generation)
		AND bool_and(d.provider_delta IS NULL AND d.scope<>?)
		FROM publication_reconciliation_request r JOIN publication_reconciliation_dirty_scope d USING (output_epoch,position_id)
		JOIN metadata_edition e ON e.release_id=? AND e.position_id IS NULL AND e.pinned AND e.provider_release_id=?
		WHERE r.output_epoch=? AND r.position_id=? GROUP BY r.requested_generation`,
		localReviewScope, musicbrainzMetadataReconciliationScope, f.release, localEdition, base.guard.Epoch, f.position).
		Scan(ctx, &requested, &localOnly); err != nil || !localOnly || requested != localPending.ObservedGeneration {
		t.Fatalf("Local retry generation = %d, want %d, Local without delta = %v, %v", requested, localPending.ObservedGeneration, localOnly, err)
	}
	snapshot, err = repo.ReadPublicationReconciliationSnapshot(ctx, *localPending)
	if err != nil || snapshot == nil || !snapshot.LocalReview || snapshot.ProviderDelta != nil {
		t.Fatalf("Local review snapshot = %+v, %v", snapshot, err)
	}
	// A subsequent selection must not leave the old Local request in front of MusicBrainz work.
	if err := repo.SetMetadataEdition(ctx, f.release, uuid.Nil, edition); err != nil {
		t.Fatal(err)
	}
	snapshot, err = repo.ReadPublicationReconciliationSnapshot(ctx, *localPending)
	if err != nil || snapshot == nil || snapshot.LocalReview {
		t.Fatalf("superseded Local review = %+v, %v", snapshot, err)
	}
	// A covered track without a configured projection must roll back the
	// album pin and review together. A second confirmation before installation
	// must retain the first switch when it replaces the dirty scope.
	setTracksPresent(true)
	if err := repo.SetMetadataEdition(ctx, f.release, uuid.Nil, localEdition); err != nil {
		t.Fatal(err)
	}
	exec := musicBrainzMergeTestExec(t, ctx, base.db)
	exec(`UPDATE track_publication SET actual_metadata=jsonb_set(actual_metadata,'{tags,CATALOGNUMBER}','["LOCAL-1"]')
		WHERE position_id=?`, f.position)
	exec(`UPDATE app_setting SET setting_value='https://unconfigured.invalid' WHERE setting_name='musicbrainz_base_url'`)
	unavailable := record()
	if err := repo.ConfirmAlbumReview(ctx, f.release, unavailable.Token, edition); !errors.Is(err, ErrPublicationAdmissionConflict) ||
		readReview().Token != unavailable.Token {
		t.Fatalf("switch without MusicBrainz projection = %v", err)
	}
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_base_url'`, pendingGraphMusicBrainzWebsite)
	for i, target := range []uuid.UUID{edition, uuid.Nil, uuid.Nil} {
		if i == 2 {
			// No pending switch survives. Only the installed track differs
			// from the accepted pair in the same MusicBrainz edition.
			exec(`DELETE FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope=?`,
				base.guard.Epoch, f.position, musicbrainzMetadataReconciliationScope)
			exec(`UPDATE track_publication SET metadata_provider_id=?,metadata_release_id=?,metadata_track_id=?
				WHERE position_id=?`, f.source.ProviderID, edition, uuid.New(), f.position)
		}
		if err := repo.ConfirmAlbumReview(ctx, f.release, record().Token, target); err != nil {
			t.Fatal(err)
		}
		var retained bool
		if err := base.db.NewRaw(`SELECT provider_delta->>'catalog_switch'='true'
			AND provider_delta#>'{after_tags,CATALOGNUMBER}'='[]'::jsonb
			FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope=?`,
			base.guard.Epoch, f.position, musicbrainzMetadataReconciliationScope).Scan(ctx, &retained); err != nil || !retained {
			t.Fatalf("confirmation %v lost pending catalog switch: %v", target, err)
		}
	}
	// A second affected CURRENT must extend the review, even when both
	// positions use the same local track and the same audio.
	prior := record()
	second := uuid.New()
	exec(insertUnboundSiblingSQL, second, f.position)
	testpostgres.SeedCatalogRevisions(t, base.db)
	if err := writeReleasePositionForTest(ctx, base.db, shareSiblingTrackSQL, f.position, second); err != nil {
		t.Fatal(err)
	}
	var sibling TrackPublication
	if err := base.db.NewSelect().Model(&sibling).Where("position_id=?", f.position).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	sibling.PositionID, sibling.Generation, sibling.RelativePath = second, uuid.New(), "album/other.flac"
	if _, err := base.db.NewInsert().Model(&sibling).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var expanded *AlbumReview
	if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := recordAlbumReview(ctx, tx, f.release, "track_missing", second); err != nil {
			return err
		}
		var err error
		expanded, err = readAlbumReview(ctx, tx, f.release)
		return err
	}); err != nil || expanded == nil || len(expanded.PositionIDs) != 2 {
		t.Fatalf("expanded review = %+v, %v", expanded, err)
	}
	if err := repo.ConfirmAlbumReview(ctx, f.release, prior.Token, uuid.Nil); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("confirmation after a second affected position = %v", err)
	}
	// An immediate PK on (release_id,medium,position) makes a direct swap
	// fail. Both generations must stay on the original position UUIDs.
	if err := base.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var positions []publishedPositionMove
		if err := tx.NewRaw(`SELECT id AS position_id,medium,position FROM release_track
			WHERE release_id=? ORDER BY medium,position FOR UPDATE`, f.release).Scan(ctx, &positions); err != nil {
			return err
		}
		if len(positions) != 2 {
			t.Fatalf("expected two positions, got %v", positions)
		}
		left, right := positions[0], positions[1]
		tracks := map[uuid.UUID]uuid.UUID{left.PositionID: uuid.New(), right.PositionID: uuid.New()}
		dest := map[uuid.UUID]catalogdb.MatchingReleaseTrack{
			tracks[left.PositionID]:  {Medium: right.Medium, Position: right.Position, DisplayedNumber: "A2"},
			tracks[right.PositionID]: {Medium: left.Medium, Position: left.Position, DisplayedNumber: "A1"},
		}
		if err := renumberPublishedPositions(ctx, tx, f.release, positions, tracks, dest); err != nil {
			return err
		}
		var preserved bool
		if err := tx.NewRaw(`SELECT count(*)=2 AND bool_and(
			(r.id=? AND r.medium=? AND r.position=? AND r.displayed_number='A2' AND p.generation=?) OR
			(r.id=? AND r.medium=? AND r.position=? AND r.displayed_number='A1' AND p.generation=?))
			FROM release_track r JOIN track_publication p ON p.position_id=r.id
			WHERE r.release_id=? AND p.epoch=?`, left.PositionID, right.Medium, right.Position, base.guard.CandidateGeneration,
			right.PositionID, left.Medium, left.Position, sibling.Generation, f.release, base.guard.Epoch).Scan(ctx, &preserved); err != nil {
			return err
		}
		if !preserved {
			t.Fatal("renumbering changed CURRENT ownership")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A shared owner can appear after acceptance. Inserting a second position
// already bound to the same provider track would violate snapshot uniqueness.
const insertUnboundSiblingSQL = `WITH sibling AS (INSERT INTO local_track(id) VALUES (gen_random_uuid()) RETURNING id)
	INSERT INTO release_track(id,release_id,track_id,medium,position)
	SELECT ?,r.release_id,s.id,r.medium,r.position+1 FROM release_track r CROSS JOIN sibling s WHERE r.id=?`

const shareSiblingTrackSQL = `UPDATE release_track SET track_id=(SELECT track_id FROM release_track WHERE id=?) WHERE id=?`

func bindAlbumReviewLocalEdition(t *testing.T, f pendingGraphFixture) uuid.UUID {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	native := NewLocalProviderRepository(db, local.NewRepository(db), mbprovider.NewRecordingRepository(db, CatalogMusicBrainzSource))
	position := uuid.New()
	var artist, release uuid.UUID
	if err := native.RunInTx(ctx, func(ctx context.Context, tx bun.Tx) error {
		var err error
		artist, err = native.Save(ctx, tx, LocalProviderItem{Kind: "artist", Name: "Local artist"}, true)
		if err != nil {
			return err
		}
		credits := []catalogdb.Credit{{ArtistID: artist, Name: "Local artist"}}
		recording, err := native.Save(ctx, tx, LocalProviderItem{Kind: "recording", Title: "Local track", Credits: credits}, true)
		if err != nil {
			return err
		}
		release, err = native.Save(ctx, tx, LocalProviderItem{
			Kind: "release", Title: "Local album", Credits: credits,
			Tracks: []LocalProviderTrack{{ID: position, RecordingID: recording}},
		}, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(testpostgres.BindingSQL("artist", `SELECT ?,?,artist_id,'manual',NULL FROM release_artist WHERE release_id=? AND position=0`), localProviderID, artist, f.release)
	exec(testpostgres.ManualBindingSQL("release", 1), localProviderID, release, f.release)
	exec(testpostgres.BindingSQL("track", `SELECT ?,?,track_id,'manual',NULL FROM release_track WHERE id=?`), localProviderID, position, f.position)
	return release
}

// PostgreSQL must undo earlier writes at the inner savepoint and commit the
// replacement decision with its exact pair on success.
func checkPublishedEditionMove(t *testing.T, f pendingGraphFixture) {
	t.Helper()
	ctx, provider, epoch := t.Context(), f.source.ProviderID, f.f.guard.Epoch
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	tx, err := f.f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	must(err)
	defer func() { must(tx.Rollback()) }()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.ExecContext(ctx, query, args...)
		must(err)
	}
	old := pendingGraphAuthorityGraph(t)
	local, key := uuid.New(), "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	exec(`UPDATE position_source_authority SET mode='automatic' WHERE position_id=?`, f.position)
	exec(`UPDATE provider_local_release SET method='automatic',decision_origin='matching' WHERE provider_id=? AND local_release_id=?`, provider, f.release)
	exec(`UPDATE provider_local_track SET method='automatic',decision_origin='matching' WHERE provider_id=? AND provider_track_id=?`, provider, old.Tracks[0].ID)
	exec(`INSERT INTO local_recording(id,title) VALUES (?,'Original')`, local)
	exec(testpostgres.BindingSQL("recording", `VALUES (?,?,?,'automatic','matching')`), provider, old.Recordings[0].ID, local)
	exec(`UPDATE release_track SET recording_id=?,position=1 WHERE id=?`, local, f.position)
	setCurrentDisc := func(number string) {
		path := "album/0" + number + ".flac"
		exec(`UPDATE publication_namespace_claim SET relative_path=?,canonical_key=?,key_digest=?
			WHERE owner_position_id=? AND epoch=? AND node_kind='file'`, path, path, publicationNamespaceKeyDigest(path), f.position, epoch)
		exec(`UPDATE track_publication SET relative_path=?,actual_metadata=jsonb_set(actual_metadata,'{tags,DISCNUMBER}',jsonb_build_array(?::text))
			WHERE position_id=? AND epoch=?`, path, number, f.position, epoch)
	}
	setCurrentDisc("2")
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('publication_path_template','album/{DISC_NUMBER:02}.{EXT}')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	must(selectMatchingAlbumEdition(ctx, tx, f.release, old.Releases[0].ID, true))
	must(testpostgres.SeedCatalogRevisionsTx(ctx, tx))

	g := publicationProviderGraphForKeys(key, old.Artists[0].ProviderKey, uuid.NewString(), uuid.NewString())
	g.Artists = []ProviderArtist{{ID: old.Artists[0].ID, ProviderKey: old.Artists[0].ProviderKey}}
	g.Entities = g.Entities[:1]
	e := &g.Entities[0]
	fields, _ := matchingRawObject(e.Fields)
	raw, _ := matchingRawObject(e.RawSource)
	fields["id"], fields["media"] = raw["id"], raw["media"]
	e.Fields, err = json.Marshal(fields)
	must(err)
	e.FieldEvidence["media"], e.FieldEvidence["normalized_artist_credits"] = e.FieldEvidence["normalized_tracks"], e.FieldEvidence["artist-credit"]
	ticket := ProviderRefreshTicket{ProviderSourceID: f.source.ID, ProviderID: provider, CacheKey: "release-lookup:" + key, FetchOrder: 3}
	accepted, err := applyProviderSourceGraph(ctx, tx, ticket, g, &musicBrainzGraphCapture{})
	must(err)
	must(applyProviderGraph(ctx, tx, ticket, g, accepted))
	exec(`UPDATE provider_source_entity SET content_revision=1,last_successful_check_at=now()
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, key)
	snapshot, err := readCanonicalMatchingProjection(ctx, tx, f.source.Endpoint, f.source.ConfigurationIdentity, []string{f.releaseKey, key}, nil, true, false)
	must(err)
	published, err := lockMatchingAlbumCurrent(ctx, tx, f.release)
	must(err)
	if !published {
		t.Fatal("missing CURRENT")
	}
	var sha domain.MediaVariantID
	var current string
	var generation int64
	must(tx.NewRaw(`SELECT p.source_sha256,to_jsonb(p)::text,COALESCE(q.requested_generation,0)
		FROM track_publication p LEFT JOIN publication_reconciliation_request q ON q.position_id=p.position_id AND q.output_epoch=p.epoch
		WHERE p.position_id=? AND p.epoch=?`, f.position, epoch).Scan(ctx, &sha, &current, &generation))
	album := PublishedAlbum{CurrentKey: f.releaseKey, Snapshot: snapshot, Positions: map[uuid.UUID]domain.MediaVariantID{f.position: sha}}
	pairs := []MatchingLayoutDecisionAssignment{{FileMemberID: sha, ProviderTrackID: g.Tracks[0].ID}}
	// Drop evidence after scoring. An automatic move must roll back rather
	// than settle with only a deferred album_review request.
	exec(`SAVEPOINT missing_projection`)
	exec(`UPDATE provider_source_entity SET field_evidence=field_evidence-'__tracks'
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, key)
	if err := replacePublishedEdition(ctx, tx, f.release, album, g.Releases[0].ID, pairs); !errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		t.Fatalf("unproven projection accepted: %v", err)
	}
	var retained bool
	must(tx.NewRaw(`SELECT e.provider_release_id=? AND r.recording_id=? AND r.position=1
		AND b.provider_track_id=? AND to_jsonb(p)::text=? AND COALESCE(q.requested_generation,0)=?
		FROM metadata_edition e JOIN release_track r ON r.release_id=e.release_id
		JOIN provider_local_track b ON b.local_track_id=r.track_id AND b.provider_id=e.provider_id
		JOIN metadata_edition_track m ON m.decision_id=e.decision_id AND m.position_id=r.id AND m.provider_track_id=b.provider_track_id
		JOIN track_publication p ON p.position_id=r.id AND p.epoch=?
		LEFT JOIN publication_reconciliation_request q ON q.position_id=p.position_id AND q.output_epoch=p.epoch
		WHERE r.id=? AND e.position_id IS NULL`, old.Releases[0].ID, local, old.Tracks[0].ID, current, generation, epoch, f.position).Scan(ctx, &retained))
	if !retained {
		t.Fatal("unproven projection changed the album")
	}
	exec(`ROLLBACK TO SAVEPOINT missing_projection`)
	for _, scenario := range []string{"occupied", "recording override", "target recording override", "conflicting release ID", "allowed"} {
		blocked := scenario != "allowed"
		targetBound := scenario == "target recording override"
		want, pos := g, 0
		if blocked {
			exec(`SAVEPOINT protected_move`)
			want, pos = old, 1
		}
		switch scenario {
		case "recording override", "target recording override":
			owner := local
			if targetBound {
				owner = uuid.New()
				exec(`INSERT INTO local_recording(id,title) VALUES (?,'Existing target')`, owner)
				exec(testpostgres.BindingSQL("recording", `VALUES (?,?,?,'automatic','matching')`), provider, g.Recordings[0].ID, owner)
				must(testpostgres.SeedCatalogRevisionsTx(ctx, tx))
			}
			exec(`UPDATE local_recording SET metadata=jsonb_set(metadata,'{local_metadata}',
				'{"version":1,"scope":"recording","desired":{"genre":{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}}}}'::jsonb),
				metadata_revision=metadata_revision+1 WHERE id=?`, owner)
		case "conflicting release ID":
			exec(`UPDATE local_release SET metadata=jsonb_set(metadata,'{local_metadata}',?::jsonb),
				metadata_revision=metadata_revision+1 WHERE id=?`,
				`{"version":1,"scope":"release","desired":{"release_mbid":{"state":"value","value":"`+f.releaseKey+`","authority":"manual","provenance":{"kind":"manual"}}}}`, f.release)
		case "occupied":
			// Renumbering discovers this occupant after changing recording and track.
			occupied := uuid.New()
			must(insertLocalCatalogOwner(ctx, tx, "local_track", occupied, `INSERT INTO local_track(id,title) VALUES (?,'Occupied')`, occupied))
			_, err := writeCatalogEdges(ctx, tx, releasePositionMutation,
				`INSERT INTO release_track(release_id,track_id,position) VALUES (?,?,0)`, f.release, occupied)
			must(err)
		}
		must(replacePublishedEdition(ctx, tx, f.release, album, g.Releases[0].ID, pairs))
		var bindings, unchanged, work, review bool
		must(tx.NewRaw(`SELECT (r.recording_id=?::uuid)=? AND c.provider_recording_id=? AND r.position=?
				AND b.provider_track_id=? AND b.binding_release_id=a.provider_release_id AND a.provider_release_id=?
				AND e.provider_release_id=a.provider_release_id AND e.admitted AND NOT e.pinned
				AND EXISTS (SELECT FROM provider_local_recording WHERE provider_id=a.provider_id AND provider_recording_id=?)=?,
			to_jsonb(p)::text=?,
			CASE WHEN ? THEN COALESCE(q.requested_generation,0)=? ELSE q.requested_generation>?
				AND d.generation<=q.requested_generation AND d.provider_delta->>'release_key'=?
				AND d.provider_delta->>'track_key'=?
				AND d.provider_delta#>>'{before_path_tokens,DISC_NUMBER}'='2'
				AND d.provider_delta#>>'{after_path_tokens,DISC_NUMBER}'='1' END,
			CASE WHEN ? THEN l.matching_review->>'reason'='replacement_blocked' ELSE l.matching_review IS NULL END
			FROM release_track r JOIN local_release l ON l.id=r.release_id
			JOIN provider_local_release a ON a.local_release_id=l.id AND a.provider_id=?
			JOIN provider_local_track b ON b.local_track_id=r.track_id AND b.provider_id=a.provider_id
			JOIN provider_local_recording c ON c.local_recording_id=r.recording_id AND c.provider_id=a.provider_id
			JOIN metadata_edition e ON e.release_id=l.id AND e.position_id IS NULL AND e.provider_id=a.provider_id
			JOIN metadata_edition_track m ON m.decision_id=e.decision_id AND m.position_id=r.id AND m.provider_track_id=b.provider_track_id
			JOIN track_publication p ON p.position_id=r.id AND p.epoch=?
			LEFT JOIN publication_reconciliation_request q ON q.position_id=r.id AND q.output_epoch=p.epoch
			LEFT JOIN publication_reconciliation_dirty_scope d ON d.position_id=r.id AND d.output_epoch=p.epoch AND d.scope=?
			WHERE r.id=? AND l.id=?`, local, blocked, want.Recordings[0].ID, pos, want.Tracks[0].ID, want.Releases[0].ID,
			g.Recordings[0].ID, targetBound || !blocked, current, blocked, generation, generation, key, g.Tracks[0].ID.String(), blocked,
			provider, epoch, musicbrainzMetadataReconciliationScope, f.position, f.release).Scan(ctx, &bindings, &unchanged, &work, &review))
		if !bindings || !unchanged || !work || !review {
			t.Fatalf("%s: bindings=%v CURRENT=%v reconciliation=%v review=%v", scenario, bindings, unchanged, work, review)
		}
		if blocked {
			exec(`ROLLBACK TO SAVEPOINT protected_move`)
		}
	}
	// With the disc already correct the remaining tag changes must not move the file.
	setCurrentDisc("1")
	exec(`UPDATE track_publication SET metadata_provider_id=?,metadata_release_id=?,metadata_track_id=?,
		actual_metadata=jsonb_set(actual_metadata,'{tags,MUSICBRAINZ_ALBUMID}',jsonb_build_array(?::text))
		WHERE position_id=?`, provider, old.Releases[0].ID, old.Tracks[0].ID, f.releaseKey, f.position)
	must(reconcileConfirmedAlbum(ctx, tx, f.release, albumAutomaticRefresh))
	var samePath bool
	must(tx.NewRaw(`SELECT provider_delta->'after_path_tokens'='{}'::jsonb AND provider_delta->>'catalog_switch' IS NULL
		FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope=?`,
		epoch, f.position, musicbrainzMetadataReconciliationScope).Scan(ctx, &samePath))
	if !samePath {
		t.Fatal("automatic refresh moved the file or gained full projection authority")
	}
	exec(`UPDATE app_setting SET setting_value='album/{ALBUM_MBID_PART}.{EXT}' WHERE setting_name='publication_path_template'`)
	must(reconcileConfirmedAlbum(ctx, tx, f.release, albumReviewKeep))
	var moved bool
	must(tx.NewRaw(`SELECT provider_delta->>'catalog_switch'='true'
		AND provider_delta#>>'{before_path_tokens,ALBUM_MBID_PART}'=?
		AND provider_delta#>>'{after_path_tokens,ALBUM_MBID_PART}'=?
		FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND scope=?`,
		f.releaseKey[:8], key[:8], epoch, f.position, musicbrainzMetadataReconciliationScope).Scan(ctx, &moved))
	if !moved {
		t.Fatal("confirmed MusicBrainz switch lost the installed album identifier")
	}
}
