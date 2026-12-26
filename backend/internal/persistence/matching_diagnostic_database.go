package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

type MatchingDiagnosticDatabaseRow struct {
	Kind       string
	Members    []domain.MediaVariantID
	Evidence   json.RawMessage
	Artist     *CurrentArtistCalculationInput
	Historical bool
}

// ReadMatchingDiagnosticSnapshot reads all baseline decisions and their
// optional artist replay inputs under one read-only database snapshot.
func ReadMatchingDiagnosticSnapshot(ctx context.Context, db *bun.DB, visit func(MatchingDiagnosticDatabaseRow)) error {
	options := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	return db.RunInTx(ctx, options, func(ctx context.Context, tx bun.Tx) error {
		var ok bool
		err := tx.NewRaw(`SELECT current_setting('transaction_read_only') = 'on'
			AND current_setting('transaction_isolation') = 'repeatable read'`).Scan(ctx, &ok)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("matching diagnostics require a read-only repeatable-read transaction")
		}
		var groups []uuid.UUID
		if err := tx.NewRaw(`SELECT group_id FROM incoming_match_evaluation ORDER BY group_id`).Scan(ctx, &groups); err != nil {
			return err
		}
		for _, group := range groups {
			row, err := readMatchingDiagnosticDatabaseRow(ctx, tx, group)
			if err != nil {
				return err
			}
			visit(row)
		}
		// A refused replay can be an ordinary witness mismatch. Still detect
		// any underlying SQL error that aborted the snapshot, even on its last row.
		var snapshotOpen bool
		return tx.NewRaw(`SELECT true`).Scan(ctx, &snapshotOpen)
	})
}

func readMatchingDiagnosticDatabaseRow(ctx context.Context, tx bun.Tx, group uuid.UUID) (MatchingDiagnosticDatabaseRow, error) {
	var row MatchingDiagnosticDatabaseRow
	header, err := readIncomingMatchEvaluationHeader(ctx, tx, group)
	if errors.Is(err, errInvalidMatchingResultKind) {
		// Count an invalid row without discarding the rest of the snapshot.
		return row, nil
	}
	if err != nil {
		return row, err
	}
	row.Kind, row.Evidence = header.ResultKind, header.EvaluationEvidence
	if err := tx.NewRaw(`SELECT file_member_id FROM incoming_match_evaluation_member
		WHERE group_id=? ORDER BY file_member_id`, group).Scan(ctx, &row.Members); err != nil {
		return row, err
	}
	saved := header.CurrentArtistInput
	if row.Kind != MatchingArtistCurrentResultKind || saved == nil || saved.ReleaseIDs == nil || len(row.Members) == 0 {
		return row, nil
	}
	input, err := readCurrentArtistCalculationInput(ctx, tx, uuid.Nil, group, saved.ReleaseIDs, false)
	if err == nil && input.Witness.ActiveGroupRevision == saved.ActiveGroupRevision &&
		artistDiagnosticWitnessMatches(input, header) {
		input.Witness.Recovery = saved.Recovery
		row.Artist = &input
		return row, nil
	}
	// A linked file may be absent from the active target even though its
	// historical locations still resolve to the original analysis. Try that
	// exact saved scope, never just the surviving subset of members.
	input, err = readHistoricalArtistDiagnosticInput(ctx, tx, header, row.Members)
	if err == nil && artistDiagnosticWitnessMatches(input, header) {
		input.Witness.Recovery = saved.Recovery
		row.Artist, row.Historical = &input, true
	}
	return row, ctx.Err()
}

func artistDiagnosticWitnessMatches(input CurrentArtistCalculationInput, header IncomingMatchEvaluationHeader) bool {
	saved, live := header.CurrentArtistInput, input.Witness
	source := input.Projection.Source
	return live.TargetSHA256 == saved.TargetSHA256 && live.EffectiveGraphSHA256 == saved.EffectiveGraphSHA256 &&
		source.ID == header.ProviderSourceID && source.ProviderID == header.ProviderID &&
		source.ConfigurationIdentity == header.ProviderConfigurationIdentity && source.Endpoint == header.ProviderEndpoint
}

func readHistoricalArtistDiagnosticInput(
	ctx context.Context,
	tx bun.Tx,
	header IncomingMatchEvaluationHeader,
	members []domain.MediaVariantID,
) (CurrentArtistCalculationInput, error) {
	input := CurrentArtistCalculationInput{GroupID: header.GroupID}
	saved := header.CurrentArtistInput
	if len(saved.ReleaseIDs) > MatchingReleaseShortlistLimit || !slices.IsSorted(saved.ReleaseIDs) {
		return input, ErrIncomingMatchConflict
	}
	for i, id := range saved.ReleaseIDs {
		if !validCanonicalID(id) || i > 0 && id == saved.ReleaseIDs[i-1] {
			return input, ErrIncomingMatchConflict
		}
	}
	var threshold struct {
		Value string `json:"layout_pair_threshold"`
	}
	if err := json.Unmarshal(header.EvaluationEvidence, &threshold); err != nil {
		return input, err
	}
	var err error
	input.PairThreshold, err = parseMatchingLayoutPairThreshold(threshold.Value)
	if err != nil {
		return input, err
	}
	var locations []IncomingGroupingMemberLocation
	err = tx.NewRaw(`SELECT file_member_id AS variant_id, source_root_id AS root_id, location_id,
		configured_path, inventory_path, relative_path, size_bytes, mtime
		FROM incoming_match_evaluation_location WHERE group_id=?
		ORDER BY file_member_id, source_root_id, relative_path`, input.GroupID).Scan(ctx, &locations)
	if err != nil {
		return input, err
	}
	if len(locations) == 0 {
		return input, ErrIncomingMatchConflict
	}
	locationIDs := make([]uuid.UUID, 0, len(locations))
	for _, location := range locations {
		locationIDs = append(locationIDs, location.LocationID)
	}
	captures, err := loadIncomingGroupingCapturesForLocations(ctx, tx, locationIDs)
	if err != nil {
		return input, err
	}
	if err := loadMatchingIdentification(ctx, tx, captures, false); err != nil {
		return input, err
	}
	work := make(map[uuid.UUID]uuid.UUID, len(captures))
	for _, capture := range captures {
		work[capture.LocationID] = capture.WorkID
	}
	for i := range locations {
		// The evaluation stores locations but not each location's work ID.
		// The target digest also binds the work ID, including on linked files.
		locations[i].WorkID = work[locations[i].LocationID]
	}
	if err := projectArtistTargetCaptures(&input, members, locations, captures); err != nil {
		return input, err
	}
	input.Witness.TargetSHA256, input.ScoringCaptures, err = projectCurrentArtistTarget(input, threshold.Value)
	if err != nil {
		return input, err
	}
	if input.Witness.TargetSHA256 != saved.TargetSHA256 {
		return input, ErrIncomingMatchConflict
	}
	err = readCurrentArtistCalculationGraph(ctx, tx, &input, saved.ReleaseIDs, false)
	return input, err
}
