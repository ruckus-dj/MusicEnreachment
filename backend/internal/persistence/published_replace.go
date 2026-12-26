package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// Older outstanding confirmations contain only the last command.
const albumReceiptSQL = `CASE WHEN matching_review_receipt IS JSON OBJECT THEN matching_review_receipt::jsonb
	ELSE jsonb_build_object('last',matching_review_receipt) END`

func publishedTargets(positions map[uuid.UUID]domain.MediaVariantID, pairs []MatchingLayoutDecisionAssignment) (map[uuid.UUID]uuid.UUID, []uuid.UUID) {
	selected := make(map[domain.MediaVariantID]uuid.UUID)
	for _, pair := range pairs {
		selected[pair.FileMemberID] = pair.ProviderTrackID
	}
	tracks := make(map[uuid.UUID]uuid.UUID)
	counts := make(map[uuid.UUID]int)
	for position, source := range positions {
		tracks[position] = selected[source]
		counts[tracks[position]]++
	}
	var lost []uuid.UUID
	for position, target := range tracks {
		if target == uuid.Nil || counts[target] != 1 {
			lost = append(lost, position)
		}
	}
	return tracks, lost
}

func replacePublishedEdition(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, album PublishedAlbum, target uuid.UUID, pairs []MatchingLayoutDecisionAssignment) error {
	// Only the review created by this proposal can be withdrawn. A later
	// structural refresh gets its own id, even if it retained the proposal.
	var candidates []uuid.UUID
	for _, row := range album.Snapshot.Releases {
		if row.ProviderKey != album.CurrentKey {
			candidates = append(candidates, row.ID)
		}
	}
	var active, own bool
	if err := tx.NewRaw(`SELECT `+activeAlbumReviewSQL+`,
		COALESCE(album.matching_review->>'reason'='replacement_blocked'
			AND album.matching_review->>'id'=album.matching_review#>>'{proposal,review_id}'
			AND album.matching_review#>>'{proposal,provider_source_id}'=?::text
			AND (album.matching_review#>>'{proposal,provider_release_id}')::uuid IN (?),false)
		FROM local_release album WHERE id=?`, album.Snapshot.Source.ID, bun.List(candidates), releaseID).Scan(ctx, &active, &own); err != nil {
		return err
	}
	if target == uuid.Nil {
		if !active || !own {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE local_release SET matching_review=NULL WHERE id=?`, releaseID); err != nil {
			return err
		}
		return reconcileConfirmedAlbum(ctx, tx, releaseID)
	}
	tracks, blocked := publishedTargets(album.Positions, pairs)
	// A compilation may arrive from both the artist and the release group.
	// Identify the proposal by the two actual editions, not the surrounding list.
	var currentRevision, candidateRevision []MatchingCanonicalEntityRef
	for _, row := range album.Snapshot.Releases {
		if row.ProviderKey == album.CurrentKey {
			currentRevision = publishedEditionRefs(album.Snapshot, row)
		} else if row.ID == target {
			candidateRevision = publishedEditionRefs(album.Snapshot, row)
		}
	}
	if len(currentRevision) == 0 || len(candidateRevision) == 0 {
		return ErrIncomingMatchConflict
	}
	// Share confirmations across lists only while the same inputs are current.
	var authority string
	if err := tx.NewRaw(`SELECT jsonb_build_array(n.output_epoch,a.metadata_revision,
		(SELECT jsonb_agg(to_jsonb(policy) ORDER BY policy.code) FROM (`+catalogPoliciesSQL+`) policy),
		(SELECT jsonb_agg(to_jsonb(e) ORDER BY e.position_id) FROM metadata_edition e WHERE e.release_id=a.id),
		jsonb_agg(jsonb_build_array(r.id,p.generation,r.metadata_revision,r.track_id,t.metadata_revision,r.recording_id,c.metadata_revision,
			s.revision,b.method,bt.method,bc.method,
			(SELECT jsonb_agg(jsonb_build_array(ts.id,ts.decision_method,ts.source_metadata_result_id) ORDER BY ts.id)
				FROM track_source ts WHERE ts.track_id=r.track_id AND ts.selected)) ORDER BY r.id))::text
		FROM local_release a JOIN release_track r ON r.release_id=a.id JOIN local_track t ON t.id=r.track_id
		JOIN track_publication p ON p.position_id=r.id JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
		LEFT JOIN local_recording c ON c.id=r.recording_id
		LEFT JOIN position_source_authority s ON s.position_id=r.id
		LEFT JOIN provider_local_release b ON b.local_release_id=a.id AND b.provider_id=?
		LEFT JOIN provider_local_track bt ON bt.local_track_id=t.id AND bt.provider_id=b.provider_id
		LEFT JOIN provider_local_recording bc ON bc.local_recording_id=c.id AND bc.provider_id=b.provider_id
		WHERE a.id=? GROUP BY a.id,n.output_epoch`, album.Snapshot.Source.ProviderID, releaseID).Scan(ctx, &authority); err != nil {
		return err
	}
	analyses := publishedAnalyses(album.Captures)
	raw, err := json.Marshal([]any{album.Snapshot.Source.ID, album.CurrentKey, currentRevision, album.Positions, album.Threshold, analyses, authority})
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	scope := hex.EncodeToString(digest[:])
	raw, err = json.Marshal([]any{scope, target, candidateRevision, tracks})
	if err != nil {
		return err
	}
	digest = sha256.Sum256(raw)
	key := hex.EncodeToString(digest[:])
	var confirmed, same bool
	if err := tx.NewRaw(`SELECT COALESCE((`+albumReceiptSQL+`)->'confirmed'->>(?::text)=?,false),
		COALESCE(matching_review#>>'{proposal,decision_key}'=?,false)
		FROM local_release WHERE id=?`, target, key, key, releaseID).Scan(ctx, &confirmed, &same); err != nil {
		return err
	}
	if active && same {
		return nil
	}
	if active && own {
		if _, err := tx.ExecContext(ctx, `UPDATE local_release SET matching_review=NULL WHERE id=?`, releaseID); err != nil {
			return err
		}
		if confirmed {
			return reconcileConfirmedAlbum(ctx, tx, releaseID)
		}
	}
	if confirmed {
		return nil
	}
	if active && !own {
		return ErrIncomingMatchConflict
	}
	if len(blocked) == 0 {
		// Roll back even the first changed binding if the last one conflicts.
		err = tx.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := guardMatchingAlbumAuthority(ctx, tx, []uuid.UUID{releaseID}); err != nil {
				return err
			}
			if err := tx.NewRaw(`SELECT r.id `+albumSnapshotFromSQL+`
				WHERE r.release_id=? AND `+matchingManualMetadataSQL, releaseID).Scan(ctx, &blocked); err != nil {
				return err
			}
			if len(blocked) > 0 {
				return ErrMatchingAlbumReview
			}
			if err := movePublishedEdition(ctx, tx, releaseID, album, target, tracks); err != nil {
				return err
			}
			return reconcileConfirmedAlbum(ctx, tx, releaseID)
		})
		if !errors.Is(err, ErrMatchingAlbumReview) {
			return err
		}
	}
	if err := recordAlbumReview(ctx, tx, releaseID, "replacement_blocked", blocked...); err != nil {
		return err
	}
	assignments, err := json.Marshal(pairs)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE local_release SET matching_review=matching_review ||
		jsonb_build_object('proposal',jsonb_build_object('provider_source_id',?::uuid,'provider_release_id',?::uuid,
			'review_id',matching_review->>'id','assignments',?::jsonb,'scope',?::text,'decision_key',?::text)) WHERE id=?`, album.Snapshot.Source.ID, target, string(assignments), scope, key, releaseID)
	return err
}

func publishedAnalyses(captures []IncomingGroupingCapture) map[string]any {
	analyses := make(map[string]any)
	for _, capture := range captures {
		analyses[capture.VariantID.String()] = []any{capture.CaptureAnalysisID, capture.MetadataWinner, capture.ProbeWinner,
			capture.FingerprintWinner, capture.AcoustIDScores, capture.TagEncoding}
	}
	return analyses
}

// Exclude other candidates in the list. An artist and a group can deliver
// the same proposal alongside different unrelated releases.
func publishedEditionRefs(snapshot ProviderMatchingSnapshot, release catalogdb.MatchingRelease) []MatchingCanonicalEntityRef {
	keys := map[MatchingCanonicalKey]bool{}
	for _, track := range release.Tracks {
		keys[MatchingCanonicalKey{Kind: "recording", MBID: track.RecordingProviderKey}] = true
	}
	for _, entity := range snapshot.ProjectionEntities {
		if entity.Kind == "recording" && keys[MatchingCanonicalKey{Kind: "recording", MBID: entity.ProviderKey}] {
			for _, artist := range canonicalMatchingRecordingArtistKeys(entity.Fields) {
				keys[MatchingCanonicalKey{Kind: "artist", MBID: artist}] = true
			}
		}
	}
	var refs []MatchingCanonicalEntityRef
	var found bool
	for _, ref := range snapshot.CanonicalDependencies.Entities {
		if ref.Kind == "release" && ref.MBID == release.ProviderKey {
			found = ref.ContentRevision > 0
		} else if !keys[MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID}] {
			continue
		}
		refs = append(refs, ref)
	}
	if !found {
		return nil
	}
	return refs
}
