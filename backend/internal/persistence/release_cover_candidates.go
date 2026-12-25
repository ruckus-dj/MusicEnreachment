package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ReleaseCoverCandidate is a saved metadata observation with a non-empty,
// observed cover, linked to at least one track on a local release.
type ReleaseCoverCandidate struct {
	ID              uuid.UUID
	WinningResultID uuid.UUID
	SourceSHA256    []byte
	MIME            string
	Data            []byte
	SizeBytes       int64
}

// AutomaticSourceCoverDecision binds the selected original to the ranking
// inputs for the exact edition. It carries no worker or admission identity.
type AutomaticSourceCoverDecision struct {
	ProvidersDisabled  bool      `json:"providers_disabled,omitempty"`
	Version            int       `json:"version"`
	EditionMBID        uuid.UUID `json:"edition_mbid"` // Nil UUID means unlinked; the witness belongs to this release row.
	SelectedGeneration uuid.UUID `json:"selected_generation"`
	CandidateSetSHA256 string    `json:"candidate_set_sha256"`
	MetadataResultID   uuid.UUID `json:"metadata_result_id"`
}

// AutomaticSourceCoverProviderFallback records disabled or exhausted providers, never a provider
// answer. Version 2 also supports a witnessed empty saved-source selection.
const AutomaticSourceCoverProviderFallback = 2

const AutomaticFirstCoverProviderWarning = "Provider artwork could not be verified after retries. Using saved source artwork if available; otherwise publishing without a cover."

type releaseCoverRankingFact struct {
	ID     uuid.UUID `bun:"id"`
	SHA256 []byte    `bun:"cover_sha256"`
	MIME   string    `bun:"cover_mime"`
	Size   int64     `bun:"cover_size_bytes"`
}

// ReleaseCoverCandidateSetSHA256 hashes only the incumbent ranking inputs:
// original bytes, MIME and candidate identity (the tiebreaker).
func ReleaseCoverCandidateSetSHA256(candidates []ReleaseCoverCandidate) string {
	facts := make([]releaseCoverRankingFact, 0, len(candidates))
	for _, candidate := range candidates {
		digest := sha256.Sum256(candidate.Data)
		facts = append(facts, releaseCoverRankingFact{candidate.ID, digest[:], candidate.MIME, candidate.SizeBytes})
	}
	return releaseCoverRankingFactsSHA256(facts)
}

func releaseCoverRankingFactsSHA256(facts []releaseCoverRankingFact) string {
	if facts == nil {
		facts = []releaseCoverRankingFact{}
	}
	slices.SortFunc(facts, func(left, right releaseCoverRankingFact) int {
		return bytes.Compare(left.ID[:], right.ID[:])
	})
	encoded := mustJSON(facts)
	digest := sha256.Sum256(append([]byte("melo:automatic-first-cover-source-rank:v1:"), encoded...))
	return hex.EncodeToString(digest[:])
}

func readReleaseCoverRankingFacts(ctx context.Context, db bun.IDB, releaseID uuid.UUID) ([]releaseCoverRankingFact, error) {
	var facts []releaseCoverRankingFact
	err := db.NewRaw(`SELECT DISTINCT result.id,result.cover_sha256,result.cover_mime,result.cover_size_bytes `+
		savedSourceCoverCandidatesQuery, releaseID).Scan(ctx, &facts)
	if err != nil {
		return nil, fmt.Errorf("read saved cover ranking facts: %w", err)
	}
	return facts, nil
}

const savedSourceCoverCandidatesQuery = `FROM release_track position
	JOIN track_source association ON association.track_id=position.track_id
	JOIN media_metadata_result result ON result.id=association.source_metadata_result_id
	WHERE position.release_id=? AND result.cover_observed=true
		AND result.cover_data IS NOT NULL AND octet_length(result.cover_data)>0
	ORDER BY result.id`

// ReleaseCoverCandidates contains provider identity and all distinct saved
// cover observations associated with tracks on a release. Candidate order is
// stable by metadata-result ID and does not imply a preference.
type ReleaseCoverCandidates struct {
	MusicBrainzMBID *string
	Candidates      []ReleaseCoverCandidate
	CoverErrors     []string
}

// ReadReleaseCoverCandidates reads candidates in a single repeatable-read
// snapshot. Covers are read from saved analysis results; source files are never
// reopened here.
func (repository *LibraryRepository) ReadReleaseCoverCandidates(ctx context.Context, releaseID uuid.UUID) (*ReleaseCoverCandidates, error) {
	result := &ReleaseCoverCandidates{Candidates: make([]ReleaseCoverCandidate, 0)}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var exists bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM local_release WHERE id=?)`, releaseID).Scan(ctx, &exists); err != nil {
			return fmt.Errorf("check library release for cover candidates: %w", err)
		}
		if !exists {
			return fmt.Errorf("read library release cover candidates: %w", ErrLibraryReleaseNotFound)
		}
		var mbid sql.NullString
		if err := tx.NewRaw(`SELECT provider_release.provider_key
			FROM provider_local_release
			JOIN provider ON provider.id=provider_local_release.provider_id AND provider.code='musicbrainz'
			JOIN provider_release ON provider_release.id=provider_local_release.provider_release_id
				AND provider_release.provider_id=provider_local_release.provider_id
			WHERE provider_local_release.local_release_id=?`, releaseID).Scan(ctx, &mbid); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("read MusicBrainz release identity for cover candidates: %w", err)
		}
		if mbid.Valid {
			result.MusicBrainzMBID = &mbid.String
		}
		if err := tx.NewRaw(`SELECT DISTINCT result.cover_error
			FROM release_track position
			JOIN track_source association ON association.track_id=position.track_id
			JOIN media_metadata_result result ON result.id=association.source_metadata_result_id
			WHERE position.release_id=? AND result.cover_error IS NOT NULL
			ORDER BY result.cover_error`, releaseID).Scan(ctx, &result.CoverErrors); err != nil {
			return fmt.Errorf("read saved cover diagnostics: %w", err)
		}
		if err := tx.NewRaw(`SELECT DISTINCT result.id, result.winning_result_id, result.source_sha256,
			result.cover_mime AS mime, result.cover_data AS data, result.cover_size_bytes AS size_bytes `+
			savedSourceCoverCandidatesQuery, releaseID).Scan(ctx, &result.Candidates); err != nil {
			return fmt.Errorf("read library release cover candidates: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
