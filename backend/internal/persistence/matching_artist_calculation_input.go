package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// CurrentArtistCalculationInput combines the live logical target with the
// selected provider graph. Materializations hold provider facts (including
// provenance), not local mapping or write authority.
type CurrentArtistCalculationInput struct {
	GroupID           uuid.UUID
	GroupRevision     string
	GroupingEpoch     int64
	AuthorityMode     string
	AuthorityRevision int64
	Captures          []IncomingGroupingCapture
	// ScoringCaptures are calculation-only copies. Equivalent locations of
	// the same member share the representative's comparison evidence, so
	// legacy raw-equality guards cannot mistake a re-observation for drift.
	// Use Captures, not these copies, for authority or materialization.
	ScoringCaptures  []IncomingGroupingCapture
	Locations        []IncomingGroupingMemberLocation
	PairThreshold    float64
	Projection       ProviderMatchingSnapshot
	Materializations []FrozenMaterialization
	RecordingIDs     map[string]uuid.UUID
	Witness          CurrentArtistInputV1
	// Include missing artist cards, whose later arrival can change credit names.
	artistKeys map[string]bool
}

// CurrentArtistCalculationStart holds the detached inputs and their start order.
// The publisher must independently validate delivery ownership and current input.
type CurrentArtistCalculationStart struct {
	CurrentArtistCalculationInput
	Order int64
}

// ReadCurrentArtistCalculationStart reads a coherent snapshot for scoring.
// Publication rechecks that evidence against live inputs under its write fences.
func (repository *SetupManagerRepository) ReadCurrentArtistCalculationStart(ctx context.Context, runID, groupID uuid.UUID, releaseIDs []string) (CurrentArtistCalculationStart, error) {
	var start CurrentArtistCalculationStart
	// nextval allocates the ordering token, so this transaction cannot be
	// read-only even though it doesn't change any matching inputs.
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		if err := tx.NewRaw(`SELECT nextval('public.incoming_match_calculation_start_seq')`).Scan(ctx, &start.Order); err != nil {
			return fmt.Errorf("allocate current artist calculation order: %w", err)
		}
		input, err := readCurrentArtistCalculationInput(ctx, tx, runID, groupID, releaseIDs, false)
		if err != nil {
			return err
		}
		start.CurrentArtistCalculationInput = input
		return nil
	})
	if err != nil {
		return CurrentArtistCalculationStart{}, err
	}
	return start, nil
}

var errArtistIdentificationChanged = fmt.Errorf("identified editions require a new search: %w", ErrIncomingMatchConflict)

// readCurrentArtistCalculationInputTx is the write-fence counterpart of the
// start read. The caller must take any output admission gate first and keep
// this read's locks through the write. It must not lock evaluation rows first.
func readCurrentArtistCalculationInputTx(ctx context.Context, tx bun.Tx, groupID uuid.UUID, releaseIDs []string) (CurrentArtistCalculationInput, error) {
	return readCurrentArtistCalculationInput(ctx, tx, uuid.Nil, groupID, releaseIDs, true)
}

func readCurrentArtistCalculationInput(ctx context.Context, tx bun.Tx, runID, groupID uuid.UUID, releaseIDs []string, lock bool) (CurrentArtistCalculationInput, error) {
	input := CurrentArtistCalculationInput{GroupID: groupID}
	if groupID == uuid.Nil || len(releaseIDs) > MatchingReleaseShortlistLimit || !slices.IsSorted(releaseIDs) {
		return input, errors.New("current artist calculation requires a group and a bounded sorted shortlist")
	}
	for i, id := range releaseIDs {
		if !validCanonicalID(id) || i > 0 && id == releaseIDs[i-1] {
			return input, errors.New("current artist calculation has invalid release identities")
		}
	}
	input, err := readCurrentMatchingCalculationTarget(ctx, tx, runID, groupID, lock)
	if err != nil {
		return input, err
	}
	// A late identification (for example after an explicit refresh) changes
	// the route. An artist-only delivery cannot authorize this smaller set.
	if lock {
		for _, capture := range input.Captures {
			if len(capture.Identification.Recordings)+len(capture.Identification.Releases) != 0 {
				return input, errArtistIdentificationChanged
			}
		}
	}
	err = readCurrentArtistCalculationGraph(ctx, tx, &input, releaseIDs, lock)
	return input, err
}

func readCurrentArtistCalculationGraph(ctx context.Context, tx bun.Tx, input *CurrentArtistCalculationInput, releaseIDs []string, lock bool) error {
	input.Witness.ReleaseIDs = append([]string{}, releaseIDs...)
	source, err := readCurrentArtistSource(ctx, tx, lock)
	if err != nil {
		return err
	}
	input.Projection = ProviderMatchingSnapshot{Source: source}
	if len(releaseIDs) != 0 {
		input.Projection, err = readCurrentArtistMatchingProjection(ctx, tx, source, releaseIDs)
		if err != nil {
			return err
		}
		for _, release := range input.Projection.Releases {
			if !release.Complete {
				return ErrMatchingCanonicalGraphUnavailable
			}
		}
		if err := readCurrentArtistMaterializations(ctx, tx, input); err != nil {
			return err
		}
	}
	input.Witness.EffectiveGraphSHA256, err = currentArtistGraphDigest(*input)
	return err
}

func readCurrentMatchingCalculationTargetTx(ctx context.Context, tx bun.Tx, runID, groupID uuid.UUID) (CurrentArtistCalculationInput, error) {
	return readCurrentMatchingCalculationTarget(ctx, tx, runID, groupID, true)
}

func readCurrentMatchingCalculationTarget(ctx context.Context, tx bun.Tx, runID, groupID uuid.UUID, lock bool) (CurrentArtistCalculationInput, error) {
	input := CurrentArtistCalculationInput{GroupID: groupID}
	if lock {
		if err := requireMatchingLayoutEvidenceReadCommitted(ctx, tx); err != nil {
			return input, err
		}
		if err := lockMatchingGroupSourceEvidence(ctx, tx, groupID); err != nil {
			return input, fmt.Errorf("lock current matching source mutations: %w", err)
		}
		if err := lockToolsMoveGateShared(ctx, tx); err != nil {
			return input, fmt.Errorf("lock current matching settings: %w", err)
		}
	}
	threshold, err := readMatchingLayoutPairThreshold(ctx, tx, lock)
	if err != nil {
		return input, err
	}
	input.PairThreshold, err = parseMatchingLayoutPairThreshold(threshold)
	if err != nil {
		return input, err
	}
	if err := readCurrentArtistTarget(ctx, tx, &input, runID, false, lock); err != nil {
		return input, err
	}
	input.Witness.TargetSHA256, input.ScoringCaptures, err = projectCurrentArtistTarget(input, threshold)
	return input, err
}

func readCurrentArtistTargetWithAuthorityTx(ctx context.Context, tx bun.Tx, input *CurrentArtistCalculationInput, allowManual bool) error {
	return readCurrentArtistTarget(ctx, tx, input, uuid.Nil, allowManual, true)
}

func readCurrentArtistTarget(ctx context.Context, tx bun.Tx, input *CurrentArtistCalculationInput, runID uuid.UUID, allowManual, lock bool) error {
	lockClause := ""
	if lock {
		// Scope locks to the same group/root rows as the layout target reader.
		if err := lockMatchingLayoutTargetRoots(ctx, tx, input.GroupID); err != nil {
			return err
		}
		lockClause = ` FOR SHARE`
	}
	var dirty bool
	if err := tx.NewRaw(`SELECT revision, needs_refresh FROM incoming_grouping_state WHERE singleton=true`+lockClause).
		Scan(ctx, &input.GroupingEpoch, &dirty); err != nil {
		return fmt.Errorf("read current artist grouping state: %w", err)
	}
	if dirty {
		return ErrMatchingTargetNeedsRefresh
	}
	err := tx.NewRaw(`SELECT revision FROM incoming_group WHERE id=?`+lockClause, input.GroupID).Scan(ctx, &input.GroupRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIncomingMatchConflict
	}
	if err != nil {
		return fmt.Errorf("read current artist group: %w", err)
	}
	var authority IncomingGroupMatchingAuthority
	if lock {
		authority, err = lockIncomingGroupMatchingAuthority(ctx, tx, input.GroupID)
	} else {
		authority, err = readIncomingGroupMatchingAuthority(ctx, tx, input.GroupID, false)
	}
	if err != nil {
		return err
	}
	if authority.Mode != "automatic" && (!allowManual || authority.Mode != "manual") {
		return ErrIncomingMatchConflict
	}
	input.AuthorityMode, input.AuthorityRevision = authority.Mode, authority.Revision
	activity, err := ReadIncomingMembershipActivity(ctx, tx, input.GroupID)
	if err != nil {
		return err
	}
	if err := requireCurrentMatchingMembers(activity, allowManual); err != nil {
		if runID == uuid.Nil || !errors.Is(err, ErrIncomingMatchingTargetInactive) {
			return err
		}
		late, err := lateCatalogTarget(ctx, tx, input.GroupID, runID, "local", lock)
		if err != nil {
			return err
		}
		var saved matchingLayoutTargetEvidence
		if err := json.Unmarshal(late.Evidence, &saved); err != nil {
			return err
		}
		input.Witness.ActiveGroupRevision = saved.Target.ActiveGroupRevision
		input.Captures = late.Captures
		for _, member := range saved.Target.Members {
			input.Locations = append(input.Locations, member.Locations...)
		}
		return nil
	}
	input.Witness.ActiveGroupRevision = IncomingActiveRevision(input.GroupRevision, activity.ReadyCount, domain.MediaMembers(activity.ActiveReady))
	return readCurrentArtistTargetCaptures(ctx, tx, input, activity.ActiveReady, activity.ActiveLocations, lock)
}

func readCurrentArtistTargetCaptures(
	ctx context.Context,
	tx bun.Tx,
	input *CurrentArtistCalculationInput,
	memberIDs []domain.MediaVariantID,
	locations []IncomingGroupingMemberLocation,
	lockInputs bool,
) error {
	members := make(map[domain.MediaVariantID]struct{}, len(memberIDs))
	for _, id := range memberIDs {
		members[id] = struct{}{}
	}
	locationIDs := make([]uuid.UUID, 0, len(locations))
	for _, location := range locations {
		mediaID, confirmed := location.VariantID.MediaID()
		if !confirmed {
			continue
		}
		if _, ok := members[mediaID]; ok {
			locationIDs = append(locationIDs, location.LocationID)
		}
	}
	if len(locationIDs) == 0 {
		return ErrIncomingMatchConflict
	}
	captures, err := loadIncomingGroupingCapturesForLocations(ctx, tx, locationIDs)
	if err != nil {
		return err
	}
	if err := loadMatchingIdentification(ctx, tx, captures, lockInputs); err != nil {
		return err
	}
	return projectArtistTargetCaptures(input, memberIDs, locations, captures)
}

func projectArtistTargetCaptures(
	input *CurrentArtistCalculationInput,
	memberIDs []domain.MediaVariantID,
	locations []IncomingGroupingMemberLocation,
	captures []IncomingGroupingCapture,
) error {
	target := automaticArtistTargetCapture{GroupID: input.GroupID}
	members := make(map[domain.MediaVariantID]int, len(memberIDs))
	for _, id := range memberIDs {
		members[id] = len(target.Members)
		target.Members = append(target.Members, automaticArtistTargetMember{VariantID: id, Ready: true})
	}
	for _, location := range locations {
		mediaID, confirmed := location.VariantID.MediaID()
		if !confirmed {
			continue
		}
		if i, ok := members[mediaID]; ok {
			target.Members[i].Locations = append(target.Members[i].Locations, location)
			input.Locations = append(input.Locations, location)
		}
	}
	for _, capture := range captures {
		if capture.VariantID == nil {
			continue
		}
		if i, ok := members[*capture.VariantID]; ok {
			target.Members[i].Captures = append(target.Members[i].Captures, capture)
		}
	}
	var err error
	input.Captures, err = matchingLayoutTargetReadyCaptures(target)
	return err
}

// readCurrentArtistSource requires a repeatable-read snapshot when lock is false.
func readCurrentArtistSource(ctx context.Context, tx bun.Tx, lock bool) (ProviderSource, error) {
	if lock {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return ProviderSource{}, fmt.Errorf("lock current artist provider configuration: %w", err)
		}
	}
	current, ok, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil {
		return ProviderSource{}, err
	}
	if !ok {
		return ProviderSource{}, ErrMatchingCanonicalGraphUnavailable
	}
	suffix := ""
	if lock {
		suffix = " FOR SHARE"
	}
	var source ProviderSource
	err = tx.NewRaw(`SELECT id, provider_id, namespace, endpoint, configuration_identity FROM provider_source
		WHERE id=? AND provider_id=? AND endpoint=? AND configuration_identity=?`+suffix,
		current.ID, current.ProviderID, current.Endpoint, current.ConfigurationIdentity).Scan(ctx, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return source, ErrMatchingCanonicalGraphUnavailable
	}
	if err != nil {
		return source, fmt.Errorf("read current artist provider source: %w", err)
	}
	return source, nil
}
