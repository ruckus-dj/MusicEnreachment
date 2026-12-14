//go:build integration

package persistence

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/bindingidentity"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCatalogEdgeRevisionDoesNotHideInterveningBindingWrites(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	_, source := seedMusicBrainzMergeSource(t, ctx, db)
	track, _, owner, merge := seedBoundTrackRecordingMerge(t, ctx, db, source)
	read := func() []catalogEdgeObservation {
		t.Helper()
		var rows []catalogEdgeObservation
		err := db.NewRaw(`SELECT scope,owner_id,revision FROM catalog_edge_revision
			WHERE (scope='recording_binding' AND owner_id=?) OR (scope='track_binding' AND owner_id=?)
			ORDER BY scope`, owner, track).Scan(ctx, &rows)
		if err != nil || len(rows) != 2 {
			t.Fatalf("read catalog observations: %v, %v", rows, err)
		}
		return rows
	}
	rebind := func(tx bun.Tx, from, to string) error {
		var target uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM provider_recording WHERE provider_id=? AND provider_key=?`,
			source.ProviderID, to).Scan(ctx, &target); err != nil {
			return err
		}
		if err := bindingidentity.ProvisionEntity(ctx, tx, "recording", source.ProviderID, target); err != nil {
			return err
		}
		n, err := writeCatalogBinding(ctx, tx, "recording", bindingidentity.MoveProvisionedSQL("recording", "",
			`provider_id=? AND local_recording_id=? AND provider_recording_id IN (
				SELECT id FROM provider_recording WHERE provider_id=? AND provider_key=?)`),
			target, source.ProviderID, owner, source.ProviderID, from)
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("changed %d recording bindings", n)
		}
		return nil
	}
	// Both the key and the owner look unchanged to an ordinary predicate.
	// The catalog version must still detect the committed round trip.
	stale := read()
	if err := db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error {
		if err := rebind(tx, merge.OldMBID, merge.TargetMBID); err != nil {
			return err
		}
		return rebind(tx, merge.TargetMBID, merge.OldMBID)
	}); err != nil {
		t.Fatal(err)
	}
	fresh := read()
	if fresh[0].Revision == stale[0].Revision || fresh[1] != stale[1] {
		t.Fatalf("wrong revisions after rebind: %v -> %v", stale, fresh)
	}
	move := func(observed []catalogEdgeObservation) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := rebind(tx, merge.OldMBID, merge.TargetMBID); err != nil {
				return err
			}
			return advanceCatalogEdgeRevisions(ctx, tx, observed)
		})
	}
	if err := move(stale); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("stale observation hidden by own binding update: %v", err)
	}
	if after := read(); after[0] != fresh[0] || after[1] != fresh[1] {
		t.Fatalf("partial version changes survived rollback: %v -> %v", fresh, after)
	}
	if err := move(fresh); err != nil {
		t.Fatalf("fresh retry after rollback: %v", err)
	}
}

func TestCatalogEdgeRevisionRechecksWaitingWrites(t *testing.T) {
	for _, scope := range []string{"provider_track", "recording_positions"} {
		for _, commit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/commit=%t", scope, commit), func(t *testing.T) {
				t.Parallel()
				db := testpostgres.OpenMigrated(t)
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				_, source := seedMusicBrainzMergeSource(t, ctx, db)
				track, position, owner, _ := seedBoundTrackRecordingMerge(t, ctx, db, source)
				var query string
				var args []any
				var mutation catalogEdgeMutation
				if scope == "provider_track" {
					mutation = bindingEdgeMutation("track")
					if err := db.NewRaw(`SELECT provider_track_id FROM provider_local_track
					WHERE provider_id=? AND local_track_id=?`, source.ProviderID, track).Scan(ctx, &owner); err != nil {
						t.Fatal(err)
					}
					query = `DELETE FROM provider_local_track WHERE provider_id=? AND provider_track_id=? AND local_track_id=?`
					args = []any{source.ProviderID, owner, track}
				} else {
					mutation = releasePositionMutation
					other := uuid.New()
					musicBrainzMergeTestExec(t, ctx, db)(`INSERT INTO local_track(id,title) VALUES (?,'other')`, other)
					testpostgres.SeedCatalogRevisions(t, db)
					query = `INSERT INTO release_track(release_id,track_id,recording_id,medium,position)
						SELECT release_id,?,recording_id,medium,position+1 FROM release_track WHERE id=?`
					args = []any{other, position}
				}
				var revision int64
				if err := db.NewRaw(`SELECT revision FROM catalog_edge_revision
				WHERE scope=? AND owner_id=?`, scope, owner).Scan(ctx, &revision); err != nil {
					t.Fatal(err)
				}
				winner, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = winner.Rollback() }()
				var pid int
				if err := winner.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
					t.Fatal(err)
				}
				if err := advanceCatalogEdgeRevisions(ctx, winner, []catalogEdgeObservation{
					{Scope: scope, OwnerID: owner, Revision: revision},
				}); err != nil {
					t.Fatal(err)
				}
				write := func() error {
					return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						changed, err := writeCatalogEdges(ctx, tx, mutation, query, args...)
						if err != nil {
							return err
						}
						if len(changed) != 1 {
							return fmt.Errorf("changed %d rows", len(changed))
						}
						return nil
					})
				}
				done := make(chan error, 1)
				go func() { done <- write() }()
				waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
				if commit {
					err = winner.Commit()
				} else {
					err = winner.Rollback()
				}
				if err != nil {
					t.Fatal(err)
				}
				err = <-done
				if commit {
					var pg *pgconn.PgError
					if !errors.As(err, &pg) || pg.Code != "40001" {
						t.Fatalf("write using the old snapshot: got %v, want 40001", err)
					}
					err = write()
				}
				if err != nil {
					t.Fatalf("write after rollback or fresh retry: %v", err)
				}
			})
		}
	}
}

func TestMusicBrainzRecordingMergeNewPositionOnUnrelatedTrack(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo, source := seedMusicBrainzMergeSource(t, ctx, db)
	_, position, owner, merge := seedBoundTrackRecordingMerge(t, ctx, db, source)
	track, added := uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'unmapped')`, track); err != nil {
		t.Fatal(err)
	}
	testpostgres.SeedCatalogRevisions(t, db)
	reason, err := repo.acceptMusicBrainzMerge(ctx, merge, func(ctx context.Context, tx bun.Tx, state musicBrainzMergeContext) (string, error) {
		if reason, err := moveMusicBrainzRecordingBinding(ctx, tx, state); err != nil || reason != "" {
			return reason, err
		}
		writer, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		err := writeReleasePositionForTest(writer, db, `INSERT INTO release_track(id,release_id,track_id,recording_id,medium,position)
			SELECT ?,release_id,?,?,medium,position+1 FROM release_track WHERE id=?`, added, track, owner, position)
		return "", err
	})
	if reason != "" || !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("new position outside original track set: reason=%q err=%v", reason, err)
	}
	check := func(want int) {
		t.Helper()
		var positions, requests int
		err := db.NewRaw(`SELECT count(*), count(r.position_id) FROM release_track p
			LEFT JOIN publication_reconciliation_request r ON r.position_id=p.id AND r.requested_generation=1
			WHERE p.recording_id=? AND p.id IN (?,?)`, owner, position, added).Scan(ctx, &positions, &requests)
		if err != nil || positions != 2 || requests != want {
			t.Fatalf("positions=%d requests=%d (want %d): %v", positions, requests, want, err)
		}
	}
	check(0)
	if reason, err := repo.acceptMusicBrainzMerge(ctx, merge, moveMusicBrainzRecordingBinding); reason != "" || err != nil {
		t.Fatalf("fresh merge: reason=%q err=%v", reason, err)
	}
	check(2)
}

func TestMusicBrainzMergeFirstPositionInEmptyEdition(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, source := seedMusicBrainzMergeSource(t, ctx, db)
	local, artist, track := uuid.New(), uuid.New(), uuid.New()
	state := musicBrainzMergeContext{
		ProviderSourceID: source.ID, ProviderID: source.ProviderID, Kind: "release",
		OldMBID: uuid.NewString(), TargetMBID: uuid.NewString(),
		OldProviderEntityID: uuid.New(), TargetProviderEntityID: uuid.New(), OldOwnerID: local,
	}
	exec := musicBrainzMergeTestExec(t, ctx, db)
	exec(`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, artist)
	exec(`INSERT INTO local_track(id,title) VALUES (?,'new')`, track)
	exec(`WITH created AS (INSERT INTO local_release(id,title) VALUES (?,'empty') RETURNING id)
		INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase)
		SELECT id,0,?,'artist','' FROM created`, local, artist)
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'old'),(?,?,?,'target')`,
		state.OldProviderEntityID, source.ProviderID, state.OldMBID, state.TargetProviderEntityID, source.ProviderID, state.TargetMBID)
	exec(testpostgres.ManualBindingSQL("release", 1), source.ProviderID, state.OldProviderEntityID, local)
	exec(`INSERT INTO release_medium(release_id,medium) VALUES (?,0)`, local)
	testpostgres.SeedCatalogRevisions(t, db)
	attempt := func(first bool) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			scope, err := observeMusicBrainzMergeCompatibilityScope(ctx, tx, state)
			if err != nil {
				return err
			}
			if first {
				writer, stop := context.WithTimeout(ctx, 3*time.Second)
				defer stop()
				if err := writeReleasePositionForTest(writer, db, `INSERT INTO release_track(release_id,track_id,position)
					VALUES (?,?,0)`, local, track); err != nil {
					return err
				}
			} else if len(scope.trackEditions) != 1 || scope.trackEditions[0].TrackID != track {
				return fmt.Errorf("missing unbound track on retry: %v", scope.trackEditions)
			}
			return scope.advance(ctx, tx)
		})
	}
	if err := attempt(true); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("first position inserted during merge: %v", err)
	}
	if err := attempt(false); err != nil {
		t.Fatal(err)
	}
}
