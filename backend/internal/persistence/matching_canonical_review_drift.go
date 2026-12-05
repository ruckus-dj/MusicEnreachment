package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

// MatchingCanonicalReviewDrift identifies the exact review and authority seen by the scanner.
type MatchingCanonicalReviewDrift struct {
	GroupID            uuid.UUID `bun:"group_id"`
	EvaluationRevision string    `bun:"evaluation_revision"`
	AuthorityMode      string    `bun:"authority_mode"`
	AuthorityRevision  int64     `bun:"authority_revision"`
}

// matchingCanonicalDriftPredicate compares only indexed exact dependencies. A missing
// canonical row is a NULL revision, not an empty dependency set.
const matchingCanonicalDriftPredicate = `EXISTS (
 SELECT 1 FROM incoming_match_canonical_dependency d
 LEFT JOIN provider_source s ON s.id=d.provider_source_id AND s.configuration_identity=d.configuration_identity
 LEFT JOIN provider p ON p.id=s.provider_id AND p.code='musicbrainz'
 LEFT JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=d.configuration_identity
 LEFT JOIN provider_source_entity e ON d.entity_kind<>'artist_discography' AND e.provider_source_id=d.provider_source_id AND e.entity_kind=d.entity_kind AND e.provider_key=d.provider_key AND e.content_revision>0
 LEFT JOIN provider_artist_discography disc ON d.entity_kind='artist_discography' AND disc.provider_source_id=d.provider_source_id AND disc.configuration_identity=d.configuration_identity AND disc.artist_mbid=CASE WHEN d.entity_kind='artist_discography' AND d.provider_key ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN d.provider_key::uuid END AND disc.content_revision>0 AND disc.release_mbids IS NOT NULL AND disc.release_hints IS NOT NULL AND disc.last_verified_at IS NOT NULL
 WHERE d.group_id=h.group_id AND d.evaluation_revision=h.evaluation_revision
  AND (p.id IS NULL OR a.setting_name IS NULL OR EXISTS (SELECT 1 FROM musicbrainz_accepted_alias alias WHERE alias.provider_id=p.id AND alias.entity_kind=CASE WHEN d.entity_kind='artist_discography' THEN 'artist' ELSE d.entity_kind END AND alias.old_mbid::text=d.provider_key)
		OR (d.entity_kind='release' AND EXISTS (SELECT 1 ` + musicBrainzRetiredReleaseFrom + `
			AND previous.provider_id=p.id AND previous.provider_key=d.provider_key))
		OR (d.entity_kind='artist_discography' AND d.provider_key !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$') OR d.observed_revision IS DISTINCT FROM CASE WHEN d.entity_kind='artist_discography' THEN disc.content_revision ELSE e.content_revision END)
)`

// Threshold drift is meaningful only for recognizable automatic layouts with a
// complete baseline. A replacement fallback marker takes precedence over its
// original frozen intent; a malformed marker must not fall back to that intent.
const matchingCanonicalThresholdDriftPredicate = `EXISTS (
 SELECT 1 FROM (
   SELECT CASE
     WHEN h.frozen_authority_version IS NULL THEN COALESCE(
       CASE WHEN jsonb_typeof(h.evaluation_evidence->'layout_pair_threshold')='string'
         THEN h.evaluation_evidence->>'layout_pair_threshold' END,
       (SELECT acquisition.intent->'layout_target'->>'pair_threshold'
        FROM matching_acquisition acquisition JOIN matching_run run ON run.id=acquisition.run_id
        WHERE acquisition.run_id=h.target_run_id AND acquisition.intent_version=2
          AND run.immutable_plan->>'intent'='automatic_artist_acquisition'))
     WHEN jsonb_exists(h.evaluation_evidence, 'canonical_fallback_review') THEN
       CASE WHEN jsonb_typeof(h.evaluation_evidence->'canonical_fallback_review')='object'
          AND h.evaluation_evidence->'canonical_fallback_review'->>'version'='1'
          AND jsonb_typeof(h.evaluation_evidence->'canonical_fallback_review'->'pair_threshold')='string'
         THEN h.evaluation_evidence->'canonical_fallback_review'->>'pair_threshold' END
     ELSE h.evaluation_evidence->'frozen_publication'->'authority'->'intent'->'layout_target'->>'pair_threshold'
   END AS baseline,
   COALESCE((SELECT setting_value FROM app_setting WHERE setting_name=?), ?) AS current_threshold
 ) thresholds
 WHERE h.matching_authority_mode='automatic' AND COALESCE(a.mode,'automatic')='automatic'
 AND CASE WHEN length(thresholds.baseline)<=1024 AND length(trim(thresholds.current_threshold))<=1024
   AND thresholds.baseline ~ '^[0-9]+(\.[0-9]+){0,1}$'
   AND trim(thresholds.current_threshold) ~ '^[0-9]+(\.[0-9]+){0,1}$'
   THEN thresholds.baseline::numeric BETWEEN 0 AND 1
     AND trim(thresholds.current_threshold)::numeric BETWEEN 0 AND 1
     AND thresholds.baseline::numeric <> trim(thresholds.current_threshold)::numeric
   ELSE false END
)`

// ListMatchingCanonicalReviewDrift returns a bounded page after the exclusive
// group cursor. Start (and wrap after an empty page) with uuid.Nil.
func (repository *IncomingMatchCandidateRepository) ListMatchingCanonicalReviewDrift(ctx context.Context, after uuid.UUID, limit int) ([]MatchingCanonicalReviewDrift, error) {
	if limit <= 0 {
		return []MatchingCanonicalReviewDrift{}, nil
	}
	var result []MatchingCanonicalReviewDrift
	err := repository.db.NewRaw(`SELECT DISTINCT h.group_id,h.evaluation_revision,COALESCE(a.mode,'automatic') AS authority_mode,COALESCE(a.revision,0) AS authority_revision
 FROM incoming_match_evaluation h JOIN incoming_group g ON g.id=h.group_id
 LEFT JOIN incoming_group_matching_authority a ON a.group_id=h.group_id
 JOIN LATERAL (
   SELECT count(*) FILTER (WHERE m.ready) AS ready_count,
          count(*) FILTER (WHERE m.ready AND NOT m.linked) AS active_count,
          string_agg(replace(m.variant_id::text,'-',''),'' ORDER BY m.variant_id)
             FILTER (WHERE m.ready AND NOT m.linked) AS active_ids
   FROM (SELECT member.variant_id,member.ready,EXISTS (
      SELECT 1 FROM incoming_group_member_location loc
      JOIN source_work_variant_identity identity ON identity.work_id=loc.work_id
      JOIN track_source link ON link.media_variant_id=identity.media_variant_id
      WHERE loc.group_id=member.group_id AND loc.variant_id=member.variant_id
   ) AS linked FROM incoming_group_member member WHERE member.group_id=h.group_id) m
 ) activity ON activity.active_count>0
 WHERE h.group_id>? AND h.canonical_dependencies IS NOT NULL AND NOT h.canonical_review_stale
 AND h.group_revision=CASE WHEN h.matching_authority_mode='manual_review' AND h.frozen_authority_version IS NULL AND activity.ready_count<>activity.active_count
   THEN encode(sha256(convert_to('melo:incoming-active:v1','UTF8') || decode('00','hex') || convert_to(g.revision,'UTF8') || decode('00','hex') || decode(activity.active_ids,'hex')),'hex')
   ELSE g.revision END
 AND NOT EXISTS (
   (SELECT member.variant_id FROM incoming_group_member member
    WHERE member.group_id=h.group_id AND member.ready AND NOT EXISTS (
      SELECT 1 FROM incoming_group_member_location loc
      JOIN source_work_variant_identity identity ON identity.work_id=loc.work_id
      JOIN track_source link ON link.media_variant_id=identity.media_variant_id
      WHERE loc.group_id=member.group_id AND loc.variant_id=member.variant_id)
    EXCEPT SELECT em.file_member_id FROM incoming_match_evaluation_member em WHERE em.group_id=h.group_id)
   UNION ALL
   (SELECT em.file_member_id FROM incoming_match_evaluation_member em WHERE em.group_id=h.group_id
    EXCEPT SELECT member.variant_id FROM incoming_group_member member
    WHERE member.group_id=h.group_id AND member.ready AND NOT EXISTS (
      SELECT 1 FROM incoming_group_member_location loc
      JOIN source_work_variant_identity identity ON identity.work_id=loc.work_id
      JOIN track_source link ON link.media_variant_id=identity.media_variant_id
      WHERE loc.group_id=member.group_id AND loc.variant_id=member.variant_id))
 )
 AND (`+matchingCanonicalDriftPredicate+` OR `+matchingCanonicalThresholdDriftPredicate+`)
 ORDER BY h.group_id,h.evaluation_revision LIMIT ?`, after, appsettings.MatchingPairThresholdKey,
		strconv.FormatFloat(*appsettings.DefaultRuntimeSettingsExpected().MatchingPairThreshold, 'f', -1, 64), limit).Scan(ctx, &result)
	if err != nil {
		return nil, fmt.Errorf("list matching canonical review drift: %w", err)
	}
	return result, nil
}

// MarkMatchingCanonicalReviewStale marks only the review metadata, after checking
// that the review, membership and authority still match the scanner's witness.
func (repository *IncomingMatchCandidateRepository) MarkMatchingCanonicalReviewStale(ctx context.Context, candidate MatchingCanonicalReviewDrift) (bool, error) {
	if candidate.GroupID == uuid.Nil || candidate.EvaluationRevision == "" {
		return false, nil
	}
	marked := false
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return err
		}
		if err := lockCurrentIncomingSourceRows(ctx, tx); err != nil {
			return err
		}
		fence, err := readIncomingActiveGroupFence(ctx, tx, candidate.GroupID, true)
		if errors.Is(err, ErrIncomingMatchConflict) {
			return nil
		}
		if err != nil {
			return err
		}
		authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, candidate.GroupID)
		if err != nil {
			return err
		}
		if authority.Mode != candidate.AuthorityMode || authority.Revision != candidate.AuthorityRevision {
			return nil
		}
		var before []byte
		err = tx.NewRaw(`SELECT canonical_dependencies FROM incoming_match_evaluation WHERE group_id=? AND evaluation_revision=? AND NOT canonical_review_stale`, candidate.GroupID, candidate.EvaluationRevision).Scan(ctx, &before)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read matching canonical witness: %w", err)
		}
		var deps MatchingCanonicalDependencies
		// Invalid or legacy witnesses are not proof of a canonical mismatch.
		if json.Unmarshal(before, &deps) != nil || !canonicalDependenciesValid(deps) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock matching canonical configuration: %w", err)
		}
		// Provider writes take either an exclusive or shared lock on this row.
		// Exclusive locking also fences insertion of previously absent keys.
		var sourceID uuid.UUID
		err = tx.NewRaw(`SELECT id FROM provider_source WHERE id=? FOR UPDATE`, deps.Scope.ProviderSourceID).Scan(ctx, &sourceID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("lock matching canonical source: %w", err)
		}
		if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "incoming-match-evaluation:"+candidate.GroupID.String()); err != nil {
			return fmt.Errorf("lock matching evaluation: %w", err)
		}
		var header IncomingMatchEvaluationHeader
		var after []byte
		err = tx.NewRaw(`SELECT group_id,evaluation_revision,group_revision,matching_authority_mode,frozen_authority_version,canonical_dependencies FROM incoming_match_evaluation WHERE group_id=? FOR UPDATE`, candidate.GroupID).Scan(ctx, &header.GroupID, &header.EvaluationRevision, &header.GroupRevision, &header.MatchingAuthorityMode, &header.FrozenAuthorityVersion, &after)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read matching review: %w", err)
		}
		if header.EvaluationRevision != candidate.EvaluationRevision || !bytes.Equal(before, after) {
			return nil
		}
		current, err := incomingEvaluationMatchesActiveMembers(ctx, tx, header, fence)
		if err != nil {
			return err
		}
		if !current {
			return nil
		}
		for _, ref := range deps.Entities {
			var revision sql.NullInt64
			err := tx.NewRaw(`SELECT content_revision FROM provider_source_entity WHERE provider_source_id=? AND entity_kind=? AND provider_key=? FOR SHARE`, deps.Scope.ProviderSourceID, ref.Kind, ref.MBID).Scan(ctx, &revision)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("lock matching canonical entity: %w", err)
			}
		}
		for _, ref := range deps.Discographies {
			var revision sql.NullInt64
			err := tx.NewRaw(`SELECT content_revision FROM provider_artist_discography WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? FOR SHARE`, deps.Scope.ProviderSourceID, deps.Scope.ConfigurationIdentity, ref.ArtistMBID).Scan(ctx, &revision)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("lock matching canonical discography: %w", err)
			}
		}
		// The validator uses deterministic dependency order and distinguishes
		// real stale data from infrastructure failures.
		err = validateMatchingCanonicalDependenciesTx(ctx, tx, deps)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
			return err
		}
		result, err := tx.NewRaw(`UPDATE incoming_match_evaluation h SET canonical_review_stale=true WHERE h.group_id=? AND h.evaluation_revision=? AND h.canonical_dependencies IS NOT NULL AND NOT h.canonical_review_stale AND `+matchingCanonicalDriftPredicate, candidate.GroupID, candidate.EvaluationRevision).Exec(ctx)
		if err != nil {
			return fmt.Errorf("mark matching canonical review stale: %w", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count stale matching reviews: %w", err)
		}
		marked = n == 1
		return nil
	})
	return marked, err
}
