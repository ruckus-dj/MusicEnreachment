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
		decision.Version == 1 && (decision.MetadataResultID == uuid.Nil || decision.ProvidersDisabled) ||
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

func (write *releaseCoverMutation) guardSourceCoverFront(editionID uuid.UUID, fallback bool) {
	const definitiveAbsence = `r.front_status=? AND r.front_absence_providers @> ` + enabledCoverProvidersSQL + ` AND r.front_error IS NULL
		AND r.front_checked_at > statement_timestamp() - (? * interval '1 second')`
	ttl := int64(CoverArtArchiveFrontAbsentTTL / time.Second)
	if fallback {
		write.guard(ErrPublicationAlbumArtworkChanged, `NOT EXISTS (SELECT 1 FROM cover_art_archive_release r
			WHERE r.release_mbid=? AND (r.front_status=? OR (`+definitiveAbsence+`)))`,
			editionID, CoverArtArchiveFrontPresent, CoverArtArchiveFrontAbsent, ttl)
		return
	}
	write.guard(ErrPublicationAlbumArtworkChanged, `EXISTS (SELECT 1 FROM cover_art_archive_release r
		WHERE r.release_mbid=? AND `+definitiveAbsence+`)`, editionID, CoverArtArchiveFrontAbsent, ttl)
}

func (write *releaseCoverMutation) guardCoverRankingFacts(facts []releaseCoverRankingFact) {
	if facts == nil {
		facts = []releaseCoverRankingFact{}
	}
	// The caller just checked the producer's hash, which sorts facts by ID.
	// Compare that exact projection, including the empty set, in SQL as well.
	write.guard(ErrPublicationAlbumArtworkChanged, `(SELECT COALESCE(jsonb_agg(jsonb_build_object(
			'ID', ranked.id, 'SHA256', encode(ranked.cover_sha256, 'base64'),
			'MIME', ranked.cover_mime, 'Size', ranked.cover_size_bytes) ORDER BY ranked.id), '[]'::jsonb)
		FROM (SELECT DISTINCT result.id,result.cover_sha256,result.cover_mime,result.cover_size_bytes `+
		savedSourceCoverCandidatesQuery+`) ranked)=?::jsonb`, write.current.ReleaseID, string(mustJSON(facts)))
}

// SelectAutomaticFirstSourceCover commits the producer's ranked saved source
// decision only if its exact candidate scope and edition binding still hold.
// Linked editions require definitive front absence or an explicit
// provider fallback. An empty decision clears only a witnessed automatic image.
func (repository *LibraryRepository) SelectAutomaticFirstSourceCover(ctx context.Context, releaseID, editionID uuid.UUID, revision int64, decision AutomaticSourceCoverDecision, data []byte, mime string) error {
	empty := decision.MetadataResultID == uuid.Nil
	fallback := decision.Version == AutomaticSourceCoverProviderFallback
	if decision.EditionMBID != editionID || !validSHA256(decision.CandidateSetSHA256) ||
		!fallback && (decision.Version != 1 || decision.ProvidersDisabled) || fallback && editionID == uuid.Nil {
		return errors.New("automatic first source cover identity is incomplete")
	}
	if !empty {
		if err := validateNewReleaseCoverImage(uuid.New(), data, mime); err != nil {
			return err
		}
	}
	digest := sha256.Sum256(data)
	_, err := repository.mutateReleaseCover(ctx, releaseID, revision, func(write *releaseCoverMutation) error {
		tx, cover := write.tx, write.current
		var mbid string
		if editionID != uuid.Nil {
			mbid = editionID.String()
		}
		write.guardEdition(mbid, ErrPublicationAlbumEditionChanged)
		if err := write.check(ctx, revision); err != nil {
			return err
		}
		if cover.Mode != "automatic" || cover.AcquisitionOwner != nil {
			return ErrReleaseCoverConflict
		}
		if editionID != uuid.Nil {
			write.guardSourceCoverFront(editionID, fallback)
			if decision.ProvidersDisabled {
				write.guard(ErrPublicationAlbumArtworkChanged, enabledCoverProvidersSQL+` = '[]'::jsonb`)
			}
			if err := write.check(ctx, revision); err != nil {
				return err
			}
		}
		previous, err := readAutomaticFirstSourceCoverDecision(ctx, tx, releaseID)
		if err != nil {
			return err
		}
		ownsSelection := cover.SelectedGeneration != nil && previous != nil && previous.SelectedGeneration == *cover.SelectedGeneration
		var warning *string
		if fallback && !decision.ProvidersDisabled {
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
				write.guard(ErrPublicationAlbumArtworkChanged, `NOT `+automaticAlbumSavedSourceCoverExists, releaseID)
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
				write.guardCoverRankingFacts(facts)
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
			if err := write.update(ctx, `selected_generation=NULL,
					selected_bytes=NULL,selected_mime=NULL,selected_sha256=NULL,selected_size=NULL,automatic_source_cover=?::jsonb,
					warning=?`, raw, warning); err != nil {
				return err
			}
			if cover.SelectedGeneration == nil {
				return repository.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{releaseID: releaseID})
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
		write.guardCoverRankingFacts(facts)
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
		write.guard(ErrAutomaticAlbumCurrentCoverNotReady, `EXISTS (SELECT 1 FROM publication_cover_derivative
				WHERE original_sha256=? AND transform_version=? AND state=?)`, digest[:], PublicationCoverTransformVersion, PublicationCoverDerivativeReady)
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
		if err := write.update(ctx, `selected_generation=?,
				selected_bytes=?,selected_mime=?,selected_sha256=?,selected_size=?,automatic_source_cover=?::jsonb,
				warning=?`, decision.SelectedGeneration, data, mime, digest[:], len(data), string(raw), warning); err != nil {
			return err
		}
		if sameImage {
			return repository.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{releaseID: releaseID})
		}
		return nil
	})
	return err
}
