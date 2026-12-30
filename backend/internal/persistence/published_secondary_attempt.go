package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type secondaryAttemptKey struct{}

type secondaryAnchor struct {
	group, release, winner uuid.UUID
	generation             int64
	code, original         string
}

const secondaryGenerationSQL = `SELECT to_jsonb(g)::text FROM incoming_matching_generation g WHERE group_id=? AND requested_generation>0 FOR UPDATE`

// Group sources and the generation fence precede any publisher writes.
// A Local selection may create the receipt inside the savepoint. Only an
// already materialized owner can have CURRENT positions in that case.
func (a *editionAttempt) beginSecondary(ctx context.Context, tx bun.Tx, group uuid.UUID, code string) (context.Context, error) {
	anchor := secondaryAnchor{group: group, code: code}
	if err := tx.NewRaw(secondaryGenerationSQL, group).Scan(ctx, &anchor.original); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ctx, nil
		}
		return ctx, err
	}
	var g struct {
		Generation int64               `json:"requested_generation"`
		Receipt    catalogApplyReceipt `json:"catalog_apply_receipt"`
		Local      struct {
			Generation int64           `json:"generation"`
			Evidence   json.RawMessage `json:"evidence"`
		} `json:"local_catalog_result"`
	}
	if err := json.Unmarshal([]byte(anchor.original), &g); err != nil {
		return ctx, err
	}
	anchor.generation = g.Generation
	if g.Receipt.Generation == g.Generation && g.Receipt.Code != code {
		anchor.release, anchor.winner = g.Receipt.LocalReleaseID, g.Receipt.ProviderReleaseID
	} else if code == "musicbrainz" && g.Local.Generation == g.Generation && g.Receipt.Generation < g.Generation {
		decision, err := decodePersistedMatchingDecision(g.Local.Evidence)
		if err == nil && decision.GroupID == group {
			anchor.winner = decision.SelectedRelease.ProviderReleaseID
			err = tx.NewRaw(`SELECT local_release_id FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`,
				localProviderID, decision.SelectedRelease.ProviderReleaseID).Scan(ctx, &anchor.release)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return ctx, err
			}
		}
	}
	if anchor.release == uuid.Nil {
		// A newly created album cannot have CURRENT. If an owner appears
		// concurrently, bind refuses to score without a protected anchor.
		return ctx, nil
	}
	var published bool
	if err := tx.NewRaw(matchingAlbumCurrentSQL, anchor.release).Scan(ctx, &published); err != nil || !published {
		if errors.Is(err, sql.ErrNoRows) {
			return ctx, nil
		}
		return ctx, err
	}
	if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
		return ctx, err
	}
	if code == "musicbrainz" {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
			return ctx, err
		}
	}
	// Different groups may name the same album. Lock its parent even
	// when there is no schedule yet (a new row needs an FK key share).
	_, err := tx.ExecContext(ctx, `SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id=? AND provider_release_id=? FOR SHARE NOWAIT`, anchor.release, anchor.winner)
	if err == nil {
		_, err = tx.ExecContext(ctx, `SELECT id FROM local_release WHERE id=? FOR UPDATE NOWAIT`, anchor.release)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `SELECT release_id FROM catalog_search_schedule WHERE release_id=? AND code=? FOR UPDATE NOWAIT`, anchor.release, code)
	}
	if secondaryBusy(err) {
		return ctx, ErrSecondaryCatalogBusy
	}
	if err != nil {
		return ctx, err
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT edition_outer"); err != nil {
		return ctx, err
	}
	a.outer = &anchor
	return context.WithValue(ctx, secondaryAttemptKey{}, a), nil
}

func (a *editionAttempt) restoreSecondary(ctx context.Context, tx bun.Tx) error {
	if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT edition_outer"); err != nil {
		return err
	}
	var original string
	if err := tx.NewRaw(secondaryGenerationSQL, a.outer.group).Scan(ctx, &original); err != nil {
		return err
	}
	if original != a.outer.original || a.outer.release != a.args.ReleaseID || a.outer.code != a.args.Code {
		return ErrIncomingMatchConflict
	}
	if err := withMetadataCAS(ctx, tx, func() error {
		return lockPublishedCatalog(ctx, tx, a.args, nil)
	}); err != nil {
		return err
	}
	if a.miss {
		// retainMiss locks the schedule and checks the negative result version.
		return nil
	}
	before := a.previous
	var failed bool
	if err := a.lockSchedule(ctx, tx, &failed); err != nil {
		return err
	}
	if before != a.previous || failed {
		return ErrIncomingMatchConflict
	}
	return nil
}
