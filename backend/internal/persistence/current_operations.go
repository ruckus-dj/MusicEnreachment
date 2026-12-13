package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const currentOperationsPageSize = 50
const currentArtworkIssueKind = "prepare_publication_cover"

type CurrentOperationsFilter struct {
	Status    string
	Kind      string
	Query     string
	Sort      string
	Direction string
	// Locale selects the localized wording used to rank operations when Sort is
	// "operation". Target labels are user data and are ordered without it.
	Locale string
	Offset int
}

// currentOperationsOrder is the validated ordering of the read model. The
// direction is the SQL keyword, so it is only ever assembled from this switch.
type currentOperationsOrder struct {
	field     string
	direction string
	locale    string
}

type OperationTargetRef struct {
	Kind       string
	RootID     *uuid.UUID
	LocationID *uuid.UUID
	ReleaseID  *uuid.UUID
	PositionID *uuid.UUID
	GroupID    *uuid.UUID
	ArtistID   *uuid.UUID
}

// MandatoryArtistSearchProgress counts durable send reservations, not River
// deliveries or confirmed HTTP responses.
type MandatoryArtistSearchProgress struct {
	ReservedAttempts int
	MaxAttempts      int
}

type ProviderFailureChild struct {
	OperationID           uuid.UUID
	OperationAttempt      int
	RiverJobID            int64
	RiverAttempt          *int
	MandatoryArtistSearch *MandatoryArtistSearchProgress
}

type CurrentOperationRow struct {
	Operation                 `bun:",extend"`
	TargetLabel               string                         `bun:"target_label"`
	TargetRef                 *OperationTargetRef            `bun:"-"`
	MatchingRecheckMember     bool                           `bun:"matching_recheck_member"`
	RetryScheduledAt          *time.Time                     `bun:"retry_scheduled_at"`
	DeliveryReason            *string                        `bun:"delivery_reason"`
	DeliveryHTTPStatus        *int                           `bun:"-"`
	DeliveryDiagnostic        *DeliveryDiagnostic            `bun:"-"`
	DisplayState              string                         `bun:"display_state"`
	ProviderFailure           *string                        `bun:"provider_failure"`
	ApplicationAttempt        *int                           `bun:"-"`
	RiverAttempt              *int                           `bun:"river_attempt"`
	MandatoryArtistSearch     *MandatoryArtistSearchProgress `bun:"-"`
	ProviderFailureChild      *ProviderFailureChild          `bun:"-"`
	ProviderFailureDiagnostic *DeliveryDiagnostic            `bun:"-"`
	ProviderFailureReason     *string                        `bun:"-"`
	ProviderFailureHTTPStatus *int                           `bun:"-"`
}

type currentOperationTargetRow struct {
	CurrentOperationRow       `bun:",extend"`
	DeliveryEvidence          *deliveryDiagnosticEvidence `bun:"delivery_evidence,type:jsonb"`
	ProviderFailureEvidence   *deliveryDiagnosticEvidence `bun:"provider_failure_evidence,type:jsonb"`
	ProviderChildID           *uuid.UUID                  `bun:"provider_child_id"`
	ProviderChildAttempt      int                         `bun:"provider_child_attempt"`
	ProviderChildReservations *int                        `bun:"provider_child_reservations"`
	RootID                    *uuid.UUID                  `bun:"resolved_root_id"`
	LocationID                *uuid.UUID                  `bun:"resolved_location_id"`
	ReleaseID                 *uuid.UUID                  `bun:"resolved_release_id"`
	PositionID                *uuid.UUID                  `bun:"resolved_position_id"`
	GroupID                   *uuid.UUID                  `bun:"resolved_group_id"`
	ArtistID                  *uuid.UUID                  `bun:"resolved_artist_id"`
}

// ListCurrentOperations is a read-only, bounded list for the Operations screen.
// Quiesced runs are already known to be superseded; the projection neither
// rewrites their history nor interprets a River job state as an operation state.
// Ordering applies to the whole filtered set before the page is cut.
func (repo *SetupManagerRepository) ListCurrentOperations(
	ctx context.Context, filter CurrentOperationsFilter,
) ([]CurrentOperationRow, int, error) {
	rows, total, _, err := repo.listCurrentOperations(ctx, filter, false)
	return rows, total, err
}

func (repo *SetupManagerRepository) ListCurrentOperationsWithIssueCount(
	ctx context.Context, filter CurrentOperationsFilter,
) ([]CurrentOperationRow, int, int, error) {
	return repo.listCurrentOperations(ctx, filter, true)
}

func (repo *SetupManagerRepository) listCurrentOperations(
	ctx context.Context, filter CurrentOperationsFilter, countIssues bool,
) ([]CurrentOperationRow, int, int, error) {
	displayStates, kinds, err := currentOperationsScope(filter)
	if err != nil {
		return nil, 0, 0, err
	}
	order, err := currentOperationsOrderFor(filter)
	if err != nil {
		return nil, 0, 0, err
	}
	query := strings.TrimSpace(filter.Query)
	needsTargets := query != "" || order.field == "target"
	filterByExecution := filter.Status != "all" && filter.Status != "failed"
	projectBeforePage := filterByExecution || order.field == "state"
	offset := int64(filter.Offset)
	rows := make([]currentOperationTargetRow, 0, currentOperationsPageSize)
	var total, issueCount int64
	err = repo.db.RunInTx(ctx, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	}, func(ctx context.Context, tx bun.Tx) error {
		current := func(includeArtwork bool) *bun.SelectQuery {
			// A retry can use a new operation ID. Keep the old failure in
			// history, but do not list it as current once newer work owns
			// the steps and no retryable failure still belongs to the old ID.
			base := tx.NewSelect()
			if includeArtwork {
				base.TableExpr(currentOperationsWithArtwork)
			} else {
				base.TableExpr("operation AS op")
			}
			return base.
				Where(`NOT EXISTS (SELECT 1 FROM matching_run retired
					WHERE retired.operation_id=op.id AND retired.quiesced_at IS NOT NULL)`).
				// A fenced generation that now owns the exact target replaces
				// the old issue, including while its delivery waits or runs.
				Where(`NOT (op.kind='matching_evaluation_v1' AND op.state='failed' AND `+
					currentMatchingFailureSuperseded+`)`, bun.Ident("op.id")).
				Where(`NOT (
					op.kind='analyze_source' AND op.state='failed' AND COALESCE((
						SELECT bool_or(step.last_operation_id<>op.id)
							AND NOT bool_or(step.last_operation_id=op.id AND step.state IN ('failed','pending'))
						FROM jsonb_array_elements_text(
							CASE WHEN jsonb_typeof(op.input_snapshot->'work_ids')='array'
								THEN op.input_snapshot->'work_ids' ELSE '[]'::jsonb END
						) AS original_work(id)
						JOIN source_analysis_step step
							ON step.work_id=CASE WHEN pg_input_is_valid(original_work.id, 'uuid')
								THEN original_work.id::uuid END
					), false)
				)`).
				Where(currentMusicBrainzFailureVisible, bun.Ident("parent.id"))
		}
		includeArtwork := (filter.Status != "running" && filter.Status != "queued") &&
			(filter.Kind == "" || filter.Kind == "publication")
		filtered := func(withTargets, withExecution bool) *bun.SelectQuery {
			base := current(includeArtwork)
			if len(kinds) != 0 {
				base.Where("op.kind IN (?)", bun.List(kinds))
			}
			switch filter.Status {
			case "failed":
				base.Where("op.state='failed'")
			case "running", "queued":
				base.Where("op.state IN ('queued','running')")
			default:
				base.Where("op.state IN ('queued','running','failed')")
			}
			if withExecution {
				base.Join(currentOperationExecution)
			}
			if filterByExecution {
				base.Where("execution.display_state IN (?)", bun.List(displayStates))
			}
			if withTargets {
				base.Join(currentOperationTargets)
			}
			if query != "" {
				base.Where("strpos(lower("+currentOperationTargetLabel+"), lower(?)) > 0", query)
			}
			return base
		}
		var countErr error
		total, countErr = filtered(query != "", filterByExecution).Count(ctx)
		if countErr != nil {
			return fmt.Errorf("count current operations: %w", countErr)
		}
		if countIssues {
			if filter.Status == "failed" && len(kinds) == 0 && query == "" {
				issueCount = total
			} else {
				issueCount, countErr = current(true).Where("op.state='failed'").Count(ctx)
				if countErr != nil {
					return fmt.Errorf("count current issues: %w", countErr)
				}
			}
		}
		if offset >= total {
			return nil
		}
		// Target labels are resolved for the entire filtered set when the order
		// or the query depends on them. Otherwise they are resolved only for the
		// chosen page after the cheap columns have ordered and cut it.
		page := filtered(needsTargets, projectBeforePage).ColumnExpr("op.*")
		if projectBeforePage {
			page.ColumnExpr(currentOperationExecutionColumns)
		}
		if needsTargets {
			page.ColumnExpr(currentOperationTargetLabel + " AS target_label").
				ColumnExpr(currentOperationTargetRefs)
		} else {
			applyCurrentOperationsOrder(page, order, "execution").
				Limit(currentOperationsPageSize).Offset(offset)
		}
		selectPage := tx.NewSelect().TableExpr("(?) AS op", page).ColumnExpr("op.*").
			Join(currentMatchingProviderFailure).
			ColumnExpr("attributed_failure.*").
			ColumnExpr(`op.state='failed' AND EXISTS (SELECT 1 FROM matching_local_recheck_publication m
				WHERE m.operation_id=op.id AND m.committed_at IS NULL AND EXISTS (
					SELECT 1 FROM matching_local_recheck_publication done
						WHERE done.recheck_id=m.recheck_id AND done.committed_at IS NOT NULL)) AS matching_recheck_member`)
		if !projectBeforePage {
			selectPage.Join(currentOperationExecution).ColumnExpr(currentOperationExecutionColumns)
		}
		if !needsTargets {
			selectPage.Join(currentOperationTargets).
				ColumnExpr(currentOperationTargetLabel + " AS target_label").
				ColumnExpr(currentOperationTargetRefs)
		}
		applyCurrentOperationsOrder(selectPage, order, "op")
		if needsTargets {
			selectPage.Limit(currentOperationsPageSize).Offset(offset)
		}
		return selectPage.Scan(ctx, &rows)
	})
	if err != nil {
		return nil, 0, 0, fmt.Errorf("list current operations: %w", err)
	}
	result := make([]CurrentOperationRow, 0, len(rows))
	for _, row := range rows {
		projected := row.CurrentOperationRow
		projected.TargetRef = row.targetRef()
		if row.Kind != currentArtworkIssueKind && row.Attempt > 0 {
			projected.ApplicationAttempt = &row.Attempt
		}
		if row.Operation.MandatoryArtistSearch {
			projected.MandatoryArtistSearch = mandatoryArtistSearchProgress(row.MandatoryArtistSearchAttempts)
		}
		if detail, output := row.DeliveryEvidence.decode(); detail != nil {
			projected.DeliveryDiagnostic = detail
			projected.DeliveryReason = &output.Reason
			projected.DeliveryHTTPStatus = deliveryHTTPStatusPointer(output.HTTPStatus)
			projected.RiverAttempt = &output.Attempt
		}
		if row.ProviderChildID != nil {
			child := &ProviderFailureChild{OperationID: *row.ProviderChildID, OperationAttempt: row.ProviderChildAttempt}
			if row.ProviderChildReservations != nil {
				child.MandatoryArtistSearch = mandatoryArtistSearchProgress(*row.ProviderChildReservations)
			}
			if detail, output := row.ProviderFailureEvidence.decode(); detail != nil {
				projected.ProviderFailureDiagnostic = detail
				projected.ProviderFailureReason = &output.Reason
				projected.ProviderFailureHTTPStatus = deliveryHTTPStatusPointer(output.HTTPStatus)
				child.RiverJobID = row.ProviderFailureEvidence.JobID
				child.RiverAttempt = &output.Attempt
			}
			projected.ProviderFailureChild = child
		}
		result = append(result, projected)
	}
	return result, int(total), int(issueCount), nil
}

func mandatoryArtistSearchProgress(reservations int) *MandatoryArtistSearchProgress {
	return &MandatoryArtistSearchProgress{ReservedAttempts: reservations, MaxAttempts: MandatoryArtistSearchMaxAttempts}
}

// Artwork blockers have no operation record to retry or dismiss. Project their
// read-only rows alongside operations so both are filtered, counted and paged
// in the same snapshot. The kind is never written to the operation table.
const currentOperationsWithArtwork = `(
	SELECT * FROM operation
	UNION ALL
	SELECT projected.*
	FROM (` + currentArtworkIssuesSQL + `) AS issue
	CROSS JOIN LATERAL jsonb_populate_record(NULL::operation, jsonb_build_object(
		'id', issue.issue_id,
		'kind', '` + currentArtworkIssueKind + `',
		'state', 'failed',
		'stage', issue.reason,
		'input_snapshot', jsonb_build_object('scope', jsonb_build_object('release_id', issue.release_id)),
		'bytes_completed', 0,
		'attempt', 1,
		'created_at', issue.failed_at,
		'updated_at', issue.failed_at,
		'finished_at', issue.failed_at
	)) AS projected
) AS op`

func currentOperationsOrderFor(filter CurrentOperationsFilter) (currentOperationsOrder, error) {
	order := currentOperationsOrder{field: "created", direction: "DESC", locale: "en"}
	switch filter.Sort {
	case "":
	case "created", "target", "operation", "state":
		order.field = filter.Sort
	default:
		return currentOperationsOrder{}, fmt.Errorf("invalid current operations sort")
	}
	switch filter.Direction {
	case "", "desc":
	case "asc":
		order.direction = "ASC"
	default:
		return currentOperationsOrder{}, fmt.Errorf("invalid current operations direction")
	}
	switch filter.Locale {
	case "":
	case "en", "ru":
		order.locale = filter.Locale
	default:
		return currentOperationsOrder{}, fmt.Errorf("invalid current operations locale")
	}
	return order, nil
}

// applyCurrentOperationsOrder orders a query that exposes the read model as
// `op`, including `target_label` once it has been resolved. Equal ordering keys
// fall back to the newest operation so pages stay deterministic.
func applyCurrentOperationsOrder(query *bun.SelectQuery, order currentOperationsOrder, executionAlias string) *bun.SelectQuery {
	switch order.field {
	case "state":
		return query.OrderExpr("CASE ? WHEN 'failed' THEN 0 WHEN 'unconfirmed' THEN 1 WHEN 'running' THEN 2 "+
			"WHEN 'waiting_retry' THEN 3 WHEN 'queued' THEN 4 ELSE 5 END "+order.direction, bun.Ident(executionAlias+".display_state")).
			OrderExpr("op.created_at DESC, op.id DESC")
	case "operation":
		expression, args := currentOperationKindSortExpr(order.locale)
		return query.OrderExpr("("+expression+") "+order.direction, args...).
			OrderExpr("op.created_at DESC, op.id DESC")
	case "target":
		return query.OrderExpr("lower(NULLIF(op.target_label, '')) " + order.direction + " NULLS LAST").
			OrderExpr("op.created_at DESC, op.id DESC")
	default:
		return query.OrderExpr("op.created_at " + order.direction + ", op.id " + order.direction)
	}
}

func currentOperationsScope(filter CurrentOperationsFilter) ([]string, []string, error) {
	if filter.Offset < 0 {
		return nil, nil, fmt.Errorf("current operations offset must be nonnegative")
	}
	var displayStates []string
	switch filter.Status {
	case "", "attention":
		displayStates = []string{"failed", "unconfirmed", "running", "waiting_retry"}
	case "all", "failed":
		// These filters only need durable-state predicates.
	case "queued":
		displayStates = []string{"queued", "waiting_dependency", "waiting_retry"}
	case "running":
		displayStates = []string{"running"}
	default:
		return nil, nil, fmt.Errorf("invalid current operations status")
	}
	var kinds []string
	switch filter.Kind {
	case "":
	case "publication":
		kinds = []string{"publish_track_v1", "prepare_publication_lyrics_v1", currentArtworkIssueKind}
	case "analysis":
		kinds = []string{"scan_source", "analyze_source"}
	case "removal":
		kinds = []string{LibraryDeletionOperationKind, "cleanup_source_analysis_artifacts",
			"cleanup_publication_sources_v1", "retry_publication_sources_v1", "obsolete_publication_output_cleanup_v1"}
	case "matching":
		kinds = []string{"matching_evaluation_v1", "matching_apply_v1"}
	default:
		return nil, nil, fmt.Errorf("invalid current operations kind")
	}
	return displayStates, kinds, nil
}

func (row currentOperationTargetRow) targetRef() *OperationTargetRef {
	switch {
	case row.PositionID != nil && row.ReleaseID != nil:
		return &OperationTargetRef{Kind: "position", PositionID: row.PositionID, ReleaseID: row.ReleaseID}
	case row.ReleaseID != nil:
		return &OperationTargetRef{Kind: "release", ReleaseID: row.ReleaseID}
	case row.ArtistID != nil:
		return &OperationTargetRef{Kind: "artist", ArtistID: row.ArtistID}
	case row.GroupID != nil:
		return &OperationTargetRef{Kind: "group", GroupID: row.GroupID}
	case row.LocationID != nil && row.RootID != nil:
		return &OperationTargetRef{Kind: "source_location", RootID: row.RootID, LocationID: row.LocationID}
	case row.RootID != nil:
		return &OperationTargetRef{Kind: "source_root", RootID: row.RootID}
	default:
		return nil
	}
}

// Compare saved JSON IDs as text after validating their form for an indexed
// UUID lookup. Missing, historical, or malformed snapshots are not links.
const currentOperationIDPattern = `'^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'`

const currentOperationTargets = `
	LEFT JOIN LATERAL (
		SELECT op.input_snapshot->>'position_id' AS position_key,
			op.input_snapshot->'scope'->>'release_id' AS release_key,
			op.input_snapshot->'scope'->>'artist_id' AS artist_key,
			op.input_snapshot->>'source_root_id' AS root_key,
			CASE WHEN jsonb_typeof(op.input_snapshot->'scope'->'publication_ids')='array'
				THEN CASE WHEN jsonb_array_length(op.input_snapshot->'scope'->'publication_ids')=1
					THEN op.input_snapshot->'scope'->'publication_ids'->>0 END END AS removal_position_key,
			CASE WHEN jsonb_typeof(op.input_snapshot->'work_ids')='array'
				THEN CASE WHEN jsonb_array_length(op.input_snapshot->'work_ids')=1
					THEN op.input_snapshot->'work_ids'->>0 END END AS work_key
	) AS keys ON true
	LEFT JOIN release_track AS pos ON pos.id=CASE
		WHEN op.kind='publish_track_v1'
			AND keys.position_key ~ ` + currentOperationIDPattern + ` THEN keys.position_key::uuid
		WHEN op.kind='delete_library_v1' AND op.input_snapshot->'scope'->>'kind'='publication'
			AND pos.release_id::text=keys.release_key
			AND keys.removal_position_key ~ ` + currentOperationIDPattern + ` THEN keys.removal_position_key::uuid END
	LEFT JOIN local_track AS track ON track.id=pos.track_id
	LEFT JOIN local_release AS release ON release.id=COALESCE(pos.release_id,
		CASE WHEN (op.kind='` + currentArtworkIssueKind + `' OR
			(op.kind='delete_library_v1' AND op.input_snapshot->'scope'->>'kind'='release'))
			AND keys.release_key ~ ` + currentOperationIDPattern + ` THEN keys.release_key::uuid END)
	LEFT JOIN local_artist AS artist ON artist.catalog_visible AND artist.id=CASE WHEN op.kind='delete_library_v1'
		AND op.input_snapshot->'scope'->>'kind'='artist'
		AND keys.artist_key ~ ` + currentOperationIDPattern + ` THEN keys.artist_key::uuid END
	LEFT JOIN source_analysis_work AS work ON op.kind='analyze_source' AND work.invalidated_at IS NULL
		AND work.id=CASE WHEN keys.work_key ~ ` + currentOperationIDPattern + ` THEN keys.work_key::uuid END
	LEFT JOIN source_root AS root ON root.id=COALESCE(
		CASE WHEN op.kind='scan_source' THEN COALESCE(op.target_source_root_id,
			CASE WHEN keys.root_key ~ ` + currentOperationIDPattern + ` THEN keys.root_key::uuid END) END,
		work.source_root_id)
	LEFT JOIN source_location AS location ON location.id=work.current_location_id
		AND location.source_root_id=root.id AND location.relative_path=work.relative_path
		AND location.size_bytes=work.size_bytes AND location.mtime=work.mtime
	LEFT JOIN matching_run AS run ON op.kind='matching_evaluation_v1' AND run.operation_id=op.id
	LEFT JOIN LATERAL (
		SELECT min(target.group_id::text)::uuid AS group_id, min(target.captured_group_revision) AS revision
		FROM matching_run_target target WHERE target.run_id=run.id HAVING count(*)=1
	) AS target ON run.id IS NOT NULL
	LEFT JOIN incoming_group AS grp ON grp.id=target.group_id AND grp.revision=target.revision
	LEFT JOIN LATERAL (
		SELECT min(NULLIF(btrim(variant.observed_tags->'ALBUM'->>0), '')) AS title
		FROM incoming_group_member member JOIN media_variant variant ON variant.id=member.variant_id
		WHERE member.group_id=grp.id
		HAVING count(DISTINCT lower(NULLIF(btrim(variant.observed_tags->'ALBUM'->>0), '')))=1
	) AS album ON grp.id IS NOT NULL`

// currentOperationTargetRefs resolves the identities of a linked target. It is
// shared by the target-label join and the page projection.
const currentOperationTargetRefs = `root.id AS resolved_root_id, location.id AS resolved_location_id,
	release.id AS resolved_release_id, pos.id AS resolved_position_id,
	grp.id AS resolved_group_id, artist.id AS resolved_artist_id`

const currentOperationTargetLabel = `COALESCE(
	NULLIF(concat_ws(' · ', NULLIF(release.title, ''), NULLIF(track.title, '')), ''),
	NULLIF(artist.name, ''), album.title,
	NULLIF(concat_ws(' · ', NULLIF(root.display_name, ''),
		NULLIF(regexp_replace(location.relative_path, '^.*/', ''), '')), ''),
	'')`
