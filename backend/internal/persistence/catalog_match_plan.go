package persistence

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

func (repository *LibraryRepository) ReadCatalogMatchCandidate(ctx context.Context, intent CatalogMatchIntent, score CatalogMatchScorer) (CatalogMatchPreview, error) {
	return repository.catalogMatch(ctx, intent, score, true)
}

func (repository *LibraryRepository) PreviewCatalogMatch(ctx context.Context, intent CatalogMatchIntent, score CatalogMatchScorer) (CatalogMatchPreview, error) {
	return repository.catalogMatch(ctx, intent, score, false)
}

func (repository *LibraryRepository) catalogMatch(ctx context.Context, intent CatalogMatchIntent, score CatalogMatchScorer, candidate bool) (CatalogMatchPreview, error) {
	plan := catalogMatchPlan{planner: repository.catalogMatchPath}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		source, _, err := CatalogMusicBrainzSource(ctx, tx)
		if err != nil {
			return err
		}
		return plan.read(ctx, tx, intent.ordered(), source, score, candidate, false)
	})
	if err != nil {
		return CatalogMatchPreview{}, err
	}
	return plan.preview, nil
}

func (plan *catalogMatchPlan) read(ctx context.Context, tx bun.Tx, intent CatalogMatchIntent, source catalogdb.Source,
	score CatalogMatchScorer, candidate, locked bool,
) error {
	if intent.ReleaseID == uuid.Nil || intent.EditionID == uuid.Nil || score == nil ||
		(intent.Provider != "local" && intent.Provider != "musicbrainz") {
		return ErrCatalogMatchInvalid
	}
	plan.preview = CatalogMatchPreview{
		ReleaseID: intent.ReleaseID, Provider: intent.Provider, EditionID: intent.EditionID,
		Targets: []CatalogMatchTarget{}, Blockers: []CatalogMatchBlocker{},
	}
	if err := plan.readOwners(ctx, tx, intent); err != nil {
		return err
	}
	state, err := plan.positions(ctx, tx, source)
	if err != nil {
		return err
	}
	edges, err := plan.revisions(ctx, tx, source)
	if err != nil {
		return err
	}
	album, err := readPublishedInputs(ctx, tx, intent.ReleaseID, false)
	if err != nil {
		return err
	}
	if locked {
		for i := range album.Captures {
			album.Captures[i].Identification = domain.MusicBrainzIDs{}
			album.Captures[i].AcoustIDScores = nil
		}
		if err := loadMatchingIdentification(ctx, tx, album.Captures, true); err != nil {
			return err
		}
	}
	plan.preview.Threshold = album.Threshold
	captures, err := matchingLocalRecheckCaptureDigest(album.Captures)
	if err != nil {
		return err
	}
	snapshot, version, err := plan.projection(ctx, tx, source, locked)
	var scores []CatalogMatchScore
	switch {
	case catalogConfirmationBusy(err):
		return err
	case errors.Is(err, ErrMatchingCanonicalGraphUnavailable), errors.Is(err, ErrMatchingRecordingCardsUnavailable):
		plan.preview.block(uuid.Nil, "edition_unverified")
	case err != nil:
		return err
	case len(snapshot.Releases) != 1 || snapshot.Releases[0].ID != intent.EditionID || len(snapshot.Releases[0].Tracks) == 0:
		plan.preview.block(uuid.Nil, "edition_unverified")
	default:
		if err := plan.targets(ctx, tx, snapshot.Releases[0]); err != nil {
			return err
		}
		album.Snapshot = snapshot
		scores, err = score(ctx, intent.Provider, album)
		if err != nil {
			return err
		}
	}
	if err := plan.assign(intent, scores, candidate); err != nil {
		return err
	}
	if candidate {
		return nil
	}
	// The draft may be incomplete. A token never grants permission to bypass
	// a blocker or the separate acknowledgement of a prior manual edge.
	plan.preview.Token, err = metadataDigest("catalog_match/v1", plan.preview, state, edges, source,
		captures, version, snapshot.AcceptedProjectionRevision, snapshot.CanonicalDependencies)
	return err
}
