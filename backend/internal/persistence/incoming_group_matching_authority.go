package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// automaticMatchingRequestSQL is for producing and tracking requests only.
// g.manual describes composition. A corrected group needs an explicit return
// to automatic matching, recorded by a positive revision on authority a.
// Admission and Apply independently validate the live target and permissions.
const automaticMatchingRequestSQL = `(COALESCE(a.mode,'automatic')='automatic'
	AND (NOT COALESCE(g.manual,false) OR COALESCE(a.revision,0)>0))`

type IncomingGroupMatchingAuthority struct {
	GroupID  uuid.UUID `json:"group_id"`
	Mode     string    `json:"mode"`
	Revision int64     `json:"revision"`
}

type IncomingGroupUnlinkResult struct {
	GroupID           uuid.UUID               `json:"group_id"`
	Mode              string                  `json:"mode"`
	AuthorityRevision int64                   `json:"authority_revision"`
	GroupRevision     string                  `json:"group_revision"`
	RemovedSourceIDs  []domain.MediaVariantID `json:"removed_source_ids"`
}

type IncomingGroupReturnAutomaticResult struct {
	GroupID             uuid.UUID `json:"group_id"`
	Mode                string    `json:"mode"`
	AuthorityRevision   int64     `json:"authority_revision"`
	GroupRevision       string    `json:"group_revision"`
	RequestedGeneration int64     `json:"requested_generation"`
}

// lockIncomingGroupMatchingAuthority serializes authority changes with new
// matching admissions and materialization. Missing rows mean the original
// automatic authority at revision zero.
func lockIncomingGroupMatchingAuthority(ctx context.Context, tx bun.Tx, groupID uuid.UUID) (IncomingGroupMatchingAuthority, error) {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "incoming-group-matching-authority:"+groupID.String()); err != nil {
		return IncomingGroupMatchingAuthority{}, fmt.Errorf("lock incoming group matching authority: %w", err)
	}
	return readIncomingGroupMatchingAuthority(ctx, tx, groupID, true)
}

func readIncomingGroupMatchingAuthority(ctx context.Context, tx bun.Tx, groupID uuid.UUID, locking bool) (IncomingGroupMatchingAuthority, error) {
	authority := IncomingGroupMatchingAuthority{GroupID: groupID, Mode: "automatic"}
	query := `SELECT mode, revision FROM incoming_group_matching_authority WHERE group_id=?`
	if locking {
		query += ` FOR UPDATE`
	}
	err := tx.NewRaw(query, groupID).Scan(ctx, &authority.Mode, &authority.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return authority, nil
	}
	if err != nil {
		return IncomingGroupMatchingAuthority{}, fmt.Errorf("read incoming group matching authority: %w", err)
	}
	return authority, nil
}

func requireAutomaticMatchingAuthority(ctx context.Context, tx bun.Tx, groupID uuid.UUID) (int64, error) {
	authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, groupID)
	if err != nil {
		return 0, err
	}
	if authority.Mode != "automatic" {
		return 0, ErrIncomingMatchConflict
	}
	return authority.Revision, nil
}

func promoteIncomingGroupMatchingManual(ctx context.Context, tx bun.Tx, groupID uuid.UUID) (int64, error) {
	authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, groupID)
	if err != nil {
		return 0, err
	}
	changed := authority.Mode != "manual"
	if changed {
		authority.Revision++
	}
	if _, err := artistSearchWrite(tx, artistSearchGroupChildMutation, `INSERT INTO incoming_group_matching_authority(group_id,mode,revision,updated_at) VALUES (?,'manual',?,now())
		ON CONFLICT (group_id) DO UPDATE SET mode='manual',revision=EXCLUDED.revision,updated_at=now()`, groupID, authority.Revision).Exec(ctx); err != nil {
		return 0, fmt.Errorf("promote incoming group matching authority: %w", err)
	}
	if changed {
		if err := notifyIncomingMatchingOnCommit(ctx, tx); err != nil {
			return 0, err
		}
		if err := notifyIncomingGroups(ctx, tx, false, false, groupID); err != nil {
			return 0, err
		}
	}
	return authority.Revision, nil
}

// UnlinkIncomingGroupMatching removes only explicitly selected manual
// track_source associations. The local/provider catalog and source files are
// deliberately untouched. requestID makes a successful intent replay-safe.
func (repository *IncomingMatchCandidateRepository) UnlinkIncomingGroupMatching(
	ctx context.Context,
	groupID uuid.UUID,
	expectedGroupRevision string,
	expectedAuthorityRevision int64,
	sourceIDs []domain.MediaVariantID,
	requestID uuid.UUID,
) (IncomingGroupUnlinkResult, error) {
	if repository == nil || groupID == uuid.Nil || expectedGroupRevision == "" || expectedAuthorityRevision < 0 || requestID == uuid.Nil || len(sourceIDs) == 0 {
		return IncomingGroupUnlinkResult{}, errors.New("unlink matching intent is incomplete")
	}
	canonicalIDs := append([]domain.MediaVariantID(nil), sourceIDs...)
	sort.Slice(canonicalIDs, func(i, j int) bool { return canonicalIDs[i].String() < canonicalIDs[j].String() })
	for i, id := range canonicalIDs {
		if i > 0 && id == canonicalIDs[i-1] {
			return IncomingGroupUnlinkResult{}, errors.New("unlink source identities are invalid")
		}
	}
	intent, err := json.Marshal(struct {
		GroupID           uuid.UUID               `json:"group_id"`
		GroupRevision     string                  `json:"group_revision"`
		AuthorityRevision int64                   `json:"authority_revision"`
		SourceIDs         []domain.MediaVariantID `json:"source_ids"`
	}{groupID, expectedGroupRevision, expectedAuthorityRevision, canonicalIDs})
	if err != nil {
		return IncomingGroupUnlinkResult{}, err
	}
	hash := sha256.Sum256(intent)
	intentHash := hex.EncodeToString(hash[:])
	var result IncomingGroupUnlinkResult
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("unlink matching: lock output admission gate: %w", err)
		}
		if err := lockMatchingGroupSources(ctx, tx, []uuid.UUID{groupID}, true, false); err != nil {
			return fmt.Errorf("unlink matching: lock source mutations: %w", err)
		}
		var saved struct {
			IntentHash string `bun:"intent_hash"`
			Response   []byte `bun:"response"`
		}
		readErr := tx.NewRaw(`SELECT intent_hash,response FROM incoming_group_unlink_receipt WHERE request_id=?`, requestID).Scan(ctx, &saved)
		if readErr == nil {
			if saved.IntentHash != intentHash {
				return ErrIncomingMatchConflict
			}
			return json.Unmarshal(saved.Response, &result)
		}
		if !errors.Is(readErr, sql.ErrNoRows) {
			return fmt.Errorf("unlink matching: read receipt: %w", readErr)
		}
		authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, groupID)
		if err != nil {
			return err
		}
		if authority.Mode != "manual" || authority.Revision != expectedAuthorityRevision {
			return ErrIncomingMatchConflict
		}
		fence, err := readIncomingActiveGroupFence(ctx, tx, groupID, true)
		if err != nil || fence.ActiveRevision != expectedGroupRevision {
			return ErrIncomingMatchConflict
		}
		var memberWorkIDs []uuid.UUID
		if err := tx.NewRaw(`SELECT work_id FROM incoming_group_location_execution WHERE group_id=? ORDER BY work_id,location_id FOR UPDATE`, groupID).Scan(ctx, &memberWorkIDs); err != nil {
			return fmt.Errorf("unlink matching: read current group members: %w", err)
		}
		// Group member identities may be work IDs or SHA-coalesced media IDs.
		// Locations retain the actual work IDs for both forms of grouping.
		var memberMediaIDs []domain.MediaVariantID
		if err := tx.NewRaw(`SELECT media_variant_id FROM source_work_variant_identity WHERE work_id IN (?) ORDER BY media_variant_id FOR SHARE`, bun.List(memberWorkIDs)).Scan(ctx, &memberMediaIDs); err != nil {
			return fmt.Errorf("unlink matching: resolve current member identities: %w", err)
		}
		memberSet := make(map[domain.MediaVariantID]bool, len(memberMediaIDs))
		for _, member := range memberMediaIDs {
			memberSet[member] = true
		}
		for _, sourceID := range canonicalIDs {
			if !memberSet[sourceID] {
				return ErrIncomingMatchConflict
			}
		}
		if err := lockIncomingGroupMatchingAuthoritySourceLinks(ctx, tx, canonicalIDs); err != nil {
			return err
		}
		// Validate every target before deleting any association. The transaction
		// would roll back partial deletes too, but doing this as a separate pass
		// makes the all-or-nothing intent explicit and avoids needless writes.
		for _, sourceID := range canonicalIDs {
			var exists, pinned bool
			if err := tx.NewRaw(`SELECT
				EXISTS(SELECT 1 FROM track_source WHERE media_variant_id=? AND decision_method='manual'),
				EXISTS(SELECT 1 FROM track_source source
					JOIN publication_source_hold hold ON hold.receipt_track_source_id=source.id
					WHERE source.media_variant_id=? AND source.decision_method='manual')`, sourceID, sourceID).Scan(ctx, &exists, &pinned); err != nil {
				return fmt.Errorf("unlink matching: inspect source association: %w", err)
			}
			if !exists || pinned {
				return ErrIncomingMatchConflict
			}
			if err := rejectCleanupOwnedSourceVariant(ctx, tx, sourceID); err != nil {
				return fmt.Errorf("unlink matching: %w", err)
			}
		}
		var removed []domain.MediaVariantID
		for _, sourceID := range canonicalIDs {
			if _, err := deleteTrackSources(ctx, tx, `DELETE FROM track_source WHERE media_variant_id=? AND decision_method='manual'`, sourceID); err != nil {
				return fmt.Errorf("unlink matching: remove manual source association: %w", err)
			}
			removed = append(removed, sourceID)
		}
		result = IncomingGroupUnlinkResult{GroupID: groupID, Mode: "manual", AuthorityRevision: authority.Revision + 1, GroupRevision: fence.ActiveRevision, RemovedSourceIDs: removed}
		if _, err := artistSearchWrite(tx, artistSearchGroupChildMutation, `UPDATE incoming_group_matching_authority SET revision=?,updated_at=now() WHERE group_id=? AND revision=? AND mode='manual'`, result.AuthorityRevision, groupID, authority.Revision).Exec(ctx); err != nil {
			return fmt.Errorf("unlink matching: advance authority revision: %w", err)
		}
		if err := notifyIncomingGroups(ctx, tx, false, false, groupID); err != nil {
			return err
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return fmt.Errorf("unlink matching: encode receipt: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO incoming_group_unlink_receipt(request_id,group_id,intent_hash,response) VALUES (?,?,?,?::jsonb)`, requestID, groupID, intentHash, string(encoded)).Exec(ctx); err != nil {
			return fmt.Errorf("unlink matching: write receipt: %w", err)
		}
		return nil
	})
	return result, err
}

// ReturnIncomingGroupMatchingToAutomatic changes authority only. It never
// applies or restores a matching decision; current reconciliation reloads the
// persisted source and provider state after this transaction commits.
func (repository *IncomingMatchCandidateRepository) ReturnIncomingGroupMatchingToAutomatic(
	ctx context.Context, groupID uuid.UUID, expectedGroupRevision string,
	expectedAuthorityRevision int64, requestID uuid.UUID,
) (IncomingGroupReturnAutomaticResult, error) {
	if repository == nil || groupID == uuid.Nil || expectedGroupRevision == "" || expectedAuthorityRevision < 0 || requestID == uuid.Nil {
		return IncomingGroupReturnAutomaticResult{}, errors.New("return automatic matching intent is incomplete")
	}
	intent, err := json.Marshal(struct {
		GroupID           uuid.UUID `json:"group_id"`
		GroupRevision     string    `json:"group_revision"`
		AuthorityRevision int64     `json:"authority_revision"`
	}{groupID, expectedGroupRevision, expectedAuthorityRevision})
	if err != nil {
		return IncomingGroupReturnAutomaticResult{}, err
	}
	hash := sha256.Sum256(intent)
	intentHash := hex.EncodeToString(hash[:])
	var result IncomingGroupReturnAutomaticResult
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("return automatic matching: lock output gate: %w", err)
		}
		if err := lockMatchingGroupSources(ctx, tx, []uuid.UUID{groupID}, true, false); err != nil {
			return fmt.Errorf("return automatic matching: lock source mutations: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("return automatic matching: lock provider configuration: %w", err)
		}
		var saved struct {
			IntentHash string `bun:"intent_hash"`
			Response   []byte `bun:"response"`
		}
		err := tx.NewRaw(`SELECT intent_hash,response FROM incoming_group_return_automatic_receipt WHERE request_id=?`, requestID).Scan(ctx, &saved)
		if err == nil {
			if saved.IntentHash != intentHash {
				return ErrIncomingMatchConflict
			}
			return json.Unmarshal(saved.Response, &result)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("return automatic matching: read receipt: %w", err)
		}
		authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, groupID)
		if err != nil {
			return err
		}
		if authority.Mode != "manual" || authority.Revision != expectedAuthorityRevision {
			return ErrIncomingMatchConflict
		}
		fence, err := readIncomingActiveGroupFence(ctx, tx, groupID, true)
		if err != nil || fence.ActiveRevision != expectedGroupRevision {
			return ErrIncomingMatchConflict
		}
		result = IncomingGroupReturnAutomaticResult{GroupID: groupID, Mode: "automatic", AuthorityRevision: authority.Revision + 1, GroupRevision: fence.ActiveRevision}
		if _, err := artistSearchWrite(tx, artistSearchGroupChildMutation, `UPDATE incoming_group_matching_authority SET mode='automatic',revision=?,updated_at=now() WHERE group_id=? AND mode='manual' AND revision=?`, result.AuthorityRevision, groupID, authority.Revision).Exec(ctx); err != nil {
			return fmt.Errorf("return automatic matching: advance authority revision: %w", err)
		}
		if err := notifyIncomingGroups(ctx, tx, false, false, groupID); err != nil {
			return err
		}
		if _, err := artistSearchWrite(tx, artistSearchGenerationMutation, `UPDATE incoming_matching_generation
			SET review_member_ids='{}' WHERE group_id=?`, groupID).Exec(ctx); err != nil {
			return fmt.Errorf("return automatic matching: clear review remainder: %w", err)
		}
		if err := RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{groupID}); err != nil {
			return fmt.Errorf("return automatic matching: request current reconciliation: %w", err)
		}
		if err := tx.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(ctx, &result.RequestedGeneration); err != nil {
			return fmt.Errorf("return automatic matching: read requested generation: %w", err)
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return fmt.Errorf("return automatic matching: encode receipt: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO incoming_group_return_automatic_receipt(request_id,group_id,intent_hash,response) VALUES (?,?,?,?::jsonb)`, requestID, groupID, intentHash, string(encoded)).Exec(ctx); err != nil {
			return fmt.Errorf("return automatic matching: write receipt: %w", err)
		}
		return nil
	})
	return result, err
}

func lockIncomingGroupMatchingAuthoritySourceLinks(ctx context.Context, tx bun.Tx, ids []domain.MediaVariantID) error {
	if len(ids) == 0 {
		return nil
	}
	var rows []struct {
		ID uuid.UUID `bun:"id"`
	}
	if err := tx.NewRaw(`SELECT id FROM track_source WHERE media_variant_id IN (?) ORDER BY media_variant_id,track_id FOR UPDATE`, bun.List(ids)).Scan(ctx, &rows); err != nil {
		return fmt.Errorf("unlink matching: lock source associations: %w", err)
	}
	return nil
}
