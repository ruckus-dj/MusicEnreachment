package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// Bind the actual score projection and the identities used to map the result.
// Sorting and tie breaking are intrinsic to the selector.
func automaticScoreKey(captures []persistence.IncomingGroupingCapture, candidates catalog.Candidates, threshold float64) (string, error) {
	view, conflicts, err := matchingLayoutStageFiles(captures)
	if err != nil {
		return "", err
	}
	stage, err := validateMatchingLayout(conflicts, candidates.Shortlist, candidates.Layouts, threshold)
	if err != nil || stage.Decision.Status == MatchingLayoutSelectionIndeterminate {
		return "", err
	}
	sources, err := matchingSources(view.Files, captures, false)
	if err != nil {
		return "", err
	}
	if len(sources) == 0 || len(candidates.Layouts) != len(candidates.Releases) {
		return "", catalog.ErrIncomplete
	}
	cards := make([]matching.TrialRelease, len(candidates.Layouts))
	acoustic := acousticByRecording(captures, nil)
	type binding struct {
		Release uuid.UUID
		Tracks  map[string]uuid.UUID
	}
	bindings := make(map[string]binding, len(cards))
	for i, row := range candidates.Layouts {
		cards[i], err = matchingEdition(candidates.Releases[i], row, acoustic)
		if err != nil {
			return "", err
		}
		if _, exists := bindings[row.ProviderKey]; exists || cards[i].ID != row.ProviderKey || !row.Complete {
			return "", catalog.ErrIncomplete
		}
		b := binding{row.ID, make(map[string]uuid.UUID, len(row.Tracks))}
		for _, track := range row.Tracks {
			b.Tracks[fmt.Sprintf("%d/%d", track.Medium, track.Position)] = track.ID
		}
		bindings[row.ProviderKey] = b
	}
	digest, err := editionScoreDigest("", threshold, sources, cards)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	if err := json.NewEncoder(hash).Encode([]any{"automatic-layout-D/v1", persistence.MatchingDecisionVersion, digest, bindings}); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

// MatchingApplyKey projects all accepted competitors without invoking a scorer.
func MatchingApplyKey(ctx context.Context, input persistence.CurrentArtistCalculationInput, header persistence.IncomingMatchEvaluationHeader) (string, error) {
	var provider mbcatalog.Catalog
	switch {
	case header.ResultKind == persistence.MatchingArtistCurrentResultKind && header.CurrentArtistInput != nil:
		provider.Artist = &mbcatalog.ArtistSelection{Witness: input.Witness, ReleaseIDs: header.CurrentArtistInput.ReleaseIDs, Projection: input.Projection}
	case header.ResultKind == persistence.MatchingFallbackCurrentResultKind && header.CurrentFallbackInput != nil:
		fallback, err := acceptedFallbackInput(input, header.CurrentFallbackInput)
		if err != nil {
			return "", err
		}
		provider.Stages = fallback.Stages
	default:
		return "", persistence.ErrIncomingMatchConflict
	}
	candidates, err := provider.Candidates(ctx, persistence.MatchingMembersFromCaptures(input.ScoringCaptures), domain.CacheOnly)
	if err != nil {
		return "", err
	}
	return automaticScoreKey(input.ScoringCaptures, candidates, input.PairThreshold)
}

// ReevaluateCurrentMatching is called only by a calculation worker.
func ReevaluateCurrentMatching(
	ctx context.Context,
	input persistence.CurrentArtistCalculationInput,
	header persistence.IncomingMatchEvaluationHeader,
) (json.RawMessage, error) {
	switch header.ResultKind {
	case persistence.MatchingArtistCurrentResultKind:
		if header.CurrentArtistInput == nil {
			return nil, fmt.Errorf("matching apply requires an artist witness")
		}
		input.Witness.Recovery = header.CurrentArtistInput.Recovery
		result, err := CalculateCurrentArtistResult(ctx, input)
		return result.Evidence, err
	case persistence.MatchingFallbackCurrentResultKind:
		if header.CurrentFallbackInput == nil {
			return nil, fmt.Errorf("matching apply requires a fallback witness")
		}
		fallback, err := acceptedFallbackInput(input, header.CurrentFallbackInput)
		if err != nil {
			return nil, err
		}
		layout, err := CalculateCurrentFallbackLayout(ctx, fallback)
		if err != nil {
			return nil, err
		}
		result, err := CurrentFallbackTerminalResult(fallback, layout)
		return result.Evidence, err
	default:
		return nil, fmt.Errorf("unsupported matching apply result kind %q", header.ResultKind)
	}
}

func acceptedFallbackInput(
	input persistence.CurrentArtistCalculationInput,
	witness *persistence.CurrentFallbackInputV1,
) (persistence.CurrentFallbackCalculationInput, error) {
	releases := make(map[string]catalogdb.MatchingRelease, len(input.Projection.Releases))
	for _, release := range input.Projection.Releases {
		releases[release.ProviderKey] = release
	}

	fallback := persistence.CurrentFallbackCalculationInput{
		Target:     input,
		Exhausted:  true,
		PlanSHA256: witness.PlanSHA256,
		Stages:     make([]persistence.CurrentFallbackStageInput, len(witness.ScoredStages)),
	}
	for i, scored := range witness.ScoredStages {
		stage := &fallback.Stages[i]
		stage.Index = scored.StageIndex
		stage.Witness = scored
		stage.Fact.Result.ReleaseIDs = scored.RankedReleaseIDs
		stage.Projection.Source = input.Projection.Source
		stage.Projection.ProjectionEntities = input.Projection.ProjectionEntities
		stage.Projection.Releases = make([]catalogdb.MatchingRelease, 0, len(scored.RankedReleaseIDs))
		for _, id := range scored.RankedReleaseIDs {
			release, ok := releases[id]
			if !ok {
				return fallback, fmt.Errorf("missing fallback release %q in current graph", id)
			}
			stage.Projection.Releases = append(stage.Projection.Releases, release)
		}
	}

	return fallback, nil
}

// AutomaticScoreStore reserves a score only after its effective inputs exist.
// Inspection, manual preview and restoration of a decision never reserve it.
type AutomaticScoreStore interface {
	ReserveAutomaticScore(context.Context, uuid.UUID, string, int64) error
	ReleaseAutomaticScore(context.Context, uuid.UUID, int64) error
}

type automaticScoreGuard struct {
	store AutomaticScoreStore
	group uuid.UUID
	job   int64
}

func (g automaticScoreGuard) reserve(ctx context.Context) func(string) error {
	return func(key string) error {
		return g.store.ReserveAutomaticScore(ctx, g.group, key, g.job)
	}
}

func (g automaticScoreGuard) interrupted(ctx context.Context, cause error) error {
	if cause != context.Canceled || ctx.Err() != context.Canceled {
		return cause
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(cause, g.store.ReleaseAutomaticScore(finish, g.group, g.job))
}

func ScoreAutomaticArtist(ctx context.Context, store AutomaticScoreStore, job int64, input persistence.CurrentArtistCalculationInput, recoveryVersion int) (persistence.CurrentArtistCalculationResult, error) {
	guard := automaticScoreGuard{store: store, group: input.GroupID, job: job}
	result, err := calculateArtist(ctx, input, recoveryVersion, guard.reserve(ctx))
	if err != nil {
		return result, err
	}
	// Cancellation after reservation cannot prove the scorer did not run.
	return result, ctx.Err()
}
