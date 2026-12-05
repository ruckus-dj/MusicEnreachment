package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const (
	// artistMatchingReviewRefreshPageSize and
	// artistMatchingReviewRefreshPagesPerRun bound one detector tick. The scans
	// are keyset pages, so a large library is never traversed in one pass and a
	// slow tick cannot monopolize the worker beyond these limits.
	artistMatchingReviewRefreshPageSize    = 10
	artistMatchingReviewRefreshPagesPerRun = 3
)

// artistMatchingReviewRefreshStore is the persistence boundary for the runtime
// artist-review refresh detector. The listing is keyset-bounded; the loader
// returns the exact historical version-2 sealed acquisition scope; the
// publisher replaces review data only, without ordinary reconciliation or
// apply work.
type artistMatchingReviewRefreshStore interface {
	LoadArtistMatchingReviewRefreshScope(context.Context, persistence.ArtistMatchingReviewRefreshCandidate) (persistence.MatchingAcquisitionEvaluationInput, bool, error)
	PublishArtistMatchingReviewRefresh(context.Context, persistence.ArtistMatchingReviewRefreshCandidate, persistence.IncomingMatchEvaluation) (bool, error)
}

// frozenMatchingReviewRefreshStore is the separate persistence boundary for
// published frozen artistless reviews. It only requests a re-evaluation when
// the sealed provider history or threshold drifted; it never scores, calls a
// provider, or replaces the published review in this tick.
type frozenMatchingReviewRefreshStore interface {
	ListFrozenMatchingReviewRefreshCandidates(context.Context, uuid.UUID, int) ([]persistence.FrozenMatchingReviewRefreshCandidate, error)
	RefreshFrozenMatchingReview(context.Context, persistence.FrozenMatchingReviewRefreshCandidate) (bool, error)
}

// canonicalMatchingReviewDriftStore only invalidates a review whose exact
// canonical dependencies have changed. It never schedules reconciliation.
type canonicalMatchingReviewDriftStore interface {
	ListMatchingCanonicalReviewDrift(context.Context, uuid.UUID, int) ([]persistence.MatchingCanonicalReviewDrift, error)
	MarkMatchingCanonicalReviewStale(context.Context, persistence.MatchingCanonicalReviewDrift) (bool, error)
}

// A mixed observation is not evidence that the underlying review is
// unprovable. Leave it visible to the drift scanner for another pass.
var errCanonicalReviewRetry = errors.New("canonical review refresh must retry")

var _ canonicalMatchingReviewDriftStore = (*persistence.IncomingMatchCandidateRepository)(nil)

// ArtistMatchingReviewRefreshDetector refreshes canonical reviews from exact
// dependency drift and checks frozen review authority without provider requests.
//
// The keyset cursor is process-local. Each tick continues where the previous
// one stopped, scans a bounded number of pages, and wraps to the beginning
// after a completed pass. Failing rows advance the cursor too, so one broken
// review cannot starve the rest of the library.
type ArtistMatchingReviewRefreshDetector struct {
	mu              sync.Mutex
	candidates      artistMatchingReviewRefreshStore
	frozen          frozenMatchingReviewRefreshStore
	runs            matchingRunFenceReader
	evaluator       *MatchingEvaluationService
	frozenCursor    uuid.UUID
	canonicalCursor uuid.UUID
	pageSize        int
	maxPages        int
	admitWork       func(context.Context, func(context.Context) error) error
}

// WithWorkAdmission guards the actual review work, not the idle periodic tick.
func (detector *ArtistMatchingReviewRefreshDetector) WithWorkAdmission(admit func(context.Context, func(context.Context) error) error) *ArtistMatchingReviewRefreshDetector {
	detector.admitWork = admit
	return detector
}

func (detector *ArtistMatchingReviewRefreshDetector) runCandidate(ctx context.Context, work func(context.Context) error) error {
	if detector.admitWork != nil {
		return detector.admitWork(ctx, work)
	}
	return work(ctx)
}

// WithArtistRetrieval is retained for existing wiring. Periodic review refresh
// is read-only and never initiates provider requests.
func (detector *ArtistMatchingReviewRefreshDetector) WithArtistRetrieval(_ *ProviderFetchService) *ArtistMatchingReviewRefreshDetector {
	return detector
}

func NewArtistMatchingReviewRefreshDetector(candidates artistMatchingReviewRefreshStore, evaluator *MatchingEvaluationService, runs matchingRunFenceReader) *ArtistMatchingReviewRefreshDetector {
	detector := &ArtistMatchingReviewRefreshDetector{
		candidates: candidates,
		evaluator:  evaluator,
		runs:       runs,
		pageSize:   artistMatchingReviewRefreshPageSize,
		maxPages:   artistMatchingReviewRefreshPagesPerRun,
	}
	if frozen, ok := candidates.(frozenMatchingReviewRefreshStore); ok {
		detector.frozen = frozen
	}
	return detector
}

// Refresh advances detector cursors through bounded candidate pages. Errors
// for individual rows are aggregated; the cursor still advances past them, so a
// persistently failing row is retried on a later pass instead of blocking the
// scan. Matching conflicts and deferred evaluations are benign: another
// authority, grouping, or evaluation already superseded the saved review.
func (detector *ArtistMatchingReviewRefreshDetector) Refresh(ctx context.Context) error {
	if detector == nil || detector.candidates == nil || detector.runs == nil || detector.evaluator == nil ||
		detector.evaluator.groups == nil || detector.evaluator.captures == nil || detector.evaluator.provider == nil ||
		detector.evaluator.results == nil || detector.evaluator.config == nil {
		return fmt.Errorf("artist matching review refresh detector is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	detector.mu.Lock()
	defer detector.mu.Unlock()
	pageSize, maxPages := detector.pageSize, detector.maxPages
	if pageSize < 1 {
		pageSize = artistMatchingReviewRefreshPageSize
	}
	if maxPages < 1 {
		maxPages = artistMatchingReviewRefreshPagesPerRun
	}
	var problems []error
	if detector.frozen != nil {
		problems = append(problems, detector.refreshFrozenCandidates(ctx, pageSize, maxPages)...)
	}
	if canonical, ok := detector.evaluator.results.(canonicalMatchingReviewDriftStore); ok {
		problems = append(problems, detector.refreshCanonicalDrift(ctx, canonical, pageSize, maxPages)...)
	}
	return errors.Join(problems...)
}

// refreshCanonicalDrift has an independent cursor and page budget so neither
// historical review scan can starve exact dependency invalidation. A
// historical frozen proof must never be automatically replayed.
func (detector *ArtistMatchingReviewRefreshDetector) refreshCanonicalDrift(ctx context.Context, store canonicalMatchingReviewDriftStore, pageSize, maxPages int) []error {
	var problems []error
	cursor, reachedEnd := detector.canonicalCursor, false
scan:
	for page := 0; page < maxPages; page++ {
		candidates, err := store.ListMatchingCanonicalReviewDrift(ctx, cursor, pageSize)
		if err != nil {
			problems = append(problems, fmt.Errorf("list canonical matching review drift after %s: %w", cursor, err))
			break
		}
		if len(candidates) == 0 {
			reachedEnd = true
			break
		}
		for _, candidate := range candidates {
			if err := ctx.Err(); err != nil {
				problems = append(problems, err)
				break scan
			}
			if candidate.GroupID == uuid.Nil {
				problems = append(problems, fmt.Errorf("canonical matching review drift candidate identity is invalid"))
				continue
			}
			err := detector.runCandidate(ctx, func(ctx context.Context) error {
				return runCanonicalReviewCandidate(ctx, store, candidate,
					detector.refreshCanonicalArtist, detector.refreshCanonicalManual, detector.refreshCanonicalFallback)
			})
			if errors.Is(err, persistence.ErrToolInstallationActive) {
				return problems
			}
			if err != nil && !errors.Is(err, errCanonicalReviewRetry) &&
				!errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) &&
				!isBenignArtistMatchingReviewRefreshError(err) {
				problems = append(problems, fmt.Errorf("refresh canonical matching review for group %s: %w", candidate.GroupID, err))
			}
			cursor = candidate.GroupID
			detector.canonicalCursor = cursor
		}
		if len(candidates) < pageSize {
			reachedEnd = true
			break
		}
	}
	if reachedEnd {
		detector.canonicalCursor = uuid.Nil
	}
	return problems
}

func runCanonicalReviewCandidate(ctx context.Context, store canonicalMatchingReviewDriftStore, candidate persistence.MatchingCanonicalReviewDrift, producers ...func(context.Context, persistence.MatchingCanonicalReviewDrift) (bool, error)) error {
	for _, produce := range producers {
		refreshed, err := produce(ctx, candidate)
		if err != nil || refreshed {
			return err
		}
	}
	_, err := store.MarkMatchingCanonicalReviewStale(ctx, candidate)
	return err
}

// refreshFrozenCandidates advances its own keyset cursor through bounded pages
// of published frozen artistless reviews. It shares the tick's page budget and
// leaves the legacy artist-review cursor and behavior untouched.
func (detector *ArtistMatchingReviewRefreshDetector) refreshFrozenCandidates(ctx context.Context, pageSize, maxPages int) []error {
	var problems []error
	cursor, reachedEnd := detector.frozenCursor, false
scan:
	for page := 0; page < maxPages; page++ {
		candidates, err := detector.frozen.ListFrozenMatchingReviewRefreshCandidates(ctx, cursor, pageSize)
		if err != nil {
			problems = append(problems, fmt.Errorf("list frozen matching review refresh candidates after %s: %w", cursor, err))
			break
		}
		if len(candidates) == 0 {
			reachedEnd = true
			break
		}
		for _, candidate := range candidates {
			if err := ctx.Err(); err != nil {
				problems = append(problems, err)
				break scan
			}
			if candidate.GroupID == uuid.Nil {
				problems = append(problems, fmt.Errorf("frozen matching review refresh candidate identity is invalid"))
				continue
			}
			err := detector.runCandidate(ctx, func(ctx context.Context) error {
				_, err := detector.frozen.RefreshFrozenMatchingReview(ctx, candidate)
				return err
			})
			if err == persistence.ErrToolInstallationActive {
				return problems
			}
			if err != nil {
				if !isBenignArtistMatchingReviewRefreshError(err) {
					problems = append(problems, fmt.Errorf("refresh frozen matching review for group %s: %w", candidate.GroupID, err))
				}
			}
			cursor = candidate.GroupID
			detector.frozenCursor = cursor
		}
		if len(candidates) < pageSize {
			reachedEnd = true
			break
		}
	}
	if reachedEnd {
		detector.frozenCursor = uuid.Nil
	}
	return problems
}

// canonicalArtistReviewSelection is derived only from one complete canonical
// membership/header snapshot. The dependency fence must travel with the
// selection and be checked again in the publication transaction.
type canonicalArtistReviewSelection struct {
	ReleaseIDs   []string
	Dependencies persistence.MatchingCanonicalDependencies
}

func selectCanonicalArtistReview(
	data persistence.MatchingCanonicalData,
	scope persistence.MatchingCanonicalScope,
	artistID string,
	captured []persistence.MatchingAcquisitionCapturedMember,
) (canonicalArtistReviewSelection, error) {
	var empty canonicalArtistReviewSelection
	deps := data.Dependencies
	if deps.SchemaVersion != persistence.MatchingCanonicalDependenciesSchemaVersion || deps.Scope != scope ||
		len(data.Missing) != 0 || len(data.MissingDiscographies) != 0 ||
		len(data.Discographies) != 1 || len(deps.Discographies) != 1 {
		return empty, fmt.Errorf("canonical artist review snapshot is incomplete")
	}
	catalog := data.Discographies[0]
	if catalog.Key.ProviderSourceID != scope.ProviderSourceID ||
		catalog.Key.ConfigurationIdentity != scope.ConfigurationIdentity ||
		catalog.Key.ArtistMBID != artistID || catalog.ContentRevision <= 0 ||
		catalog.LastVerifiedAt.IsZero() ||
		deps.Discographies[0] != (persistence.MatchingCanonicalDiscographyRef{ArtistMBID: artistID, ContentRevision: catalog.ContentRevision}) {
		return empty, fmt.Errorf("canonical artist review discography is invalid")
	}
	membership := make(map[string]bool, len(catalog.ReleaseKeys))
	for _, id := range catalog.ReleaseKeys {
		if membership[id] {
			return empty, fmt.Errorf("canonical artist review discography repeats a release")
		}
		membership[id] = true
	}
	if len(membership) == 0 || len(data.Entities) != len(membership)+1 || len(deps.Entities) != len(data.Entities) {
		return empty, fmt.Errorf("canonical artist review headers are incomplete")
	}
	refs := make(map[persistence.MatchingCanonicalEntityRef]bool, len(deps.Entities))
	for _, ref := range deps.Entities {
		if refs[ref] {
			return empty, fmt.Errorf("canonical artist review dependencies repeat an entity")
		}
		refs[ref] = true
	}
	headers := make([]persistence.MatchingCanonicalEntity, 0, len(membership))
	foundArtist := false
	for _, entity := range data.Entities {
		if !refs[entity.Ref] {
			return empty, fmt.Errorf("canonical artist review entity is not fenced")
		}
		delete(refs, entity.Ref)
		switch entity.Ref.Kind {
		case "artist":
			if foundArtist || entity.Ref.MBID != artistID {
				return empty, fmt.Errorf("canonical artist review artist differs from discovery")
			}
			if _, err := matchingCanonicalArtistName(entity); err != nil {
				return empty, err
			}
			foundArtist = true
		case "release":
			if !membership[entity.Ref.MBID] {
				return empty, fmt.Errorf("canonical artist review header is outside membership")
			}
			delete(membership, entity.Ref.MBID)
			headers = append(headers, entity)
		default:
			return empty, fmt.Errorf("canonical artist review has an unexpected entity")
		}
	}
	if !foundArtist || len(membership) != 0 || len(refs) != 0 {
		return empty, fmt.Errorf("canonical artist review snapshot does not match membership")
	}
	projected, err := matchingCanonicalReleaseHeaders(headers)
	if err != nil {
		return empty, err
	}
	selected, err := RankMatchingReleaseShortlist(captured, projected)
	if err != nil {
		return empty, err
	}
	return canonicalArtistReviewSelection{ReleaseIDs: selected, Dependencies: deps}, nil
}

// artistReviewProviderDependencies compares the saved provider fence with the
// committed snapshot read for the same historical scope. sameProvider is false
// when the snapshot belongs to another source or configuration; such a snapshot
// must never replace the saved review. With the same provider, unchanged
// reports whether both the accepted projection digest and every exact cache
// dependency revision still match.
func artistReviewProviderDependencies(fence persistence.IncomingMatchProviderFence, snapshot persistence.ProviderMatchingSnapshot) (sameProvider, unchanged bool) {
	if snapshot.Source.ID == uuid.Nil ||
		snapshot.Source.ID != fence.ProviderSourceID ||
		snapshot.Source.ProviderID != fence.ProviderID ||
		snapshot.Source.Namespace != fence.Namespace ||
		snapshot.Source.Endpoint != fence.Endpoint ||
		snapshot.Source.ConfigurationIdentity != fence.ConfigurationIdentity {
		return false, false
	}
	if snapshot.AcceptedProjectionRevision != fence.AcceptedProjectionRevision {
		return true, false
	}
	expected := fence.CacheRevisions
	if len(expected) == 0 && fence.CacheKey != "" {
		expected = map[string]*string{fence.CacheKey: fence.CacheRevision}
	}
	for key, revision := range expected {
		if !strings.HasPrefix(key, "release-lookup:") {
			continue
		}
		response, present := snapshot.Responses[key]
		if !present || !sameOptionalRevision(matchingCachedRevision(response), revision) {
			return true, false
		}
	}
	return true, true
}

// isBenignArtistMatchingReviewRefreshError treats a superseded authority or a
// deferred evaluation as a normal outcome of a runtime refresh: another writer
// already owns the current state, so this candidate must simply be skipped.
func isBenignArtistMatchingReviewRefreshError(err error) bool {
	return errors.Is(err, persistence.ErrIncomingMatchConflict) ||
		errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) ||
		errors.Is(err, ErrMatchingEvaluationDeferred) ||
		errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete)
}
