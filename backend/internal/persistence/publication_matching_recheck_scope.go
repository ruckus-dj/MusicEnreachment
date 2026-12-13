package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// MatchingRecheckPublicationEndpoint identifies an exact writer resource.
// The repository still checks the complete receipt and claim set under its
// transaction guards; acquiring these resources is not publication authority.
type MatchingRecheckPublicationEndpoint struct {
	Epoch        uuid.UUID
	PositionID   uuid.UUID
	CanonicalKey string
}

type matchingRecheckPublicationFile struct {
	MatchingRecheckPublicationEndpoint
	ClaimID      uuid.UUID
	RelativePath string
}

func (file matchingRecheckPublicationFile) installEndpoint() publicationInstallEndpoint {
	return publicationInstallEndpoint{
		PositionID: file.PositionID, CanonicalKey: file.CanonicalKey, RelativePath: file.RelativePath,
	}
}

type matchingRecheckPublicationEndpoints struct {
	Predecessor matchingRecheckPublicationFile
	Target      matchingRecheckPublicationFile
}

// AcquireMatchingRecheckPublicationScope fences all endpoints for the lifetime
// of a finalization or abandonment, including native proof.
type AcquireMatchingRecheckPublicationScope func(context.Context, []MatchingRecheckPublicationEndpoint) (func(), error)

func readMatchingRecheckPublicationEndpoints(ctx context.Context, tx bun.Tx, members []publicationMatchingRecheckMember) ([]matchingRecheckPublicationEndpoints, error) {
	endpoints := make([]matchingRecheckPublicationEndpoints, 0, len(members))
	for _, member := range members {
		if member.PredecessorPositionID == nil || member.PredecessorClaimID == nil {
			return nil, ErrPublicationAdmissionConflict
		}
		type fileClaim struct {
			ID           uuid.UUID
			CanonicalKey string
			RelativePath string
		}
		var predecessor fileClaim
		var targets []fileClaim
		// In a committed same-path transfer the frozen predecessor claim now
		// belongs to the target, but it still names the same native path.
		err := tx.NewRaw(`SELECT id,canonical_key,relative_path FROM publication_namespace_claim
			WHERE id=? AND epoch=? AND node_kind='file' AND relative_path=(?::jsonb->>'relative_path')`,
			*member.PredecessorClaimID, member.OutputEpoch, string(member.PredecessorSnapshot)).Scan(ctx, &predecessor)
		if err != nil {
			return nil, matchingRecheckPublicationScopeError("read predecessor claim", err)
		}
		err = tx.NewRaw(`SELECT c.id,c.canonical_key,c.relative_path FROM publication_namespace_claim c
			JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id
			WHERE c.epoch=? AND c.node_kind='file' AND r.position_id=? AND r.generation=? LIMIT 2`,
			member.OutputEpoch, member.PositionID, member.CandidateGeneration).Scan(ctx, &targets)
		if err != nil {
			return nil, matchingRecheckPublicationScopeError("read target claim", err)
		}
		if len(targets) != 1 {
			return nil, ErrPublicationAdmissionConflict
		}
		target := targets[0]
		if predecessor.CanonicalKey == "" || target.CanonicalKey == "" ||
			member.SamePath != (predecessor.ID == target.ID) {
			return nil, ErrPublicationAdmissionConflict
		}
		endpoints = append(endpoints, matchingRecheckPublicationEndpoints{
			Predecessor: matchingRecheckPublicationFile{
				MatchingRecheckPublicationEndpoint: MatchingRecheckPublicationEndpoint{member.OutputEpoch, *member.PredecessorPositionID, predecessor.CanonicalKey},
				ClaimID:                            predecessor.ID, RelativePath: predecessor.RelativePath,
			},
			Target: matchingRecheckPublicationFile{
				MatchingRecheckPublicationEndpoint: MatchingRecheckPublicationEndpoint{member.OutputEpoch, member.PositionID, target.CanonicalKey},
				ClaimID:                            target.ID, RelativePath: target.RelativePath,
			},
		})
	}
	return endpoints, nil
}

func matchingRecheckPublicationScopeError(action string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	return fmt.Errorf("matching recheck publication scope: %s: %w", action, err)
}

func matchingRecheckWriterEndpoints(endpoints []matchingRecheckPublicationEndpoints) []MatchingRecheckPublicationEndpoint {
	resources := make([]MatchingRecheckPublicationEndpoint, 0, 2*len(endpoints))
	for _, pair := range endpoints {
		resources = append(resources, pair.Predecessor.MatchingRecheckPublicationEndpoint, pair.Target.MatchingRecheckPublicationEndpoint)
	}
	return resources
}
