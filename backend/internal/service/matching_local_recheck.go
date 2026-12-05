package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const (
	// matchingLocalRecheckOutageDelay asks the provider again soon enough to
	// notice recovery without treating the outage as a decision.
	matchingLocalRecheckOutageDelay = 15 * time.Minute

	// matchingLocalRecheckRetryDelay leaves the exact source veto in place while
	// accepted evidence cannot decide the comparison.
	matchingLocalRecheckRetryDelay = time.Hour

	// MatchingLocalRecheckQueue carries scoring and settlement. Provider
	// retrieval is dispatched to the captured MusicBrainz provider queue.
	MatchingLocalRecheckQueue = "matching-local-recheck"
)

const (
	matchingLocalRecheckFailureOutage     = "outage"
	matchingLocalRecheckFailureIncomplete = "incomplete"
)

// MatchingLocalRecheckTargetWitness freezes the mutable comparison inputs that
// are not part of the recheck row's due version. The incumbent snapshot itself
// is write-once for a given row. A settlement whose witness no longer matches
// leaves the obligation due for the next dispatch.
type MatchingLocalRecheckTargetWitness struct {
	Threshold   string `json:"threshold"`
	LocalDigest string `json:"local_digest"`
}

// MatchingLocalRecheckFetchArgs is the durable provider retrieval for one Local
// recheck. RecheckID, Due, and the captured source/configuration identify the
// exact obligation; River uniqueness is keyed by the same values.
type MatchingLocalRecheckFetchArgs struct {
	RecheckID             uuid.UUID                         `json:"recheck_id"`
	Due                   time.Time                         `json:"due"`
	ProviderSourceID      uuid.UUID                         `json:"provider_source_id"`
	ProviderID            uuid.UUID                         `json:"provider_id"`
	Endpoint              string                            `json:"endpoint"`
	ConfigurationIdentity string                            `json:"configuration_identity"`
	Target                MatchingLocalRecheckTargetWitness `json:"target"`
}

func (MatchingLocalRecheckFetchArgs) Kind() string {
	return persistence.MatchingLocalRecheckFetchJobKind
}

func (args MatchingLocalRecheckFetchArgs) providerSource() persistence.AutomaticFallbackProviderSource {
	return persistence.AutomaticFallbackProviderSource{
		ID: args.ProviderSourceID, ProviderID: args.ProviderID,
		Endpoint: args.Endpoint, ConfigurationIdentity: args.ConfigurationIdentity,
	}
}

// MatchingLocalRecheckRetrievalResult is the bounded, accepted evidence handed
// from the provider queue to the matching-local-recheck queue. The full provider
// graph is never serialized: canonical lookup keys reconstruct it without HTTP,
// while run-owned search scores preserve discovery inputs for scoring.
type MatchingLocalRecheckRetrievalResult struct {
	Owner                        *MatchingLocalRecheckContinuationOwner                `json:"owner,omitempty"`
	CanonicalDependencies        *persistence.MatchingCanonicalDependencies            `json:"canonical_dependencies,omitempty"`
	CanonicalScoringDependencies *persistence.MatchingCanonicalDependencies            `json:"canonical_scoring_dependencies,omitempty"`
	Evidence                     []persistence.MatchingProviderLayoutEvidence          `json:"evidence,omitempty"`
	Shortlist                    []string                                              `json:"shortlist,omitempty"`
	CacheKeys                    []string                                              `json:"cache_keys,omitempty"`
	SearchKeys                   map[uuid.UUID]MatchingSearchKeys                      `json:"search_keys,omitempty"`
	SearchScores                 map[string]map[string]persistence.MatchingSearchScore `json:"search_scores"`
	NoResult                     bool                                                  `json:"no_result,omitempty"`
	Reason                       string                                                `json:"reason,omitempty"`
}

// MatchingLocalRecheckContinuationOwner binds discovery to the exact target
// whose provider retrieval produced it, including a definitive empty result.
type MatchingLocalRecheckContinuationOwner struct {
	RecheckID uuid.UUID                         `json:"recheck_id"`
	Due       time.Time                         `json:"due"`
	Target    MatchingLocalRecheckTargetWitness `json:"target"`
}

// MatchingLocalRecheckSettlementArgs resumes scoring and settlement for the
// exact due version. Failure carries the preserved outage/incomplete delay
// classification when retrieval could not produce accepted evidence.
type MatchingLocalRecheckSettlementArgs struct {
	RecheckID             uuid.UUID                           `json:"recheck_id"`
	Due                   time.Time                           `json:"due"`
	ProviderSourceID      uuid.UUID                           `json:"provider_source_id"`
	ProviderID            uuid.UUID                           `json:"provider_id"`
	Endpoint              string                              `json:"endpoint"`
	ConfigurationIdentity string                              `json:"configuration_identity"`
	Target                MatchingLocalRecheckTargetWitness   `json:"target"`
	Retrieval             MatchingLocalRecheckRetrievalResult `json:"retrieval"`
	Failure               string                              `json:"failure,omitempty"`
}

func (MatchingLocalRecheckSettlementArgs) Kind() string {
	return persistence.MatchingLocalRecheckSettlementJobKind
}

func (args MatchingLocalRecheckSettlementArgs) providerSource() persistence.AutomaticFallbackProviderSource {
	return persistence.AutomaticFallbackProviderSource{
		ID: args.ProviderSourceID, ProviderID: args.ProviderID,
		Endpoint: args.Endpoint, ConfigurationIdentity: args.ConfigurationIdentity,
	}
}

// matchingLocalRecheckRepository is the persistence boundary for the independent
// due recheck. Settlement revalidates the exact target, the accepted provider
// evidence and the Local catalog inside its own transaction; this service never
// writes those facts itself. Every method keeps the exact source veto unless an
// explicit settlement succeeds.
type matchingLocalRecheckRepository interface {
	RetireExactSupersededMatchingLocalRecheck(context.Context, uuid.UUID, time.Time) (bool, error)
	ReadExactDueMatchingLocalRecheck(context.Context, uuid.UUID, time.Time) (*persistence.MatchingLocalRecheckTarget, error)
	ReadMatchingLocalRecheckPublicationCandidates(context.Context, persistence.MatchingLocalRecheckTarget, persistence.MatchingLayoutDecision, uuid.UUID) ([]persistence.MatchingLocalRecheckPublicationCandidate, error)
	RetainMatchingLocalAssignment(context.Context, persistence.MatchingLocalRecheckTarget, []persistence.MatchingProviderLayoutEvidence) error
	PostponeMatchingLocalRecheck(context.Context, persistence.MatchingLocalRecheckTarget, time.Time) error
	ApplyMatchingLocalRecheck(context.Context, persistence.MatchingLocalRecheckTarget, []persistence.MatchingProviderLayoutEvidence, persistence.MatchingLayoutDecision, persistence.MatchingRecheckPublicationPlan, persistence.RiverInserter) error
	ReadMatchingLocalRecheckHandoffTarget(context.Context, uuid.UUID, time.Time, persistence.AutomaticFallbackProviderSource) (*persistence.MatchingLocalRecheckTarget, bool, error)
	MatchingLocalRecheckSettlementPending(context.Context, uuid.UUID, time.Time, string) (bool, error)
	EnqueueMatchingLocalRecheckRetrieval(context.Context, persistence.MatchingLocalRecheckTarget, persistence.AutomaticFallbackProviderSource, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) (bool, error)
	EnqueueMatchingLocalRecheckSettlement(context.Context, persistence.MatchingLocalRecheckTarget, persistence.AutomaticFallbackProviderSource, persistence.RiverInserter, river.JobArgs, *river.InsertOpts) (bool, error)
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
	RetrieveMatchingLocalRecheckMusicBrainzAtSource(context.Context, []persistence.IncomingGroupingCapture, float64, persistence.AutomaticFallbackProviderSource) (MatchingLocalRecheckMusicBrainzRetrieval, error)
	ResumeMatchingLocalRecheckMusicBrainz(context.Context, persistence.AutomaticFallbackProviderSource, MatchingLocalRecheckRetrievalResult) (MatchingLocalRecheckMusicBrainzRetrieval, error)
}

// MatchingLocalRecheckService advances due Local matching rechecks. The
// matching-local-recheck queue only dispatches and settles; the captured
// MusicBrainz provider queue performs the bounded retrieval. For each obligation
// it compares the exact incumbent Local sum with the new layout on the same saved
// inputs, and either settles the veto (retain or apply) or postpones it. An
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

// dispatch enqueues one bounded retrieval on the provider queue selected by the
// captured endpoint. No HTTP request is made while holding this queue's slot.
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
	witness, err := matchingLocalRecheckWitness(*target)
	if err != nil {
		return fmt.Errorf("capture Local matching recheck target witness: %w", err)
	}
	args := MatchingLocalRecheckFetchArgs{
		RecheckID: target.ID, Due: target.Next.UTC(),
		ProviderSourceID: source.ID, ProviderID: source.ProviderID,
		Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
		Target: witness,
	}
	options := persistence.MusicBrainzFetchOpts(source.Endpoint, &river.InsertOpts{
		MaxAttempts: 1,
		UniqueOpts:  river.UniqueOpts{ByArgs: true, ByState: matchingLocalRecheckActiveStates()},
	})
	if _, err := service.repository.EnqueueMatchingLocalRecheckRetrieval(
		ctx, *target, source, service.river, args, options,
	); err != nil {
		return fmt.Errorf("enqueue MusicBrainz Local recheck retrieval: %w", err)
	}
	return nil
}

// ExecuteMatchingLocalRecheckFetch performs only the captured provider
// retrieval and hands its bounded accepted evidence to the settlement queue. A
// stale due version, changed configuration, or already-ready continuation is a
// safe no-op; an outage or incomplete answer preserves its own retry delay.
func (service *MatchingLocalRecheckService) ExecuteMatchingLocalRecheckFetch(ctx context.Context, args MatchingLocalRecheckFetchArgs) error {
	if service == nil || service.repository == nil || service.retriever == nil {
		return fmt.Errorf("local matching recheck service is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	source := args.providerSource()
	target, current, err := service.repository.ReadMatchingLocalRecheckHandoffTarget(ctx, args.RecheckID, args.Due, source)
	if err != nil {
		return fmt.Errorf("read Local matching recheck retrieval target %s: %w", args.RecheckID, err)
	}
	if !current || target == nil {
		return nil
	}
	if !args.Target.matches(target) {
		return nil // The comparison inputs changed; leave the new due for dispatch.
	}
	pending, err := service.repository.MatchingLocalRecheckSettlementPending(ctx, args.RecheckID, args.Due, source.ConfigurationIdentity)
	if err != nil {
		return fmt.Errorf("read Local matching recheck continuation: %w", err)
	}
	if pending {
		return nil
	}
	retrieval, err := service.retriever.RetrieveMatchingLocalRecheckMusicBrainzAtSource(ctx, target.Captures, target.Threshold, source)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errMatchingLocalRecheckProviderChanged) {
			return nil // The next dispatch captures the new configuration.
		}
		failure := matchingLocalRecheckFailureOutage
		if errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
			failure = matchingLocalRecheckFailureIncomplete
		}
		return service.enqueueSettlement(ctx, *target, source, MatchingLocalRecheckRetrievalResult{}, failure)
	}
	result := matchingLocalRecheckRetrievalResult(retrieval)
	result.Owner = &MatchingLocalRecheckContinuationOwner{RecheckID: args.RecheckID, Due: args.Due.UTC(), Target: args.Target}
	return service.enqueueSettlement(ctx, *target, source, result, "")
}

// ExecuteMatchingLocalRecheckSettlement resumes scoring and settlement on the
// matching-local-recheck queue. The reconstructed snapshot is read from the
// accepted cache, never fetched over HTTP.
func (service *MatchingLocalRecheckService) ExecuteMatchingLocalRecheckSettlement(ctx context.Context, args MatchingLocalRecheckSettlementArgs) error {
	if service == nil || service.repository == nil || service.retriever == nil {
		return fmt.Errorf("local matching recheck service is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	source := args.providerSource()
	target, current, err := service.repository.ReadMatchingLocalRecheckHandoffTarget(ctx, args.RecheckID, args.Due, source)
	if err != nil {
		return fmt.Errorf("read Local matching recheck settlement target %s: %w", args.RecheckID, err)
	}
	if !current || target == nil {
		return nil
	}
	if !args.Target.matches(target) {
		return nil // The comparison inputs changed; leave the new due for dispatch.
	}
	if args.Failure != "" {
		switch args.Failure {
		case matchingLocalRecheckFailureOutage:
			return service.postpone(ctx, *target, matchingLocalRecheckOutageDelay)
		case matchingLocalRecheckFailureIncomplete:
			return service.postpone(ctx, *target, matchingLocalRecheckRetryDelay)
		default:
			return fmt.Errorf("unknown Local matching recheck retrieval failure %q", args.Failure)
		}
	}
	var retrieval MatchingLocalRecheckMusicBrainzRetrieval
	err = validateLocalRecheckContinuationOwner(args)
	if err == nil {
		retrieval, err = service.retriever.ResumeMatchingLocalRecheckMusicBrainz(ctx, source, args.Retrieval)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errMatchingLocalRecheckProviderChanged) {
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

func validateLocalRecheckContinuationOwner(args MatchingLocalRecheckSettlementArgs) error {
	owner := args.Retrieval.Owner
	if owner == nil || owner.RecheckID == uuid.Nil || owner.RecheckID != args.RecheckID ||
		owner.Due.IsZero() || !owner.Due.Equal(args.Due) || owner.Target != args.Target {
		return fmt.Errorf("%w: discovery continuation owner is missing or changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	return nil
}

func (service *MatchingLocalRecheckService) enqueueSettlement(ctx context.Context, target persistence.MatchingLocalRecheckTarget, source persistence.AutomaticFallbackProviderSource, retrieval MatchingLocalRecheckRetrievalResult, failure string) error {
	if service.river == nil {
		return errors.New("local matching recheck settlement requires a River inserter")
	}
	witness, err := matchingLocalRecheckWitness(target)
	if err != nil {
		return fmt.Errorf("capture Local matching recheck settlement witness: %w", err)
	}
	args := MatchingLocalRecheckSettlementArgs{
		RecheckID: target.ID, Due: target.Next.UTC(),
		ProviderSourceID: source.ID, ProviderID: source.ProviderID,
		Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
		Target: witness, Retrieval: retrieval, Failure: failure,
	}
	options := &river.InsertOpts{
		Queue:       MatchingLocalRecheckQueue,
		MaxAttempts: 1,
		UniqueOpts:  river.UniqueOpts{ByArgs: true, ByState: matchingLocalRecheckActiveStates()},
	}
	if _, err := service.repository.EnqueueMatchingLocalRecheckSettlement(
		ctx, target, source, service.river, args, options,
	); err != nil {
		return fmt.Errorf("enqueue Local matching recheck settlement: %w", err)
	}
	return nil
}

func (service *MatchingLocalRecheckService) settle(ctx context.Context, target *persistence.MatchingLocalRecheckTarget, retrieval MatchingLocalRecheckMusicBrainzRetrieval) error {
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
		return service.retain(ctx, *target, retrieval.Evidence)
	}
	result, err := RecheckMatchingLayout(ctx, MatchingLayoutRecheckInput{
		AuthorityMode:           "automatic",
		Captures:                target.Captures,
		MusicBrainzShortlist:    retrieval.Shortlist,
		MusicBrainzSnapshot:     retrieval.Snapshot,
		MusicBrainzSearchKeys:   retrieval.SearchKeys,
		CurrentLocal:            target.Local,
		CurrentLocalAssignments: target.Assignments,
		Threshold:               target.Threshold,
	})
	if err != nil {
		return errors.Join(fmt.Errorf("compare Local and MusicBrainz layouts: %w", err), service.postpone(ctx, *target, matchingLocalRecheckRetryDelay))
	}
	switch result.Status {
	case MatchingLayoutRecheckMusicBrainz:
		decision, err := result.MusicBrainz.DurableDecision()
		if err != nil {
			return errors.Join(fmt.Errorf("project MusicBrainz layout decision: %w", err), service.postpone(ctx, *target, matchingLocalRecheckRetryDelay))
		}
		if err := decision.Validate(MatchingLayoutPolicyVersion, target.Threshold, matchingLocalRecheckMembers(target.Captures), retrieval.Snapshot.Releases); err != nil {
			return errors.Join(fmt.Errorf("validate MusicBrainz layout decision: %w", err), service.postpone(ctx, *target, matchingLocalRecheckRetryDelay))
		}
		return service.apply(ctx, *target, retrieval.Evidence, decision)
	case MatchingLayoutRecheckRetained:
		return service.retain(ctx, *target, retrieval.Evidence)
	default:
		// Complete accepted tracklists may prove that no candidate fits. A
		// malformed/incomplete provider answer or missing Local baseline
		// cannot make that decision.
		if result.MusicBrainz.Decision.Status == MatchingLayoutSelectionNone {
			return service.retain(ctx, *target, retrieval.Evidence)
		}
		return service.postpone(ctx, *target, matchingLocalRecheckRetryDelay)
	}
}

func (service *MatchingLocalRecheckService) retain(ctx context.Context, target persistence.MatchingLocalRecheckTarget, evidence []persistence.MatchingProviderLayoutEvidence) error {
	if err := service.repository.RetainMatchingLocalAssignment(ctx, target, evidence); err != nil {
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
		if errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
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
		if errors.Is(err, persistence.ErrIncomingMatchConflict) || errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			slog.DebugContext(ctx, "postpone Local recheck after winning layout lost authority", "recheck", target.ID, "cause", err)
			return service.postpone(ctx, target, matchingLocalRecheckRetryDelay)
		}
		return fmt.Errorf("apply MusicBrainz layout for Local matching recheck %s: %w", target.ID, err)
	}
	return nil
}

// publicationPlan runs the bounded, read-only same-position preflight. With the
// bridge disabled it returns an empty plan, so a winning comparison that meets
// an existing CURRENT still postpones instead of claiming a no-op it did not
// prove.
func (service *MatchingLocalRecheckService) publicationPlan(ctx context.Context, target persistence.MatchingLocalRecheckTarget, decision persistence.MatchingLayoutDecision, providerSourceID uuid.UUID) (persistence.MatchingRecheckPublicationPlan, error) {
	plan := persistence.MatchingRecheckPublicationPlan{}
	if service.publications == nil {
		return plan, nil
	}
	if service.river == nil {
		return plan, errors.New("same-position republication requires a River inserter")
	}
	plan.PrepareMove = service.publications.PrepareMatchingRecheckMovedPublication
	candidates, err := service.repository.ReadMatchingLocalRecheckPublicationCandidates(ctx, target, decision, providerSourceID)
	if err != nil {
		return plan, fmt.Errorf("read same-position CURRENT candidates: %w", err)
	}
	for _, candidate := range candidates {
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
func matchingLocalRecheckMembers(captures []persistence.IncomingGroupingCapture) []uuid.UUID {
	members := make([]uuid.UUID, 0, len(captures))
	seen := make(map[uuid.UUID]struct{}, len(captures))
	for _, capture := range captures {
		if _, ok := seen[capture.VariantID]; ok {
			continue
		}
		seen[capture.VariantID] = struct{}{}
		members = append(members, capture.VariantID)
	}
	return members
}

func matchingLocalRecheckWitness(target persistence.MatchingLocalRecheckTarget) (MatchingLocalRecheckTargetWitness, error) {
	threshold, err := persistence.CanonicalMatchingLayoutThreshold(target.Threshold)
	if err != nil {
		return MatchingLocalRecheckTargetWitness{}, err
	}
	return MatchingLocalRecheckTargetWitness{Threshold: threshold, LocalDigest: target.LocalDigest}, nil
}

// matches reports whether the comparison inputs still equal the witness that
// produced the retrieved shortlist. A mismatch leaves the obligation untouched.
func (witness MatchingLocalRecheckTargetWitness) matches(target *persistence.MatchingLocalRecheckTarget) bool {
	if target == nil {
		return false
	}
	threshold, err := persistence.CanonicalMatchingLayoutThreshold(target.Threshold)
	return err == nil && witness.Threshold == threshold && witness.LocalDigest == target.LocalDigest
}

func matchingLocalRecheckRetrievalResult(retrieval MatchingLocalRecheckMusicBrainzRetrieval) MatchingLocalRecheckRetrievalResult {
	return MatchingLocalRecheckRetrievalResult{
		CanonicalDependencies:        retrieval.CanonicalDependencies,
		CanonicalScoringDependencies: retrieval.CanonicalScoringDependencies,
		Evidence:                     retrieval.Evidence,
		Shortlist:                    retrieval.Shortlist,
		CacheKeys:                    retrieval.CacheKeys,
		SearchKeys:                   retrieval.SearchKeys,
		SearchScores:                 retrieval.Snapshot.SearchScores,
		NoResult:                     retrieval.NoResult,
		Reason:                       retrieval.Reason,
	}
}

func matchingLocalRecheckActiveStates() []rivertype.JobState {
	return []rivertype.JobState{
		rivertype.JobStateAvailable,
		rivertype.JobStatePending,
		rivertype.JobStateRunning,
		rivertype.JobStateRetryable,
		rivertype.JobStateScheduled,
	}
}
