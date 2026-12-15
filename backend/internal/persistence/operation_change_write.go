package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const operationChangeNotifySQL = `pg_notify('` + OperationChangeChannel + `', operation_write.id::text)`

// operationWriteSQL emits one wake for each row actually changed, in the same
// statement as the write. The outer SELECT returns one row per mutation so
// Exec's RowsAffected still reports the mutation count (including zero).
// Pass only application-owned SQL, with the original bind arguments unchanged.
func operationWriteSQL(write string) string {
	return `WITH operation_write AS (` + write + ` RETURNING id, ` + artistSearchOperationKey + `),
		artist_search_affected AS (` + artistSearchOperationAffected + `),
		artist_search_bump AS (` + artistSearchRevisionUpdate + `)
		SELECT ` + operationChangeNotifySQL + ` FROM operation_write`
}

// operationWriteReturningSQL keeps the caller's result shape, including zero
// rows. The lateral function emits the wake without adding a column to the
// caller's projection. returning must include id.
func operationWriteReturningSQL(write, returning, projection string) string {
	return `WITH operation_write AS (` + write + ` RETURNING ` + returning + `, ` + artistSearchOperationKey + `),
		artist_search_affected AS (` + artistSearchOperationAffected + `),
		artist_search_bump AS (` + artistSearchRevisionUpdate + `)
		SELECT ` + projection + ` FROM operation_write
		CROSS JOIN LATERAL ` + operationChangeNotifySQL + ` AS wake`
}

func operationWriteModelReturningSQL(write string) string {
	return operationWriteReturningSQL(write, "operation.id, operation AS row_data", "(row_data).*")
}

func execOperationModelWrite(ctx context.Context, db bun.IDB, write bun.Query) (sql.Result, error) {
	return db.NewSelect().With("operation_write", write).
		ColumnExpr(operationChangeNotifySQL).Table("operation_write").Exec(ctx)
}

func execOperationUpdate(ctx context.Context, db bun.IDB, write *bun.UpdateQuery) (sql.Result, error) {
	return execOperationUpdateWithArtistSearchRevision(ctx, db, write, artistSearchRevisionUpdate)
}

// Only an active parent claim/park may use this for state/stage changes.
func execMatchingDispatchOperationUpdate(ctx context.Context, db bun.IDB, write *bun.UpdateQuery) (sql.Result, error) {
	return execOperationUpdateWithArtistSearchRevision(ctx, db, write, artistSearchDeliveryRevisionUpdate)
}

func execOperationUpdateWithArtistSearchRevision(ctx context.Context, db bun.IDB, write *bun.UpdateQuery, bump string) (sql.Result, error) {
	return db.NewSelect().With("operation_write", write.Returning("operation.id, "+artistSearchOperationKey)).
		With("artist_search_affected", db.NewRaw(artistSearchOperationAffected)).
		With("artist_search_bump", db.NewRaw(bump)).
		ColumnExpr(operationChangeNotifySQL).Table("operation_write").Exec(ctx)
}

func execOperationDelete(ctx context.Context, db bun.IDB, write *bun.DeleteQuery) (sql.Result, error) {
	return execOperationModelWrite(ctx, db, write.Returning("operation.id"))
}

func scanOperationUpdate(ctx context.Context, tx bun.Tx, write *bun.UpdateQuery, dest *Operation) error {
	if err := write.Returning("operation.*").Scan(ctx, dest); err != nil {
		return err
	}
	if dest.Kind == "matching_evaluation_v1" {
		if err := artistSearchOperationChanged(ctx, tx, dest.ID); err != nil {
			return err
		}
	}
	return notifyOperationChange(ctx, tx, dest.ID)
}

// Keep Bun's implicit INSERT RETURNING and its model hydration intact.
func insertOperation(ctx context.Context, db bun.IDB, operation *Operation) error {
	insert := func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewInsert().Model(operation).Exec(ctx); err != nil {
			return err
		}
		return notifyOperationChange(ctx, tx, operation.ID)
	}
	switch tx := db.(type) {
	case bun.Tx:
		return insert(ctx, tx)
	case *bun.Tx:
		return insert(ctx, *tx)
	default:
		return db.RunInTx(ctx, nil, insert)
	}
}

func notifyOperationChange(ctx context.Context, tx bun.Tx, id uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_notify(?, ?)`, OperationChangeChannel, id.String()); err != nil {
		return fmt.Errorf("notify operation change: %w", err)
	}
	return nil
}

// Batched model inserts have no conflict clause: all these IDs were inserted.
func notifyInsertedOperations(ctx context.Context, tx bun.Tx, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_notify(?, id::text) FROM unnest(ARRAY[?]::uuid[]) AS op(id)`,
		OperationChangeChannel, bun.List(ids)); err != nil {
		return fmt.Errorf("notify inserted operations: %w", err)
	}
	return nil
}

// Notify before deleting locked operation targets, while their ON DELETE SET
// NULL references are still visible. The caller owns the delete transaction.
func notifyRelatedOperationChanges(ctx context.Context, tx bun.IDB, predicate string, args ...any) error {
	if _, err := tx.ExecContext(ctx, `WITH related_operations AS (SELECT id, kind FROM operation WHERE `+predicate+`),
		artist_search_affected AS (
			SELECT run.id FROM matching_run run
			JOIN related_operations op ON op.id=run.operation_id
			WHERE op.kind='matching_evaluation_v1'
		),
		artist_search_bump AS (`+artistSearchRevisionUpdate+`)
		SELECT pg_notify('`+OperationChangeChannel+`', id::text) FROM related_operations`, args...); err != nil {
		return fmt.Errorf("notify operation target removal: %w", err)
	}
	return nil
}
