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
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingCanonicalDataAndValidation(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "canonical", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	id := "10000000-0000-4000-8000-000000000001"
	missing := "10000000-0000-4000-8000-000000000002"
	scope := MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: "config"}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,content_revision,last_successful_check_at) VALUES (?,?,'artist',?,'Artist','{"name":"Artist","sort-name":"Provisional"}','{"name":{"authority":3,"fetch_order":1},"sort-name":{"authority":2,"fetch_order":1}}',3,1,1,now())`, source.ID, provider.ID, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_artist_discography(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at) VALUES (?,?,'config',?,0,now(),'[]','[]',1,now())`, source.ID, provider.ID, id); err != nil {
		t.Fatal(err)
	}
	keys := []MatchingCanonicalKey{{Kind: "artist", MBID: missing}, {Kind: "artist", MBID: id}, {Kind: "artist", MBID: id}}
	data, err := repo.ReadCanonicalMatchingData(ctx, scope, keys, []string{missing, id})
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Entities) != 1 || data.Entities[0].Name != "Artist" || len(data.Missing) != 1 || len(data.Discographies) != 1 || len(data.MissingDiscographies) != 1 {
		t.Fatalf("unexpected result: %+v", data)
	}
	if string(data.Entities[0].Fields) != `{"name":"Artist"}` {
		t.Fatalf("provisional field was not stripped: %s", data.Entities[0].Fields)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,content_revision,last_successful_check_at)
		SELECT ?,?,'artist','10000000-0000-4000-8000-' || lpad(n::text,12,'0'),'Artist',
		'{"name":"Artist"}','{"name":{"authority":3,"fetch_order":1}}',3,1,1,now() FROM generate_series(10,34) n`, source.ID, provider.ID); err != nil {
		t.Fatal(err)
	}
	many := []MatchingCanonicalKey{{Kind: "artist", MBID: missing}}
	for i := 34; i >= 10; i-- {
		many = append(many, MatchingCanonicalKey{Kind: "artist", MBID: fmt.Sprintf("10000000-0000-4000-8000-%012d", i)})
	}
	many = append(many, many[1])
	batch, err := repo.ReadCanonicalMatchingData(ctx, scope, many, nil)
	if err != nil || len(batch.Entities) != 25 || len(batch.Missing) != 1 || !canonicalDependenciesValid(batch.Dependencies) {
		t.Fatalf("batch read: %+v %v", batch, err)
	}
	absence := batch.Dependencies
	absence.Entities = []MatchingCanonicalEntityRef{{Kind: "artist", MBID: missing, Absent: true}}
	combined, err := MergeMatchingCanonicalDependencies(data.Dependencies, batch.Dependencies, absence)
	if err != nil {
		t.Fatal(err)
	}
	validateCombined := func() error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return validateMatchingCanonicalDependenciesTx(ctx, tx, combined)
		})
	}
	if err := validateCombined(); err != nil {
		t.Fatalf("validate batch: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=2 WHERE provider_source_id=? AND provider_key=?`, source.ID, many[1].MBID); err != nil {
		t.Fatal(err)
	}
	if err := validateCombined(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("changed batch member: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=1 WHERE provider_source_id=? AND provider_key=?`, source.ID, many[1].MBID); err != nil {
		t.Fatal(err)
	}
	validate := func() error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return validateMatchingCanonicalDependenciesTx(ctx, tx, data.Dependencies)
		})
	}
	if err = validate(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=now() WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if err = validate(); err != nil {
		t.Fatalf("no-op: %v", err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE provider_source_entity SET name='Changed',content_revision=2 WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if err = validate(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("changed entity: %v", err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE provider_source_entity SET name='Artist',content_revision=1 WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE provider_artist_discography SET content_revision=2 WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if err = validate(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("changed membership: %v", err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE provider_artist_discography SET content_revision=1 WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=NULL,last_successful_check_at=NULL WHERE provider_source_id=?`, source.ID); err != nil {
		t.Fatal(err)
	}
	if err = validate(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("legacy: %v", err)
	}
	legacy, err := repo.ReadCanonicalMatchingData(ctx, scope, keys, nil)
	if err != nil || len(legacy.Entities) != 0 || len(legacy.Missing) != 2 {
		t.Fatalf("legacy read: %+v %v", legacy, err)
	}
	wrong := scope
	wrong.ConfigurationIdentity = "other"
	result, err := repo.ReadCanonicalMatchingData(ctx, wrong, keys, []string{id})
	if err != nil || len(result.Entities) != 0 || len(result.Missing) != 2 || len(result.MissingDiscographies) != 1 {
		t.Fatalf("wrong scope: %+v %v", result, err)
	}
	wrongDeps := data.Dependencies
	wrongDeps.Scope = wrong
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return validateMatchingCanonicalDependenciesTx(ctx, tx, wrongDeps)
	})
	if !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("wrong configuration validation: %v", err)
	}
}

func TestMatchingCanonicalAbsenceFence(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "absence", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
		t.Fatal(err)
	}
	artist := "10000000-0000-4000-8000-000000000001"
	recording := "10000000-0000-4000-8000-000000000002"
	// A legacy row is absent from canonical evidence until its first versioned lookup.
	if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order) VALUES (?,?,'artist',?,1,1)`, source.ID, provider.ID, artist); err != nil {
		t.Fatal(err)
	}
	scope := MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: "config"}
	data, err := repo.ReadCanonicalMatchingData(ctx, scope, []MatchingCanonicalKey{{Kind: "artist", MBID: artist}, {Kind: "recording", MBID: recording}}, nil)
	if err != nil || len(data.Missing) != 2 || len(data.Dependencies.Entities) != 0 {
		t.Fatalf("mandatory read must report missing: %+v %v", data, err)
	}
	deps := data.Dependencies
	deps.Entities = []MatchingCanonicalEntityRef{{Kind: "artist", MBID: artist, Absent: true}, {Kind: "recording", MBID: recording, Absent: true}}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = validateMatchingCanonicalDependenciesTx(ctx, tx, deps); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	// Provider canonical writers take this source lock before inserting/updating entities.
	blocked, err := db.BeginTx(ctx, nil)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err = blocked.ExecContext(ctx, `SET LOCAL lock_timeout='100ms'`); err != nil {
		t.Fatal(err)
	}
	_, err = blocked.ExecContext(ctx, `SELECT id FROM provider_source WHERE id=? FOR UPDATE`, source.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("writer should time out on source lock, got %v", err)
	}
	if err = blocked.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE provider_source_entity SET content_revision=1,last_successful_check_at=now() WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, source.ID, artist); err != nil {
		t.Fatal(err)
	}
	check := func(d MatchingCanonicalDependencies) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error { return validateMatchingCanonicalDependenciesTx(ctx, tx, d) })
	}
	if err = check(deps); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("legacy became canonical: %v", err)
	}
	deps.Entities = deps.Entities[1:]
	if err = check(deps); err != nil {
		t.Fatalf("absent recording: %v", err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at) VALUES (?,?,'recording',?,1,1,1,now())`, source.ID, provider.ID, recording); err != nil {
		t.Fatal(err)
	}
	if err = check(deps); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("recording became canonical: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	err = db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error {
		return validateMatchingCanonicalDependenciesTx(canceled, tx, deps)
	})
	if err == nil || errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("canceled validation is not a stale mismatch: %v", err)
	}
}

func TestMatchingAcquisitionRetriesConcurrentCanonicalValidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		changeCard bool
	}{
		{name: "unchanged receipt"},
		{name: "changed card", changeCard: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testpostgres.OpenMigrated(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cache := NewProviderCacheRepository(db)
			provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
			if err := cache.CreateProvider(ctx, &provider); err != nil {
				t.Fatal(err)
			}
			source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "canonical", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config"}
			if err := cache.CreateProviderSource(ctx, &source); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config')
				ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
				t.Fatal(err)
			}
			artist := uuid.NewString()
			if _, err := db.ExecContext(ctx, `INSERT INTO provider_source_entity
				(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at)
				VALUES (?,?,'artist',?,3,1,1,now())`, source.ID, provider.ID, artist); err != nil {
				t.Fatal(err)
			}
			deps := MatchingCanonicalDependencies{
				SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
				Scope:         MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: "config"},
				Entities:      []MatchingCanonicalEntityRef{{Kind: "artist", MBID: artist, ContentRevision: 1}},
				Discographies: []MatchingCanonicalDiscographyRef{},
			}

			// A second parent validates the same receipt and holds revisions that
			// remain invisible to the acquisition until the transaction commits.
			winner, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = winner.Rollback() }()
			var winnerPID int
			if err := winner.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &winnerPID); err != nil {
				t.Fatal(err)
			}
			if err := validateMatchingCanonicalDependenciesTx(ctx, winner, deps); err != nil {
				t.Fatal(err)
			}
			if tc.changeCard {
				if _, err := winner.ExecContext(ctx, `UPDATE provider_source_entity SET name='Updated',content_revision=2
					WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, source.ID, artist); err != nil {
					t.Fatal(err)
				}
			}

			repository := &SetupManagerRepository{db: db}
			type transitionResult struct {
				err      error
				attempts int
			}
			done := make(chan transitionResult, 1)
			go func() {
				attempts := 0
				err := repository.runMatchingAcquisitionTransition(ctx, func(ctx context.Context, tx bun.Tx) error {
					attempts++
					return validateMatchingCanonicalDependenciesTx(ctx, tx, deps)
				})
				done <- transitionResult{err, attempts}
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var blocked bool
				if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))
					AND strpos(query, 'musicbrainz_graph_revision') > 0)`, winnerPID).Scan(ctx, &blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case result := <-done:
					t.Fatalf("acquisition did not contend on the graph CAS: %+v", result)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-ticker.C:
				}
			}
			if err := winner.Commit(); err != nil {
				t.Fatal(err)
			}
			select {
			case result := <-done:
				if result.attempts != 2 {
					t.Fatalf("transaction attempts = %d, want 2 (err=%v)", result.attempts, result.err)
				}
				if tc.changeCard {
					if !errors.Is(result.err, ErrMatchingCanonicalDependenciesStale) || isMatchingCanonicalValidationContention(result.err) {
						t.Fatalf("changed dependency must remain semantically stale: %v", result.err)
					}
				} else if result.err != nil {
					t.Fatalf("same receipt must survive validation contention: %v", result.err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}
