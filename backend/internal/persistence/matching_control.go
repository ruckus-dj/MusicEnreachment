package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// MatchingControl retains digest multisets only. Snapshot facts include row
// identities, while content uses source bytes and catalogue keys across runs.
type MatchingControl struct {
	facts   map[controlFact]int
	content map[controlFact]int
}

type controlFact struct {
	kind   string
	digest [32]byte
}

// Equal compares files, decisions and applied positions across installations.
func (c MatchingControl) Equal(other MatchingControl) bool {
	return c.content != nil && other.content != nil && maps.Equal(c.content, other.content)
}

// SameSnapshot also detects changes in internal identities and execution state.
func (c MatchingControl) SameSnapshot(other MatchingControl) bool {
	return c.Equal(other) && c.facts != nil && other.facts != nil && maps.Equal(c.facts, other.facts)
}

func (c MatchingControl) inventory(kind string) map[controlFact]int {
	switch kind {
	case "variant", "file_content", "decision_content", "position_content", "catalog_policy":
		return c.content
	default:
		return c.facts
	}
}

// Count is for in-process checks only. Evaluation, acquisition and application
// observations are independent, not a partition of the current groups.
func (c MatchingControl) Count(kind string) int {
	n := 0
	for fact, count := range c.inventory(kind) {
		if fact.kind == kind {
			n += count
		}
	}
	return n
}

// ReadMatchingControl opens a fresh snapshot on every call. Do not retry
// missing inputs, resolve them over HTTP, or substitute a newer evaluation.
func ReadMatchingControl(ctx context.Context, db *bun.DB) (MatchingControl, error) {
	c := MatchingControl{facts: make(map[controlFact]int), content: make(map[controlFact]int)}
	err := db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var ok bool
		if err := tx.NewRaw(`SELECT current_setting('transaction_read_only')='on'
			AND current_setting('transaction_isolation')='repeatable read'`).Scan(ctx, &ok); err != nil {
			return err
		}
		if !ok {
			return errors.New("unsafe matching control transaction")
		}
		for _, q := range controlQueries {
			if err := c.readFacts(ctx, tx, q.kind, q.query); err != nil {
				return err
			}
		}
		return c.readEvaluations(ctx, tx)
	})
	if err != nil {
		return MatchingControl{}, err
	}
	return c, nil
}

// Only fixed projections below are interpolated. Hash the inventory in
// PostgreSQL. Only the evaluation pass needs to hydrate candidate cards.
func (c MatchingControl) readFacts(ctx context.Context, tx bun.Tx, kind, query string) (err error) {
	rows, err := tx.QueryContext(ctx, `SELECT sha256(convert_to(to_jsonb(f)::text,'UTF8')) FROM (`+query+`) f`)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		var digest []byte
		if err := rows.Scan(&digest); err != nil {
			return err
		}
		if len(digest) != 32 {
			return errors.New("invalid matching control digest")
		}
		c.inventory(kind)[controlFact{kind, [32]byte(digest)}]++
	}
	return rows.Err()
}

var controlQueries = []struct{ kind, query string }{
	{"root", `SELECT id,configured_path,inventory_path,processing_mode FROM source_root`},
	{"file", `SELECT id,source_root_id,relative_path,size_bytes,mtime,probe_status,media_variant_id FROM source_location`},
	{"variant", `SELECT source_sha256,size_bytes FROM media_variant`},
	{"probe", `SELECT id,size_bytes,source_sha256,analysis_policy_version,ffprobe_version,ffprobe_json,observed_tags,audio_stream_count FROM media_probe_result`},
	{"work", `SELECT id,location_id,current_location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,invalidated_at FROM source_analysis_work`},
	{"analysis", `SELECT work_id,step,state,success_sha_variant_id,success_probe_result_id,success_metadata_result_id FROM source_analysis_step`},
	{"metadata", `SELECT id,source_sha256,observed_tags,winning_result_id,properties,tag_encoding FROM media_metadata_result`},
	{"work_variant", `SELECT work_id,media_variant_id FROM source_work_variant_identity`},
	{"grouping", `SELECT revision,needs_refresh FROM incoming_grouping_state`},
	{"group", `SELECT id,manual,revision FROM incoming_group`},
	{"authority", `SELECT * FROM incoming_group_matching_authority`},
	{"member", `SELECT * FROM incoming_group_member`},
	// Group membership is a file-version fact. Work and assignments have
	// separate observations, so replacing a worker cannot move a member.
	{"location", `SELECT group_id,variant_id,source_root_id,location_id,configured_path,inventory_path,
		relative_path,size_bytes,mtime FROM incoming_group_member_location`},
	{"generation", `SELECT group_id,high_water,current_run_id,requested_generation,reconciled_generation,committed_current_artist_order FROM incoming_matching_generation`},
	{"target", `SELECT * FROM matching_run_target`},
	{"run", `SELECT id,operation_id,plan_digest,provider_source_id,provider_configuration_identity,state FROM matching_run`},
	{"acquisition", `SELECT run_id,intent_digest,current_phase,revision FROM matching_acquisition`},
	{"phase", `SELECT run_id,revision,phase,input,output,response_provenance FROM matching_acquisition_phase`},
	{"dependency", `SELECT parent_run_id,request_id,cache_key,terminal_outcome,accepted_artist_response FROM matching_provider_dependency`},
	// A failed request can coexist with a usable direct card.
	{"failed_lookup", `SELECT parent_run_id,request_id FROM matching_provider_dependency WHERE terminal_outcome='failed'`},
	{"lookup_issue", `SELECT provider_source_id,configuration_identity,entity_kind,mbid,status,replacement_mbid,generation FROM musicbrainz_lookup_issue`},
	{"search", `SELECT run_id,request_id,stage_index,provider_source_id,configuration_identity,cache_key,payload_sha256,cache_revision FROM matching_fallback_search_receipt`},
	{"fallback", `SELECT * FROM matching_fallback_stage_fact`},
	{"evaluated_member", `SELECT * FROM incoming_match_evaluation_member`},
	{"evaluated_location", `SELECT * FROM incoming_match_evaluation_location`},
	// Include the complete persisted envelope (including layout_pair_threshold),
	// its exact revision, canonical_review_stale, captures and provider fences.
	{"evaluation", `SELECT * FROM incoming_match_evaluation`},
	{"canonical_dependency", `SELECT * FROM incoming_match_canonical_dependency`},

	// Catalogue identities, source-specific full cards, credits and positions.
	{"catalog_policy", `SELECT code,priority,enabled FROM catalog_policy`},
	{"metadata_edition", `SELECT * FROM metadata_edition`},
	{"metadata_edition_track", `SELECT * FROM metadata_edition_track`},
	{"metadata_edition_fresh", `SELECT * FROM metadata_edition_fresh`},
	{"provider", `SELECT id,code FROM provider`},
	{"source", `SELECT id,provider_id,namespace,configuration_identity FROM provider_source`},
	{"card", `SELECT provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,raw_source,complete,authority,content_revision FROM provider_source_entity`},
	{"discography", `SELECT provider_source_id,configuration_identity,artist_mbid,release_mbids,release_hints,content_revision FROM provider_artist_discography`},
	{"artist", `SELECT * FROM provider_artist`},
	{"recording", `SELECT * FROM provider_recording`},
	{"release", `SELECT * FROM provider_release`},
	{"credit", `SELECT * FROM provider_release_artist_credit`},
	{"position", `SELECT * FROM provider_release_track`},
	{"source_credit", `SELECT * FROM provider_source_release_artist_credit`},
	{"source_position", `SELECT * FROM provider_source_release_track`},
	{"artist_binding", `SELECT * FROM provider_local_artist`},
	{"recording_binding", `SELECT * FROM provider_local_recording`},
	{"release_binding", `SELECT * FROM provider_local_release`},
	{"track_binding", `SELECT * FROM provider_local_track`},
	{"local_artist", `SELECT * FROM local_artist`},
	{"local_recording", `SELECT * FROM local_recording`},
	{"local_release", `SELECT * FROM local_release`},
	{"local_track", `SELECT * FROM local_track`},
	{"recording_artist", `SELECT * FROM recording_artist`},
	{"release_artist", `SELECT * FROM release_artist`},
	{"track_artist", `SELECT * FROM track_artist`},
	{"medium", `SELECT * FROM release_medium`},
	{"local_position", `SELECT * FROM release_track`},

	// Keep receipts even if the request or the current evaluation has gone.
	{"apply_request", `SELECT q.*,CASE WHEN o.id IS NULL AND c.operation_id IS NOT NULL THEN 'succeeded' ELSE o.state END AS state
		FROM matching_apply_request q LEFT JOIN operation o ON o.id=q.apply_operation_id
		LEFT JOIN operation_completion_receipt c ON c.operation_id=q.apply_operation_id AND c.kind='matching_apply_v1'`},
	{"apply_receipt", `SELECT * FROM matching_apply_receipt`},
	{"applied", `SELECT apply_operation_id,group_id FROM matching_apply_receipt WHERE outcome='applied'`},
	{"write_rejected", `SELECT apply_operation_id,group_id FROM matching_apply_receipt WHERE outcome IN ('review_required','stale')
		UNION ALL SELECT q.apply_operation_id,q.group_id FROM matching_apply_request q JOIN operation o ON o.id=q.apply_operation_id
		WHERE o.state='failed' AND NOT EXISTS (SELECT FROM matching_apply_receipt r WHERE r.apply_operation_id=q.apply_operation_id)`},
	{"local_apply", `SELECT * FROM local_matching_receipt`},
	{"manual_apply", `SELECT * FROM manual_matching_receipt`},
	{"unlink", `SELECT * FROM incoming_group_unlink_receipt`},
	{"return_automatic", `SELECT * FROM incoming_group_return_automatic_receipt`},
	{"assignment", `SELECT * FROM track_source`},
	{"visibility", `SELECT * FROM track_source_visibility`},
	{"position_authority", `SELECT position_id,mode,revision,publication_epoch,publication_generation,source_location_id,media_variant_id FROM position_source_authority`},
	{"local_recheck", `SELECT id,local_apply_operation_id,state,incumbent_snapshot,publication_progress FROM matching_local_recheck`},
	{"recheck_source", `SELECT * FROM matching_local_recheck_source`},
	{"recheck_publication", `SELECT * FROM matching_local_recheck_publication`},
	{"publication_outcome", `SELECT * FROM automatic_publication_outcome`},
	{"publication_attempt", `SELECT a.operation_id,a.position_id,a.epoch,a.expected_generation,a.candidate_generation,a.intent_kind,a.phase,o.state
		FROM track_publication_attempt a LEFT JOIN operation o ON o.id=a.operation_id`},
	{"publication_receipt", `SELECT * FROM publication_result_receipt`},
	{"publication", `SELECT * FROM track_publication`},

	{"file_content", `SELECT r.configured_path,l.relative_path,l.size_bytes,l.media_variant_id
		FROM source_location l JOIN source_root r ON r.id=l.source_root_id`},
	{"decision_content", `SELECT p.code,e.canonical_review_stale,d->>'outcome' AS outcome,
		d->'selected_release'->>'provider_release_key' AS edition,
		ARRAY(SELECT m.file_member_id FROM incoming_match_evaluation_member m
			WHERE m.group_id=e.group_id ORDER BY m.file_member_id) AS members,
		ARRAY(SELECT jsonb_build_array(a->>'file_member_id',a->'medium',a->'position')
			FROM jsonb_array_elements(CASE WHEN jsonb_typeof(d->'assignments')='array'
				THEN d->'assignments' ELSE '[]'::jsonb END) a ORDER BY 1) AS assignments
		FROM incoming_match_evaluation e JOIN provider p ON p.id=e.provider_id
		CROSS JOIN LATERAL (SELECT e.evaluation_evidence->'evaluation_decision' AS d) decision`},

	// Compare applied content independently of regenerated row IDs. Keep the
	// accepted observation tied to its publication even after cache replacement.
	{"position_content", `SELECT r.title AS album,t.title AS track,rec.title AS recording,
		rt.medium,rt.position,rt.displayed_number,ts.media_variant_id,ts.selected,ts.compatible,
		ARRAY(SELECT jsonb_build_array(p.code,b.binding_provider_key,e.position_id IS NOT NULL,e.pinned,e.admitted)
			FROM provider_local_release b JOIN provider p ON p.id=b.provider_id
			LEFT JOIN metadata_edition e ON e.release_id=b.local_release_id AND e.provider_id=b.provider_id
				AND e.provider_release_id=b.provider_release_id AND (e.position_id IS NULL OR e.position_id=rt.id)
			WHERE b.local_release_id=rt.release_id
			ORDER BY p.code,b.binding_provider_key,e.position_id IS NOT NULL) AS editions,
		ARRAY(SELECT jsonb_build_array(p.code,pr.provider_key,e.position_id IS NOT NULL,e.pinned,e.admitted,pt.medium,pt.position)
			FROM metadata_edition e JOIN provider p ON p.id=e.provider_id
			JOIN provider_release pr ON pr.id=e.provider_release_id
			LEFT JOIN metadata_edition_track m ON m.decision_id=e.decision_id AND m.position_id=rt.id
			LEFT JOIN provider_release_track pt ON pt.id=m.provider_track_id
			WHERE e.release_id=rt.release_id AND (e.position_id IS NULL OR e.position_id=rt.id)
			ORDER BY e.position_id IS NOT NULL) AS accepted_editions,
		ARRAY(SELECT jsonb_build_array(p.code,b.binding_provider_key)
			FROM provider_local_recording b JOIN provider p ON p.id=b.provider_id
			WHERE b.local_recording_id=rt.recording_id ORDER BY p.code,b.binding_provider_key) AS recordings,
		pub.relative_path,pub.source_sha256,probe.ffprobe_json,probe.observed_tags,probe.audio_stream_count
		FROM release_track rt JOIN local_release r ON r.id=rt.release_id
		JOIN local_track t ON t.id=rt.track_id LEFT JOIN local_recording rec ON rec.id=rt.recording_id
		LEFT JOIN track_source ts ON ts.track_id=rt.track_id
		LEFT JOIN track_publication pub ON pub.position_id=rt.id
		LEFT JOIN media_probe_result probe ON probe.id=pub.source_probe_result_id AND probe.source_sha256=pub.source_sha256`},
}

type controlEvaluation struct {
	GroupID          uuid.UUID
	ProviderID       uuid.UUID
	ProviderSourceID uuid.UUID
	ResultKind       string
	Outcome          string
	Evidence         json.RawMessage
	Artist           *CurrentArtistInputV1   `bun:"artist,type:jsonb"`
	Fallback         *CurrentFallbackInputV1 `bun:"fallback,type:jsonb"`
}

func (c MatchingControl) readEvaluations(ctx context.Context, tx bun.Tx) error {
	var evaluations []controlEvaluation
	if err := tx.NewRaw(`SELECT group_id,provider_id,provider_source_id,result_kind,
		evaluation_evidence->'evaluation_decision'->>'outcome' AS outcome,
		current_artist_input AS artist,current_fallback_input AS fallback,
		CASE WHEN current_fallback_input->>'selected_stage_index' IS NOT NULL THEN evaluation_evidence END AS evidence
		FROM incoming_match_evaluation`).Scan(ctx, &evaluations); err != nil {
		return err
	}
	// Every decision in the comparison must also have a disposition.
	if len(evaluations) != c.Count("evaluation") {
		return errors.New("incomplete matching control evaluation inventory")
	}
	for _, e := range evaluations {
		kind, err := e.classify(ctx, tx)
		if err != nil {
			return err
		}
		c.facts[controlFact{kind, sha256.Sum256(e.GroupID[:])}]++
	}
	return nil
}

func (e controlEvaluation) classify(ctx context.Context, tx bun.Tx) (string, error) {
	var keys []string
	switch e.ResultKind {
	case MatchingProviderFencedResultKind:
		// Provider fences do not establish the complete candidate inventory.
		return "unknown", nil
	case MatchingArtistCurrentResultKind:
		if e.Artist == nil || !validMatchingReleaseIDs(e.Artist.ReleaseIDs) {
			return "unknown", nil
		}
		keys = slices.Clone(e.Artist.ReleaseIDs)
	case MatchingFallbackCurrentResultKind:
		f := e.Fallback
		if f == nil || f.ScoredStages == nil || (e.Outcome == "unique") != (f.SelectedStageIndex != nil) {
			return "unknown", nil
		}
		if f.Completion == "no_query" && len(f.ScoredStages) == 0 && f.TerminalInventory == nil && f.SelectedStageIndex == nil {
			return "no_query", nil
		}
		if len(f.ScoredStages) == 0 {
			return "unknown", nil
		}
		for i, stage := range f.ScoredStages {
			if !validMatchingReleaseIDs(stage.RankedReleaseIDs) || i > 0 && f.ScoredStages[i-1].StageIndex >= stage.StageIndex {
				return "unknown", nil
			}
			keys = append(keys, stage.RankedReleaseIDs...)
		}
		// The selected release must first occur in the claimed scored stage.
		if f.SelectedStageIndex != nil {
			if _, err := currentFallbackScope(IncomingMatchEvaluationHeader{
				GroupID: e.GroupID, ResultKind: e.ResultKind, CurrentFallbackInput: f, EvaluationEvidence: e.Evidence,
			}); err != nil {
				return "unknown", nil
			}
		}
		switch f.Completion {
		case "exhausted":
			inventory := f.TerminalInventory
			if inventory == nil || !validMatchingReleaseIDs(inventory.ReleaseIDs) || inventory.StageIndex != f.ScoredStages[len(f.ScoredStages)-1].StageIndex {
				return "unknown", nil
			}
			keys = append(keys, inventory.ReleaseIDs...)
		default:
			return "unknown", nil
		}
	default:
		return "", errInvalidMatchingResultKind
	}
	if len(keys) == 0 {
		return "no_candidate", nil
	}
	slices.Sort(keys)
	source := ProviderSource{ID: e.ProviderSourceID, ProviderID: e.ProviderID}
	_, err := readCurrentArtistMatchingProjection(ctx, tx, source, slices.Compact(keys))
	switch {
	case errors.Is(err, ErrMatchingCanonicalGraphUnavailable), errors.Is(err, ErrMatchingRecordingCardsUnavailable):
		return "incomplete", nil
	case err != nil:
		return "", err
	case e.Outcome == "unique":
		return "selected", nil
	case e.Outcome == "infeasible" || e.Outcome == "tie" || e.Outcome == "review":
		return "score_rejected", nil
	default:
		return "unknown", nil
	}
}
