package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const (
	// matchingLocalRecheckOutageDelay asks the provider again soon enough to
	// notice recovery without treating the outage as a decision.
	matchingLocalRecheckOutageDelay = 15 * time.Minute

	// matchingLocalRecheckRetryDelay leaves the exact source veto in place while
	// accepted evidence cannot decide the comparison.
	matchingLocalRecheckRetryDelay = time.Hour
)

const (
	matchingLocalRecheckFailureOutage     = "outage"
	matchingLocalRecheckFailureIncomplete = "incomplete"
)

// matchingLocalRecheckRepository is the persistence boundary for the independent
// due recheck. Settlement revalidates the exact target, the accepted provider
// evidence and the Local catalog inside its own transaction; this service never
// writes those facts itself. Every method keeps the exact source veto unless an
// explicit settlement succeeds.
type matchingLocalRecheckRepository interface {
	CompareMatchingLocalRecheck(context.Context, persistence.MatchingLocalRecheckTarget, []persistence.MatchingProviderLayoutEvidence, string, func() error) (bool, error)
	RetireExactSupersededMatchingLocalRecheck(context.Context, uuid.UUID, time.Time) (bool, error)
	ReadExactDueMatchingLocalRecheck(context.Context, uuid.UUID, time.Time) (*persistence.MatchingLocalRecheckTarget, error)
	ReadMatchingLocalRecheckPublicationCandidates(context.Context, persistence.MatchingLocalRecheckTarget, persistence.MatchingLayoutDecision, uuid.UUID) (persistence.MatchingLocalRecheckPublicationPreflight, error)
	RetainMatchingLocalAssignment(context.Context, persistence.MatchingLocalRecheckTarget, []persistence.MatchingProviderLayoutEvidence, string) error
	PostponeMatchingLocalRecheck(context.Context, persistence.MatchingLocalRecheckTarget, time.Time) error
	ApplyMatchingLocalRecheck(context.Context, persistence.MatchingLocalRecheckTarget, []persistence.MatchingProviderLayoutEvidence, persistence.MatchingLayoutDecision, persistence.MatchingRecheckPublicationPlan, persistence.RiverInserter) error
	ReadMatchingLocalRecheckHandoffTarget(context.Context, uuid.UUID, time.Time, persistence.AutomaticFallbackProviderSource) (*persistence.MatchingLocalRecheckTarget, *persistence.MatchingLocalRecheckHandoff, error)
	DispatchMatchingLocalRecheck(context.Context, persistence.MatchingLocalRecheckTarget, persistence.AutomaticFallbackProviderSource, persistence.RiverInserter) error
	SaveMatchingLocalRecheckHandoff(context.Context, persistence.MatchingLocalRecheckTarget, persistence.AutomaticFallbackProviderSource, json.RawMessage, string, persistence.RiverInserter) error
}

// RunMatchingLocalRecheckDue dispatches only the due version captured by the
// delivery. Stale, settled and superseded deliveries do not inspect other rows.
func (service *MatchingLocalRecheckService) RunMatchingLocalRecheckDue(ctx context.Context, id uuid.UUID, due time.Time) error {
	if service == nil || service.repository == nil || service.retriever == nil {
		return fmt.Errorf("local matching recheck service is unavailable")
	}
	if id == uuid.Nil || due.IsZero() {
		return errors.New("local matching recheck due requires an ID and due time")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	retired, err := service.repository.RetireExactSupersededMatchingLocalRecheck(ctx, id, due)
	if err != nil {
		return fmt.Errorf("retire superseded Local matching recheck %s: %w", id, err)
	}
	if retired {
		return nil
	}
	target, err := service.repository.ReadExactDueMatchingLocalRecheck(ctx, id, due)
	if err != nil {
		return fmt.Errorf("read due Local matching recheck %s: %w", id, err)
	}
	if target == nil {
		return nil
	}
	if !target.MusicBrainzPreferred {
		return service.retain(ctx, *target, nil, "")
	}
	if len(target.Captures) == 0 || !matchingGroupAudioReady(target.Captures) {
		return nil // The due sweep re-reads readiness without spending a comparison.
	}
	if err := service.dispatch(ctx, target); err != nil {
		return fmt.Errorf("dispatch Local matching recheck %s: %w", id, err)
	}
	return nil
}

// matchingLocalRecheckPublicationPreparer freezes one bounded source-free
// provider-tag rewrite (or an exact no-op proof) for an already-published
// incumbent position. It performs no admission; only the winning comparison
// transaction may bind the preparation to a durable owner.
type matchingLocalRecheckPublicationPreparer interface {
	PrepareMatchingRecheckPublication(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (*persistence.MatchingRecheckPublicationPreparation, error)
	PrepareMatchingRecheckMovedPublication(context.Context, persistence.MatchingRecheckMoveSnapshot) (persistence.PublicationAdmission, error)
}

// matchingLocalRecheckMusicBrainzRetriever recovers the exact accepted
// MusicBrainz evidence for a saved Local recheck. It performs no writes and
// never applies a layout.
type matchingLocalRecheckMusicBrainzRetriever interface {
	ResolveCurrentMusicBrainzSource(context.Context) (persistence.AutomaticFallbackProviderSource, error)
	RetrieveMatchingLocalRecheckMusicBrainzAtSource(context.Context, []persistence.IncomingGroupingCapture, float64, persistence.AutomaticFallbackProviderSource) (catalog.Candidates, error)
	ResumeMatchingLocalRecheckMusicBrainz(context.Context, persistence.AutomaticFallbackProviderSource, []persistence.IncomingGroupingCapture, MatchingLocalRecheckRetrievalResult) (catalog.Candidates, error)
}

// MatchingLocalRecheckService advances due Local matching rechecks. The
// matching-local-recheck queue only dispatches and settles; the captured
// MusicBrainz provider queue performs the bounded retrieval. For each obligation
// it checks catalog priority before requesting or applying MusicBrainz.
// It either settles the veto (retain or apply) or postpones it. An
// outage, a definitive no-result without accepted evidence, an indeterminate
// provider answer, and a conflict are all distinct from a proved comparison and
// never release the veto.
type MatchingLocalRecheckService struct {
	repository   matchingLocalRecheckRepository
	retriever    matchingLocalRecheckMusicBrainzRetriever
	publications matchingLocalRecheckPublicationPreparer
	river        persistence.RiverInserter
	now          func() time.Time
}

func NewMatchingLocalRecheckService(repository matchingLocalRecheckRepository, retriever matchingLocalRecheckMusicBrainzRetriever) *MatchingLocalRecheckService {
	return &MatchingLocalRecheckService{repository: repository, retriever: retriever, now: time.Now}
}

// WithPublicationAdmission enables the same-position republication bridge. The
// route stays disabled until both a preparer and a River inserter are supplied:
// without them a winning comparison that meets an existing CURRENT postpones
// instead of silently skipping the provider rewrite.
func (service *MatchingLocalRecheckService) WithPublicationAdmission(preparer matchingLocalRecheckPublicationPreparer, river persistence.RiverInserter) *MatchingLocalRecheckService {
	if service != nil {
		service.publications = preparer
		service.river = river
	}
	return service
}

// dispatch reuses accepted evidence when possible. No HTTP request is made
// while holding the matching queue's slot.
func (service *MatchingLocalRecheckService) dispatch(ctx context.Context, target *persistence.MatchingLocalRecheckTarget) error {
	if service.river == nil {
		return errors.New("local matching recheck dispatch requires a River inserter")
	}
	source, err := service.retriever.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		if errors.Is(err, ErrMusicBrainzConfigurationMissing) {
			return service.postpone(ctx, *target, matchingLocalRecheckOutageDelay)
		}
		return fmt.Errorf("resolve MusicBrainz provider source: %w", err)
	}
	if target.HasFailedComparisons {
		// Recovery still has to observe changed cache evidence. Use the due
		// delivery itself on this same queue instead of continuously enqueueing
		// settlements for a failed comparison.
		current, handoff, err := service.repository.ReadMatchingLocalRecheckHandoffTarget(ctx, target.ID, target.Next, source)
		if err != nil || current == nil {
			return err
		}
		if handoff != nil {
			return service.resumeHandoff(ctx, current, handoff, source)
		}
	}
	err = service.repository.DispatchMatchingLocalRecheck(ctx, *target, source, service.river)
	if errors.Is(err, persistence.ErrCatalogDisabled) {
		return service.postpone(ctx, *target, matchingLocalRecheckOutageDelay)
	}
	return err
}

// ExecuteMatchingLocalRecheckFetch reads the current provider and target
// before performing HTTP and hands only accepted evidence to settlement.
func (service *MatchingLocalRecheckService) ExecuteMatchingLocalRecheckFetch(ctx context.Context, args persistence.MatchingLocalRecheckFetchArgs) error {
	if service == nil || service.repository == nil || service.retriever == nil || service.river == nil {
		return fmt.Errorf("local matching recheck service is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if args.RecheckID == uuid.Nil || args.Due.IsZero() {
		return nil
	}
	source, err := service.retriever.ResolveCurrentMusicBrainzSource(ctx)
	if errors.Is(err, ErrMusicBrainzConfigurationMissing) {
		return nil // The due dispatcher handles an unconfigured provider.
	}
	if err != nil {
		return err
	}
	target, handoff, err := service.repository.ReadMatchingLocalRecheckHandoffTarget(ctx, args.RecheckID, args.Due, source)
	if err != nil {
		return fmt.Errorf("read Local matching recheck retrieval target %s: %w", args.RecheckID, err)
	}
	if target == nil || handoff != nil {
		return nil
	}
	if !target.MusicBrainzPreferred {
		return service.retain(ctx, *target, nil, "")
	}
	if len(target.Captures) == 0 || !matchingGroupAudioReady(target.Captures) {
		return nil // The due sweep re-reads readiness without spending a comparison.
	}
	wait := persistence.IdentificationWait{ID: target.ID, Due: target.Next}
	identified, err := identifyMatchingGroup(ctx, service.retriever, target.Captures, wait)
	if err != nil {
		if errors.Is(err, persistence.ErrSourceAnalysisStale) {
			return ErrIdentificationPending
		}
		return err
	}
	if identified != nil {
		// Identification can settle after the initial target read. Use the same
		// capture snapshot for the extended search, its scores and the handoff.
		current, saved, err := service.repository.ReadMatchingLocalRecheckHandoffTarget(ctx, args.RecheckID, args.Due, source)
		if err != nil || current == nil || saved != nil {
			return err
		}
		if current.CaptureDigest != target.CaptureDigest {
			return ErrIdentificationPending
		}
		target = current
	}
	witness, err := matchingLocalRecheckWitness(*target)
	if err != nil {
		return err
	}
	retrieval, err := service.retriever.RetrieveMatchingLocalRecheckMusicBrainzAtSource(ctx, target.Captures, target.Threshold, source)
	if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil {
		return stop
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, mbcatalog.ErrSourceChanged) {
			return nil // The next dispatch captures the new configuration.
		}
		failure := matchingLocalRecheckFailureOutage
		if errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
			failure = matchingLocalRecheckFailureIncomplete
		}
		return service.repository.SaveMatchingLocalRecheckHandoff(ctx, *target, source, nil, failure, service.river)
	}
	result := matchingLocalRecheckRetrievalResult(retrieval)
	result.Owner = &MatchingLocalRecheckContinuationOwner{RecheckID: target.ID, Due: target.Next.UTC(), Target: witness}
	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode Local matching recheck retrieval: %w", err)
	}
	// Leave room for jsonb's expanded representation under the DB limit.
	if len(data) > persistence.MatchingLocalRecheckMaxRetrievalBytes/2 {
		return service.repository.SaveMatchingLocalRecheckHandoff(ctx, *target, source, nil, matchingLocalRecheckFailureIncomplete, service.river)
	}
	return service.repository.SaveMatchingLocalRecheckHandoff(ctx, *target, source, data, "", service.river)
}

// ExecuteMatchingLocalRecheckSettlement resumes scoring and settlement on the
// matching-local-recheck queue. The reconstructed snapshot is read from the
// accepted cache, never fetched over HTTP.
func (service *MatchingLocalRecheckService) ExecuteMatchingLocalRecheckSettlement(ctx context.Context, args persistence.MatchingLocalRecheckSettlementArgs) error {
	if service == nil || service.repository == nil || service.retriever == nil {
		return fmt.Errorf("local matching recheck service is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if args.RecheckID == uuid.Nil || args.Due.IsZero() || args.HandoffID == uuid.Nil {
		return nil
	}
	source, err := service.retriever.ResolveCurrentMusicBrainzSource(ctx)
	if errors.Is(err, ErrMusicBrainzConfigurationMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	target, handoff, err := service.repository.ReadMatchingLocalRecheckHandoffTarget(ctx, args.RecheckID, args.Due, source)
	if err != nil {
		return fmt.Errorf("read Local matching recheck settlement target %s: %w", args.RecheckID, err)
	}
	if target == nil || handoff == nil || handoff.ID != args.HandoffID {
		return nil
	}
	return service.resumeHandoff(ctx, target, handoff, source)
}

func (service *MatchingLocalRecheckService) resumeHandoff(ctx context.Context, target *persistence.MatchingLocalRecheckTarget, handoff *persistence.MatchingLocalRecheckHandoff, source persistence.AutomaticFallbackProviderSource) error {
	target.HandoffID = handoff.ID
	if !target.MusicBrainzPreferred {
		return service.retain(ctx, *target, nil, "")
	}
	if handoff.Failure != "" {
		switch handoff.Failure {
		case matchingLocalRecheckFailureOutage:
			return service.postpone(ctx, *target, matchingLocalRecheckOutageDelay)
		case matchingLocalRecheckFailureIncomplete:
			return service.postpone(ctx, *target, matchingLocalRecheckRetryDelay)
		default:
			return errors.New("unknown Local matching recheck retrieval failure")
		}
	}
	var retrieval catalog.Candidates
	var result MatchingLocalRecheckRetrievalResult
	var err error
	if err = json.Unmarshal(handoff.Retrieval, &result); err != nil {
		err = fmt.Errorf("%w: invalid durable retrieval", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	} else {
		err = validateLocalRecheckContinuationOwner(target, result.Owner)
	}
	if err == nil {
		retrieval, err = service.retriever.ResumeMatchingLocalRecheckMusicBrainz(ctx, source, target.Captures, result)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, mbcatalog.ErrSourceChanged) {
			return nil // The next dispatch captures the new configuration.
		}
		delay := matchingLocalRecheckOutageDelay
		if errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
			delay = matchingLocalRecheckRetryDelay
		}
		return errors.Join(fmt.Errorf("reload MusicBrainz Local recheck evidence: %w", err), service.postpone(ctx, *target, delay))
	}
	return service.settle(ctx, target, retrieval)
}

func validateLocalRecheckContinuationOwner(target *persistence.MatchingLocalRecheckTarget, owner *MatchingLocalRecheckContinuationOwner) error {
	if owner == nil || owner.RecheckID == uuid.Nil || owner.RecheckID != target.ID ||
		owner.Due.IsZero() || !owner.Due.Equal(target.Next) || !owner.Target.Matches(target) {
		return fmt.Errorf("%w: discovery continuation owner is missing or changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	return nil
}

// A partial cache or a temporarily missing analysis is not a failed
// comparison. Keep the veto and allow discovery to supply the missing inputs.
func localComparisonKey(input MatchingLayoutRecheckInput) (string, error) {
	mb := input.MusicBrainz
	if len(mb.Layouts) == 0 || len(mb.Releases) != len(mb.Layouts) || len(mb.Shortlist) != len(mb.Layouts) {
		return "", nil
	}
	view, conflicts, err := matchingLayoutStageFiles(input.Captures)
	if err != nil || matchingLayoutRecheckLocalPairs(view.Files, input.CurrentLocal, input.CurrentLocalAssignments) != "" {
		return "", nil
	}
	return layoutComparisonKey(input.Captures, view.Files, conflicts, mb, input.MusicBrainzAcoustIDScores, input.Threshold)
}

// Only the scored graph and the identities needed to project and validate its
// winner are shared across roles. Eligibility is checked by each caller.
func layoutComparisonKey(captures []persistence.IncomingGroupingCapture, files []IncomingFile, conflicts map[domain.MediaVariantID]bool,
	candidates catalog.Candidates, scores map[MatchingAcoustIDKey]float64, threshold float64,
) (string, error) {
	if len(candidates.Layouts) == 0 || len(candidates.Releases) != len(candidates.Layouts) || len(candidates.Shortlist) != len(candidates.Layouts) {
		return "", nil
	}
	stage, err := validateMatchingLayout(conflicts, candidates.Shortlist, candidates.Layouts, threshold)
	if err != nil || stage.Decision.Status == MatchingLayoutSelectionIndeterminate {
		return "", nil
	}
	sources, err := matchingSources(files, captures, false)
	if err != nil || len(sources) == 0 {
		return "", err
	}
	type edition struct {
		ID     uuid.UUID
		Tracks map[string]uuid.UUID
	}
	cards := make([]matching.TrialRelease, 0, len(candidates.Layouts))
	editions := make(map[string]edition, len(candidates.Layouts))
	acoustic := acousticByRecording(captures, scores)
	if len(acoustic) > 0 {
		members := make(map[string]bool, len(sources))
		for _, source := range sources {
			members[source.ID] = true
		}
		for _, scores := range acoustic {
			maps.DeleteFunc(scores, func(id string, _ float64) bool { return !members[id] })
		}
	}
	for i, layout := range candidates.Layouts {
		card, err := matchingEdition(candidates.Releases[i], layout, acoustic)
		if err != nil {
			return "", err
		}
		if card.ID != layout.ProviderKey {
			return "", catalog.ErrIncomplete
		}
		cards = append(cards, card)
		value := edition{ID: layout.ID, Tracks: make(map[string]uuid.UUID, len(layout.Tracks))}
		for _, track := range layout.Tracks {
			value.Tracks[matchingLayoutChoiceID(layout.ProviderKey, track.Medium, track.Position)] = track.ID
		}
		editions[layout.ProviderKey] = value
	}
	score, err := editionScoreDigest("", threshold, sources, cards)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	err = json.NewEncoder(hash).Encode([]any{score, editions})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (service *MatchingLocalRecheckService) settle(ctx context.Context, target *persistence.MatchingLocalRecheckTarget, retrieval catalog.Candidates) error {
	if len(retrieval.Evidence) == 0 {
		// A no-result without accepted provider evidence cannot retire the veto:
		// settlement must be able to revalidate that exact evidence later.
		return service.postpone(ctx, *target, matchingLocalRecheckRetryDelay)
	}
	if retrieval.CanonicalDependencies != nil {
		retrieval.Evidence = append([]persistence.MatchingProviderLayoutEvidence(nil), retrieval.Evidence...)
		retrieval.Evidence[len(retrieval.Evidence)-1].CanonicalDependencies = retrieval.CanonicalDependencies
		retrieval.Evidence[len(retrieval.Evidence)-1].CanonicalScoringDependencies = retrieval.CanonicalScoringDependencies
	}
	if retrieval.NoResult {
		return service.retain(ctx, *target, retrieval.Evidence, "")
	}
	input := MatchingLayoutRecheckInput{
		AuthorityMode:           "automatic",
		Captures:                target.Captures,
		MusicBrainz:             retrieval,
		CurrentLocal:            target.Local,
		CurrentLocalAssignments: target.Assignments,
		Threshold:               target.Threshold,
	}
	key, err := localComparisonKey(input)
	if err != nil {
		return fmt.Errorf("identify Local comparison inputs: %w", err)
	}
	if key == "" {
		return service.postpone(ctx, *target, matchingLocalRecheckRetryDelay)
	}
	var result MatchingLayoutRecheck
	var decision persistence.MatchingLayoutDecision
	calculated, err := service.repository.CompareMatchingLocalRecheck(ctx, *target, retrieval.Evidence, key, func() error {
		var compareErr error
		result, compareErr = RecheckMatchingLayout(ctx, input)
		// Only the pure comparison can report a direct parent interruption.
		// A timeout or another failure racing cancellation is still terminal.
		if compareErr == context.Canceled && ctx.Err() == context.Canceled {
			return persistence.ErrEditionInterrupted
		}
		if compareErr != nil {
			return fmt.Errorf("compare Local and MusicBrainz layouts: %w", compareErr)
		}
		if result.Status != MatchingLayoutRecheckMusicBrainz {
			return nil
		}
		decision, compareErr = result.MusicBrainz.DurableDecision()
		if compareErr != nil {
			return fmt.Errorf("project MusicBrainz layout decision: %w", compareErr)
		}
		if err := decision.Validate(target.Threshold, matchingLocalRecheckMembers(target.Captures), retrieval.Layouts); err != nil {
			return fmt.Errorf("validate MusicBrainz layout decision: %w", err)
		}
		return nil
	})
	if err != nil || !calculated {
		return err
	}
	if result.Status == MatchingLayoutRecheckMusicBrainz {
		err = service.apply(ctx, *target, retrieval.Evidence, decision)
		if errors.Is(err, persistence.ErrMatchingAlbumReview) {
			review := *target
			review.ReviewCandidate = &decision
			reason := "replacement_blocked"
			if len(decision.Assignments) < len(target.Assignments) {
				reason = "assignment_unconfirmed"
			}
			return service.retain(ctx, review, retrieval.Evidence, reason)
		}
		return err
	}
	// Complete accepted tracklists may prove that no candidate fits. A
	// malformed/incomplete provider answer or missing Local baseline
	// cannot make that decision.
	if result.MusicBrainz.Decision.Status == MatchingLayoutSelectionNone {
		return service.retain(ctx, *target, retrieval.Evidence, "")
	}
	return service.postpone(ctx, *target, matchingLocalRecheckRetryDelay)
}

func (service *MatchingLocalRecheckService) retain(ctx context.Context, target persistence.MatchingLocalRecheckTarget, evidence []persistence.MatchingProviderLayoutEvidence, reason string) error {
	if err := service.repository.RetainMatchingLocalAssignment(ctx, target, evidence, reason); err != nil {
		if errors.Is(err, persistence.ErrIncomingMatchConflict) {
			return service.postpone(ctx, target, matchingLocalRecheckRetryDelay)
		}
		return fmt.Errorf("retain Local matching assignment %s: %w", target.ID, err)
	}
	return nil
}

func (service *MatchingLocalRecheckService) apply(ctx context.Context, target persistence.MatchingLocalRecheckTarget, evidence []persistence.MatchingProviderLayoutEvidence, decision persistence.MatchingLayoutDecision) error {
	plan, err := service.publicationPlan(ctx, target, decision, evidence[len(evidence)-1].ProviderSourceID)
	if err != nil {
		if errors.Is(err, persistence.ErrIncomingMatchConflict) || errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			return service.postpone(ctx, target, matchingLocalRecheckRetryDelay)
		}
		return fmt.Errorf("prepare same-position republication for Local matching recheck %s: %w", target.ID, err)
	}
	err = service.repository.ApplyMatchingLocalRecheck(ctx, target, evidence, decision, plan, service.river)
	var coverPending *matchingMoveCoverPending
	if errors.As(err, &coverPending) {
		if preparer, ok := service.publications.(interface {
			prepareSelectedCoverDerivative(context.Context, []byte) error
		}); ok {
			if prepErr := preparer.prepareSelectedCoverDerivative(ctx, coverPending.original); prepErr != nil {
				return prepErr
			}
			// Re-derive the exact destination and its selected cover inside a
			// fresh transaction. A second change postpones rather than spinning.
			err = service.repository.ApplyMatchingLocalRecheck(ctx, target, evidence, decision, plan, service.river)
		}
	}
	if err != nil {
		if errors.Is(err, persistence.ErrIncomingMatchConflict) || errors.Is(err, persistence.ErrPublicationAdmissionConflict) ||
			errors.Is(err, persistence.ErrMatchingManualProtection) || (!target.Published && errors.Is(err, persistence.ErrMatchingAlbumReview)) {
			slog.WarnContext(ctx, "postpone blocked Local recheck",
				"recheck_id", target.ID, "phase", "apply", "reason", err)
			return service.postpone(ctx, target, matchingLocalRecheckRetryDelay)
		}
		return fmt.Errorf("apply MusicBrainz layout for Local matching recheck %s: %w", target.ID, err)
	}
	return nil
}

// publicationPlan takes the read-only preflight snapshot even when the bridge is
// disabled. Without the bridge it prepares no publications, so a winning
// comparison that meets an existing CURRENT still postpones.
func (service *MatchingLocalRecheckService) publicationPlan(ctx context.Context, target persistence.MatchingLocalRecheckTarget, decision persistence.MatchingLayoutDecision, providerSourceID uuid.UUID) (persistence.MatchingRecheckPublicationPlan, error) {
	plan := persistence.MatchingRecheckPublicationPlan{}
	if service.publications != nil && service.river == nil {
		return plan, errors.New("same-position republication requires a River inserter")
	}
	preflight, err := service.repository.ReadMatchingLocalRecheckPublicationCandidates(ctx, target, decision, providerSourceID)
	if err != nil {
		return plan, fmt.Errorf("read Local recheck publication preflight: %w", err)
	}
	plan.Observation = preflight.Observation
	if service.publications == nil {
		return plan, nil
	}
	plan.PrepareMove = service.publications.PrepareMatchingRecheckMovedPublication
	for _, candidate := range preflight.Candidates {
		preparation, err := service.publications.PrepareMatchingRecheckPublication(ctx, candidate.ReleaseID, candidate.PositionID, candidate.Generation)
		if err != nil {
			return plan, fmt.Errorf("prepare same-position publication at %s: %w", candidate.PositionID, err)
		}
		if preparation == nil {
			return plan, fmt.Errorf("prepare same-position publication at %s returned no preparation", candidate.PositionID)
		}
		switch {
		case preparation.Admission != nil && preparation.NoOp != nil:
			return plan, fmt.Errorf("prepare same-position publication at %s returned several preparations", candidate.PositionID)
		case preparation.Admission != nil:
			plan.Publications = append(plan.Publications, *preparation.Admission)
		case preparation.NoOp != nil:
			plan.NoOps = append(plan.NoOps, *preparation.NoOp)
		default:
			return plan, fmt.Errorf("prepare same-position publication at %s returned no decision", candidate.PositionID)
		}
	}
	return plan, nil
}

// postpone advances only the due time, so the exact source veto remains intact.
func (service *MatchingLocalRecheckService) postpone(ctx context.Context, target persistence.MatchingLocalRecheckTarget, delay time.Duration) error {
	now := service.now
	if now == nil {
		now = time.Now
	}
	next := now().UTC().Add(delay)
	if err := service.repository.PostponeMatchingLocalRecheck(ctx, target, next); err != nil {
		return fmt.Errorf("postpone Local matching recheck %s: %w", target.ID, err)
	}
	return nil
}

// matchingLocalRecheckMembers is the exact saved file set used by both sides of
// the comparison. Several captures may share one member.
func matchingLocalRecheckMembers(captures []persistence.IncomingGroupingCapture) []domain.MediaVariantID {
	members := make([]domain.MediaVariantID, 0, len(captures))
	seen := make(map[domain.MediaVariantID]struct{}, len(captures))
	for _, capture := range captures {
		if capture.VariantID == nil {
			continue
		}
		if _, ok := seen[*capture.VariantID]; ok {
			continue
		}
		seen[*capture.VariantID] = struct{}{}
		members = append(members, *capture.VariantID)
	}
	return members
}

func matchingLocalRecheckWitness(target persistence.MatchingLocalRecheckTarget) (MatchingLocalRecheckTargetWitness, error) {
	threshold, err := persistence.CanonicalMatchingLayoutThreshold(target.Threshold)
	if err != nil {
		return MatchingLocalRecheckTargetWitness{}, err
	}
	return MatchingLocalRecheckTargetWitness{Threshold: threshold, LocalDigest: target.LocalDigest, CaptureDigest: target.CaptureDigest}, nil
}

func matchingLocalRecheckRetrievalResult(retrieval catalog.Candidates) MatchingLocalRecheckRetrievalResult {
	return MatchingLocalRecheckRetrievalResult{
		Recovery:                     retrieval.Recovery,
		AlbumFirst:                   retrieval.AlbumFirst,
		CanonicalDependencies:        retrieval.CanonicalDependencies,
		CanonicalScoringDependencies: retrieval.CanonicalScoringDependencies,
		Evidence:                     retrieval.Evidence,
		Shortlist:                    retrieval.Shortlist,
		CacheKeys:                    retrieval.CacheKeys,
		SearchKeys:                   retrieval.SearchKeys,
		SearchScores:                 retrieval.SearchScores,
		NoResult:                     retrieval.NoResult,
		Reason:                       retrieval.Reason,
	}
}
