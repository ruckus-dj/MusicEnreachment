package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func automaticFirstFrontDefinitivelyAbsent(front automaticFirstCoverFront) bool {
	return front.Status == CoverArtArchiveFrontAbsent && front.AbsenceVerified && front.Error == nil &&
		front.Time != nil && time.Now().Before(front.Time.Add(CoverArtArchiveFrontAbsentTTL))
}

func readAutomaticFirstSourceCoverDecision(ctx context.Context, db bun.IDB, releaseID uuid.UUID) (*AutomaticSourceCoverDecision, error) {
	var raw []byte
	err := db.NewRaw(`SELECT automatic_source_cover FROM release_publication_cover WHERE release_id=?`,
		releaseID).Scan(ctx, &raw)
	if errors.Is(err, sql.ErrNoRows) || err == nil && len(raw) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read automatic first source cover decision: %w", err)
	}
	var wire struct {
		AutomaticSourceCoverDecision
		EditionMBID *uuid.UUID `json:"edition_mbid"`
	}
	if err := decodeStrictJSON(raw, &wire); err != nil {
		// Malformed evidence proves neither readiness nor ownership of the
		// existing image. A producer may still certify the same image anew.
		return nil, nil
	}
	decision := wire.AutomaticSourceCoverDecision
	if wire.EditionMBID == nil || !validSHA256(decision.CandidateSetSHA256) ||
		decision.Version != 1 && decision.Version != AutomaticSourceCoverProviderFallback ||
		decision.Version == 1 && decision.MetadataResultID == uuid.Nil ||
		decision.Version == AutomaticSourceCoverProviderFallback && *wire.EditionMBID == uuid.Nil ||
		(decision.MetadataResultID == uuid.Nil) != (decision.SelectedGeneration == uuid.Nil) {
		return nil, nil
	}
	decision.EditionMBID = *wire.EditionMBID
	return &decision, nil
}

func automaticFirstSourceCoverMatches(decision AutomaticSourceCoverDecision, facts []releaseCoverRankingFact, digest []byte, mime *string) bool {
	if mime == nil || !validSHA256(decision.CandidateSetSHA256) ||
		decision.CandidateSetSHA256 != releaseCoverRankingFactsSHA256(facts) {
		return false
	}
	for _, fact := range facts {
		if fact.ID == decision.MetadataResultID {
			return fact.MIME == *mime && bytes.Equal(fact.SHA256, digest)
		}
	}
	return false
}

// SelectAutomaticFirstSourceCover commits the producer's ranked saved source
// decision only if its exact candidate scope and edition binding still hold.
// Linked editions require definitive front absence or an explicit exhausted
// provider fallback. An empty decision clears only a witnessed automatic image.
func (repository *LibraryRepository) SelectAutomaticFirstSourceCover(ctx context.Context, releaseID, editionID uuid.UUID, revision int64, decision AutomaticSourceCoverDecision, data []byte, mime string) error {
	empty := decision.MetadataResultID == uuid.Nil
	fallback := decision.Version == AutomaticSourceCoverProviderFallback
	if decision.EditionMBID != editionID || !validSHA256(decision.CandidateSetSHA256) ||
		!fallback && decision.Version != 1 || fallback && editionID == uuid.Nil {
		return errors.New("automatic first source cover identity is incomplete")
	}
	if !empty {
		if err := validateNewReleaseCoverImage(uuid.New(), data, mime); err != nil {
			return err
		}
	}
	digest := sha256.Sum256(data)
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return err
		}
		writer := *repository
		writer.db = tx
		_, err := writer.mutateReleaseCover(ctx, releaseID, revision, func(tx bun.Tx, cover ReleaseCover) error {
			if err := lockPublicationReleaseBinding(ctx, tx, releaseID); err != nil {
				return fmt.Errorf("guard saved source cover edition: %w", err)
			}
			if err := lockPublicationReleaseCoverSources(ctx, tx, releaseID); err != nil {
				return fmt.Errorf("guard saved source cover ranking: %w", err)
			}
			mbid, linked, err := readReleaseMusicBrainzReleaseID(ctx, tx, releaseID, true)
			if err != nil {
				return err
			}
			if linked != (editionID != uuid.Nil) || linked && mbid != editionID.String() {
				return ErrPublicationAlbumEditionChanged
			}
			if cover.Mode != "automatic" || cover.AcquisitionOwner != nil {
				return ErrReleaseCoverConflict
			}
			if linked {
				front, err := readAutomaticFirstCoverFront(ctx, tx, editionID)
				if err != nil {
					return err
				}
				if fallback && (front.Status == CoverArtArchiveFrontPresent || automaticFirstFrontDefinitivelyAbsent(front)) ||
					!fallback && !automaticFirstFrontDefinitivelyAbsent(front) {
					return ErrPublicationAlbumArtworkChanged
				}
			}
			previous, err := readAutomaticFirstSourceCoverDecision(ctx, tx, releaseID)
			if err != nil {
				return err
			}
			ownsSelection := cover.SelectedGeneration != nil && previous != nil && previous.SelectedGeneration == *cover.SelectedGeneration
			var warning *string
			if fallback {
				text := AutomaticFirstCoverProviderWarning
				warning = &text
			}
			if empty {
				if cover.SelectedGeneration == nil && !fallback {
					return nil
				}
				if cover.SelectedGeneration != nil && !ownsSelection {
					return ErrReleaseCoverConflict
				}
				if !fallback {
					blocked, err := automaticAlbumHasSavedSourceCover(ctx, tx, releaseID)
					if err != nil {
						return err
					}
					if blocked {
						return ErrPublicationAlbumArtworkChanged
					}
				}
				var raw *string
				if fallback {
					facts, err := readReleaseCoverRankingFacts(ctx, tx, releaseID)
					if err != nil {
						return err
					}
					if decision.CandidateSetSHA256 != releaseCoverRankingFactsSHA256(facts) {
						return ErrPublicationAlbumArtworkChanged
					}
					decision.SelectedGeneration = uuid.Nil
					if previous != nil && *previous == decision {
						return nil
					}
					encoded, err := json.Marshal(decision)
					if err != nil {
						return fmt.Errorf("encode automatic first coverless fallback: %w", err)
					}
					text := string(encoded)
					raw = &text
				}
				if _, err := tx.ExecContext(ctx, `UPDATE release_publication_cover SET revision=revision+1,selected_generation=NULL,
					selected_bytes=NULL,selected_mime=NULL,selected_sha256=NULL,selected_size=NULL,automatic_source_cover=?::jsonb,
					warning=?,updated_at=now() WHERE release_id=?`, raw, warning, releaseID); err != nil {
					return err
				}
				if cover.SelectedGeneration == nil {
					return writer.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{releaseID: releaseID})
				}
				return nil
			}
			facts, err := readReleaseCoverRankingFacts(ctx, tx, releaseID)
			if err != nil {
				return err
			}
			if !automaticFirstSourceCoverMatches(decision, facts, digest[:], &mime) {
				return ErrPublicationAlbumArtworkChanged
			}
			derivative, err := ReadPublicationCoverDerivative(ctx, tx, digest[:], false)
			if err != nil {
				return err
			}
			if derivative.State != PublicationCoverDerivativeReady {
				if derivative.State == PublicationCoverDerivativeUnusable {
					return ErrAutomaticAlbumFirstCoverUnavailable
				}
				return ErrAutomaticAlbumCurrentCoverNotReady
			}
			sameImage := cover.SelectedGeneration != nil && bytes.Equal(cover.SelectedSHA256, digest[:]) &&
				cover.SelectedMIME != nil && *cover.SelectedMIME == mime
			if cover.SelectedGeneration != nil && !sameImage && !ownsSelection {
				// Do not infer that a previously selected image was an automatic
				// fallback merely because the owner has returned to auto mode.
				return ErrReleaseCoverConflict
			}
			if sameImage {
				decision.SelectedGeneration = *cover.SelectedGeneration
				if previous != nil && *previous == decision {
					return nil
				}
			} else {
				decision.SelectedGeneration = uuid.New()
			}
			raw, err := json.Marshal(decision)
			if err != nil {
				return fmt.Errorf("encode automatic first source cover decision: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE release_publication_cover SET revision=revision+1,selected_generation=?,
				selected_bytes=?,selected_mime=?,selected_sha256=?,selected_size=?,automatic_source_cover=?::jsonb,
				warning=?,updated_at=now() WHERE release_id=?`,
				decision.SelectedGeneration, data, mime, digest[:], len(data), string(raw), warning, releaseID); err != nil {
				return err
			}
			if sameImage {
				return writer.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{releaseID: releaseID})
			}
			return nil
		})
		return err
	})
}

// The release parent fences a new placement, and the placement rows fence
// deletion or reassignment. Each track parent and its current associations
// similarly fence additions and changes to the complete candidate set.
func lockPublicationReleaseCoverSources(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `SELECT id FROM release_track WHERE release_id=? ORDER BY id FOR SHARE NOWAIT`, releaseID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT track.id FROM local_track track
		WHERE EXISTS(SELECT 1 FROM release_track position WHERE position.release_id=? AND position.track_id=track.id)
		ORDER BY track.id FOR UPDATE OF track NOWAIT`, releaseID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT association.id FROM track_source association
		WHERE EXISTS(SELECT 1 FROM release_track position WHERE position.release_id=? AND position.track_id=association.track_id)
		ORDER BY association.id FOR SHARE OF association NOWAIT`, releaseID); err != nil {
		return err
	}
	// Include results without covers: one could acquire a cover and enter the
	// ranking without changing the existing source association.
	_, err := tx.ExecContext(ctx, `SELECT result.id FROM media_metadata_result result
		WHERE EXISTS(SELECT 1 FROM release_track position JOIN track_source association ON association.track_id=position.track_id
			WHERE position.release_id=? AND association.source_metadata_result_id=result.id)
		ORDER BY result.id FOR SHARE OF result NOWAIT`, releaseID)
	return err
}
