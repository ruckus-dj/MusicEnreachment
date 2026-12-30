package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// CurrentFirstPublicationScope retains the exact dispatch grant independently
// of the album job's lifetime. Only the admitted position can be returned.
type CurrentFirstPublicationScope struct {
	LocalSelection    *localFirstSelection              `json:"local_selection,omitempty"`
	Version           int                               `json:"version"`
	Album             PublicationAutoAlbumRequest       `json:"album"`
	ExplicitReleaseID uuid.UUID                         `json:"explicit_release_id,omitempty"`
	Receipt           *MatchingReceiptPublicationSource `json:"receipt,omitempty"`
	PositionID        uuid.UUID                         `json:"position_id"`
	AssociationID     uuid.UUID                         `json:"association_id"`
	Namespace         CurrentFirstPublicationNamespace  `json:"namespace"`
}

func (scope CurrentFirstPublicationScope) ReleaseID() uuid.UUID {
	if scope.ExplicitReleaseID != uuid.Nil {
		return scope.ExplicitReleaseID
	}
	return scope.Album.ReleaseID
}

// CurrentFirstPublicationNamespace retains the rendered request as well as the
// independently reserved native path. The rendered request prevents a stale
// reservation (including a collision-suffixed leaf) from masking a retarget.
type CurrentFirstPublicationNamespace struct {
	OutputRoot string                           `json:"output_root"`
	Rendered   []publication.NamespaceCandidate `json:"rendered"`
}

type CurrentFirstPublicationStart struct {
	GenreArtistDigest string `json:"genre_artist_digest,omitempty"`

	Version         int                          `json:"version"`
	Inputs          PublicationInputs            `json:"inputs"`
	Lyrics          PublicationPreparedLyrics    `json:"lyrics"`
	LyricsLookupKey string                       `json:"lyrics_lookup_key,omitempty"`
	Cover           currentFirstPublicationCover `json:"cover"`
	ToolsRoot       string                       `json:"tools_root"`
}

type currentFirstPublicationCover struct {
	Revision         int64      `json:"revision"`
	Mode             string     `json:"mode"`
	State            string     `json:"state"`
	Generation       *uuid.UUID `json:"generation,omitempty"`
	OriginalSHA256   []byte     `json:"original_sha256,omitempty"`
	TransformVersion int        `json:"transform_version,omitempty"`
	DerivativeState  string     `json:"derivative_state,omitempty"`
	DerivativeSHA256 []byte     `json:"derivative_sha256,omitempty"`
}

func currentFirstCoverBinding(input PublicationAttemptCoverInput) currentFirstPublicationCover {
	return currentFirstPublicationCover{
		Revision: input.Revision, Mode: input.Mode, State: input.State, Generation: input.Generation, OriginalSHA256: input.SHA256,
		TransformVersion: input.TransformVersion, DerivativeState: string(input.Derivative.State),
		DerivativeSHA256: input.Derivative.SHA256,
	}
}

type CurrentFirstPublicationPlan struct {
	Namespace       CurrentFirstPublicationNamespace
	ToolsRoot       string
	Source          PublicationSourceSelection
	Lyrics          PublicationPreparedLyrics
	LyricsLookupKey string
	Inputs          PublicationInputs
}

type CurrentFirstLyricsReader func(string) (*PublicationFirstLyricsResult, error)

type CurrentFirstPublicationIntent struct {
	Audio          PublicationAudioInput
	SourceMode     string
	Format         publication.AudioPublicationFormat
	PreparedLyrics *PublicationPreparedLyrics
}

type CurrentFirstPublicationPlanner func(context.Context, CurrentFirstPublicationScope, FirstPublicationAdmissionSnapshot, CurrentFirstPublicationIntent, CurrentFirstLyricsReader) (*CurrentFirstPublicationPlan, error)

var ErrCurrentFirstPublicationManualTakeover = errors.New("current automatic first publication requires manual source selection")
var ErrCurrentFirstPublicationLyricsNeedPreparation = errors.New("current first publication lyrics need preparation")

// publicationExecutionInputs never substitutes admission projections for a
// worker-start plan on a current-read attempt.
func publicationExecutionInputs(attempt *TrackPublicationAttempt) (PublicationInputs, error) {
	if attempt.CurrentFirstScope == nil {
		if start := attempt.ExecutionStart; start != nil {
			if start.Version != 1 || start.Inputs.Validate() != nil {
				return PublicationInputs{}, errors.New("publication execution start plan is invalid")
			}
			return start.Inputs.Clone(), nil
		}
		if start := attempt.ManualRewriteStart; start != nil {
			if start.Version != 1 || !validManualRewriteExecution(start.Inputs) ||
				start.Candidate != nil && !validManualRewriteIdentity(start.Candidate) {
				return PublicationInputs{}, errors.New("manual rewrite start plan is invalid")
			}
			return start.Inputs.Clone(), nil
		}
		if attempt.SourceRepublishStart != nil {
			start := attempt.SourceRepublishStart
			if start.Version != 1 || !validSourceRepublishPreparation(start.Inputs) {
				return PublicationInputs{}, errors.New("source republish start plan is invalid")
			}
			return start.Inputs.Clone(), nil
		}
		input, err := DecodePublicationInputs(attempt.FrozenInputs)
		if err == nil && input.SourceRepublish != nil && input.SourceRepublish.OutputRoot != "" {
			return PublicationInputs{}, errors.New("source republish start plan is unavailable")
		}
		return input, err
	}
	start := attempt.CurrentFirstStart
	if start == nil || start.Version != 1 || start.Lyrics.Validate() != nil ||
		!publicationFirstAudioCandidateInput(attempt, start.Inputs) {
		return PublicationInputs{}, errors.New("current first publication start plan is unavailable")
	}
	return start.Inputs.Clone(), nil
}

// CurrentFirstPublicationContentionError reports a known PostgreSQL rollback
// from the pre-file start transaction. It is not a delivery retry instruction.
type CurrentFirstPublicationContentionError struct {
	Cause error
}

func (err *CurrentFirstPublicationContentionError) Error() string { return err.Cause.Error() }
func (err *CurrentFirstPublicationContentionError) Unwrap() error { return err.Cause }

// StartCurrentFirstPublication captures the inputs just before preparation. It
// never refreshes an artifact that has already been handed off for install.
// A return commits both the disposition of this attempt and dispatcher demand.
func (repository *SetupManagerRepository) StartCurrentFirstPublication(ctx context.Context, guard PublicationDeliveryGuard, sourceReady bool, client RiverInserter) (*TrackPublicationAttempt, bool, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return nil, false, err
	}
	var delivery *publicationDeliverySnapshot
	var snapshot *currentFirstPlanSnapshot
	returned := false
	diagnosticSaved := false
	returnFacts := publicationReturnDiagnostic
	err := repository.db.RunInTx(ctx, publicationStartSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		var err error
		delivery, err = readPublicationStartDelivery(ctx, tx, guard, "start current first publication")
		if err != nil || delivery == nil {
			return err
		}
		attempt := &delivery.Attempt
		if attempt.Phase != "preparing" || delivery.Operation.Stage != "preparing" || attempt.CurrentFirstScope == nil ||
			attempt.PreparedCandidate != nil || delivery.Queue != publication.PreparationQueue {
			return ErrPublicationAdmissionConflict
		}
		if !sourceReady && attempt.CurrentFirstScope.ExplicitReleaseID != uuid.Nil {
			return ErrPublicationAdmissionConflict
		}
		snapshot, err = readCurrentFirstPlanSnapshot(ctx, tx, attempt, guard)
		return err
	})
	if err != nil || delivery == nil {
		if err != nil {
			err = currentFirstPublicationStartError(err)
		}
		return nil, false, err
	}
	attempt := &delivery.Attempt
	explicit := attempt.CurrentFirstScope.ExplicitReleaseID != uuid.Nil
	start, planErr := planCurrentFirstSnapshot(ctx, snapshot, attempt, guard, &returnFacts)
	needsLyrics := errors.Is(planErr, ErrCurrentFirstPublicationLyricsNeedPreparation) && explicit
	manualTakeover := errors.Is(planErr, ErrCurrentFirstPublicationManualTakeover)
	if planErr != nil && !needsLyrics && !manualTakeover {
		return nil, false, currentFirstPublicationStartError(planErr)
	}
	err = repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if needsLyrics {
			current, err := readCurrentFirstPlanSnapshot(ctx, tx, attempt, guard)
			if err != nil {
				return err
			}
			if !sameCurrentFirstPlanSnapshot(snapshot, current) {
				return ErrPublicationAdmissionConflict
			}
			if err := requeueCurrentFirstLyrics(ctx, tx, delivery, client); err != nil {
				return err
			}
			returned = true
			return nil
		}
		if start != nil {
			live, err := checkCurrentFirstHeldAuthority(ctx, tx, attempt, guard, start.Inputs, false)
			if err != nil {
				return err
			}
			if !live {
				start = nil
			}
		}
		if start == nil || !sourceReady {
			if explicit {
				// Returning an explicit grant to the album dispatcher would
				// authorize a different source or destination.
				return ErrPublicationAdmissionConflict
			}
			// Snapshot the returning track's still-bound delivery before
			// rearming dispatcher work and releasing the track's claim.
			if err := checkPublicationStartDelivery(ctx, tx, delivery); err != nil {
				return err
			}
			current, err := readCurrentFirstPlanSnapshot(ctx, tx, attempt, guard)
			if err != nil {
				return err
			}
			if !sameCurrentFirstPlanSnapshot(snapshot, current) {
				return ErrPublicationAdmissionConflict
			}
			hold, err := readPublicationHandoffHold(ctx, tx, guard)
			if err != nil {
				return err
			}
			toolHold, err := readPublicationStartToolHold(ctx, tx, guard.OperationID)
			if err != nil {
				return err
			}
			if snapshot != nil && (!reflect.DeepEqual(snapshot.hold, hold) || snapshot.toolHold != toolHold) {
				return ErrPublicationAdmissionConflict
			}
			if err := returnCurrentFirstStartTx(ctx, tx, delivery, hold, toolHold, client, manualTakeover); err != nil {
				return err
			}
			diagnosticSaved, err = writePublicationReturnDiagnosticTx(ctx, tx, guard, returnFacts)
			if err != nil {
				return err
			}
			returned = true
			return nil
		}
		if err := savePublicationStartReceipt(ctx, tx, delivery, "current_first_start", start); err != nil {
			return err
		}
		current, err := readCurrentFirstPlanSnapshot(ctx, tx, attempt, guard)
		if err != nil {
			return err
		}
		if !sameCurrentFirstPlanSnapshot(snapshot, current) {
			return ErrPublicationAdmissionConflict
		}
		if err := pinPublicationStartTools(ctx, tx, attempt.OperationID, snapshot.toolHold, start.Inputs.Tools); err != nil {
			return err
		}
		live, err := checkCurrentFirstHeldAuthority(ctx, tx, attempt, guard, start.Inputs, false)
		if err != nil || !live {
			return errors.Join(err, ErrPublicationAdmissionConflict)
		}
		return checkPublicationStartDelivery(ctx, tx, delivery)
	})
	if err != nil {
		return nil, false, currentFirstPublicationStartError(err)
	}
	if diagnosticSaved {
		deliverydiagnostic.ReportCommittedFailure(ctx, returnFacts)
	}
	if returned {
		return nil, true, nil
	}
	attempt.CurrentFirstStart = start
	return attempt, false, nil
}

func currentFirstPublicationStartError(err error) error {
	wrapped := fmt.Errorf("start current first publication: %w", err)
	// Follow only a single cause. A joined failure might contain other errors
	// for which the start transaction cannot promise a safe retry.
	cause := err
	for next := errors.Unwrap(cause); next != nil; next = errors.Unwrap(cause) {
		cause = next
	}
	if postgres, ok := cause.(interface{ SQLState() string }); ok {
		switch postgres.SQLState() {
		case "55P03", "40001", "40P01": // lock not available, serialization failure, deadlock detected
			return &CurrentFirstPublicationContentionError{Cause: wrapped}
		}
	}
	return wrapped
}

func checkCurrentFirstPlan(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, guard PublicationDeliveryGuard) (*CurrentFirstPublicationStart, error) {
	snapshot, err := readCurrentFirstPlanSnapshot(ctx, tx, attempt, guard)
	if err != nil {
		return nil, err
	}
	start, err := planCurrentFirstSnapshot(ctx, snapshot, attempt, guard, nil)
	if err != nil || start == nil {
		return start, err
	}
	if live, err := checkCurrentFirstHeldAuthority(ctx, tx, attempt, guard, start.Inputs, false); err != nil || !live {
		return nil, err
	}
	return start, nil
}

type currentFirstPlanSnapshot struct {
	library    FirstPublicationAdmissionSnapshot
	admitted   PublicationInputs
	lyrics     *PublicationFirstLyricsResult
	coverReady bool
	hold       *PublicationSourceHold
	toolHold   uuid.UUID
}

func sameCurrentFirstPlanSnapshot(left, right *currentFirstPlanSnapshot) bool {
	if left == nil || right == nil {
		return left == right
	}
	l, r := *left, *right
	l.library, r.library = FirstPublicationAdmissionSnapshot{}, FirstPublicationAdmissionSnapshot{}
	return reflect.DeepEqual(l, r) && samePublicationStartPlanningLibrary(left.library, right.library)
}

func readCurrentFirstPlanSnapshot(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, guard PublicationDeliveryGuard) (*currentFirstPlanSnapshot, error) {
	scope := attempt.CurrentFirstScope
	if scope == nil || scope.Version != 1 || scope.PositionID != attempt.PositionID ||
		scope.ReleaseID() == uuid.Nil || scope.AssociationID == uuid.Nil || guard.PlanCurrentFirst == nil {
		return nil, errors.New("current first publication scope or planner is unavailable")
	}
	explicit := scope.ExplicitReleaseID != uuid.Nil
	if !explicit && (scope.Album.OutputEpoch != attempt.Epoch || len(scope.Album.PositionWorkIDs(scope.PositionID)) == 0) {
		return nil, errors.New("current first publication album scope is unavailable")
	}
	admitted, err := DecodePublicationInputs(attempt.FrozenInputs)
	if err != nil || admitted.Audio == nil {
		return nil, errors.Join(err, errors.New("current first publication source witness is unavailable"))
	}
	snapshot := &currentFirstPlanSnapshot{admitted: admitted, coverReady: true}
	err = readLibraryFirstPublicationContextTx(ctx, tx, scope.ReleaseID(), scope.PositionID, &snapshot.library.Context)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if snapshot.library.Context.Library.Current != nil || snapshot.library.Context.Library.ActiveAttempt == nil ||
		snapshot.library.Context.Library.ActiveAttempt.ID != attempt.OperationID {
		return nil, nil
	}
	if err := readPublicationPlanningSettings(ctx, tx, &snapshot.library); err != nil {
		return nil, err
	}
	snapshot.lyrics, err = readPublicationFirstLyricsResult(ctx, tx, scope.PositionID)
	if err != nil {
		return nil, err
	}
	snapshot.hold, err = readPublicationHandoffHold(ctx, tx, guard)
	if err != nil {
		return nil, err
	}
	snapshot.toolHold, err = readPublicationStartToolHold(ctx, tx, attempt.OperationID)
	if err != nil {
		return nil, err
	}
	if !explicit {
		snapshot.coverReady, err = automaticAlbumSnapshotCover(ctx, tx, snapshot.library.Context)
	}
	return snapshot, err
}

func readPublicationPlanningSettings(ctx context.Context, tx bun.Tx, snapshot *FirstPublicationAdmissionSnapshot) error {
	var values []AppSetting
	if err := tx.NewSelect().Model(&values).Where("setting_name IN (?)", bun.List(publicationPlanningKeys)).Scan(ctx); err != nil {
		return err
	}
	snapshot.Settings = make(map[string]string, len(values))
	for _, setting := range values {
		snapshot.Settings[setting.Name] = setting.Value
	}
	return tx.NewSelect().Model(&snapshot.Installations).
		Where("package_kind='ffmpeg' AND state='ready'").Order("id").Scan(ctx)
}

func planCurrentFirstSnapshot(ctx context.Context, snapshot *currentFirstPlanSnapshot, attempt *TrackPublicationAttempt, guard PublicationDeliveryGuard, facts *deliverydiagnostic.Facts) (*CurrentFirstPublicationStart, error) {
	if snapshot == nil {
		return nil, nil
	}
	scope := attempt.CurrentFirstScope
	explicit := scope.ExplicitReleaseID != uuid.Nil
	admitted := snapshot.admitted
	source := snapshot.library.Context.metadataSource()
	if source != admitted.MetadataSource {
		if facts != nil && deliverydiagnostic.ReportInputDifference(ctx, "metadata_source", admitted.MetadataSource != (PublicationMetadataSource{}), source != (PublicationMetadataSource{}), true) {
			facts.Reason = "inputs_changed"
		}
		return nil, nil
	}
	intent := CurrentFirstPublicationIntent{
		Audio: *admitted.Audio, SourceMode: admitted.SourceAuthorityMode, Format: admitted.Format,
		PreparedLyrics: attempt.PreparedLyrics,
	}
	plan, err := (*guard.PlanCurrentFirst)(ctx, *scope, snapshot.library, intent, func(key string) (*PublicationFirstLyricsResult, error) {
		return snapshot.lyrics.forKey(key), nil
	})
	if err != nil || plan == nil {
		return nil, err
	}
	if plan.Inputs.MetadataSource != (PublicationMetadataSource{}) && plan.Inputs.MetadataSource != source {
		return nil, nil
	}
	plan.Inputs.MetadataSource = source
	if facts != nil {
		switch {
		case scope.Namespace.OutputRoot != plan.Namespace.OutputRoot:
			deliverydiagnostic.ReportInputDifference(ctx, "output_root", scope.Namespace.OutputRoot != "", plan.Namespace.OutputRoot != "", true)
			facts.Reason = "inputs_changed"
		case !reflect.DeepEqual(scope.Namespace.Rendered, plan.Namespace.Rendered):
			deliverydiagnostic.ReportInputDifference(ctx, "rendered_path", scope.Namespace.Rendered != nil, plan.Namespace.Rendered != nil, true)
			facts.Reason = "inputs_changed"
		case !explicit && !samePublicationTools(admitted.Tools, plan.Inputs.Tools):
			deliverydiagnostic.ReportInputDifference(ctx, "tool_selection", admitted.Tools != nil, plan.Inputs.Tools != nil, true)
			facts.Reason = "inputs_changed"
		}
	}
	if !publicationFirstAudioCandidateInput(attempt, plan.Inputs) ||
		plan.Inputs.SourceAuthorityMode != admitted.SourceAuthorityMode || plan.Lyrics.Validate() != nil ||
		!reflect.DeepEqual(scope.Namespace, plan.Namespace) ||
		(!explicit && !samePublicationTools(admitted.Tools, plan.Inputs.Tools)) ||
		plan.Inputs.Audio.AudioFacts.StreamIndex != admitted.Audio.AudioFacts.StreamIndex ||
		!publicationSourceMatchesInput(plan.Source, *admitted.Audio) ||
		(!explicit && !slices.Contains(scope.Album.PositionWorkIDs(scope.PositionID), plan.Source.WorkID)) {
		return nil, nil
	}
	if !explicit && (!snapshot.coverReady || snapshot.toolHold != plan.Inputs.Tools[0].InstallationID) {
		return nil, nil
	}
	cover := snapshot.library.Context.EffectiveCoverInput
	if cover.State == "value" && cover.Derivative.State == "" {
		return nil, nil
	}
	cover.OperationID, cover.PositionID = attempt.OperationID, attempt.PositionID
	if err := validateAttemptCoverInput(cover); err != nil {
		return nil, err
	}
	return &CurrentFirstPublicationStart{
		Version: 1, Inputs: plan.Inputs, Lyrics: plan.Lyrics,
		GenreArtistDigest: snapshot.library.Context.GenreArtistDigest,
		Cover:             currentFirstCoverBinding(cover), ToolsRoot: plan.ToolsRoot, LyricsLookupKey: plan.LyricsLookupKey,
	}, nil
}

func checkCurrentFirstHeldAuthority(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, guard PublicationDeliveryGuard, input PublicationInputs, settling bool) (bool, error) {
	var hold PublicationSourceHold
	query := tx.NewSelect().Model(&hold).Where("operation_id=?", guard.OperationID)
	err := query.Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if input.Audio == nil || hold.ApplicationAttempt != guard.ApplicationAttempt || hold.RiverJobID != guard.RiverJobID ||
		hold.Epoch != attempt.Epoch || !publicationSourceHoldMatchesFrozenAudio(hold, *input.Audio) {
		return false, nil
	}
	scope := attempt.CurrentFirstScope
	if scope.Receipt != nil {
		if err := readMatchingReceiptPublicationSource(ctx, tx, scope.ReleaseID(), scope.PositionID, input.Audio.MediaVariantID, *scope.Receipt); err != nil {
			if errors.Is(err, ErrPublicationAdmissionConflict) {
				return false, nil
			}
			return false, err
		}
	}
	var association uuid.UUID
	err = tx.NewRaw(`SELECT a.id FROM release_track p JOIN track_source a ON a.track_id=p.track_id
		WHERE p.id=? AND p.release_id=? AND a.id=? AND a.media_variant_id=? AND a.selected AND a.compatible
		AND (? OR a.decision_method='automatic')`, attempt.PositionID, scope.ReleaseID(),
		scope.AssociationID, input.Audio.MediaVariantID, scope.ExplicitReleaseID != uuid.Nil).Scan(ctx, &association)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	live, err := checkPreparedPublicationSourceTx(ctx, tx, guard, input, hold, settling)
	if err != nil || !live {
		return false, err
	}
	target, err := firstPublicationManifestFileNode(attempt)
	if err == nil {
		err = checkPublicationTargetNamespace(ctx, tx, attempt, target.CanonicalKey, target.RelativePath)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func sameCurrentFirstPlan(start, current *CurrentFirstPublicationStart) bool {
	if start == nil || current == nil {
		return false
	}
	left, right := *start, *current
	left.Inputs, right.Inputs = start.Inputs.Clone(), current.Inputs.Clone()
	if left.Inputs.Audio != nil && right.Inputs.Audio != nil {
		// Its relevant tags, exact provider lookup key and resulting lyrics
		// have all been compared separately. Do not compare unused tag values
		// or the ID of their metadata result as if they were audio facts.
		left.Inputs.Audio.AnalysedMetadata, right.Inputs.Audio.AnalysedMetadata = nil, nil
	}
	// A pending draft may change mode or revision without replacing the
	// selected original or the immutable derivative used by the candidate.
	left.Cover.Mode, left.Cover.Revision = right.Cover.Mode, right.Cover.Revision
	if left.Inputs.InitialLyrics != nil && right.Inputs.InitialLyrics != nil {
		// Compare effective lyrics and its desired authority, not the revision of
		// the entire position envelope (which includes unrelated fields).
		left.Inputs.InitialLyrics.ExpectedMetadataRevision = right.Inputs.InitialLyrics.ExpectedMetadataRevision
	}
	return reflect.DeepEqual(left, right)
}

func currentFirstStartCover(ctx context.Context, tx bun.IDB, attempt *TrackPublicationAttempt, includeBytes bool) (PublicationAttemptCoverInput, error) {
	if attempt.CurrentFirstScope == nil || attempt.CurrentFirstStart == nil {
		return PublicationAttemptCoverInput{}, errors.New("current first publication cover receipt is unavailable")
	}
	return publicationStartCover(ctx, tx, attempt, attempt.CurrentFirstScope.ReleaseID(), attempt.CurrentFirstStart.Cover, includeBytes)
}

func publicationStartCover(ctx context.Context, tx bun.IDB, attempt *TrackPublicationAttempt, release uuid.UUID, binding currentFirstPublicationCover, includeBytes bool) (PublicationAttemptCoverInput, error) {
	cover := PublicationAttemptCoverInput{
		OperationID: attempt.OperationID, PositionID: attempt.PositionID, ReleaseID: release,
		Revision: binding.Revision, Mode: binding.Mode, State: binding.State,
		Generation: binding.Generation, SHA256: binding.OriginalSHA256, TransformVersion: binding.TransformVersion,
	}
	if cover.ReleaseID == uuid.Nil || cover.Revision < 1 || (cover.Mode != "manual" && cover.Mode != "automatic") {
		return PublicationAttemptCoverInput{}, errors.New("current first publication cover identity is inconsistent")
	}
	if cover.State == "value" {
		if cover.Generation == nil || *cover.Generation == uuid.Nil || cover.TransformVersion < 1 ||
			(binding.DerivativeState != PublicationCoverDerivativeReady && binding.DerivativeState != PublicationCoverDerivativeUnusable) {
			return PublicationAttemptCoverInput{}, errors.New("current first publication cover binding is incomplete")
		}
		derivative, err := readPublicationCoverDerivativeVersion(ctx, tx, cover.SHA256, cover.TransformVersion, includeBytes)
		if err != nil {
			return PublicationAttemptCoverInput{}, err
		}
		cover.Derivative = derivative
	} else if cover.State != "absent" || cover.Generation != nil || len(cover.SHA256) != 0 || cover.TransformVersion != 0 {
		return PublicationAttemptCoverInput{}, errors.New("current first publication absence binding is inconsistent")
	}
	if !reflect.DeepEqual(currentFirstCoverBinding(cover), binding) {
		return PublicationAttemptCoverInput{}, errors.New("current first publication cover receipt is inconsistent")
	}
	return cover, nil
}
