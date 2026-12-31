package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

var ErrIncomingGroupingConflict = errors.New("incoming grouping changed")

// ErrIncomingGroupingInvalidated is returned by automatic refresh only when
// committed revisions invalidate its optimistic publication attempts.
var ErrIncomingGroupingInvalidated = fmt.Errorf("automatic grouping invalidated during refresh: %w", ErrIncomingGroupingConflict)

type groupingRevisionConflict struct {
	before, after int64
}

func (groupingRevisionConflict) Error() string { return errIncomingGroupingSnapshotChanged.Error() }
func (groupingRevisionConflict) Unwrap() error { return errIncomingGroupingSnapshotChanged }

var errIncomingGroupingSnapshotChanged = errors.New("incoming grouping snapshot changed")

type IncomingGroupingState struct {
	Revision     int64
	NeedsRefresh bool
}

type IncomingGroupingGroup struct {
	ID             uuid.UUID
	Manual         bool
	Revision       string
	Members        []domain.IncomingMemberID
	UnreadyMembers []domain.IncomingMemberID
	Diagnostics    json.RawMessage
	Locations      []IncomingGroupingMemberLocation
}

// IncomingGroupingMemberLocation carries a read-time witness in WorkID.
// Before analysis exists this matches the provisional location key used by
// loadIncomingGroupingCapturesForLocations. It does not prove a work row
// exists or authorize a write. Only file-version fields are persisted.
type IncomingGroupingMemberLocation struct {
	VariantID      domain.IncomingMemberID
	RootID         uuid.UUID
	WorkID         uuid.UUID
	LocationID     uuid.UUID
	ConfiguredPath string
	InventoryPath  string
	RelativePath   string
	SizeBytes      int64
	Mtime          time.Time
}

// IncomingGroupingCapture is read only from persisted analysis results. The
// technical payloads are retained for later consumers; grouping itself uses only
// captured tags and current inventory identity.
type IncomingGroupingCapture struct {
	Identification domain.MusicBrainzIDs `bun:"-" json:"-"`
	AcoustIDScores map[string]float64    `bun:"-" json:"-"`
	// WorkID falls back to the physical location until analysis is scheduled.
	WorkID uuid.UUID
	// VariantID comes from the current successful SHA step. MediaVariantID
	// can also identify an existing association after work retirement.
	VariantID         *domain.MediaVariantID
	MediaVariantID    *domain.MediaVariantID
	CaptureAnalysisID *uuid.UUID
	RootID            uuid.UUID
	RootStatus        string
	RootStale         bool
	LocationID        uuid.UUID
	ConfiguredPath    string
	InventoryPath     string
	RelativePath      string
	SizeBytes         int64
	Mtime             time.Time
	Tags              json.RawMessage
	// TagEncoding is the saved full tagencoding.Report for the selected metadata
	// result. It is view-only: the field is excluded from JSON so the canonical
	// capture bytes and existing matching target digests are unchanged.
	TagEncoding      json.RawMessage `bun:"tag_encoding,type:jsonb,nullzero" json:"-"`
	ProbeResult      json.RawMessage
	ProbeWinner      *uuid.UUID
	ProbeVersion     *string
	ProbePolicy      *int
	ProbeInspectedAt *time.Time

	MetadataWinner                *uuid.UUID
	MetadataObservedAt            *time.Time
	MetadataProvenance            json.RawMessage
	Fingerprint                   *string
	FingerprintResultID           *uuid.UUID
	FingerprintWinner             *uuid.UUID
	FingerprintDuration           *float64
	FingerprintVersion            *string
	FingerprintBanner             *string
	FingerprintAlgorithmNamespace *string
	FingerprintAlgorithmID        *int16
	FingerprintCalculatedAt       *time.Time
	FingerprintParserVersion      *int
	Ready                         bool
	// Linked reports a live track_source at the current inventory location,
	// including while a replacement work has no analysis identity yet.
	// It is informational: generic capture readers never filter on it. Incoming
	// grouping uses it to hide dormant membership from the active projection
	// while retaining the raw persisted group and its exact location fences.
	Linked bool `bun:"linked" json:"-"`
	// NonAudioAnalysisSettled is true only for the current location of a work
	// whose probe succeeded as 'no_audio' with no step still in flight or failed.
	// Audio captures are never classified here; consumers combine it with the
	// normal Ready capture requirement.
	NonAudioAnalysisSettled bool `bun:"non_audio_analysis_settled" json:"-"`
}

func (capture IncomingGroupingCapture) MemberID() domain.IncomingMemberID {
	if capture.VariantID != nil {
		return domain.MediaMember(*capture.VariantID)
	}
	return domain.ProvisionalMember(capture.WorkID)
}

// Variant projects confirmed content only. A path or work without a digest
// can block folder readiness but cannot be used for identification.
func (capture IncomingGroupingCapture) Variant() *domain.MediaVariant {
	if capture.VariantID == nil {
		return nil
	}
	return &domain.MediaVariant{
		ID: *capture.VariantID, SizeBytes: capture.SizeBytes,
		Fingerprint: capture.selectedFingerprint(),
	}
}

func (capture IncomingGroupingCapture) selectedFingerprint() *domain.Fingerprint {
	if !capture.HasLocalFingerprint() || capture.FingerprintDuration == nil || capture.FingerprintVersion == nil ||
		capture.FingerprintAlgorithmNamespace == nil || capture.FingerprintAlgorithmID == nil || capture.FingerprintParserVersion == nil {
		return nil
	}
	return &domain.Fingerprint{
		Value:                 *capture.Fingerprint,
		ReportedDuration:      *capture.FingerprintDuration,
		FPCalcVersion:         *capture.FingerprintVersion,
		AlgorithmNamespace:    *capture.FingerprintAlgorithmNamespace,
		AlgorithmID:           *capture.FingerprintAlgorithmID,
		ParserContractVersion: *capture.FingerprintParserVersion,
	}
}

type IncomingMatchingReconcileGroup struct {
	Group          IncomingGroupingGroup
	Authority      IncomingGroupMatchingAuthority
	MemberCaptures map[domain.IncomingMemberID][]IncomingGroupingCapture
}

type IncomingMatchingReconcileSnapshot struct {
	Groups []IncomingMatchingReconcileGroup
}

type IncomingGroupingRepository struct {
	db                 *bun.DB
	readerSlot         sync.Mutex
	observationTimeout groupingTimeout
}

func NewIncomingGroupingRepository(db *bun.DB) *IncomingGroupingRepository {
	return &IncomingGroupingRepository{db: db, observationTimeout: context.WithTimeout}
}

// Inventory changes invalidate the whole partition, but only saved witnesses
// with a changed file or analysis work lose their matching fence. Read the saved
// locations, not the live inventory: deleted paths and every physical copy
// of a shared member must still participate. A nil scope means the whole root.
// The caller holds source mutation compatibility before the grouping lock.
func invalidateIncomingInventory(ctx context.Context, tx bun.IDB, rootID uuid.UUID, locations []uuid.UUID) ([]uuid.UUID, error) {
	if err := markIncomingGroupingStale(ctx, tx); err != nil {
		return nil, err
	}
	query := tx.NewSelect().TableExpr("incoming_group_member_location AS member").
		ColumnExpr("DISTINCT member.group_id").
		Join("JOIN incoming_group g ON g.id=member.group_id").
		Join("LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id").
		Where("member.source_root_id=?", rootID).
		Where(automaticMatchingRequestSQL)
	if locations != nil {
		if len(locations) == 0 {
			return nil, nil
		}
		query = query.Where("member.location_id IN (?)", bun.List(locations))
	}
	var ids []uuid.UUID
	if err := query.OrderExpr("member.group_id").Scan(ctx, &ids); err != nil {
		return nil, fmt.Errorf("find incoming groups affected by inventory: %w", err)
	}
	return ids, nil
}

// InvalidateIncomingGroupingForRoot fences the saved groups of a changed
// or deleted source root and wakes refresh even if it had no groups.
func InvalidateIncomingGroupingForRoot(ctx context.Context, tx bun.IDB, rootID uuid.UUID) error {
	ids, err := invalidateIncomingInventory(ctx, tx, rootID, nil)
	if err != nil {
		return err
	}
	return requestInventoryMatching(ctx, tx, ids)
}

func requestInventoryMatching(ctx context.Context, tx bun.IDB, ids []uuid.UUID) error {
	if len(ids) == 0 {
		// New folders may have no saved groups yet.
		return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
	}
	return RequestIncomingMatchingReconciliationWith(ctx, tx, ids)
}

// Advance the input revision even if the partition was already dirty. An
// automatic refresh may have captured the previous dirty revision.
func markIncomingGroupingStale(ctx context.Context, tx bun.IDB) error {
	if _, err := tx.NewRaw(`UPDATE incoming_grouping_state
		SET revision=revision+1, needs_refresh=true, updated_at=now() WHERE singleton=true`).Exec(ctx); err != nil {
		return fmt.Errorf("invalidate incoming grouping: %w", err)
	}
	return nil
}

// invalidateIncomingGroupingForLocations invalidates the partition and fences
// saved matching targets that include the changed analysis locations. Refresh
// compares the new partition to the saved one and requests changed/new groups.
// As for invalidateIncomingInventory, the caller holds source mutation
// compatibility (or the exclusive fence).
func invalidateIncomingGroupingForLocations(ctx context.Context, tx bun.IDB, locationIDs ...uuid.UUID) error {
	return invalidateIncomingGroupingForAnalysis(ctx, tx, locationIDs, incomingSharedAnalysisResults{})
}

// Canonical results can be changed in place or receive references migrated
// from a digest-less row. A different location may select the same row.
type incomingSharedAnalysisResults struct {
	probe, fingerprint, metadata *uuid.UUID
	movedWorkIDs                 []uuid.UUID
}

func invalidateIncomingGroupingForAnalysis(ctx context.Context, tx bun.IDB, locationIDs []uuid.UUID, shared incomingSharedAnalysisResults) error {
	if err := markIncomingGroupingStale(ctx, tx); err != nil {
		return err
	}
	sharedGroups := ""
	args := []any{bun.List(locationIDs)}
	if shared.probe != nil || shared.fingerprint != nil || shared.metadata != nil {
		sharedGroups += ` UNION
			SELECT location.group_id
			FROM incoming_group_location_execution location
			JOIN source_analysis_step step ON step.work_id=location.work_id
			WHERE step.state='succeeded' AND (
				step.success_probe_result_id=?::uuid OR
				step.success_fingerprint_result_id=?::uuid OR
				step.success_metadata_result_id=?::uuid)`
		args = append(args, shared.probe, shared.fingerprint, shared.metadata)
	}
	if len(shared.movedWorkIDs) > 0 {
		sharedGroups += ` UNION SELECT group_id FROM incoming_group_location_execution WHERE work_id IN (?)`
		args = append(args, bun.List(shared.movedWorkIDs))
	}
	var groups []uuid.UUID
	if err := tx.NewRaw(`SELECT DISTINCT g.id FROM (
		SELECT group_id FROM incoming_group_member_location WHERE location_id IN (?) `+sharedGroups+`
		) affected
		JOIN incoming_group g ON g.id=affected.group_id
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		WHERE `+automaticMatchingRequestSQL+`
		ORDER BY g.id`, args...).Scan(ctx, &groups); err != nil {
		return fmt.Errorf("find incoming groups affected by source analysis: %w", err)
	}
	if len(groups) == 0 {
		// A newly ready source may not belong to any saved group yet.
		return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
	}
	if err := RequestIncomingMatchingReconciliationWith(ctx, tx, groups); err != nil {
		return err
	}
	if sharedGroups != "" {
		return recordScanPipelineSharedAnalysisRequests(ctx, tx, locationIDs, groups)
	}
	return nil
}

func (repository *IncomingGroupingRepository) State(ctx context.Context) (IncomingGroupingState, error) {
	var state IncomingGroupingState
	err := repository.db.NewRaw(`SELECT revision, needs_refresh FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &state.Revision, &state.NeedsRefresh)
	if err != nil {
		return state, fmt.Errorf("read incoming grouping state: %w", err)
	}
	return state, nil
}

// ReadVisibleCount only trusts the materialized groups while their state is
// current. The flag and count are read in one statement, in the same snapshot.
// A group counts only when it has a ready member that is still active: a member
// whose canonical media identity already has a live track_source association is
// dormant and does not make its group visible.
func (repository *IncomingGroupingRepository) ReadVisibleCount(ctx context.Context) (count int, current bool, err error) {
	err = repository.db.NewRaw(`SELECT CASE WHEN needs_refresh THEN 0 ELSE (
		SELECT count(DISTINCT member.group_id) FROM incoming_group_member member
		WHERE member.ready IS TRUE AND NOT EXISTS (
			SELECT 1 FROM incoming_group_member_media location
			JOIN track_source link ON link.media_variant_id=location.media_variant_id
			WHERE location.group_id=member.group_id AND location.variant_id=member.variant_id
		)
	) END, NOT needs_refresh FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &count, &current)
	if err != nil {
		return 0, false, fmt.Errorf("read visible incoming group count: %w", err)
	}
	return count, current, nil
}

type IncomingGroupingPartition struct {
	State    IncomingGroupingState
	Captures []IncomingGroupingCapture
	Groups   []IncomingGroupingGroup
}

// ReadPartition binds the grouping epoch to the membership and evidence read
// from the same database snapshot. It never invokes the refresh writer.
func (repository *IncomingGroupingRepository) ReadPartition(ctx context.Context) (IncomingGroupingPartition, error) {
	var partition IncomingGroupingPartition
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		if err := tx.NewRaw(`SELECT revision, needs_refresh FROM incoming_grouping_state WHERE singleton=true`).
			Scan(ctx, &partition.State.Revision, &partition.State.NeedsRefresh); err != nil {
			return fmt.Errorf("read incoming grouping partition state: %w", err)
		}
		var err error
		partition.Captures, err = loadIncomingGroupingCaptures(ctx, tx)
		if err != nil {
			return err
		}
		partition.Groups, err = loadIncomingGroupingGroups(ctx, tx)
		return err
	})
	return partition, err
}

func (repository *IncomingGroupingRepository) List(ctx context.Context) ([]IncomingGroupingGroup, error) {
	return loadIncomingGroupingGroups(ctx, repository.db)
}

// CurrentCaptures returns every current inventory member, with persisted analysis
// selections when available and an explicit readiness bit. It performs no source IO.
func (repository *IncomingGroupingRepository) CurrentCaptures(ctx context.Context) ([]IncomingGroupingCapture, error) {
	return loadIncomingGroupingCaptures(ctx, repository.db)
}

// MatchingReconcileSnapshot combines saved grouping state, current persisted
// captures, and authority. It never reads source paths or derives authority from
// the group's manual-correction bit. Omitting the scope reads all groups.
func (repository *IncomingGroupingRepository) MatchingReconcileSnapshot(ctx context.Context, groupIDs ...uuid.UUID) (IncomingMatchingReconcileSnapshot, error) {
	var snapshot IncomingMatchingReconcileSnapshot
	if groupIDs != nil && len(groupIDs) == 0 {
		return IncomingMatchingReconcileSnapshot{Groups: []IncomingMatchingReconcileGroup{}}, nil
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		groups, err := loadIncomingGroupingGroupsForIDs(ctx, tx, groupIDs)
		if err != nil {
			return err
		}
		snapshot.Groups = make([]IncomingMatchingReconcileGroup, 0, len(groups))
		if len(groups) == 0 {
			return nil
		}
		var locations []uuid.UUID
		authorityQuery := "SELECT group_id, mode, revision FROM incoming_group_matching_authority"
		var args []any
		if groupIDs != nil {
			authorityQuery += " WHERE group_id IN (?)"
			args = append(args, bun.List(groupIDs))
			for _, group := range groups {
				for _, location := range group.Locations {
					locations = append(locations, location.LocationID)
				}
			}
		}
		// An empty location list selects the global inventory in the shared reader.
		var captures []IncomingGroupingCapture
		if groupIDs == nil || len(locations) > 0 {
			captures, err = loadIncomingGroupingCapturesForLocations(ctx, tx, locations)
			if err != nil {
				return err
			}
		}
		var rows []IncomingGroupMatchingAuthority
		if err := tx.NewRaw(authorityQuery+" ORDER BY group_id", args...).Scan(ctx, &rows); err != nil {
			return fmt.Errorf("load incoming group matching authority: %w", err)
		}
		authorities := make(map[uuid.UUID]IncomingGroupMatchingAuthority, len(rows))
		for _, authority := range rows {
			authorities[authority.GroupID] = authority
		}
		byLocation := make(map[uuid.UUID]IncomingGroupingCapture, len(captures))
		for _, capture := range captures {
			byLocation[capture.LocationID] = capture
		}
		for _, group := range groups {
			authority, ok := authorities[group.ID]
			if !ok {
				authority = IncomingGroupMatchingAuthority{GroupID: group.ID, Mode: "automatic"}
			}
			memberCaptures := make(map[domain.IncomingMemberID][]IncomingGroupingCapture, len(group.Members)+len(group.UnreadyMembers))
			dormant := make(map[domain.IncomingMemberID]bool)
			for _, location := range group.Locations {
				capture, ok := byLocation[location.LocationID]
				if !ok || !currentIncomingGroupingWitness(location, capture) {
					continue
				}
				memberCaptures[location.VariantID] = append(memberCaptures[location.VariantID], capture)
				if capture.Linked {
					dormant[location.VariantID] = true
				}
			}
			readyCount := len(group.Members)
			group.Members = slices.DeleteFunc(group.Members, func(id domain.IncomingMemberID) bool { return dormant[id] })
			group.UnreadyMembers = slices.DeleteFunc(group.UnreadyMembers, func(id domain.IncomingMemberID) bool { return dormant[id] })
			group.Locations = slices.DeleteFunc(group.Locations, func(location IncomingGroupingMemberLocation) bool {
				return dormant[location.VariantID]
			})
			group.Revision = IncomingActiveRevision(group.Revision, readyCount, group.Members)
			for member := range dormant {
				delete(memberCaptures, member)
			}
			snapshot.Groups = append(snapshot.Groups, IncomingMatchingReconcileGroup{Group: group, Authority: authority, MemberCaptures: memberCaptures})
		}
		return nil
	})
	return snapshot, err
}

func currentIncomingGroupingWitness(location IncomingGroupingMemberLocation, capture IncomingGroupingCapture) bool {
	provisional := capture.VariantID == nil
	ready := capture.Ready && capture.CaptureAnalysisID != nil
	sameMember := !provisional && domain.MediaMember(*capture.VariantID) == location.VariantID ||
		(provisional && !ready && capture.MediaVariantID != nil && domain.MediaMember(*capture.MediaVariantID) == location.VariantID)
	return sameMember && !capture.RootStale &&
		location.LocationID == capture.LocationID && location.RootID == capture.RootID && location.WorkID == capture.WorkID &&
		location.ConfiguredPath == capture.ConfiguredPath && location.InventoryPath == capture.InventoryPath &&
		location.RelativePath == capture.RelativePath &&
		fileversion.Same(location.SizeBytes, location.Mtime, capture.SizeBytes, capture.Mtime)
}

func loadIncomingGroupingCaptures(ctx context.Context, database bun.IDB) ([]IncomingGroupingCapture, error) {
	return loadIncomingGroupingCapturesForLocations(ctx, database, nil)
}

// loadIncomingGroupingCapturesForLocations preserves the global reader when no
// scope is supplied, while allowing target captures to be constrained in SQL.
func loadIncomingGroupingCapturesForLocations(ctx context.Context, database bun.IDB, locationIDs []uuid.UUID) ([]IncomingGroupingCapture, error) {
	captures := make([]IncomingGroupingCapture, 0)
	query := `
		SELECT sha.success_sha_variant_id AS variant_id,
			COALESCE(association.media_variant_id, work_identity.media_variant_id) AS media_variant_id,
			association.media_variant_id IS NOT NULL AS linked,
			COALESCE(work.id, location.id) AS work_id, metadata.success_metadata_result_id AS capture_analysis_id,
			root.id AS root_id, root.status AS root_status,
			(root.inventory_path IS NOT NULL AND root.inventory_path<>root.configured_path) AS root_stale,
			location.id AS location_id, root.configured_path, root.inventory_path,
			location.relative_path, location.size_bytes, location.mtime,
			metadata_result.observed_tags AS tags, metadata_result.tag_encoding AS tag_encoding,
			metadata_result.winning_result_id AS metadata_winner,
			metadata_result.observed_at AS metadata_observed_at, metadata_result.provenance AS metadata_provenance,
			COALESCE(probe_result.ffprobe_json, '{}'::jsonb) AS probe_result,
			probe_result.id AS probe_winner, probe_result.ffprobe_version AS probe_version,
			probe_result.analysis_policy_version AS probe_policy, probe_result.inspected_at AS probe_inspected_at,
			fingerprint_result.fingerprint,
			fingerprint_result.id AS fingerprint_result_id,
			fingerprint_result.winning_result_id AS fingerprint_winner,
			fingerprint_result.reported_duration AS fingerprint_duration,
			fingerprint_result.fpcalc_version AS fingerprint_version,
			fingerprint_result.version_banner AS fingerprint_banner,
			fingerprint_result.algorithm_namespace AS fingerprint_algorithm_namespace,
			fingerprint_result.algorithm_id AS fingerprint_algorithm_id,
			fingerprint_result.calculated_at AS fingerprint_calculated_at,
			fingerprint_result.parser_contract_version AS fingerprint_parser_version,
			COALESCE(sha_variant.source_sha256 IS NOT NULL AND ((metadata.state='succeeded' AND metadata.success_metadata_result_id IS NOT NULL)
				OR (metadata.input_snapshot IS NULL AND (metadata.state='not_requested'
					OR (metadata.state='skipped' AND metadata.skip_reason IN ('disabled','not_requested')))))
				AND NOT EXISTS (SELECT 1 FROM source_analysis_step analysis_step
					WHERE analysis_step.work_id=work.id AND analysis_step.step<>'metadata'
					AND NOT (
						(analysis_step.state='succeeded' AND CASE analysis_step.step
							WHEN 'sha256' THEN analysis_step.success_sha_variant_id IS NOT NULL
							WHEN 'probe' THEN probe_result.id IS NOT NULL
							WHEN 'fingerprint' THEN analysis_step.success_fingerprint_result_id IS NOT NULL
							ELSE false
						END)
						OR (analysis_step.input_snapshot IS NULL AND (
							analysis_step.state='not_requested'
							OR (analysis_step.state='skipped' AND analysis_step.skip_reason IN ('disabled','not_requested'))
						))
					)), false) AS ready,
			COALESCE(location.probe_status='no_audio'
				AND work.id IS NOT NULL
				AND probe.state='succeeded' AND probe_result.id IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM source_analysis_step blocking_step
					WHERE blocking_step.work_id=work.id
					AND blocking_step.state IN ('pending','queued','running','failed')), false) AS non_audio_analysis_settled
		FROM source_root root
		JOIN source_location location ON location.source_root_id=root.id
		LEFT JOIN source_analysis_work work ON work.current_location_id=location.id AND work.location_id=location.id
			AND work.invalidated_at IS NULL
			AND work.configured_path=root.configured_path AND work.inventory_path=root.inventory_path
			AND work.relative_path=location.relative_path AND work.size_bytes=location.size_bytes AND work.mtime=location.mtime
		LEFT JOIN source_analysis_step metadata ON metadata.work_id=work.id AND metadata.step='metadata'
		LEFT JOIN media_metadata_result metadata_result ON metadata_result.id=metadata.success_metadata_result_id
		LEFT JOIN source_analysis_step sha ON sha.work_id=work.id AND sha.step='sha256' AND sha.state='succeeded'
		LEFT JOIN source_analysis_step probe ON probe.work_id=work.id AND probe.step='probe' AND probe.state='succeeded'
		LEFT JOIN source_analysis_step fingerprint ON fingerprint.work_id=work.id AND fingerprint.step='fingerprint' AND fingerprint.state='succeeded'
		LEFT JOIN source_work_variant_identity work_identity ON work_identity.work_id=work.id
		LEFT JOIN LATERAL (
			SELECT link.media_variant_id FROM track_source link
			WHERE link.media_variant_id=location.media_variant_id LIMIT 1
		) association ON true
		LEFT JOIN media_variant sha_variant ON sha_variant.source_sha256=sha.success_sha_variant_id
		LEFT JOIN media_probe_result probe_result ON probe_result.id=probe.success_probe_result_id
			AND probe_result.source_sha256=sha_variant.source_sha256 AND probe_result.size_bytes=sha_variant.size_bytes
		LEFT JOIN media_fingerprint_result fingerprint_result ON fingerprint_result.id=fingerprint.success_fingerprint_result_id
		`
	args := make([]any, 0, 1)
	if len(locationIDs) > 0 {
		query += ` WHERE location.id IN (?)`
		args = append(args, bun.List(locationIDs))
	}
	query += ` ORDER BY variant_id, root.id, location.relative_path, work.id`
	err := database.NewRaw(query, args...).Scan(ctx, &captures)
	if err != nil {
		return nil, fmt.Errorf("read current incoming grouping captures: %w", err)
	}
	for i := range captures {
		captures[i].Mtime = fileversion.NormalizeMTime(captures[i].Mtime)
	}
	return captures, nil
}

type IncomingGroupingCompute func([]IncomingGroupingCapture, []IncomingGroupingGroup) ([]IncomingGroupingGroup, error)

// Refresh computes the read model from a snapshot and replaces it only if the
// grouping revision is still current.
func (repository *IncomingGroupingRepository) Refresh(ctx context.Context, compute IncomingGroupingCompute) error {
	return repository.refreshGrouping(ctx, false, compute)
}

// RefreshIfNeeded also checks the marker under the writer lock so overlapping
// wakes or consumers don't rewrite a revision already covered by a refresh.
func (repository *IncomingGroupingRepository) RefreshIfNeeded(ctx context.Context, compute IncomingGroupingCompute) error {
	state, err := repository.State(ctx)
	if err != nil || !state.NeedsRefresh {
		return err
	}
	return repository.refreshGrouping(ctx, true, compute)
}

// Confirm computes an explicitly requested correction from a fresh snapshot of
// the approved revision. It never rebases the correction onto another revision.
func (repository *IncomingGroupingRepository) Confirm(ctx context.Context, expectedEpoch int64, compute IncomingGroupingCompute) error {
	if compute == nil {
		return fmt.Errorf("incoming grouping computation is required")
	}
	partition, err := repository.ReadPartition(ctx)
	if err != nil {
		return err
	}
	if partition.State.Revision != expectedEpoch {
		return ErrIncomingGroupingConflict
	}
	err = repository.publishGroupingPartition(ctx, partition, false, true, compute, nil)
	if errors.Is(err, errIncomingGroupingSnapshotChanged) {
		return ErrIncomingGroupingConflict
	}
	return err
}

func (repository *IncomingGroupingRepository) refreshGrouping(ctx context.Context, onlyIfDirty bool, compute IncomingGroupingCompute) error {
	if compute == nil {
		return fmt.Errorf("incoming grouping computation is required")
	}
	var last error
	var readTime time.Duration
	for attempt := range 3 {
		started := time.Now()
		partition, err := repository.ReadPartition(ctx)
		readTime += time.Since(started)
		if err != nil {
			return err
		}
		if onlyIfDirty && !partition.State.NeedsRefresh {
			return nil
		}
		var observation *groupingObservation
		finalDirty := onlyIfDirty && attempt == 2
		if finalDirty && repository.readerSlot.TryLock() {
			defer repository.readerSlot.Unlock()
			observation = repository.newGroupingObservation(ctx, readTime)
			defer observation.close()
			if observation.ctx != nil {
				observation.before = freezeGroupingInput(observation.ctx, partition)
			}
		}
		if pass := deliverydiagnostic.CurrentGroupingPass(ctx); pass != nil {
			pass.Computations++
		}
		err = repository.publishGroupingPartition(ctx, partition, onlyIfDirty, false, compute, observation)
		if !errors.Is(err, errIncomingGroupingSnapshotChanged) {
			return err
		}
		var conflict groupingRevisionConflict
		last = ErrIncomingGroupingInvalidated
		if errors.As(err, &conflict) {
			var comparison string
			if finalDirty {
				comparison = "unconfirmed"
				if observation != nil {
					comparison = observation.result()
				}
			}
			last = deliverydiagnostic.GroupingRevisionChange(ctx, last, conflict.before, conflict.after, comparison)
		}
	}
	// Leave the durable dirty revision for the next wake instead of escalating
	// to an exclusive source gate and computing with all source rows locked.
	if onlyIfDirty {
		return last
	}
	return ErrIncomingGroupingConflict
}

func (repository *IncomingGroupingRepository) publishGroupingPartition(
	ctx context.Context, partition IncomingGroupingPartition, onlyIfDirty, manualCorrection bool,
	compute IncomingGroupingCompute, observation *groupingObservation,
) error {
	replacement, computeErr := prepareIncomingGroupingReplacement(partition.Captures, partition.Groups, manualCorrection, compute)
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if observation != nil && computeErr == nil {
			observation.begin(repository.db)
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("lock incoming grouping source compatibility: %w", err)
		}
		// Optimistic publication does not lock or change source rows. An
		// analysis writer either already advanced the revision or will
		// invalidate the newly installed groups in its own transaction.
		var state IncomingGroupingState
		if err := tx.NewRaw(`SELECT revision, needs_refresh FROM incoming_grouping_state WHERE singleton=true FOR UPDATE`).Scan(ctx, &state.Revision, &state.NeedsRefresh); err != nil {
			return fmt.Errorf("lock incoming grouping state: %w", err)
		}
		if onlyIfDirty && !state.NeedsRefresh {
			return nil // Another writer covered this refresh.
		}
		if pass := deliverydiagnostic.CurrentGroupingPass(ctx); pass != nil {
			pass.CASAttempts++
			if state.Revision != partition.State.Revision {
				pass.Conflicts++
			}
		}
		if state.Revision != partition.State.Revision {
			if observation != nil {
				observation.pin(state.Revision)
			}
			return groupingRevisionConflict{partition.State.Revision, state.Revision}
		}
		if manualCorrection {
			// Materializing a match can hide members without rewriting their
			// raw group or bumping its revision. Validate that part of the
			// confirmed draft's input under source compatibility as well.
			current, err := incomingGroupingLinksUnchanged(ctx, tx, partition.Captures)
			if err != nil {
				return err
			}
			if !current {
				return errIncomingGroupingSnapshotChanged
			}
		}
		if computeErr != nil {
			return computeErr
		}
		return replacement.publish(ctx, tx, state.Revision)
	})
}

func incomingGroupingLinksUnchanged(ctx context.Context, tx bun.Tx, captures []IncomingGroupingCapture) (bool, error) {
	expected := make(map[domain.MediaVariantID]bool)
	var variants []domain.MediaVariantID
	for _, capture := range captures {
		if capture.MediaVariantID == nil {
			continue
		}
		id := *capture.MediaVariantID
		if _, seen := expected[id]; !seen {
			variants = append(variants, id)
		}
		expected[id] = capture.Linked
	}
	if len(variants) == 0 {
		return true, nil
	}
	var linked []domain.MediaVariantID
	if err := tx.NewRaw(`SELECT DISTINCT media_variant_id FROM track_source WHERE media_variant_id IN (?)`, bun.List(variants)).Scan(ctx, &linked); err != nil {
		return false, fmt.Errorf("recheck source links for incoming grouping correction: %w", err)
	}
	for _, id := range linked {
		if !expected[id] {
			return false, nil
		}
		delete(expected, id)
	}
	for _, wasLinked := range expected {
		if wasLinked {
			return false, nil
		}
	}
	return true, nil
}

type incomingGroupingReplacement struct {
	rows                incomingGroupingRows
	insertGroups        []IncomingGroupingGroup
	deleteGroupIDs      []uuid.UUID
	changedAutomatic    []uuid.UUID
	changedOldAutomatic []uuid.UUID
}

func prepareIncomingGroupingReplacement(
	captures []IncomingGroupingCapture, current []IncomingGroupingGroup, manualCorrection bool, compute IncomingGroupingCompute,
) (incomingGroupingReplacement, error) {
	next, err := compute(captures, current)
	if err != nil {
		return incomingGroupingReplacement{}, err
	}
	currentByID := make(map[uuid.UUID]IncomingGroupingGroup, len(current))
	for _, group := range current {
		currentByID[group.ID] = group
	}
	nextByID := make(map[uuid.UUID]IncomingGroupingGroup, len(next))
	var replacement incomingGroupingReplacement
	for _, group := range next {
		previous, exists := currentByID[group.ID]
		// A committed group can retain exact inventory members whose analysis
		// is temporarily unavailable. New automatic groups still need a ready file.
		unreadyOnly := len(group.UnreadyMembers) > 0 && (exists || group.Manual)
		if group.ID == uuid.Nil || (len(group.Members) == 0 && !unreadyOnly) {
			return incomingGroupingReplacement{}, fmt.Errorf("computed incoming group is invalid")
		}
		nextByID[group.ID] = group
		// Rewriting the whole projection would wake every group on every
		// refresh. Write only new or visibly changed groups; unchanged groups
		// keep their rows, members, and location fences untouched.
		if !exists || !incomingGroupingGroupsEqual(previous, group) {
			replacement.insertGroups = append(replacement.insertGroups, group)
			if exists {
				replacement.deleteGroupIDs = append(replacement.deleteGroupIDs, group.ID)
			}
		}
		// A correction can retain a manually composed group that the user
		// explicitly returned to automatic matching. Check authority at commit.
		if !exists || previous.Manual != group.Manual || previous.Revision != group.Revision || incomingGroupReadinessChanged(previous, group) {
			replacement.changedAutomatic = append(replacement.changedAutomatic, group.ID)
		}
	}
	for _, group := range current {
		if _, exists := nextByID[group.ID]; !exists {
			replacement.deleteGroupIDs = append(replacement.deleteGroupIDs, group.ID)
		}
		nextGroup, exists := nextByID[group.ID]
		// Vanished groups aren't in changedAutomatic. Their requests still
		// need reconciliation even under a scoped invalidation.
		if !exists || len(group.Members) > 0 && len(nextGroup.Members) == 0 ||
			manualCorrection && group.Manual != nextGroup.Manual {
			replacement.changedOldAutomatic = append(replacement.changedOldAutomatic, group.ID)
		}
	}
	replacement.rows, err = prepareIncomingGroupingRows(replacement.insertGroups)
	return replacement, err
}

func (replacement incomingGroupingReplacement) publish(ctx context.Context, tx bun.Tx, revision int64) error {
	if len(replacement.changedOldAutomatic) != 0 {
		var oldIDs []uuid.UUID
		if err := tx.NewRaw(`SELECT g.id FROM incoming_group g
			LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
			WHERE g.id IN (?) AND `+automaticMatchingRequestSQL+`
			ORDER BY g.id`, bun.List(replacement.changedOldAutomatic)).Scan(ctx, &oldIDs); err != nil {
			return fmt.Errorf("select changed old automatic incoming groups: %w", err)
		}
		if err := RequestIncomingMatchingReconciliationWith(ctx, tx, oldIDs); err != nil {
			return fmt.Errorf("fence changed old automatic incoming groups: %w", err)
		}
	}
	previousPipelineTargets, err := readScanPipelineGroupingTargets(ctx, tx)
	if err != nil {
		return err
	}
	if len(replacement.deleteGroupIDs) != 0 {
		var removed []uuid.UUID
		if err := artistSearchWriteReturning(tx, artistSearchGroupMutation,
			`DELETE FROM incoming_group WHERE id IN (?)`, `old.id AS group_id`, `group_id`,
			bun.List(replacement.deleteGroupIDs)).Scan(ctx, &removed); err != nil {
			return fmt.Errorf("replace incoming groups: %w", err)
		}
		if err := notifyIncomingGroups(ctx, tx, true, true, removed...); err != nil {
			return err
		}
	}
	if err := replacement.rows.insert(ctx, tx); err != nil {
		return err
	}
	if err := requestChangedAutomaticIncomingGroupsWith(ctx, tx, replacement.changedAutomatic); err != nil {
		return fmt.Errorf("request changed automatic incoming groups: %w", err)
	}
	if err := recordScanPipelineGroupingTargets(ctx, tx, previousPipelineTargets); err != nil {
		return err
	}
	result, err := tx.NewRaw(`UPDATE incoming_grouping_state SET revision=revision+1, needs_refresh=false, updated_at=now() WHERE singleton=true AND revision=?`, revision).Exec(ctx)
	if err != nil {
		return fmt.Errorf("advance incoming grouping state: %w", err)
	}
	if err := requireRowsAffected(result, 1, "advance incoming grouping state"); err != nil {
		return err
	}
	if _, err := tx.NewRaw(`SELECT pg_notify(?, jsonb_build_object('scope','incoming-list')::text)`, DataChangeChannel).Exec(ctx); err != nil {
		return fmt.Errorf("notify published incoming grouping epoch: %w", err)
	}
	return completeScanPipelineGrouping(ctx, tx)
}

func incomingGroupReadinessChanged(previous, next IncomingGroupingGroup) bool {
	if len(previous.Members) != len(next.Members) || len(previous.UnreadyMembers) != len(next.UnreadyMembers) {
		return true
	}
	ready := make(map[domain.IncomingMemberID]bool, len(previous.Members))
	for _, member := range previous.Members {
		ready[member] = true
	}
	for _, member := range next.Members {
		if !ready[member] {
			return true
		}
	}
	unready := make(map[domain.IncomingMemberID]bool, len(previous.UnreadyMembers))
	for _, member := range previous.UnreadyMembers {
		unready[member] = true
	}
	for _, member := range next.UnreadyMembers {
		if !unready[member] {
			return true
		}
	}
	return false
}

// incomingGroupingGroupsEqual reports whether a computed group would write any
// visible row. Diagnostics and member order are normalized because the reader
// and the compute pass can express the same set differently.
func incomingGroupingGroupsEqual(previous, next IncomingGroupingGroup) bool {
	if previous.Manual != next.Manual || previous.Revision != next.Revision {
		return false
	}
	if !sameJSONValue(normalizedIncomingGroupingDiagnostics(previous.Diagnostics), normalizedIncomingGroupingDiagnostics(next.Diagnostics)) {
		return false
	}
	if !incomingUUIDSetEqual(previous.Members, next.Members) || !incomingUUIDSetEqual(previous.UnreadyMembers, next.UnreadyMembers) {
		return false
	}
	return incomingGroupingLocationsEqual(previous.Locations, next.Locations)
}

func normalizedIncomingGroupingDiagnostics(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage(`[]`)
	}
	return raw
}

func incomingUUIDSetEqual(left, right []domain.IncomingMemberID) bool {
	if len(left) != len(right) {
		return false
	}
	set := make(map[domain.IncomingMemberID]struct{}, len(left))
	for _, id := range left {
		set[id] = struct{}{}
	}
	for _, id := range right {
		if _, ok := set[id]; !ok {
			return false
		}
	}
	return true
}

// Compare only persisted location fields. WorkID is resolved at read time.
type incomingGroupingLocationKey struct {
	VariantID      domain.IncomingMemberID
	RootID         uuid.UUID
	LocationID     uuid.UUID
	ConfiguredPath string
	InventoryPath  string
	RelativePath   string
	SizeBytes      int64
	MtimeMicro     int64
}

func incomingGroupingLocationKeyOf(location IncomingGroupingMemberLocation) incomingGroupingLocationKey {
	return incomingGroupingLocationKey{
		VariantID: location.VariantID, RootID: location.RootID, LocationID: location.LocationID,
		ConfiguredPath: location.ConfiguredPath, InventoryPath: location.InventoryPath, RelativePath: location.RelativePath,
		SizeBytes: location.SizeBytes, MtimeMicro: fileversion.NormalizeMTime(location.Mtime).UnixMicro(),
	}
}

func incomingGroupingLocationsEqual(left, right []IncomingGroupingMemberLocation) bool {
	if len(left) != len(right) {
		return false
	}
	set := make(map[incomingGroupingLocationKey]struct{}, len(left))
	for _, location := range left {
		set[incomingGroupingLocationKeyOf(location)] = struct{}{}
	}
	for _, location := range right {
		if _, ok := set[incomingGroupingLocationKeyOf(location)]; !ok {
			return false
		}
	}
	return true
}

func requestChangedAutomaticIncomingGroupsWith(ctx context.Context, tx bun.IDB, groupIDs []uuid.UUID) error {
	if len(groupIDs) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(groupIDs))
	if err := tx.NewRaw(`SELECT g.id FROM incoming_group g
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		WHERE g.id IN (?) AND `+automaticMatchingRequestSQL+`
		AND EXISTS (SELECT 1 FROM incoming_group_member member WHERE member.group_id=g.id AND member.ready=true)
		ORDER BY g.id`, bun.List(groupIDs)).Scan(ctx, &ids); err != nil {
		return fmt.Errorf("select changed automatic incoming groups: %w", err)
	}
	return RequestIncomingMatchingReconciliationWith(ctx, tx, ids)
}

// incomingGroupingGroupRow is one ordered group/member/location row from the
// single projection read. Only member and location presence are pointers;
// joined payload columns are non-null whenever their presence ID is present.
type incomingGroupingGroupRow struct {
	GroupID                uuid.UUID                `bun:"group_id"`
	Manual                 bool                     `bun:"manual"`
	Revision               string                   `bun:"revision"`
	Diagnostics            json.RawMessage          `bun:"diagnostics"`
	MemberVariantID        *domain.IncomingMemberID `bun:"member_variant_id"`
	MemberReady            bool                     `bun:"member_ready"`
	LocationID             *uuid.UUID               `bun:"location_id"`
	LocationRootID         uuid.UUID                `bun:"location_root_id"`
	LocationWorkID         uuid.UUID                `bun:"location_work_id"`
	LocationConfiguredPath string                   `bun:"location_configured_path"`
	LocationInventoryPath  string                   `bun:"location_inventory_path"`
	LocationRelativePath   string                   `bun:"location_relative_path"`
	LocationSizeBytes      int64                    `bun:"location_size_bytes"`
	LocationMtime          time.Time                `bun:"location_mtime"`
}

// loadIncomingGroupingGroups reads the whole projection in one ordered,
// read-only statement on the supplied db or transaction. Folding the ordered
// rows keeps deterministic group, member, and location order in a single
// snapshot without per-group reads or locks. Group diagnostics travel only on
// the first ordered row per group, so JSON is not repeated per location.
func loadIncomingGroupingGroups(ctx context.Context, database bun.IDB) ([]IncomingGroupingGroup, error) {
	return loadIncomingGroupingGroupsForIDs(ctx, database, nil)
}

func loadIncomingGroupingGroupsForIDs(ctx context.Context, database bun.IDB, groupIDs []uuid.UUID) ([]IncomingGroupingGroup, error) {
	rows := make([]incomingGroupingGroupRow, 0)
	query := `SELECT g.id AS group_id, g.manual AS manual, g.revision AS revision,
		CASE WHEN row_number() OVER (PARTITION BY g.id ORDER BY m.variant_id, l.source_root_id, l.relative_path)=1
			THEN g.diagnostics END AS diagnostics,
		m.variant_id AS member_variant_id, m.ready AS member_ready,
		l.source_root_id AS location_root_id, l.work_id AS location_work_id,
		l.location_id AS location_id, l.configured_path AS location_configured_path,
		l.inventory_path AS location_inventory_path, l.relative_path AS location_relative_path,
		l.size_bytes AS location_size_bytes, l.mtime AS location_mtime
		FROM incoming_group g
		LEFT JOIN incoming_group_member m ON m.group_id=g.id
		LEFT JOIN incoming_group_location_execution l ON l.group_id=m.group_id AND l.variant_id=m.variant_id`
	var args []any
	if groupIDs != nil {
		query += " WHERE g.id IN (?)"
		args = append(args, bun.List(groupIDs))
	}
	query += " ORDER BY g.id, m.variant_id, l.source_root_id, l.relative_path"
	if err := database.NewRaw(query, args...).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("load incoming groups: %w", err)
	}
	groups := make([]IncomingGroupingGroup, 0)
	var previousMember *domain.IncomingMemberID
	for _, row := range rows {
		if len(groups) == 0 || groups[len(groups)-1].ID != row.GroupID {
			groups = append(groups, IncomingGroupingGroup{
				ID:          row.GroupID,
				Manual:      row.Manual,
				Revision:    row.Revision,
				Diagnostics: row.Diagnostics,
			})
			previousMember = nil
		}
		if row.MemberVariantID == nil {
			continue
		}
		group := &groups[len(groups)-1]
		memberID := *row.MemberVariantID
		if previousMember == nil || memberID != *previousMember {
			previousMember = row.MemberVariantID
			if row.MemberReady {
				group.Members = append(group.Members, memberID)
			} else {
				group.UnreadyMembers = append(group.UnreadyMembers, memberID)
			}
		}
		if row.LocationID == nil {
			continue
		}
		group.Locations = append(group.Locations, IncomingGroupingMemberLocation{
			VariantID:      memberID,
			RootID:         row.LocationRootID,
			WorkID:         row.LocationWorkID,
			LocationID:     *row.LocationID,
			ConfiguredPath: row.LocationConfiguredPath,
			InventoryPath:  row.LocationInventoryPath,
			RelativePath:   row.LocationRelativePath,
			SizeBytes:      row.LocationSizeBytes,
			Mtime:          row.LocationMtime,
		})
	}
	return groups, nil
}
