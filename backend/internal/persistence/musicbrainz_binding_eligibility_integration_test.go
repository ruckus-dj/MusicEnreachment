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

func requireAliasEligibilityError(t *testing.T, err error, constraint string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected PostgreSQL alias eligibility constraint error, got %v", err)
	}
	if pgErr.Code != "23503" || pgErr.ConstraintName != constraint {
		t.Fatalf("expected 23503 constraint %s, got %s constraint %s: %v", constraint, pgErr.Code, pgErr.ConstraintName, err)
	}
}

type eligibilityFixture struct {
	db                                           *bun.DB
	ctx                                          context.Context
	provider, source, old, target, entity, local uuid.UUID
	kind                                         string
}

// seedEligibilityCatalog creates a complete local graph in one transaction so
// deferred catalog constraints cannot obscure the eligibility assertion.
func seedEligibilityCatalog(t *testing.T, db *bun.DB, ctx context.Context) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	artist, recording, release, track, position := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, []any{artist}},
			{`INSERT INTO local_recording(id,title) VALUES (?,'recording')`, []any{recording}},
			{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
			{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{track}},
			{`INSERT INTO recording_artist(recording_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'artist','')`, []any{recording, artist}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'artist','')`, []any{release, artist}},
			{`INSERT INTO track_artist(track_id,artist_id,position,name,name_join_phrase) VALUES (?,?,0,'artist','')`, []any{track, artist}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,recording_id,position) VALUES (?,?,?,?,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{position, release, track, recording}},
			{`UPDATE local_track SET metadata=jsonb_set(metadata,'{artist_credit_origin}','{"version":1,"kind":"recording_fallback"}'::jsonb,true) WHERE id=?`, []any{track}},
		} {
			if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return recording, release, track
}

func newEligibilityFixture(t *testing.T, kind string) eligibilityFixture {
	t.Helper()
	return openEligibilityMatrix(t).newCase(t, kind)
}

// Only the provider and source are shared. Each race gets its own eligibility
// keys and local graph so committed bindings cannot affect later cases.
func openEligibilityMatrix(t *testing.T) eligibilityFixture {
	t.Helper()
	base := eligibilityFixture{db: testpostgres.OpenMigrated(t), ctx: t.Context(), provider: uuid.New(), source: uuid.New()}
	base.exec(t, `INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, base.provider)
	base.exec(t, `INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES (?,?,'test','https://example.test','config')`, base.source, base.provider)
	return base
}

func (f eligibilityFixture) newCase(t *testing.T, kind string) eligibilityFixture {
	t.Helper()
	f.ctx, f.kind = t.Context(), kind
	f.old, f.target, f.entity, f.local = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	f.registry(t, f.old, f.entity)
	if kind == "artist" {
		f.exec(t, `INSERT INTO local_artist(id) VALUES (?)`, f.local)
	} else {
		recording, release, _ := seedEligibilityCatalog(t, f.db, f.ctx)
		f.local = recording
		if kind == "release" {
			f.local = release
		}
	}
	return f
}

func (f eligibilityFixture) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.db.ExecContext(f.ctx, q, args...); err != nil {
		t.Fatal(err)
	}
}

func (f eligibilityFixture) registry(t *testing.T, key, id uuid.UUID) {
	t.Helper()
	name := "title"
	if f.kind == "artist" {
		name = "name"
	}
	f.exec(t, fmt.Sprintf(`INSERT INTO provider_%s(id,provider_id,provider_key,%s) VALUES (?,?,?,'fixture')`, f.kind, name), id, f.provider, key.String())
}

func (f eligibilityFixture) alias(q bun.IDB) error {
	_, err := q.ExecContext(f.ctx, testpostgres.AliasSQL(`INSERT INTO musicbrainz_accepted_alias(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order) VALUES (?,?,?,?,?,?,'config',1)`), f.provider, f.kind, f.old, f.target, f.target, f.source)
	return err
}

func (f eligibilityFixture) bind(q bun.IDB) error {
	_, err := q.ExecContext(f.ctx, testpostgres.ManualBindingSQL(f.kind, 1), f.provider, f.entity, f.local)
	return err
}

func (f *eligibilityFixture) trackBinding(t *testing.T) (uuid.UUID, func(bun.IDB) error) {
	t.Helper()
	recording, track := uuid.New(), uuid.New()
	_, _, localTrack := seedEligibilityCatalog(t, f.db, f.ctx)
	f.exec(t, `INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'recording')`, recording, f.provider, uuid.NewString())
	f.exec(t, `INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number) VALUES (?,?,?,?,0,0,'1')`, track, f.provider, f.entity, recording)
	return track, func(q bun.IDB) error {
		_, err := q.ExecContext(f.ctx, testpostgres.ManualBindingSQL("track", 1), f.provider, track, localTrack)
		return err
	}
}

func TestMusicBrainzBindingEligibilityPostgreSQL(t *testing.T) {
	t.Parallel()
	matrix := openEligibilityMatrix(t)
	for _, kind := range []string{"artist", "recording", "release"} {
		for _, order := range []string{"alias first", "binding first"} {
			t.Run(kind+"/"+order, func(t *testing.T) {
				f := matrix.newCase(t, kind)
				if order == "alias first" {
					if err := f.alias(f.db); err != nil {
						t.Fatal(err)
					}
					requireAliasEligibilityError(t, f.bind(f.db), "musicbrainz_"+kind+"_binding_eligible_fk")
				} else {
					if err := f.bind(f.db); err != nil {
						t.Fatal(err)
					}
					requireAliasEligibilityError(t, f.alias(f.db), "musicbrainz_"+kind+"_binding_eligible_fk")
				}
			})
		}
	}
}

func TestMusicBrainzBindingEligibilityUnregisteredAndTerminalPostgreSQL(t *testing.T) {
	f := newEligibilityFixture(t, "recording")
	// The alias may predate registration of its old key.
	f.old = uuid.New()
	if err := f.alias(f.db); err != nil {
		t.Fatal(err)
	}
	f.entity = uuid.New()
	f.registry(t, f.old, f.entity)
	requireAliasEligibilityError(t, f.bind(f.db), "musicbrainz_recording_binding_eligible_fk")
	f.entity = uuid.New()
	f.registry(t, f.target, f.entity)
	if err := f.bind(f.db); err != nil {
		t.Fatalf("terminal binding: %v", err)
	}
}

func TestMusicBrainzBindingEligibilityOtherKindAndProviderPostgreSQL(t *testing.T) {
	f := newEligibilityFixture(t, "recording")
	if err := f.alias(f.db); err != nil {
		t.Fatal(err)
	}
	artist, local := uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'artist')`, artist, f.provider, f.old.String())
	f.exec(t, `INSERT INTO local_artist(id) VALUES (?)`, local)
	f.exec(t, testpostgres.ManualBindingSQL("artist", 1), f.provider, artist, local)
	other, rec := uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO provider(id,code) VALUES (?,'other')`, other)
	f.exec(t, `INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'other')`, rec, other, f.old.String())
	f.exec(t, testpostgres.ManualBindingSQL("recording", 1), other, rec, f.local)
}

func TestMusicBrainzBindingEligibilityInboundFlattenPostgreSQL(t *testing.T) {
	f := newEligibilityFixture(t, "recording")
	if err := f.alias(f.db); err != nil {
		t.Fatal(err)
	}
	terminal := uuid.New()
	if err := f.db.RunInTx(f.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := bindingidentity.RetargetAliases(ctx, tx, f.provider, "recording", f.target.String(), terminal.String(), []string{f.old.String()}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, testpostgres.AliasSQL(`INSERT INTO musicbrainz_accepted_alias(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order) VALUES (?,'recording',?,?,?,?, 'config',2)`), f.provider, f.target, terminal, terminal, f.source)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var target, issue uuid.UUID
	if err := f.db.NewRaw(`SELECT target_mbid,issue_target_mbid FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='recording' AND old_mbid=?`, f.provider, f.old).Scan(f.ctx, &target, &issue); err != nil {
		t.Fatal(err)
	}
	if target != terminal || issue != f.target {
		t.Fatalf("flattened target %s issue target %s", target, issue)
	}
	requireAliasEligibilityError(t, f.bind(f.db), "musicbrainz_recording_binding_eligible_fk")
	inbound := f
	inbound.old, inbound.target = uuid.New(), f.old
	requireAliasEligibilityError(t, inbound.alias(f.db), "musicbrainz_alias_target_eligible_fk")
	f.entity = uuid.New()
	f.registry(t, terminal, f.entity)
	if err := f.bind(f.db); err != nil {
		t.Fatalf("terminal binding: %v", err)
	}
}

func TestMusicBrainzBindingEligibilitySkippedAliasDoesNotProvisionNewTarget(t *testing.T) {
	f := newEligibilityFixture(t, "recording")
	if err := f.alias(f.db); err != nil {
		t.Fatal(err)
	}
	otherTarget := uuid.New()
	result, err := f.db.ExecContext(f.ctx, bindingidentity.InsertAliasSQL(`INSERT INTO musicbrainz_accepted_alias
		(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
		VALUES (?,'recording',?,?,?,?,'config',2) ON CONFLICT (provider_id,entity_kind,old_mbid) DO NOTHING`),
		f.provider, f.old, otherTarget, otherTarget, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 0 {
		t.Fatalf("skipped alias affected %d rows: %v", n, err)
	}
	var retained, provisioned bool
	if err := f.db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='recording'
				AND old_mbid=? AND target_mbid=? AND issue_target_mbid=? AND issue_fetch_order=1
		), EXISTS (
			SELECT 1 FROM musicbrainz_binding_eligibility WHERE provider_id=? AND entity_kind='recording' AND provider_key=?
		)`, f.provider, f.old, f.target, f.target, f.provider, otherTarget.String()).
		Scan(f.ctx, &retained, &provisioned); err != nil || !retained || provisioned {
		t.Fatalf("original alias retained=%v, other target provisioned=%v: %v", retained, provisioned, err)
	}
}

func TestMusicBrainzBindingEligibilityLateReleaseTrackPostgreSQL(t *testing.T) {
	f := newEligibilityFixture(t, "release")
	if err := f.alias(f.db); err != nil {
		t.Fatal(err)
	}
	_, bind := f.trackBinding(t)
	requireAliasEligibilityError(t, bind(f.db), "musicbrainz_track_binding_eligible_fk")
}

func TestMusicBrainzBindingEligibilityConcurrentPostgreSQL(t *testing.T) {
	t.Parallel()
	matrix := openEligibilityMatrix(t)
	for _, kind := range []string{"artist", "recording", "release", "track"} {
		for _, first := range []string{"alias", "binding"} {
			for _, finish := range []string{"commit", "rollback"} {
				t.Run(kind+"/"+first+"/"+finish, func(t *testing.T) {
					registryKind := kind
					if kind == "track" {
						registryKind = "release"
					}
					f := matrix.newCase(t, registryKind)
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					f.ctx = ctx
					bind := f.bind
					bindingID := f.entity
					if kind == "track" {
						bindingID, bind = f.trackBinding(t)
					}
					// Exercise the live FK race itself, not just contention on
					// the initial insert of a lazily provisioned identity.
					if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						return bindingidentity.ProvisionEntity(ctx, tx, registryKind, f.provider, f.entity)
					}); err != nil {
						t.Fatal(err)
					}
					tx1, err := f.db.BeginTx(ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer tx1.Rollback()
					tx2, err := f.db.BeginTx(ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					defer tx2.Rollback()
					var pid1, pid2 int
					if err := tx1.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid1); err != nil {
						t.Fatal(err)
					}
					if err := tx2.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid2); err != nil {
						t.Fatal(err)
					}
					initial, competing := f.alias, bind
					if first == "binding" {
						initial, competing = bind, f.alias
					}
					if err := initial(tx1); err != nil {
						t.Fatal(err)
					}
					result := make(chan error, 1)
					go func() { result <- competing(tx2) }()
					// Observe the actual PostgreSQL lock wait, not goroutine scheduling.
					for {
						var blocked bool
						if err := f.db.NewRaw(`SELECT ? = ANY(pg_blocking_pids(?))`, pid1, pid2).Scan(ctx, &blocked); err != nil {
							t.Fatal(err)
						}
						if blocked {
							break
						}
						select {
						case err := <-result:
							t.Fatalf("competing write did not wait for first transaction: %v", err)
						case <-ctx.Done():
							t.Fatal(ctx.Err())
						default:
						}
					}
					if finish == "commit" {
						err = tx1.Commit()
					} else {
						err = tx1.Rollback()
					}
					if err != nil {
						t.Fatal(err)
					}
					err = <-result
					if finish == "commit" {
						requireAliasEligibilityError(t, err, "musicbrainz_"+kind+"_binding_eligible_fk")
					} else {
						if err != nil {
							t.Fatalf("competing write after rollback: %v", err)
						}
						if err := tx2.Commit(); err != nil {
							t.Fatal(err)
						}
					}
					var aliasExists, bindingExists bool
					if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind=? AND old_mbid=?)`, f.provider, f.kind, f.old).Scan(ctx, &aliasExists); err != nil {
						t.Fatal(err)
					}
					query := fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM provider_local_%s WHERE provider_id=? AND provider_%s_id=?)`, kind, kind)
					if err := f.db.NewRaw(query, f.provider, bindingID).Scan(ctx, &bindingExists); err != nil {
						t.Fatal(err)
					}
					wantAlias := (first == "alias") == (finish == "commit")
					if aliasExists != wantAlias || bindingExists == wantAlias {
						t.Fatalf("persisted alias=%v binding=%v, want alias=%v binding=%v", aliasExists, bindingExists, wantAlias, !wantAlias)
					}
					if kind == "track" {
						var releaseBound bool
						if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_local_release WHERE provider_id=? AND provider_release_id=?)`, f.provider, f.entity).Scan(ctx, &releaseBound); err != nil {
							t.Fatal(err)
						}
						if releaseBound {
							t.Fatal("track case unexpectedly has a local release binding")
						}
					}
				})
			}
		}
	}
}
