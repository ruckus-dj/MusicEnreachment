package main

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type captureEvaluation struct {
	GroupID   string            `bun:"group_id"`
	Revision  string            `bun:"evaluation_revision"`
	Policy    string            `bun:"policy_version"`
	RunID     string            `bun:"target_run_id"`
	Kind      string            `bun:"result_kind"`
	Threshold string            `bun:"layout_pair_threshold"`
	Hashes    map[string]string `bun:"hashes"`
	Decision  string            `bun:"decision"`
	Artist    []string          `bun:"artist"`
	Fallback  []struct {
		Index *int     `json:"stage_index"`
		IDs   []string `json:"ranked_release_ids"`
	} `bun:"fallback"`
	Selected   *int   `bun:"selected"`
	Completion string `bun:"completion"`
}

func readCapture(dsn string, groups []string) (evaluations []captureEvaluation, err error) {
	// Neither driver errors nor panics may expose connection or capture data.
	defer func() {
		if recover() != nil || err != nil {
			evaluations = nil
			err = errors.New("failed to read matching capture")
		}
	}()
	if len(groups) == 0 {
		return nil, nil
	}
	ids := make([]uuid.UUID, len(groups))
	for i, group := range groups {
		ids[i], err = uuid.Parse(group)
		if err != nil {
			return nil, err
		}
	}

	db := openReplayDatabase(dsn)
	defer func() { _ = db.Close() }()

	options := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	err = db.RunInTx(context.Background(), options, func(ctx context.Context, tx bun.Tx) error {
		var safe bool
		if err := tx.NewRaw("SELECT current_setting('transaction_read_only') = 'on' AND current_setting('transaction_isolation') = 'repeatable read'").Scan(ctx, &safe); err != nil || !safe {
			return errors.New("unsafe snapshot")
		}
		return tx.NewRaw(`
			SELECT e.group_id::text AS group_id,
			       COALESCE(e.evaluation_revision, '') AS evaluation_revision,
			       e.policy_version,
			       COALESCE(e.target_run_id::text, '') AS target_run_id,
			       e.result_kind,
			       COALESCE(e.evaluation_evidence->>'layout_pair_threshold', '') AS layout_pair_threshold,
			       (SELECT jsonb_object_agg(m.file_member_id, encode(m.source_sha256, 'hex'))
			        FROM public.incoming_match_evaluation_member m WHERE m.group_id=e.group_id) AS hashes,
			       e.evaluation_evidence->>'evaluation_decision' AS decision,
			       e.current_artist_input->'release_ids' AS artist,
			       (SELECT jsonb_agg(jsonb_build_object('stage_index', stage->'stage_index',
			                  'ranked_release_ids', stage->'ranked_release_ids') ORDER BY ord)
			        FROM jsonb_array_elements(e.current_fallback_input->'scored_stages') WITH ORDINALITY AS stages(stage,ord)) AS fallback,
			       e.current_fallback_input->>'selected_stage_index' AS selected,
			       e.current_fallback_input->>'completion' AS completion
			FROM public.incoming_match_evaluation AS e
			WHERE e.group_id IN (?)`, bun.List(ids)).Scan(ctx, &evaluations)
	})
	return evaluations, err
}
