package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// MatchingApplyDiagnostic is an observation, never authority to retry a write.
// The target digest includes the effective captures and media variants; it
// does not prove which sources were selected by another group at apply time.
type MatchingApplyDiagnostic struct {
	Unavailable      string
	Evidence         json.RawMessage
	Members          []uuid.UUID
	Input            CurrentArtistCalculationInput
	RecoveryVersion  int
	TargetChanged    bool
	GraphChanged     bool
	AuthorityChanged bool
	MatchingApplyObservation
}

// ReadMatchingApplyDiagnostics only reopens the exact evaluation referenced
// by each receipt. Never substitute a later decision or historical fallback.
func ReadMatchingApplyDiagnostics(ctx context.Context, db *bun.DB, visit func(MatchingApplyDiagnostic)) error {
	return db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		var requests []struct {
			GroupID            uuid.UUID
			ParentRunID        uuid.UUID
			EvaluationRevision string
			RecoveryVersion    int
		}
		if err := tx.NewRaw(`SELECT q.group_id, q.parent_run_id, q.evaluation_revision,
			COALESCE((SELECT (phase.output->'recovery'->>'version')::int FROM matching_acquisition_phase phase
				WHERE phase.run_id=q.parent_run_id AND phase.phase='artist_recovery'
				ORDER BY phase.revision DESC LIMIT 1),0) AS recovery_version
			FROM matching_apply_request q JOIN matching_apply_receipt r USING(apply_operation_id,group_id)
			WHERE q.parent_run_id IS NOT NULL AND q.schema_version=? AND r.outcome='review_required' ORDER BY q.group_id`, CurrentArtistApplySchemaVersion).
			Scan(ctx, &requests); err != nil {
			return err
		}
		for _, request := range requests {
			header, err := readIncomingMatchEvaluationHeader(ctx, tx, request.GroupID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err != nil || header.TargetRunID != request.ParentRunID || header.EvaluationRevision != request.EvaluationRevision {
				visit(MatchingApplyDiagnostic{Unavailable: "evaluation_replaced"})
				continue
			}
			row, err := observeMatchingApply(ctx, tx, header)
			if err != nil {
				return err
			}
			row.RecoveryVersion = request.RecoveryVersion
			visit(row)
		}
		return nil
	})
}

func observeMatchingApply(ctx context.Context, tx bun.Tx, header IncomingMatchEvaluationHeader) (MatchingApplyDiagnostic, error) {
	row := MatchingApplyDiagnostic{Evidence: header.EvaluationEvidence}
	if err := tx.NewRaw(`SELECT file_member_id FROM incoming_match_evaluation_member WHERE group_id=? ORDER BY file_member_id`,
		header.GroupID).Scan(ctx, &row.Members); err != nil {
		return row, err
	}
	saved := header.CurrentArtistInput
	if header.ResultKind != MatchingArtistCurrentResultKind || saved == nil {
		row.Unavailable = "unsupported_result"
		return row, nil
	}
	decision, _, err := currentAutomaticApplyDecision(header)
	if err != nil {
		row.Unavailable = "not_automatic"
		return row, nil
	}
	authority, err := readIncomingGroupMatchingAuthority(ctx, tx, header.GroupID, false)
	if err != nil {
		return row, err
	}
	if authority.Mode != "automatic" {
		row.Unavailable = "manual_authority"
		return row, nil
	}
	row.AuthorityChanged = authority.Revision != header.MatchingAuthorityRevision
	input, err := readCurrentArtistCalculationInput(ctx, tx, header.GroupID, saved.ReleaseIDs, false)
	switch {
	case errors.Is(err, ErrMatchingCanonicalGraphUnavailable), errors.Is(err, ErrMatchingRecordingCardsUnavailable):
		row.Unavailable = "graph_unavailable"
		return row, nil
	case errors.Is(err, ErrIncomingMatchConflict), errors.Is(err, ErrMatchingTargetNeedsRefresh), errors.Is(err, ErrIncomingMatchingTargetInactive):
		row.Unavailable = "target_unavailable"
		return row, nil
	case err != nil:
		return row, err
	}
	source := input.Projection.Source
	if source.ID != header.ProviderSourceID || source.ProviderID != header.ProviderID ||
		source.ConfigurationIdentity != header.ProviderConfigurationIdentity || source.Endpoint != header.ProviderEndpoint {
		row.Unavailable = "provider_changed"
		return row, nil
	}
	row.Input = input
	row.TargetChanged = input.GroupRevision != header.GroupRevision || input.Witness.ActiveGroupRevision != saved.ActiveGroupRevision ||
		input.Witness.TargetSHA256 != saved.TargetSHA256
	row.GraphChanged = input.Witness.EffectiveGraphSHA256 != saved.EffectiveGraphSHA256
	row.MatchingApplyObservation, err = observeApplyPlan(ctx, tx, input, row.Members, decision)
	return row, err
}
