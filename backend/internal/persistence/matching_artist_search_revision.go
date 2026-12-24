package persistence

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Each writer chooses the authority edges its mutation can change. PostgreSQL
// returns the actual old and new keys, including the conflict path of upserts;
// an empty write (guard miss or DO NOTHING) never advances a revision.
type artistSearchMutation struct {
	keys string
	runs string
}

var (
	artistSearchRunMutation = artistSearchMutation{
		`old.id AS old_key, new.id AS new_key`,
		`SELECT key FROM artist_search_keys`,
	}
	artistSearchRunChildMutation = artistSearchMutation{
		`old.run_id AS old_key, new.run_id AS new_key`,
		`SELECT key FROM artist_search_keys`,
	}
	artistSearchDependencyMutation = artistSearchMutation{
		`old.parent_run_id AS old_key, new.parent_run_id AS new_key`,
		`SELECT key FROM artist_search_keys`,
	}
	artistSearchGroupMutation = artistSearchMutation{
		`old.id AS old_key, new.id AS new_key`,
		`SELECT current_run_id FROM incoming_matching_generation JOIN artist_search_keys ON key=group_id`,
	}
	artistSearchGroupChildMutation = artistSearchMutation{
		`old.group_id AS old_key, new.group_id AS new_key`,
		`SELECT current_run_id FROM incoming_matching_generation JOIN artist_search_keys ON key=group_id`,
	}
	artistSearchGenerationMutation = artistSearchMutation{
		`old.current_run_id AS old_key, new.current_run_id AS new_key`,
		`SELECT key FROM artist_search_keys`,
	}
	artistSearchRootMutation = artistSearchMutation{
		`old.id AS old_key, NULL::uuid AS new_key`,
		`SELECT generation.current_run_id FROM incoming_group_member_location member
		 JOIN artist_search_keys ON key=member.source_root_id
		 JOIN incoming_matching_generation generation ON generation.group_id=member.group_id`,
	}
	artistSearchRootDeleteMutation = artistSearchMutation{
		artistSearchRootMutation.keys,
		artistSearchRootMutation.runs + `
		UNION SELECT generation.current_run_id
		FROM source_location location
		JOIN artist_search_keys ON key=location.source_root_id
		JOIN incoming_group_member_location member ON member.location_id=location.id
		JOIN incoming_matching_generation generation ON generation.group_id=member.group_id`,
	}
	artistSearchLocationMutation = artistSearchMutation{
		`old.id AS old_key, new.id AS new_key`,
		`SELECT generation.current_run_id
		 FROM incoming_matching_generation generation
		 JOIN incoming_group_member_location member ON member.group_id=generation.group_id
		 JOIN artist_search_keys ON key=member.location_id`,
	}
	artistSearchLocationDeleteMutation = artistSearchMutation{
		artistSearchLocationMutation.keys,
		artistSearchLocationMutation.runs + `
		UNION SELECT generation.current_run_id
		FROM source_analysis_work work
		JOIN artist_search_keys ON key=work.current_location_id
		JOIN incoming_group_location_execution member ON member.work_id=work.id
		JOIN incoming_matching_generation generation ON generation.group_id=member.group_id`,
	}
	artistSearchWorkMutation = artistSearchMutation{
		`old.id AS old_key, new.id AS new_key,
		 old.current_location_id AS old_location, new.current_location_id AS new_location`,
		`SELECT generation.current_run_id
		 FROM incoming_matching_generation generation
		 JOIN incoming_group_location_execution member ON member.group_id=generation.group_id
		 WHERE member.work_id IN (SELECT key FROM artist_search_keys)
		    OR member.location_id IN (
			SELECT old_location FROM artist_search_change
			UNION SELECT new_location FROM artist_search_change
		 )`,
	}
	artistSearchWorkChildMutation = artistSearchMutation{
		`old.work_id AS old_key, new.work_id AS new_key`,
		artistSearchRunsForWorksPrefix + `SELECT key FROM artist_search_keys` + artistSearchRunsForWorksSuffix,
	}
	artistSearchTrackSourceMutation = artistSearchMutation{
		`old.media_variant_id AS old_key, new.media_variant_id AS new_key`,
		`SELECT generation.current_run_id FROM incoming_group_member_media member
		 JOIN artist_search_keys ON key=member.media_variant_id
		 JOIN incoming_matching_generation generation ON generation.group_id=member.group_id`,
	}
	artistSearchVariantMutation = artistSearchMutation{
		`old.id AS old_key, NULL::uuid AS new_key`,
		artistSearchRunsForWorksPrefix + `
		 SELECT work_id FROM source_work_variant_identity JOIN artist_search_keys ON key=media_variant_id
		 UNION SELECT work_id FROM source_analysis_step JOIN artist_search_keys
		   ON key=success_probe_variant_id OR key=success_sha_variant_id` + artistSearchRunsForWorksSuffix,
	}
	artistSearchMetadataMutation = artistSearchMutation{
		`old.id AS old_key, NULL::uuid AS new_key`,
		artistSearchRunsForWorksPrefix +
			`SELECT work_id FROM source_analysis_step JOIN artist_search_keys ON key=success_metadata_result_id` +
			artistSearchRunsForWorksSuffix,
	}
	artistSearchFingerprintMutation = artistSearchMutation{
		`old.id AS old_key, NULL::uuid AS new_key`,
		artistSearchRunsForWorksPrefix +
			`SELECT work_id FROM source_analysis_step JOIN artist_search_keys ON key=success_fingerprint_result_id` +
			artistSearchRunsForWorksSuffix,
	}
	artistSearchProviderSourceMutation = artistSearchMutation{
		`old.id AS old_key, NULL::uuid AS new_key`,
		`SELECT run.id FROM matching_run run JOIN artist_search_keys ON key=run.provider_source_id`,
	}
	artistSearchSettingMutation = artistSearchMutation{
		`old.setting_name AS old_key, new.setting_name AS new_key,
		 (old.setting_name, old.setting_value) IS DISTINCT FROM (new.setting_name, new.setting_value) AS value_changed`,
		`SELECT run_id FROM artist_search_revision WHERE EXISTS (
			SELECT 1 FROM artist_search_change WHERE value_changed AND (
				old_key IN ('musicbrainz_config_identity','musicbrainz_mode','musicbrainz_base_url') OR
				new_key IN ('musicbrainz_config_identity','musicbrainz_mode','musicbrainz_base_url')
			)
		)`,
	}
)

const artistSearchRunsForWorksPrefix = `WITH affected_works(work_id) AS (`
const artistSearchRunsForWorksSuffix = `)
	SELECT generation.current_run_id
	FROM incoming_matching_generation generation
	JOIN incoming_group_location_execution member ON member.group_id=generation.group_id
	WHERE member.work_id IN (SELECT work_id FROM affected_works)
	   OR member.location_id IN (
		SELECT current_location_id FROM source_analysis_work JOIN affected_works ON work_id=id
	   )`

// The first change in this transaction preserves its predecessor so a scope
// observed before our own provisional writes can still confirm it. A committed
// intervening change is visible even if the authority's other values cycle back.
// Only the affected runs participate; never lock them in a preliminary read.
const artistSearchRevisionIncrement = `
	UPDATE artist_search_revision revision SET
		base_revision=CASE WHEN last_writer=pg_current_xact_id() THEN base_revision ELSE revision.revision END,
		last_writer=pg_current_xact_id(),
		revision=revision.revision+1`

const artistSearchRevisionUpdate = artistSearchRevisionIncrement + artistSearchRevisionWhere

// Only known parent dispatch bookkeeping uses this increment. A live child
// can distinguish those writes from authority changes without weakening the
// full revision CAS used by recovery and other observers.
const artistSearchDeliveryRevisionUpdate = artistSearchRevisionIncrement + `,
		delivery_bumps=revision.delivery_bumps+1` + artistSearchRevisionWhere

const artistSearchRevisionWhere = `
	WHERE run_id IN (SELECT * FROM artist_search_affected)`

const artistSearchOperationKey = `CASE WHEN old.kind='matching_evaluation_v1' AND new.id IS NOT NULL
	THEN old.id END AS artist_search_parent`

const artistSearchOperationAffected = `SELECT run.id FROM matching_run run
	JOIN operation_write changed ON changed.artist_search_parent=run.operation_id`

func artistSearchOperationChanged(ctx context.Context, tx bun.Tx, id uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `WITH artist_search_affected AS (
		SELECT id FROM matching_run WHERE operation_id=?
	) `+artistSearchRevisionUpdate, id)
	return err
}

type artistSearchMutationQuery struct {
	query *bun.RawQuery
}

func artistSearchWrite(db bun.IDB, mutation artistSearchMutation, statement string, args ...any) artistSearchMutationQuery {
	return artistSearchMutationQuery{query: artistSearchWriteReturning(db, mutation, statement, "", "count(*)", args...)}
}

func artistSearchDeliveryWrite(db bun.IDB, mutation artistSearchMutation, statement string, args ...any) artistSearchMutationQuery {
	return artistSearchMutationQuery{query: db.NewRaw(
		artistSearchMutationCTEsWithBump(mutation, statement, "", artistSearchDeliveryRevisionUpdate)+
			` SELECT count(*) FROM artist_search_change`, args...)}
}

func (write artistSearchMutationQuery) Exec(ctx context.Context) (sql.Result, error) {
	var affected int64
	if err := write.query.Scan(ctx, &affected); err != nil {
		return nil, err
	}
	return driver.RowsAffected(affected), nil
}

// statement has no RETURNING clause. The explicit return expressions allow
// callers to retain any existing scan contract without exposing authority keys.
func artistSearchWriteReturning(
	db bun.IDB, mutation artistSearchMutation,
	statement, returning, result string, args ...any,
) *bun.RawQuery {
	return db.NewRaw(artistSearchMutationSQL(mutation, statement, returning, result), args...)
}

func artistSearchMutationSQL(mutation artistSearchMutation, statement, returning, result string) string {
	return artistSearchMutationCTEs(mutation, statement, returning) +
		` SELECT ` + result + ` FROM artist_search_change`
}

func artistSearchMutationCTEs(mutation artistSearchMutation, statement, returning string) string {
	return artistSearchMutationCTEsWithBump(mutation, statement, returning, artistSearchRevisionUpdate)
}

func artistSearchMutationCTEsWithBump(mutation artistSearchMutation, statement, returning, bump string) string {
	if returning != "" {
		returning += ", "
	}
	return `WITH artist_search_change AS (` + statement + ` RETURNING ` + returning + mutation.keys + `),
		artist_search_keys AS (` + artistSearchKeysSQL + `),
		artist_search_affected AS (` + mutation.runs + `),
		artist_search_bump AS (` + bump + `)`
}

const artistSearchKeysSQL = `
	SELECT old_key AS key FROM artist_search_change WHERE old_key IS NOT NULL
	UNION SELECT new_key FROM artist_search_change WHERE new_key IS NOT NULL`

func artistSearchBuilder(db bun.IDB, mutation artistSearchMutation, statement bun.Query) *bun.SelectQuery {
	return db.NewSelect().
		With("artist_search_change", statement).
		With("artist_search_keys", db.NewRaw(artistSearchKeysSQL)).
		With("artist_search_affected", db.NewRaw(mutation.runs)).
		With("artist_search_bump", db.NewRaw(artistSearchRevisionUpdate)).
		Table("artist_search_change")
}

func artistSearchBuilderExec(ctx context.Context, db bun.IDB, mutation artistSearchMutation, statement bun.Query) (sql.Result, error) {
	var affected int64
	if err := artistSearchBuilder(db, mutation, statement).ColumnExpr("count(*)").Scan(ctx, &affected); err != nil {
		return nil, err
	}
	return driver.RowsAffected(affected), nil
}

func artistSearchUpdate(ctx context.Context, db bun.IDB, mutation artistSearchMutation, statement *bun.UpdateQuery) (sql.Result, error) {
	return artistSearchBuilderExec(ctx, db, mutation, statement.Returning(mutation.keys))
}

func artistSearchWorkChanged(ctx context.Context, tx bun.Tx, workID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `WITH artist_search_keys(key) AS (VALUES (?::uuid)),
		artist_search_affected AS (`+artistSearchWorkChildMutation.runs+`) `+artistSearchRevisionUpdate, workID)
	return err
}

func createArtistSearchRevision(ctx context.Context, tx bun.Tx, runID uuid.UUID) error {
	if _, err := tx.NewRaw(`INSERT INTO artist_search_revision (run_id) VALUES (?) ON CONFLICT (run_id) DO NOTHING`, runID).Exec(ctx); err != nil {
		return fmt.Errorf("create mandatory artist search revision: %w", err)
	}
	return nil
}
