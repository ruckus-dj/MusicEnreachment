//go:build integration

package persistence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Adjacent SQL events can share a monotonic clock tick on Windows.
// Wait for the clock itself to advance, without changing recorded times.
func waitPastLocalGuardTick(at int64) {
	for localProviderTime() == at {
		time.Sleep(time.Millisecond)
	}
}

type localGuardTickHook struct{}

func (localGuardTickHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if guard, ok := ctx.Value(localProviderGuardKey{}).(*localProviderGuard); ok && guard.begin != 0 {
		// Separate NOWAIT start from its result, then acquisition from
		// the next validation query (including its nested read hook).
		waitPastLocalGuardTick(max(guard.begin, guard.end))
	}
	return ctx
}

func (localGuardTickHook) AfterQuery(context.Context, *bun.QueryEvent) {}

func TestValidateMatchingLocalLayoutEvidenceTxFence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	t.Run("catalog apply receipt survives ACK", func(t *testing.T) {
		inventory := NewSourceInventoryRepository(db)
		for _, winner := range []string{"musicbrainz", "local"} {
			t.Run(winner+" first", func(t *testing.T) {
				ctx := t.Context()
				groupID := uuid.New()
				providerReleaseID := uuid.New()
				commit := AutomaticLocalFallbackCommit{
					GroupID: groupID, OutageRunID: uuid.New(), ObservedRequestGeneration: 1,
					ProviderReleaseID: providerReleaseID, ReleaseIDs: []uuid.UUID{providerReleaseID},
					HeaderDigest: "header", LayoutDigest: "layout",
					Assignments: []MatchingLocalAssignment{{FileMemberID: domain.MediaVariantID{1}, ProviderTrackID: uuid.New()}},
					LayoutTarget: mustJSON(matchingLayoutTargetEvidence{
						SchemaVersion: matchingLayoutTargetEvidenceVersion,
						Target:        automaticArtistTargetCapture{GroupID: groupID, GroupRevision: "revision"},
					}),
				}
				decision, err := automaticLocalFallbackDecisionDigest(commit.LayoutTarget, commit.ProviderReleaseID, commit.Assignments)
				if err != nil {
					t.Fatal(err)
				}
				digest, err := digestCurrentArtistValues("matching:catalog:local", []string{commit.OutageRunID.String(), decision})
				if err != nil {
					t.Fatal(err)
				}
				first := catalogApplyReceipt{Generation: 1, Code: "musicbrainz", Digest: "mb", LocalReleaseID: uuid.New()}
				late := catalogApplyReceipt{Generation: 1, Code: "local", Digest: digest, LocalReleaseID: uuid.New(), RecheckID: uuid.New()}
				first.ProviderReleaseID = uuid.New()
				first.Positions = map[domain.MediaVariantID]catalogPosition{{1}: {uuid.New(), uuid.New()}}
				if winner == "local" {
					first, late = late, first
				}
				request := func() {
					t.Helper()
					if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						return RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{groupID})
					}); err != nil {
						t.Fatal(err)
					}
				}
				apply := func(receipt catalogApplyReceipt) error {
					return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						return markCatalogApplied(ctx, tx, groupID, receipt)
					})
				}
				// Recover from committed JSONB alone, without recheck or run history.
				assertReceipt := func(generation int64, want catalogApplyReceipt) {
					t.Helper()
					var got catalogApplyReceipt
					err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						var err error
						got, err = readCatalogApplyReceipt(ctx, tx, groupID, generation)
						return err
					})
					if err != nil || !reflect.DeepEqual(got, want) {
						t.Fatalf("generation %d receipt = %+v, want %+v, err=%v", generation, got, want, err)
					}
				}

				request()
				if err := apply(first); err != nil {
					t.Fatal(err)
				}
				if err := inventory.AcknowledgeCurrentRequest(ctx, groupID, first.Generation); err != nil {
					t.Fatal(err)
				}
				got, err := NewIncomingMatchCandidateRepository(db).ApplyAutomaticLocalFallback(ctx, commit)
				if winner == "local" {
					want := AutomaticLocalFallbackResult{Replayed: true, LocalReleaseID: first.LocalReleaseID, RecheckID: first.RecheckID}
					if err != nil || got != want {
						t.Fatalf("Local replay after ACK = %+v, want %+v, err=%v", got, want, err)
					}
				} else if !errors.Is(err, ErrIncomingMatchConflict) || got.Applied || got.Replayed {
					t.Fatalf("Local after MusicBrainz ACK = %+v, err=%v, want conflict", got, err)
				}
				if err := apply(late); !errors.Is(err, ErrIncomingMatchConflict) {
					t.Fatalf("late apply after ACK: got %v, want conflict", err)
				}
				assertReceipt(first.Generation, first)

				request()
				late.Generation++
				assertReceipt(late.Generation, catalogApplyReceipt{})
				// Separate transactions race for the next generation. Only one
				// may materialize its result, even for an identical decision.
				firstTx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = firstTx.Rollback() }()
				if err := markCatalogApplied(ctx, firstTx, groupID, late); err != nil {
					t.Fatal(err)
				}
				secondTx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = secondTx.Rollback() }()
				// The second transaction still sees no committed winner.
				if got, err := readCatalogApplyReceipt(ctx, secondTx, groupID, late.Generation); err != nil || got.Generation != 0 {
					t.Fatalf("uncommitted winner visible: %+v, %v", got, err)
				}
				done := make(chan error, 1)
				go func() { done <- markCatalogApplied(ctx, secondTx, groupID, late) }()
				commitErr := firstTx.Commit()
				if err := <-done; commitErr != nil || !errors.Is(err, ErrIncomingMatchConflict) {
					t.Fatalf("competing transactions: %v, %v", commitErr, err)
				}
				assertReceipt(late.Generation, late)
			})
		}
	})

	repository := NewMatchingLocalCatalogRepository(db)
	validate := func(headerDigest string, releaseIDs []uuid.UUID, layoutDigest string) error {
		t.Helper()
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return ValidateMatchingLocalLayoutEvidenceTx(ctx, tx, headerDigest, releaseIDs, layoutDigest)
		})
	}

	emptySelection, err := repository.ReadMatchingLocalSelection(ctx, func(headers []catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error) {
		if len(headers) != 0 {
			t.Errorf("expected empty local catalog, got %d headers", len(headers))
		}
		return nil, nil
	})
	if err != nil {
		t.Fatalf("read empty local catalog: %v", err)
	}
	if err := validate(emptySelection.HeaderDigest, nil, emptySelection.Layouts.Digest); err != nil {
		t.Fatalf("validate empty local catalog proof: %v", err)
	}

	// Even unrelated searches must fence the same negative header evidence.
	// Keep the successful validator open while a second connection tries it.
	t.Run("empty Local validators contend on provider", func(t *testing.T) {
		ctx := t.Context()
		db := db.WithQueryHook(localGuardTickHook{})
		group, other := uuid.New(), uuid.New()
		target := json.RawMessage(`{"schema_version":1}`)
		for _, id := range []uuid.UUID{group, other} {
			if _, err := db.ExecContext(ctx, `INSERT INTO incoming_matching_generation(group_id,requested_generation,local_catalog_result)
				VALUES (?,1,jsonb_build_object('generation',1,'layout_target',?::jsonb,'header_digest',?::text))`,
				id, string(target), emptySelection.HeaderDigest); err != nil {
				t.Fatal(err)
			}
		}
		// The Local provider lock outlives validation. The repository must
		// retain its slot until the outer PostgreSQL transaction settles.
		guardedStore := func(db *bun.DB, statement string) (*IncomingMatchCandidateRepository, func()) {
			var store *IncomingMatchCandidateRepository
			held := false
			hook := &reservationBeforeQuery{needle: statement, run: func() {
				held = len(store.localResultGate) == 1
			}}
			store = NewIncomingMatchCandidateRepository(db.WithQueryHook(hook))
			return store, func() {
				t.Helper()
				if !held || len(store.localResultGate) != 0 {
					t.Fatalf("Local slot not held through %s or not released afterwards", statement)
				}
			}
		}
		stale, afterSave := guardedStore(db, "ROLLBACK")
		evidence := mustJSON(map[string]any{"evaluation_decision": map[string]any{
			"version": MatchingDecisionVersion, "group_id": group, "outcome": "infeasible",
		}})
		if err := stale.SaveLocalCatalogResult(ctx, group, 2, LocalCatalogResult{Evidence: evidence, LayoutTarget: target}); !errors.Is(err, ErrIncomingMatchConflict) {
			t.Fatalf("save outside the requested generation: %v", err)
		}
		afterSave()
		store, afterRollback := guardedStore(db, "ROLLBACK")
		owner, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = owner.Rollback() }()
		var holder localProviderGuard
		if err := holder.validate(ctx, owner, LocalCatalogResult{HeaderDigest: emptySelection.HeaderDigest}); err != nil {
			t.Fatal(err)
		}
		contender, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = contender.Rollback() }()
		var logs bytes.Buffer
		stamp := deliverydiagnostic.ExecutionStamp{JobID: 1, Attempt: 1, AttemptedAt: time.Unix(100, 1)}
		probe := deliverydiagnostic.WithExecutionStamp(ctx, stamp)
		probe = context.WithValue(probe, publishedLoggerKey{}, slog.New(slog.NewJSONHandler(&logs, nil)))
		err = ValidateMatchingLocalLayoutEvidenceTx(probe, contender, emptySelection.HeaderDigest, nil, "")
		assertTrackEditionSQLState(t, err, "55P03")
		if !errors.Is(err, ErrMatchingLocalCatalogLocked) {
			t.Fatalf("unexpected Local conflict: %v", err)
		}
		if err := contender.Rollback(); err != nil {
			t.Fatal(err)
		}
		// The first validator has returned but still owns the row. This
		// conflict must fall outside its conservative attribution window.
		var observed bytes.Buffer
		readCtx := context.WithValue(probe, publishedLoggerKey{}, slog.New(slog.NewJSONHandler(&observed, nil)))
		waitPastLocalGuardTick(holder.validated)
		_, err = store.ReadLocalCatalogResult(readCtx, group, 1, target)
		afterRollback()
		assertTrackEditionSQLState(t, err, "55P03")
		if !errors.Is(err, ErrMatchingLocalCatalogLocked) {
			t.Fatalf("read lost Local conflict: %v", err)
		}
		if err := owner.Commit(); err != nil {
			t.Fatal(err)
		}
		conflictInterval := func(data []byte, ref string) (float64, float64) {
			t.Helper()
			var conflict map[string]any
			if json.Unmarshal(data, &conflict) != nil || len(conflict) != 11 ||
				conflict["level"] != "INFO" || conflict["msg"] != "local provider guard" || conflict["path"] != "read" ||
				conflict["diagnostic_ref"] != ref || conflict["sqlstate"] != "55P03" ||
				conflict["lock_target"] != "local provider" || conflict["row_conflict"] != true {
				t.Fatal("expected one scoped Local row conflict without a commit claim")
			}
			begin, hasBegin := conflict["begin_sql_ns"].(float64)
			end, hasEnd := conflict["end_sql_ns"].(float64)
			if !hasBegin || !hasEnd || begin >= end {
				t.Fatalf("lost the Local conflict interval: begin=%v end=%v", conflict["begin_sql_ns"], conflict["end_sql_ns"])
			}
			return begin, end
		}
		begin, _ := conflictInterval(observed.Bytes(), stamp.Reference())
		if !holder.locked || holder.end >= holder.validated || begin <= float64(holder.validated) {
			t.Fatalf("Local guard extended past validation: locked=%t acquired=%d validated=%d begin=%.0f", holder.locked, holder.end, holder.validated, begin)
		}
		observed.Reset()
		holder.log(readCtx, "save", context.Canceled)
		if observed.Len() != 0 {
			t.Fatal("uncertain transaction reported a confirmed holder")
		}

		// Interleave two actual repository reads. Only the owner's DB handle
		// has this one-shot hook. The next guard runs after the provider row
		// lock was recorded and before header validation can finish.
		var nested bytes.Buffer
		otherStamp := deliverydiagnostic.ExecutionStamp{JobID: 2, Attempt: 1, AttemptedAt: time.Unix(101, 1)}
		otherCtx := deliverydiagnostic.WithExecutionStamp(ctx, otherStamp)
		otherCtx = context.WithValue(otherCtx, publishedLoggerKey{}, slog.New(slog.NewJSONHandler(&nested, nil)))
		var nestedErr error
		hook := &reservationBeforeQuery{needle: "SELECT id FROM provider_release WHERE provider_id=", run: func() {
			_, nestedErr = store.ReadLocalCatalogResult(otherCtx, other, 1, target)
			// The owner must finish validation strictly after this conflict.
			waitPastLocalGuardTick(localProviderTime())
		}}
		reader, afterCommit := guardedStore(db.WithQueryHook(hook), "COMMIT")
		recovered, err := reader.ReadLocalCatalogResult(readCtx, group, 1, target)
		afterCommit()
		if err != nil || recovered.HeaderDigest != emptySelection.HeaderDigest {
			t.Fatalf("read after owner commit: %v", err)
		}
		assertTrackEditionSQLState(t, nestedErr, "55P03")
		if !errors.Is(nestedErr, ErrMatchingLocalCatalogLocked) {
			t.Fatalf("nested read lost Local conflict: %v", nestedErr)
		}
		begin, end := conflictInterval(nested.Bytes(), otherStamp.Reference())
		var held map[string]any
		if json.Unmarshal(observed.Bytes(), &held) != nil || len(held) != 10 ||
			held["level"] != "INFO" || held["msg"] != "local provider guard" || held["lock_target"] != "local provider" ||
			held["commit"] != "confirmed" || held["path"] != "read" || held["diagnostic_ref"] != stamp.Reference() ||
			held["sqlstate"] != nil {
			t.Fatal("expected only the committed read interval")
		}
		acquired, hasStart := held["acquired_ns"].(float64)
		validated, hasEnd := held["validated_ns"].(float64)
		if !hasStart || !hasEnd || !(acquired < begin && end < validated) {
			t.Fatalf("competing NOWAIT was not strictly inside the committed Local guard: acquired=%v begin=%.0f end=%.0f validated=%v",
				held["acquired_ns"], begin, end, held["validated_ns"])
		}
		var event map[string]any
		if json.Unmarshal(logs.Bytes(), &event) != nil || len(event) != 9 ||
			event["level"] != "INFO" || event["msg"] != "matching lock conflict" ||
			event["phase"] != "unknown" || event["owner_verified"] != false ||
			event["lock_target"] != "local provider" || event["sqlstate"] != "55P03" ||
			event["diagnostic_ref"] != stamp.Reference() || event["river_attempt"] != float64(stamp.Attempt) {
			t.Fatal("expected a single provider conflict for the contending execution")
		}
		if err := validate(emptySelection.HeaderDigest, nil, ""); err != nil {
			t.Fatalf("unchanged Local evidence after owner commit: %v", err)
		}
	})

	otherProvider := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider(id,code) VALUES (?,?)`, otherProvider, "unrelated"); err != nil {
		t.Fatal(err)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,'Unrelated')`,
		uuid.New(), otherProvider, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if err := validate(emptySelection.HeaderDigest, nil, emptySelection.Layouts.Digest); err != nil {
		t.Fatalf("unrelated provider write blocked empty Local proof: %v", err)
	}
	if _, err := writer.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,'Phantom')`,
		uuid.New(), localProviderID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	err = validate(emptySelection.HeaderDigest, nil, emptySelection.Layouts.Digest)
	assertTrackEditionSQLState(t, err, "55P03")
	if !errors.Is(err, ErrMatchingLocalCatalogLocked) {
		t.Fatalf("uncommitted phantom error = %v, want %v", err, ErrMatchingLocalCatalogLocked)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := validate(emptySelection.HeaderDigest, nil, emptySelection.Layouts.Digest); err != nil {
		t.Fatalf("empty Local evidence after writer rollback: %v", err)
	}

	artistID, recordingID, releaseID, trackID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES(?,?,?,?)`, artistID, localProviderID, uuid.NewString(), "Local Artist"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES(?,?,?,?)`, recordingID, localProviderID, uuid.NewString(), "Recording"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,?)`, releaseID, localProviderID, uuid.NewString(), "Release"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_release_artist_credit(provider_id,release_id,position,artist_id,name_join_phrase,present) VALUES(?,?,0,?,'',true)`, localProviderID, releaseID, artistID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number,present) VALUES(?,?,?,?,0,0,'1',true)`, trackID, localProviderID, releaseID, recordingID); err != nil {
		t.Fatal(err)
	}

	releaseIDs := []uuid.UUID{releaseID}
	selection, err := repository.ReadMatchingLocalSelection(ctx, func(headers []catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error) {
		if len(headers) != 1 || headers[0].ReleaseID != releaseID || headers[0].Title != "Release" {
			t.Errorf("unexpected local headers: %+v", headers)
		}
		// Commit on a separate connection between the two snapshot reads.
		// Hydration must still see the title that was used for ranking.
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err := db.ExecContext(writeCtx, `UPDATE provider_release SET title=? WHERE id=?`, "New Release", releaseID)
		return releaseIDs, err
	})
	if err != nil {
		t.Fatalf("read local selection: %v", err)
	}
	layouts := selection.Layouts
	if len(layouts.Releases) != 1 || layouts.Releases[0].Name != "Release" {
		t.Fatalf("hydration did not use the header snapshot: %+v", layouts.Releases)
	}
	if err := validate(selection.HeaderDigest, releaseIDs, layouts.Digest); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("stale snapshot error = %v, want %v", err, ErrIncomingMatchConflict)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_release SET title=? WHERE id=?`, "Release", releaseID); err != nil {
		t.Fatal(err)
	}
	if err := validate(selection.HeaderDigest, releaseIDs, layouts.Digest); err != nil {
		t.Fatalf("validate current local evidence: %v", err)
	}

	// A selected-only publication/recheck proof must not take the whole
	// header fence: another Local release can be saved concurrently.
	fence, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fence.Rollback() }()
	if err := lockMatchingLocalCatalogEvidenceTx(ctx, fence, releaseIDs, false); err != nil {
		t.Fatal(err)
	}
	unrelatedID := uuid.New()
	writeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := db.ExecContext(writeCtx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,'Unrelated')`,
		unrelatedID, localProviderID, uuid.NewString()); err != nil {
		t.Fatalf("other Local release blocked by selected-only proof: %v", err)
	}
	if err := fence.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM provider_release WHERE id=?`, unrelatedID); err != nil {
		t.Fatal(err)
	}

	// A recording mutation changes only the shortlisted layout digest; the
	// whole-catalog header digest remains valid.
	if _, err := db.ExecContext(ctx, `UPDATE provider_recording SET title=? WHERE id=?`, "Changed Recording", recordingID); err != nil {
		t.Fatal(err)
	}
	if err := validate(selection.HeaderDigest, releaseIDs, layouts.Digest); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("layout mutation error = %v, want %v", err, ErrIncomingMatchConflict)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_recording SET title=? WHERE id=?`, "Recording", recordingID); err != nil {
		t.Fatal(err)
	}
	if err := validate(selection.HeaderDigest, releaseIDs, layouts.Digest); err != nil {
		t.Fatalf("validate restored local evidence: %v", err)
	}

	// A competing Local header (phantom release) must invalidate both the
	// original shortlist decision and the proved-empty header evidence.
	phantomID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,?)`, phantomID, localProviderID, uuid.NewString(), "Phantom"); err != nil {
		t.Fatal(err)
	}
	if err := validate(selection.HeaderDigest, releaseIDs, layouts.Digest); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("phantom header error = %v, want %v", err, ErrIncomingMatchConflict)
	}
	if err := validate(emptySelection.HeaderDigest, nil, emptySelection.Layouts.Digest); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("empty proof after phantom error = %v, want %v", err, ErrIncomingMatchConflict)
	}

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	sourceID, guestID, sharedID := uuid.New(), uuid.New(), uuid.New()
	guestKey, sharedKey := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES (?,?,'test','https://example.test/ws/2','test')`, sourceID, otherProvider)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Guest')`, guestID, otherProvider, guestKey)
	exec(`INSERT INTO provider_release_artist_credit(provider_id,release_id,position,artist_id,name_join_phrase,present)
		VALUES (?,?,0,?,'',true)`, localProviderID, phantomID, guestID)
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title,metadata)
		VALUES (?,?,?,'Shared','{"duration_ms":999}')`, sharedID, otherProvider, sharedKey)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,authority,fetch_order,fields,field_evidence)
		VALUES (?,?,'recording',?,'Shared',3,1,jsonb_build_object('length',120000,'artist-credit',jsonb_build_array(
			jsonb_build_object('name','Guest','joinphrase',' feat. '),
			jsonb_build_object('name','Alias','joinphrase',' & ','artist',jsonb_build_object('id',?::text)),
			jsonb_build_object('artist',jsonb_build_object('id',?::text,'name','Nested')))),
			'{"artist-credit":{"authority":3,"fetch_order":1},"length":{"authority":3,"fetch_order":1}}')`,
		sourceID, otherProvider, sharedKey, guestKey, guestKey)
	const insertTrack = `INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number,metadata)
		VALUES (?,?,?,?,?,?,?,?::jsonb)`
	exec(insertTrack, uuid.New(), localProviderID, phantomID, sharedID, 0, 0, "1", "{}")
	read := func(ids ...uuid.UUID) catalogdb.MatchingLocalSelection {
		t.Helper()
		got, err := repository.ReadMatchingLocalSelection(ctx, func([]catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error) { return ids, nil })
		if err != nil || len(got.Layouts.Releases) != len(ids) {
			t.Fatalf("selection=%+v err=%v", got, err)
		}
		return got
	}
	before := db.DBStats().Queries
	read(phantomID)
	oneSQL := db.DBStats().Queries - before
	exec(insertTrack, uuid.New(), localProviderID, phantomID, sharedID, 1, 0, "B1", `{"title_override":"Edit","duration_override_ms":42000}`)
	before = db.DBStats().Queries
	batch := read(phantomID, releaseID)
	if got := db.DBStats().Queries - before; oneSQL == 0 || got != oneSQL {
		t.Fatalf("Local selection SQL: one=%d batch=%d", oneSQL, got)
	}
	t.Logf("Local selection SQL for one position and three across two releases: %d", oneSQL)
	releases, err := (catalogdb.SnapshotReader{}).LoadReleases(uuid.Nil, batch.Layouts.Releases, domain.ReleaseMatching())
	if err != nil || len(releases) != 2 {
		t.Fatalf("releases=%v err=%v", releases, err)
	}
	shared := releases[0]
	if shared.ID() != phantomID {
		shared = releases[1]
	}
	credits, err := shared.ArtistCredits()
	if shared.ID() != phantomID || shared.Key().ProviderID != localProviderID || err != nil || len(credits) != 1 || credits[0].Artist == nil ||
		credits[0].Artist.Key() != (domain.CatalogKey{ProviderID: otherProvider, Key: guestKey}) {
		t.Fatalf("release=%v credits=%v err=%v", shared, credits, err)
	}
	tracks, err := shared.Tracks()
	if err != nil || len(tracks) != 2 || tracks[1].Position().Medium != 1 || tracks[1].Position().DisplayedNumber != "B1" {
		t.Fatalf("tracks=%v err=%v", tracks, err)
	}
	for _, track := range tracks {
		recording, err := track.Recording()
		if err != nil || recording == nil || recording.ID() != sharedID || recording.Key() != (domain.CatalogKey{ProviderID: otherProvider, Key: sharedKey}) ||
			recording.Title() != "Shared" || recording.Metadata().DurationMS == nil || *recording.Metadata().DurationMS != 120000 {
			t.Fatalf("recording=%v err=%v", recording, err)
		}
		artists, err := recording.ArtistCredits()
		if err != nil || len(artists) != 3 || artists[0].Name != "Guest" || artists[0].Artist != nil || artists[0].JoinPhrase != " feat. " ||
			artists[1].Name != "Alias" || artists[2].DisplayName() != "Nested" || artists[1].JoinPhrase != " & " ||
			artists[1].Artist == nil || artists[1].Artist.ID() != guestID || artists[1].Artist.Key() != (domain.CatalogKey{ProviderID: otherProvider, Key: guestKey}) {
			t.Fatalf("artists=%v err=%v", artists, err)
		}
	}
	original, edit := tracks[0].Overrides(), tracks[1].Overrides()
	if original.Title != nil || original.DurationMS != nil || edit.Title == nil || *edit.Title != "Edit" || edit.DurationMS == nil || *edit.DurationMS != 42000 {
		t.Fatalf("original=%+v edit=%+v", original, edit)
	}
	if err := validate(batch.HeaderDigest, []uuid.UUID{phantomID, releaseID}, batch.Layouts.Digest); err != nil {
		t.Fatal(err)
	}

	locked, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locked.Rollback() }()
	if _, err := loadMatchingProviderRelease(ctx, locked, phantomID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `SELECT id FROM provider_artist WHERE id=? FOR UPDATE NOWAIT`, guestID); !errors.Is(mapMatchingLocalCatalogLockError(err), ErrMatchingLocalCatalogLocked) {
		t.Fatalf("release artist lock: %v", err)
	}
	if _, err := db.ExecContext(ctx, `SELECT provider_key FROM provider_source_entity WHERE provider_source_id=? FOR UPDATE NOWAIT`, sourceID); !errors.Is(mapMatchingLocalCatalogLockError(err), ErrMatchingLocalCatalogLocked) {
		t.Fatalf("accepted recording projection lock: %v", err)
	}
	if err := locked.Rollback(); err != nil {
		t.Fatal(err)
	}

	// An external identity without accepted fields must not inherit Local metadata.
	exec(`UPDATE provider_source_entity SET field_evidence='{}' WHERE provider_source_id=? AND entity_kind='recording'`, sourceID)
	exec(`UPDATE provider_recording SET metadata=jsonb_build_object('duration_ms',999,'credits',
		jsonb_build_array(jsonb_build_object('artist_id','external-key'))) WHERE id=?`, sharedID)
	withoutFields := read(phantomID)
	if err := validate(withoutFields.HeaderDigest, []uuid.UUID{phantomID}, withoutFields.Layouts.Digest); err != nil {
		t.Fatalf("external metadata affected the evidence fence: %v", err)
	}
	absent := withoutFields.Layouts.Releases[0].Tracks[0]
	if absent.RecordingLengthMS != nil || len(absent.RecordingArtists) != 0 {
		t.Fatalf("external recording inherited Local fields: %+v", absent)
	}

	exec(`UPDATE provider_recording SET metadata=jsonb_build_object('credits',jsonb_build_array(
		jsonb_build_object('artist_id',?::uuid),jsonb_build_object('artist_id',?::uuid))) WHERE id=?`, artistID, guestID, recordingID)
	before = db.DBStats().Queries
	read(releaseID)
	localSQL := db.DBStats().Queries - before
	secondLocalID := uuid.New()
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title,metadata)
		SELECT ?,provider_id,?,'Another',metadata FROM provider_recording WHERE id=?`, secondLocalID, uuid.NewString(), recordingID)
	exec(insertTrack, uuid.New(), localProviderID, releaseID, secondLocalID, 0, 1, "2", "{}")
	before = db.DBStats().Queries
	localTracks := read(releaseID).Layouts.Releases[0].Tracks
	if got := db.DBStats().Queries - before; got != localSQL || len(localTracks) != 2 || !slices.Equal(localTracks[1].RecordingArtists, []string{"Local Artist", "Guest"}) {
		t.Fatalf("fallback SQL one=%d two=%d tracks=%+v", localSQL, got, localTracks)
	}
}
