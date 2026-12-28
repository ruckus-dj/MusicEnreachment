package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

func retainMatchingAlbumCandidate(ctx context.Context, tx bun.Tx, target *MatchingLocalRecheckTarget,
	incumbent matchingLocalRecheckSnapshot, evidence MatchingProviderLayoutEvidence, candidate MatchingLayoutDecision, automatic bool,
) error {
	snapshot, err := matchingRecheckDecisionSnapshot(ctx, tx, target, evidence, candidate)
	if err != nil {
		return err
	}
	album, release := incumbent.LocalReleaseID, *candidate.ProviderReleaseID
	assignments, err := json.Marshal(candidate.Assignments)
	if err != nil {
		return err
	}
	// A proposal never claims a binding, a selected edition or permission to publish.
	if _, err := tx.ExecContext(ctx, `UPDATE local_release SET matching_review=matching_review ||
		jsonb_build_object('proposal',jsonb_build_object('provider_source_id',?::uuid,'provider_release_id',?::uuid,
			'assignments',?::jsonb))
		WHERE id=?`, evidence.ProviderSourceID, release, string(assignments), album); err != nil || !automatic {
		return err
	}
	// The caller locked the destination and decisions before recording
	// the proposal. Recheck the protected winner under those locks.
	var safe bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM metadata_edition
		WHERE release_id=? AND position_id IS NULL AND provider_release_id=?)`,
		album, incumbent.ProviderReleaseID).Scan(ctx, &safe); err != nil || !safe {
		return err
	}
	provider := evidence.ProviderID
	bound, err := bindMatchingReviewEntity(ctx, tx, "release", provider, release, album)
	if err != nil || !bound {
		return err
	}
	tracks := matchingReviewTracks(incumbent.Sources, candidate.Assignments)
	for _, id := range slices.SortedFunc(maps.Keys(tracks), compareMatchingUUIDs) {
		if err := tryAutomaticBinding(ctx, tx, "track", provider, id); err != nil {
			return err
		}
	}
	for _, edition := range snapshot.Releases {
		if edition.ID != release {
			continue
		}
		for _, track := range edition.Tracks {
			source := tracks[track.ID]
			if source.LocalTrackID == uuid.Nil {
				continue
			}
			var exact bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM release_track r
				JOIN track_publication p ON p.position_id=r.id
				JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
				WHERE r.release_id=? AND r.id=? AND r.track_id=? AND p.source_sha256=? AND r.medium=? AND r.position=?
				AND NOT EXISTS (SELECT 1 FROM position_source_authority a WHERE a.position_id=r.id AND a.mode='manual')
				AND NOT EXISTS (SELECT 1 FROM metadata_edition e WHERE e.position_id=r.id AND e.pinned)
				AND NOT EXISTS (SELECT 1 FROM release_track other WHERE other.track_id=r.track_id AND other.id<>r.id))`,
				album, source.ReleaseTrackID, source.LocalTrackID, source.MediaVariantID, track.Medium, track.Position).Scan(ctx, &exact); err != nil {
				return err
			}
			if exact {
				if _, err := bindMatchingReviewEntity(ctx, tx, "track", provider, track.ID, source.LocalTrackID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func matchingReviewTracks(sources []matchingLocalRecheckSnapshotSource, assignments []MatchingLayoutDecisionAssignment) map[uuid.UUID]matchingLocalRecheckSnapshotSource {
	selected := make(map[domain.MediaVariantID]uuid.UUID, len(assignments))
	for _, pair := range assignments {
		selected[pair.FileMemberID] = pair.ProviderTrackID
	}
	tracks := make(map[uuid.UUID]matchingLocalRecheckSnapshotSource, len(assignments))
	for _, source := range sources {
		if source.Capture.VariantID == nil {
			continue
		}
		track := selected[*source.Capture.VariantID]
		if track == uuid.Nil {
			continue
		}
		if previous, ok := tracks[track]; ok && (previous.LocalTrackID != source.LocalTrackID ||
			previous.ReleaseTrackID != source.ReleaseTrackID || previous.MediaVariantID != source.MediaVariantID) {
			source = matchingLocalRecheckSnapshotSource{}
		}
		tracks[track] = source
	}
	return tracks
}

// Roll back the individual insert even when retirement is detected after it.
func bindMatchingReviewEntity(ctx context.Context, tx bun.Tx, kind string, provider, entity, local uuid.UUID) (bool, error) {
	err := tx.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if kind == "release" {
			if err := requireCurrentMatchingRelease(ctx, tx, provider, entity); err != nil {
				return err
			}
			var existing bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_local_release
				WHERE provider_id=? AND provider_release_id=? AND local_release_id=? AND method='automatic' FOR UPDATE NOWAIT)`,
				provider, entity, local).Scan(ctx, &existing); err != nil || existing {
				return err
			}
		} else if err := requireCurrentMatchingTrack(ctx, tx, provider, entity); err != nil {
			return err
		}
		return insertMatchingBinding(ctx, tx, kind, provider, entity, local, "automatic", DecisionOriginLocalFallback)
	})
	var pgErr *pgconn.PgError
	if errors.Is(err, ErrIncomingMatchConflict) || errors.As(err, &pgErr) && pgErr.Code == "23505" &&
		pgErr.ConstraintName == "provider_local_"+kind+"_provider_id_local_"+kind+"_id_key" {
		return false, nil
	}
	return err == nil, matchingDestinationError(err)
}
