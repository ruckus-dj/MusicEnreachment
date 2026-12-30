//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func seedPublishedRecording(t *testing.T, f pendingGraphFixture) {
	t.Helper()
	exec := musicBrainzMergeTestExec(t, t.Context(), f.f.db)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at)
		SELECT provider_source_id,provider_id,'recording',fields#>>'{normalized_tracks,0,recording_provider_key}','Track',
		'{"title":"Track","artist-credit":[]}','{"__direct_recording_lookup":{"authority":3,"fetch_order":2}}',3,2,true,1,now()
		FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, f.source.ID, f.releaseKey)
}

// Exercise the schedule and pair write in the same CURRENT fixture as full search.
// Local fills behind a pin, MusicBrainz behind an admitted automatic choice.
func checkPublishedEditionPairs(t *testing.T, f pendingGraphFixture, source *AutomaticFallbackProviderSource, now time.Time,
	result PublishedSearchResult, latest func(string) PublishedSearchArgs, publication func() string, editLocal func(),
) {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	exec := musicBrainzMergeTestExec(t, ctx, db)
	code, provider := "local", localProviderID
	if source != nil {
		code, provider = "musicbrainz", source.ProviderID
		exec(`UPDATE position_source_authority SET mode='automatic' WHERE position_id=?`, f.position)
		exec(`UPDATE metadata_edition SET pinned=false,admitted=true WHERE release_id=? AND position_id IS NULL`, f.release)
	}
	track := result.Pairs[0].ProviderTrackID
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, provider, track)
	schedule := func(want bool) PublishedSearchArgs {
		t.Helper()
		inserter := new(libraryProviderRefreshInserter)
		if err := f.cache.SchedulePublishedSearch(ctx, inserter, code, source, now); err != nil {
			t.Fatal(err)
		}
		if (inserter.jobID != 0) != want {
			t.Fatalf("%s pair job = %d, want scheduled=%v", code, inserter.jobID, want)
		}
		if !want {
			return PublishedSearchArgs{}
		}
		args := latest(code)
		if args.EditionEvent == uuid.Nil || args.LocalChanges {
			t.Fatalf("expected edition reservation: %+v", args)
		}
		return args
	}
	scored := 0
	var scoredLength *int64
	score := func(_ context.Context, catalog string, album PublishedAlbum) (PublishedSearchResult, error) {
		if err := album.AdmitEdition("eligible pair"); err != nil {
			return PublishedSearchResult{}, err
		}
		scored++
		if catalog != code || len(album.Snapshot.Releases) != 1 || album.Snapshot.Releases[0].ID != result.Target {
			t.Fatalf("unexpected %s pair candidate: %+v", catalog, album.Snapshot.Releases)
		}
		if source != nil {
			scoredLength = album.Snapshot.Releases[0].Tracks[0].ReleaseLengthMS
		}
		return result, nil
	}
	review := func(args PublishedSearchArgs) error {
		return f.cache.ReviewPublishedEditionPairs(ctx, args, now, score)
	}
	replacement := func(old PublishedSearchArgs) PublishedSearchArgs {
		t.Helper()
		fresh := schedule(true)
		if fresh.EditionEvent == old.EditionEvent || fresh.DeliveryID == old.DeliveryID {
			t.Fatalf("%s edit reused the reserved event or delivery", code)
		}
		return fresh
	}
	var coverAt time.Time
	refreshCover := func(title string, front, changeLength bool) {
		t.Helper()
		response := boundPublicationProviderRefresh(t, ctx, f, title)
		if coverAt.IsZero() {
			coverAt = response.FetchedAt.Truncate(time.Microsecond)
		}
		coverAt = coverAt.Add(time.Hour)
		response.FetchedAt = coverAt
		entity := &response.Graph.Entities[0]
		cover := `{"cover-art-archive":{"front":` + strconv.FormatBool(front) + `},`
		payload := strings.Replace(string(response.Payload), "{", cover, 1)
		fields := strings.Replace(string(entity.Fields), "{", cover, 1)
		if changeLength {
			payload = strings.Replace(payload, `"number":"1"`, `"number":"1","length":234567`, 1)
			fields = strings.Replace(fields, `"displayed_number":"1"`, `"displayed_number":"1","length":234567`, 1)
		}
		response.Payload = json.RawMessage(payload)
		response.Graph.Releases[0].RawSource = response.Payload
		entity.Fields, entity.RawSource = json.RawMessage(fields), response.Payload
		entity.FieldEvidence["cover-art-archive"] = catalogdb.FieldEvidence{Authority: 3}
		if err := f.cache.ApplySuccessfulResponse(ctx, response); err != nil {
			t.Fatal(err)
		}
	}
	var job PublishedSearchArgs
	if source == nil {
		request := func() PublishedSearchArgs {
			t.Helper()
			editLocal()
			return schedule(true)
		}
		// Independent dimensions: the last completed miss and all failed
		// inputs. Replacing the delivery changes neither trial identity.
		trials := 0
		var candidate PublishedAlbum
		miss := func(args PublishedSearchArgs, digest string, interrupt bool) error {
			scoring, cancel := context.WithCancel(ctx)
			defer cancel()
			return NewProviderCacheRepository(db).ReviewPublishedEditionPairs(scoring, args, now,
				func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
					if err := album.AdmitEdition(digest); err != nil {
						return PublishedSearchResult{}, err
					}
					trials++
					candidate = album
					candidate.AdmitEdition = nil
					if interrupt {
						cancel()
					}
					return PublishedSearchResult{}, nil
				})
		}
		pending := request()
		if err := miss(pending, "miss A", true); !errors.Is(err, context.Canceled) || trials != 1 {
			t.Fatalf("cancel after miss: %d, %v", trials, err)
		}
		var reserved bool
		if err := db.NewRaw(`SELECT edition_event=? AND edition_reserved AND delivery_id=?
			FROM catalog_search_schedule WHERE release_id=? AND code='local'`,
			pending.EditionEvent, pending.DeliveryID, f.release).Scan(ctx, &reserved); err != nil || !reserved {
			t.Fatalf("canceled miss consumed delivery: %v, %v", reserved, err)
		}
		failed := 0
		for i := range 2 {
			args := request()
			err := NewProviderCacheRepository(db).ReviewPublishedEditionPairs(ctx, args, now, func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
				if err := album.AdmitEdition("failed pair"); err != nil {
					return PublishedSearchResult{}, err
				}
				failed++
				return PublishedSearchResult{}, context.DeadlineExceeded
			})
			if !errors.Is(err, ErrEditionScoreBlocked) || failed != 1 {
				t.Fatalf("failed pair calls=%d: %v", failed, err)
			}
			var intact bool
			if err := db.NewRaw(`SELECT edition_event=? AND NOT edition_reserved AND delivery_id IS NULL AND retry_after IS NULL
				FROM catalog_search_schedule WHERE release_id=? AND code='local'`, args.EditionEvent, f.release).Scan(ctx, &intact); err != nil || !intact {
				t.Fatalf("failed event was acknowledged or retained delivery: %v, %v", intact, err)
			}
			if err := review(args); !errors.Is(err, ErrIncomingMatchConflict) {
				t.Fatalf("duplicate failed delivery: %v", err)
			}
			schedule(false)
			if i == 0 {
				if err := miss(request(), "miss A", false); err != nil || trials != 1 {
					t.Fatalf("failure evicted miss A: %d, %v", trials, err)
				}
				// Reject the ACK after scoring. Persist only the new miss.
				next := request()
				exec(`ALTER TABLE catalog_search_schedule ADD CONSTRAINT reject_miss_ack
					CHECK (code <> 'local' OR release_id <> ? OR edition_event IS NOT NULL)`, f.release)
				if err := miss(next, "miss B", false); err == nil || !strings.Contains(err.Error(), "reject_miss_ack") || trials != 2 {
					t.Fatalf("miss B ACK: %d, %v", trials, err)
				}
				exec(`ALTER TABLE catalog_search_schedule DROP CONSTRAINT reject_miss_ack`)
				if err := miss(next, "miss B", false); err != nil || trials != 2 {
					t.Fatalf("failed application lost miss B: %d, %v", trials, err)
				}
			}
		}
		if err := miss(request(), "miss A", false); err != nil || trials != 3 {
			t.Fatalf("only the latest miss should survive: %d, %v", trials, err)
		}
		// Once the first transaction releases the schedule before CURRENT,
		// another delivery can finish. Recovery must not replace its score.
		older := request()
		err := runEditionTx(ctx, db, nil, func(tx bun.Tx, attempt *editionAttempt) error {
			_, err := attempt.score(ctx, tx, older, MusicBrainzEditionDelta{}, candidate,
				func(_ context.Context, _ string, album PublishedAlbum) (PublishedSearchResult, error) {
					return PublishedSearchResult{}, album.AdmitEdition("superseded miss")
				})
			if err != nil {
				return err
			}
			if err := miss(request(), "newer miss", false); err != nil {
				return err
			}
			// Restore the original digest under a new version (ABA).
			if err := miss(request(), "miss A", false); err != nil {
				return err
			}
			return ErrIncomingMatchConflict
		})
		if !errors.Is(err, ErrEditionOutcomeWrite) || !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("stale miss overwrote a newer result: %v", err)
		}
		if err := miss(request(), "miss A", false); err != nil || trials != 5 {
			t.Fatalf("newer miss lost to stale recovery: %d, %v", trials, err)
		}
		checkProtectedPublishedPairs(t, f, track, request, review, publication)
		// An edit with full coverage must retire the reservation even if the pair is later freed.
		covered := request()
		if err := writeCatalogEdgesForTest(ctx, db, bindingEdgeMutation("track"), bindingidentity.InsertProvisionedSQL("track",
			`SELECT ?,?,track_id,'manual',NULL FROM release_track WHERE id=?`, ""), provider, track, f.position); err != nil {
			t.Fatal(err)
		}
		editLocal()
		exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, provider, track)
		if err := review(covered); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("Local reservation survived a fully covered edit: %v", err)
		}
		schedule(false)
		old := request()
		schedule(false)
		editLocal()
		job = replacement(old)
		stale := job
		stale.EditionEvent = old.EditionEvent
		if err := review(stale); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("old event with fresh delivery = %v", err)
		}
		stale = job
		stale.DeliveryID = old.DeliveryID
		if err := review(stale); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("fresh event with old delivery = %v", err)
		}
	} else {
		refreshBoundPublicationProvider(t, ctx, f, "Changed secondary edition")
		schedule(false)
		var event uuid.UUID
		if err := db.NewRaw(`SELECT edition_event FROM catalog_search_schedule
			WHERE release_id=? AND code='musicbrainz' AND edition_id=? AND NOT edition_reserved`,
			f.release, result.Target).Scan(ctx, &event); err != nil {
			t.Fatal(err)
		}
		refreshCover("Changed secondary edition", true, false)
		seedPublishedRecording(t, f)
		job = schedule(true)
		if job.EditionEvent != event {
			t.Fatal("Recording readiness did not resume the pending Release event")
		}
		// The same reserved delivery must still execute at the new revision.
		refreshCover("Changed secondary edition", false, false)
	}
	before := publication()
	if source == nil {
		// Fail the final ACK after insertion. The same delivery must remain usable.
		exec(`ALTER TABLE catalog_search_schedule ADD CONSTRAINT reject_pair_ack
			CHECK (code <> 'local' OR release_id <> ? OR edition_event IS NOT NULL)`, f.release)
		if err := review(job); err == nil || !strings.Contains(err.Error(), "reject_pair_ack") {
			t.Fatalf("expected failed pair acknowledgement, got %v", err)
		}
		exec(`ALTER TABLE catalog_search_schedule DROP CONSTRAINT reject_pair_ack`)
		var partial bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT FROM provider_local_track WHERE provider_track_id=?)`,
			track).Scan(ctx, &partial); err != nil || partial {
			t.Fatalf("pair survived failed ACK = %v, %v", partial, err)
		}
		// Full Local coverage would promote the admitted edition, but an
		// in-flight publication must leave this same delivery retryable.
		var admitted bool
		if err := db.NewRaw(`UPDATE metadata_edition SET pinned=false,admitted=true
			WHERE release_id=? AND position_id IS NULL RETURNING old.admitted`, f.release).Scan(ctx, &admitted); err != nil {
			t.Fatal(err)
		}
		op := uuid.New()
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,'publish_track_v1','queued','queued',
			jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'))`,
			op, f.position, f.f.guard.Epoch)
		exec(`INSERT INTO track_publication_attempt(operation_id,position_id,epoch,expected_generation,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
			SELECT ?,position_id,epoch,generation,?,'audio','queued','{}','{}' FROM track_publication WHERE position_id=? AND epoch=?`,
			op, uuid.New(), f.position, f.f.guard.Epoch)
		if err := review(job); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("promotion during publication = %v", err)
		}
		var reserved bool
		if err := db.NewRaw(`SELECT edition_reserved AND edition_event=? AND delivery_id=?
			AND NOT EXISTS (SELECT FROM provider_local_track WHERE provider_track_id=?)
			FROM catalog_search_schedule WHERE release_id=? AND code='local'`,
			job.EditionEvent, job.DeliveryID, track, f.release).Scan(ctx, &reserved); err != nil || !reserved {
			t.Fatalf("promotion conflict retained reservation without pair = %v, %v", reserved, err)
		}
		exec(`DELETE FROM track_publication_attempt WHERE operation_id=?`, op)
		exec(`UPDATE metadata_edition SET pinned=true,admitted=? WHERE release_id=? AND position_id IS NULL`, admitted, f.release)
	}
	apply := func(job PublishedSearchArgs, before string) {
		t.Helper()
		if err := review(job); err != nil {
			t.Fatal(err)
		}
		if err := review(job); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("%s pair replay = %v", code, err)
		}
		schedule(false)
		var linked bool
		if err := db.NewRaw(`SELECT b.method='automatic' AND t.method='automatic' AND t.provider_track_id=?
			AND s.edition_event IS NULL AND NOT s.edition_reserved AND s.delivery_id IS NULL AND s.retry_after IS NULL
			FROM release_track r JOIN provider_local_release b ON b.local_release_id=r.release_id
			JOIN provider_local_track t ON t.provider_id=b.provider_id AND t.binding_release_id=b.provider_release_id AND t.local_track_id=r.track_id
			JOIN catalog_search_schedule s ON s.release_id=r.release_id AND s.code=?
			WHERE r.id=? AND b.provider_id=? AND b.provider_release_id=?`, track, code, f.position, provider, result.Target).
			Scan(ctx, &linked); err != nil || !linked || publication() != before {
			t.Fatalf("%s pair, ACK and unchanged publication choice = %v, %v", code, linked, err)
		}
	}
	apply(job, before)
	if source != nil {
		// Start a separate gap after the delayed Recording has already completed the first event.
		exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, provider, track)
		var releaseRevision int64
		const releaseRow = ` FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`
		if err := db.NewRaw(`SELECT content_revision`+releaseRow, source.ID, f.releaseKey).Scan(ctx, &releaseRevision); err != nil {
			t.Fatal(err)
		}
		// With a real gap and ready Recording, neither a cover change nor a
		// later identical lookup may create another comparison.
		for range 2 {
			refreshCover("Changed secondary edition", true, false)
			schedule(false)
			var valid bool
			if err := db.NewRaw(`SELECT content_revision=? AND last_successful_check_at=? AND fields#>>'{cover-art-archive,front}'='true'
				AND NOT EXISTS (SELECT FROM catalog_search_schedule WHERE release_id=? AND code='musicbrainz'
					AND edition_event IS NOT NULL)`+releaseRow,
				releaseRevision+1, coverAt, f.release, source.ID, f.releaseKey).Scan(ctx, &valid); err != nil || !valid || scored != 1 || publication() != before {
				t.Fatalf("cover refresh valid=%v checked=%v comparisons=%d: %v", valid, coverAt, scored, err)
			}
		}
		// Position title shadows the Recording. A new duration is effective
		// even without a Release revision and must reopen this gap.
		refreshRecording := func(length string) {
			t.Helper()
			r := pendingGraphAuthorityGraph(t).Recordings[0]
			r.Title = "Other"
			r.RawSource = json.RawMessage(`{"id":"` + r.ProviderKey + `","title":"Other","artist-credit":[],"releases":[]` + length + `}`)
			ticket, err := f.cache.BeginRefresh(ctx, source.ID, "recording-lookup:"+r.ProviderKey, source.ConfigurationIdentity)
			if err != nil {
				t.Fatal(err)
			}
			e := ProviderSourceEntity{Kind: "recording", ProviderKey: r.ProviderKey, Name: r.Title, Fields: r.RawSource,
				RawSource: r.RawSource, Authority: 3, Complete: true, FieldEvidence: map[string]catalogdb.FieldEvidence{
					DirectRecordingLookupEvidence: {Authority: 3}, "title": {Authority: 3}, "artist-credit": {Authority: 3},
				}}
			if length != "" {
				e.FieldEvidence["length"] = catalogdb.FieldEvidence{Authority: 3}
			}
			if err := f.cache.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: now, Payload: r.RawSource,
				Graph: ProviderGraph{Recordings: []ProviderRecording{r}, Entities: []ProviderSourceEntity{e}}}); err != nil {
				t.Fatal(err)
			}
		}
		refreshRecording("")
		schedule(false)
		refreshRecording(`,"length":123456`)
		dependent := schedule(true)
		refreshRecording(`,"length":123456`)
		apply(dependent, publication())
		// Losing direct evidence hides the old projection. Its recovery
		// must fill a gap even when the Recording revision does not move.
		recording := pendingGraphAuthorityGraph(t).Recordings[0].ProviderKey
		for i, length := range []string{`,"length":123456`, `,"length":123457`} {
			exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, provider, track)
			var revision, current int64
			const recordingRow = ` WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`
			if err := db.NewRaw(`UPDATE provider_source_entity SET field_evidence=jsonb_set(field_evidence,
				'{__direct_recording_lookup,fetch_order}','0'::jsonb)`+recordingRow+` RETURNING content_revision`,
				source.ID, recording).Scan(ctx, &revision); err != nil {
				t.Fatal(err)
			}
			before = publication()
			refreshRecording(length)
			if err := db.NewRaw(`SELECT content_revision FROM provider_source_entity`+recordingRow,
				source.ID, recording).Scan(ctx, &current); err != nil || current != revision+int64(i) {
				t.Fatalf("Recording revision after recovery = %d, want %d: %v", current, revision+int64(i), err)
			}
			recovered := schedule(true)
			refreshRecording(length)
			apply(recovered, before)
			refreshRecording(length)
			schedule(false)
			if publication() != before {
				t.Fatal("repeated Recording refresh changed CURRENT or manual source choices")
			}
		}
		exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, provider, track)
		refreshBoundPublicationProvider(t, ctx, f, "Reserved secondary edition")
		stale := schedule(true)
		exec(`UPDATE catalog_search_schedule SET edition_revision=edition_revision-1
			WHERE release_id=? AND code='musicbrainz'`, f.release)
		refreshCover("Reserved secondary edition", false, false)
		if err := review(stale); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("cover revived stale revision: %v", err)
		}
		schedule(false)
		// Complete alone does not prove that the media and tracks were accepted together.
		exec(`UPDATE provider_source_entity SET field_evidence=field_evidence-'media'
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, f.releaseKey)
		refreshCover("Reserved secondary edition", true, false)
		old := replacement(stale)
		refreshCover("Latest secondary edition", false, true)
		fresh := replacement(old)
		before = publication()
		previousCalls := scored
		if err := review(old); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("superseded MusicBrainz reservation = %v", err)
		}
		apply(fresh, before)
		if scored != previousCalls+1 || scoredLength == nil || *scoredLength != 234567 {
			t.Fatalf("mixed cover and track change scored %d times, length=%v", scored-previousCalls, scoredLength)
		}
		exec(`UPDATE metadata_edition SET pinned=true,admitted=false WHERE release_id=? AND position_id IS NULL`, f.release)
		exec(`DELETE FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`,
			source.ID, pendingGraphAuthorityGraph(t).Recordings[0].ProviderKey)
	}
	exec(`UPDATE position_source_authority SET mode='manual' WHERE position_id=?`, f.position)
}

func checkProtectedPublishedPairs(t *testing.T, f pendingGraphFixture, track uuid.UUID,
	request func() PublishedSearchArgs, review func(PublishedSearchArgs) error, publication func() string,
) {
	t.Helper()
	ctx, db := t.Context(), f.f.db
	exec := musicBrainzMergeTestExec(t, ctx, db)
	bindings := func() string {
		t.Helper()
		var rows string
		if err := db.NewRaw(`SELECT jsonb_build_array(r.metadata,
			(SELECT jsonb_agg(t ORDER BY provider_track_id) FROM provider_local_track t WHERE provider_id=?))::text
			FROM release_track r WHERE r.id=?`, localProviderID, f.position).Scan(ctx, &rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	protected := func(job PublishedSearchArgs, reason string) {
		t.Helper()
		before, pairs := publication(), bindings()
		if err := review(job); err != nil || publication() != before || bindings() != pairs {
			t.Fatalf("pair review failed or changed %s: %v", reason, err)
		}
	}
	protected(request(), "manual source authority")
	exec(`UPDATE position_source_authority SET mode='automatic' WHERE position_id=?`, f.position)

	exec(`UPDATE release_track SET metadata=metadata || '{"manual_matching_override":{"title_override":"Edited"}}'::jsonb WHERE id=?`, f.position)
	protected(request(), "manual title")
	exec(`UPDATE release_track SET metadata=metadata-'manual_matching_override' WHERE id=?`, f.position)

	// A competing decision may claim either side after reservation.
	job := request()
	owner := uuid.New()
	exec(`INSERT INTO local_track(id) VALUES (?)`, owner)
	testpostgres.SeedCatalogRevisions(t, db)
	if err := writeCatalogEdgesForTest(ctx, db, bindingEdgeMutation("track"), bindingidentity.InsertProvisionedSQL("track",
		"VALUES (?,?,?,'manual',NULL)", ""), localProviderID, track, owner); err != nil {
		t.Fatal(err)
	}
	protected(job, "occupied provider track")
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND local_track_id=?`, localProviderID, owner)

	job = request()
	other := uuid.New()
	exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
		SELECT ?,provider_id,release_id,recording_id,medium,position+1,'2' FROM provider_release_track WHERE id=?`, other, track)
	testpostgres.SeedCatalogRevisions(t, db)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := bindingidentity.ProvisionEntity(ctx, tx, "track", localProviderID, other); err != nil {
			return err
		}
		_, err := writeCatalogBinding(ctx, tx, "track", bindingidentity.InsertProvisionedSQL("track",
			`SELECT ?,?,track_id,'manual',NULL FROM release_track WHERE id=?`, ""), localProviderID, other, f.position)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	protected(job, "occupied local track")
	exec(`DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=?`, localProviderID, other)
	exec(`DELETE FROM provider_release_track WHERE id=?`, other)
}
