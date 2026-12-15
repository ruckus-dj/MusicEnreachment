package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type OperationsInput struct {
	State string `query:"state" enum:"queued,running,failed"`
	// ActiveSourceScans selects the Sources discovery read: only queued or
	// running scan_source operations that own a source root. When set, state is
	// ignored and no other operation is listed.
	ActiveSourceScans bool `query:"active_source_scans" doc:"Return only queued or running source scans that own a source root; state is ignored."`
	// ToolDiscovery selects managed-tool discovery: only failed, queued, or
	// running installations, optionally widened with tools-root moves. An
	// explicit state narrows that fixed set. ActiveSourceScans takes priority
	// when both selectors are present.
	ToolDiscovery string `query:"tool_discovery" enum:"install,install_and_move" doc:"Return only queued, running, or failed managed-tool operations. install lists installations; install_and_move also lists tools-root moves. An explicit state narrows that fixed set; active_source_scans takes priority."`
}

type OperationsOutput struct {
	Body OperationsBody `json:"body"`
}

type OperationsBody struct {
	Operations []OperationResponse `json:"operations"`
}

type CurrentOperationsInput struct {
	Status    string `query:"status" default:"attention" enum:"attention,all,failed,running,queued" doc:"Filters the current display state: running requires active delivery, queued includes waiting dependencies and retry backoff, and attention includes failures, running work, retry backoff and unconfirmed execution."`
	Kind      string `query:"kind" required:"false" enum:"publication,analysis,removal,matching"`
	Query     string `query:"q" maxLength:"200"`
	Offset    int    `query:"offset" minimum:"0" maximum:"1000000"`
	Sort      string `query:"sort" default:"created" enum:"target,operation,state,created" doc:"Column used to order the whole filtered set before pagination."`
	Direction string `query:"direction" default:"desc" enum:"asc,desc" doc:"Ordering direction of the selected sort column."`
	Locale    string `query:"locale" default:"en" enum:"en,ru" doc:"Locale of the operation wording used by the operation sort."`
}

type CurrentOperationsOutput struct {
	CacheControl string                `header:"Cache-Control"`
	Body         CurrentOperationsBody `json:"body"`
}

type CurrentOperationsBody struct {
	Operations []OperationResponse `json:"operations"`
	Total      int                 `json:"total"`
	IssueCount int                 `json:"issue_count" doc:"Total unresolved issues across all pages, independent of filters."`
}

type OperationsPipelineInput struct{}

type OperationsPipelineOutput struct {
	CacheControl string                 `header:"Cache-Control"`
	Body         OperationsPipelineBody `json:"body"`
}

type OperationsPipelineBody struct {
	Pools                        []OperationsPipelinePool                  `json:"pools"`
	Subprocesses                 OperationsPipelineSubprocesses            `json:"subprocesses"`
	Runs                         []OperationsPipelineRun                   `json:"runs"`
	AutomaticPublicationOutcomes []persistence.AutomaticPublicationOutcome `json:"automatic_publication_outcomes,omitempty" maxItems:"50"`
	ScheduledRetries             []OperationsPipelineScheduledRetry        `json:"scheduled_retries,omitempty" maxItems:"50" doc:"Committed retries not already represented by a current operation row."`
	RecentDeliveryFailures       []OperationsPipelineDeliveryFailure       `json:"recent_delivery_failures,omitempty" maxItems:"50" doc:"Recent settled delivery failures not already represented by a current operation row."`
}

type OperationsPipelineDelivery struct {
	JobID              int64               `json:"job_id"`
	Queue              string              `json:"queue"`
	Kind               string              `json:"kind"`
	Attempt            int                 `json:"attempt" doc:"Legacy attempt value; use river_attempt when a confirmed count is required."`
	RiverAttempt       *int                `json:"river_attempt,omitempty" minimum:"1" doc:"Confirmed River attempt for this delivery, if available."`
	DeliveryReason     string              `json:"delivery_reason" enum:"cancelled,deadline_exceeded,database_error,database_contention,filesystem_error,network_error,provider_cooldown,provider_unavailable,admission_deadline,http_slot_deadline,rate_limit_deadline,http_deadline,http_status,inputs_changed,resource_busy,album_position_busy,publication_staging_quota_locked,publication_staging_capacity_full,publication_staging_writer_busy,dependency_pending,provider_result_missing,provider_result_replaced,invalid_response,empty_response,retry_window_expired,worker_panic,invalid_command,invalid_input,encode_failed,permission_denied,file_version_unavailable,atomic_install_unavailable,source_path_unavailable,reason_unknown"`
	DeliveryHTTPStatus *int                `json:"delivery_http_status,omitempty" minimum:"100" maximum:"599"`
	DeliveryDiagnostic *DeliveryDiagnostic `json:"delivery_diagnostic,omitempty"`
}

// DeliveryDiagnostic exposes only validated facts from the same execution as
// the delivery reason and HTTP status.
type DeliveryDiagnostic struct {
	Reference string `json:"reference" pattern:"^d1_[0-9a-f]{32}$" doc:"Opaque lookup key for the execution in structured logs."`
	DeliveryDiagnosticContext
	Cleanup *DeliveryFailureCause `json:"cleanup,omitempty" doc:"Secondary failure from cleanup of the same execution, if recorded."`
}

// DeliveryDiagnosticContext describes an observed failure or wait; none of
// these fields is authority to retry or evidence that a retry was scheduled.
type DeliveryDiagnosticContext struct {
	Action         deliverydiagnostic.Action         `json:"action,omitempty" enum:"create_staging_directory,create_writer_marker,initialize_writer_marker,acquire_writer_marker,close_staging,remove_staging,close_writer_marker,remove_source_file,read_cover_body,write_cover_body,analyze_source,prepare_file,install_file,cleanup,release_claim,provider_request,decode_response,read_response_body,persist_result,acquire_position,reconcile_matching,install_tool,move_tools"`
	Stage          deliverydiagnostic.Stage          `json:"stage,omitempty" enum:"reading_state,scanning_source,analyzing_source,preparing_file,installing_file,cleaning_up,installing_tool,moving_tools,matching,dispatching,preparing_assets,reading_cache,waiting_http_slot,waiting_rate_limit,http_request,processing_response,saving_result,deferred_retry"`
	Role           deliverydiagnostic.Role           `json:"role,omitempty" enum:"source,publication_staging,writer_marker,cover_original,source_file,staged_output,installed_output,provider_response,provider_cache,album_position,reconciliation,analysis_artifact,tool" doc:"Kind of affected object, not its identity, location or contents."`
	OSCode         int                               `json:"os_code,omitempty" minimum:"1" maximum:"4095"`
	SQLState       string                            `json:"sqlstate,omitempty" pattern:"^[0-9A-Z]{5}$"`
	DatabaseAction deliverydiagnostic.DatabaseAction `json:"database_action,omitempty" enum:"lock_publication_binding_owner,lock_publication_binding_rows,lock_publication_artist_owners,lock_publication_return_album,update_automatic_album_position"`
	Impact         deliverydiagnostic.Impact         `json:"impact,omitempty" enum:"failed,waiting,deferred,cancelled,fallback" doc:"Recorded effect on this execution, not the current operation state."`
	RetryCondition deliverydiagnostic.RetryCondition `json:"retry_condition,omitempty" enum:"resource_available,dependency_ready,provider_available,inputs_refreshed,not_applicable" doc:"Recorded condition affecting another attempt, not a planned retry."`
	NextStep       deliverydiagnostic.NextStep       `json:"next_step,omitempty" enum:"wait,inspect_logs,check_inputs,check_permissions,use_fallback" doc:"Recorded guidance, not an available command."`
	DurationMS     *int                              `json:"duration_ms,omitempty" minimum:"0" maximum:"86400000" doc:"Measured elapsed milliseconds for the named span, if observed. Not a timeout or planned wait."`
	DurationBasis  deliverydiagnostic.DurationBasis  `json:"duration_basis,omitempty" enum:"http_exchange,response_body" doc:"Span for the measured duration. Present only with duration_ms."`
}

// DeliveryFailureCause has no execution identity of its own.
type DeliveryFailureCause struct {
	Reason     string `json:"reason,omitempty" enum:"cancelled,deadline_exceeded,database_error,database_contention,filesystem_error,network_error,provider_cooldown,provider_unavailable,admission_deadline,http_slot_deadline,rate_limit_deadline,http_deadline,http_status,inputs_changed,resource_busy,album_position_busy,publication_staging_quota_locked,publication_staging_capacity_full,publication_staging_writer_busy,dependency_pending,provider_result_missing,provider_result_replaced,invalid_response,empty_response,retry_window_expired,worker_panic,invalid_command,invalid_input,encode_failed,permission_denied,file_version_unavailable,atomic_install_unavailable,source_path_unavailable,reason_unknown"`
	HTTPStatus int    `json:"http_status,omitempty" minimum:"100" maximum:"599"`
	DeliveryDiagnosticContext
}

func deliveryDiagnosticContext(facts deliverydiagnostic.Facts) DeliveryDiagnosticContext {
	return DeliveryDiagnosticContext{
		Action: facts.Action, Stage: facts.Stage, Role: facts.Role,
		OSCode: facts.OSCode, SQLState: facts.SQLState, DatabaseAction: facts.DatabaseAction,
		Impact: facts.Impact, RetryCondition: facts.RetryCondition, NextStep: facts.NextStep,
		DurationMS: facts.DurationMS, DurationBasis: facts.DurationBasis,
	}
}

func deliveryFailureCause(facts *deliverydiagnostic.Facts) *DeliveryFailureCause {
	if facts == nil {
		return nil
	}
	return &DeliveryFailureCause{
		Reason: facts.Reason, HTTPStatus: facts.HTTPStatus,
		DeliveryDiagnosticContext: deliveryDiagnosticContext(*facts),
	}
}

func deliveryDiagnosticResponse(detail *persistence.DeliveryDiagnostic) *DeliveryDiagnostic {
	if detail == nil {
		return nil
	}
	facts := (deliverydiagnostic.Facts{
		Action: detail.Action, Stage: detail.Stage,
		OSCode: detail.OSCode, SQLState: detail.SQLState, DatabaseAction: detail.DatabaseAction,
		Role: detail.Role, Impact: detail.Impact, RetryCondition: detail.RetryCondition,
		NextStep: detail.NextStep, DurationMS: detail.DurationMS,
		DurationBasis: detail.DurationBasis, Cleanup: detail.Cleanup,
	}).Safe()
	return &DeliveryDiagnostic{
		Reference: detail.Reference, DeliveryDiagnosticContext: deliveryDiagnosticContext(facts),
		Cleanup: deliveryFailureCause(facts.Cleanup),
	}
}

type OperationsPipelineScheduledRetry struct {
	OperationsPipelineDelivery
	RetryScheduledAt time.Time `json:"retry_scheduled_at"`
}

type OperationsPipelineDeliveryFailure struct {
	OperationsPipelineDelivery
	FinishedAt time.Time `json:"finished_at"`
}

func operationsPipelineDelivery(job persistence.PipelineDetachedDelivery) OperationsPipelineDelivery {
	return OperationsPipelineDelivery{
		JobID: job.JobID, Queue: job.Queue, Kind: job.Kind, Attempt: job.Attempt,
		RiverAttempt:   job.RiverAttempt,
		DeliveryReason: job.DeliveryReason, DeliveryHTTPStatus: job.DeliveryHTTPStatus,
		DeliveryDiagnostic: deliveryDiagnosticResponse(job.DeliveryDiagnostic),
	}
}

type OperationsPipelinePool struct {
	Name    string                      `json:"name"`
	Busy    int                         `json:"busy"`
	Limit   int                         `json:"limit"`
	Ready   int                         `json:"ready"`
	Running []OperationsPipelineRunning `json:"running"`
}

type OperationsPipelineRunning struct {
	Kind        string     `json:"kind"`
	OperationID *uuid.UUID `json:"operation_id,omitempty"`
	// ProviderState is an observed stage of this exact running delivery. An
	// absent value does not imply a slot wait or a provider outage.
	ProviderState  string `json:"provider_state,omitempty"`
	ExecutionStage string `json:"execution_stage,omitempty"`
}

type OperationsPipelineSubprocesses struct {
	Busy  int `json:"busy"`
	Limit int `json:"limit"`
}

type OperationsPipelineStage struct {
	Name                            string                             `json:"name"`
	Pending                         int                                `json:"pending" doc:"Pending work in the recorded stage outcome; use workload for live counts."`
	Errors                          int                                `json:"errors" doc:"Errors in the recorded stage outcome, not the current unresolved count."`
	CurrentErrors                   *int                               `json:"current_errors,omitempty" doc:"Current unresolved errors attributed to this stage. Omitted when the count is unknown."`
	Workload                        *OperationsPipelineStageWorkload   `json:"workload,omitempty" doc:"Current workload attributed to this stage of this scan attempt. Omitted when unmeasured."`
	Retry                           *OperationsPipelineStageRetry      `json:"retry,omitempty" doc:"Live retry summary for this exact scan attempt. Omitted when no committed retry is attributable to the stage."`
	Manual                          int                                `json:"manual" doc:"Manual actions in the recorded stage outcome, not the current unresolved count."`
	CurrentManual                   *int                               `json:"current_manual,omitempty" minimum:"0" doc:"Current unresolved manual actions attributed to this stage. Omitted when the count is unknown."`
	ArtworkFailures                 []OperationsPipelineArtworkFailure `json:"artwork_failures,omitempty" maxItems:"10"`
	ArtworkFailuresTruncated        bool                               `json:"artwork_failures_truncated,omitempty"`
	CurrentArtworkFailures          []OperationsPipelineArtworkFailure `json:"current_artwork_failures,omitempty" maxItems:"10"`
	CurrentArtworkFailuresTruncated bool                               `json:"current_artwork_failures_truncated,omitempty"`
	LyricsFailures                  []OperationsPipelineLyricsFailure  `json:"lyrics_failures,omitempty" maxItems:"10"`
	LyricsFailuresTruncated         bool                               `json:"lyrics_failures_truncated,omitempty"`
	ManualFailures                  []OperationsPipelineManualFailure  `json:"manual_failures,omitempty" maxItems:"10" doc:"Manual action details from the recorded outcome; these do not establish that the actions are still unresolved."`
	ManualFailuresTruncated         bool                               `json:"manual_failures_truncated,omitempty"`
}

type OperationsPipelineStageWorkload struct {
	Active            int  `json:"active" minimum:"0"`
	Ready             int  `json:"ready" minimum:"0"`
	WaitingDependency int  `json:"waiting_dependency" minimum:"0"`
	Delayed           int  `json:"delayed" minimum:"0"`
	Blocked           int  `json:"blocked" minimum:"0"`
	Failed            int  `json:"failed" minimum:"0"`
	Partial           bool `json:"partial,omitempty" doc:"Only the confirmed subset is counted; other work for this stage may be unmeasured."`
}

type OperationsPipelineStageRetry struct {
	Positions          *int                `json:"positions,omitempty" minimum:"0" doc:"Count of distinct positions with confirmed retries, when measured."`
	Partial            bool                `json:"partial,omitempty" doc:"Retry attribution does not cover every obligation for this stage."`
	ScheduledAt        time.Time           `json:"scheduled_at" doc:"Committed schedule of the earliest attributable retry, the focused task."`
	RiverJobID         string              `json:"river_job_id" pattern:"^[1-9][0-9]*$" doc:"Exact River job ID of the focused task, encoded as decimal text."`
	OperationID        *uuid.UUID          `json:"operation_id,omitempty" doc:"Exact owning operation of the focused task, if known."`
	JobKind            string              `json:"job_kind"`
	RiverAttempt       *int                `json:"river_attempt,omitempty" minimum:"1" doc:"Confirmed River attempt for the focused task, if available."`
	DeliveryReason     string              `json:"delivery_reason" enum:"cancelled,deadline_exceeded,database_error,database_contention,filesystem_error,network_error,provider_cooldown,provider_unavailable,admission_deadline,http_slot_deadline,rate_limit_deadline,http_deadline,http_status,inputs_changed,resource_busy,album_position_busy,publication_staging_quota_locked,publication_staging_capacity_full,publication_staging_writer_busy,dependency_pending,provider_result_missing,provider_result_replaced,invalid_response,empty_response,retry_window_expired,worker_panic,invalid_command,invalid_input,encode_failed,permission_denied,file_version_unavailable,atomic_install_unavailable,source_path_unavailable,reason_unknown"`
	DeliveryHTTPStatus *int                `json:"delivery_http_status,omitempty" minimum:"100" maximum:"599"`
	DeliveryDiagnostic *DeliveryDiagnostic `json:"delivery_diagnostic,omitempty"`
}

func operationsPipelineStageRetry(retry *persistence.ScanPipelineRetrySummary) *OperationsPipelineStageRetry {
	if retry == nil || retry.JobID <= 0 || retry.ScheduledAt.IsZero() || retry.Kind == "" {
		return nil
	}
	var operationID *uuid.UUID
	if retry.OperationID != uuid.Nil {
		operationID = &retry.OperationID
	}
	reason := retry.Reason
	if !deliverydiagnostic.KnownReason(reason) {
		reason = deliverydiagnostic.ReasonUnknown
	}
	return &OperationsPipelineStageRetry{
		Positions: retry.Positions, Partial: retry.Partial, ScheduledAt: retry.ScheduledAt,
		RiverJobID: strconv.FormatInt(retry.JobID, 10), OperationID: operationID,
		JobKind: retry.Kind, RiverAttempt: retry.RiverAttempt, DeliveryReason: reason,
		DeliveryHTTPStatus: retry.HTTPStatus,
		DeliveryDiagnostic: deliveryDiagnosticResponse(retry.DeliveryDiagnostic),
	}
}

type OperationsPipelineArtworkFailure struct {
	Reason    string    `json:"reason" enum:"automatic_album_cover_unavailable"`
	ReleaseID uuid.UUID `json:"release_id"`
}

type OperationsPipelineLyricsFailure struct {
	Reason    string    `json:"reason" enum:"automatic_album_lyrics_unavailable"`
	ReleaseID uuid.UUID `json:"release_id"`
}

type OperationsPipelineManualFailure struct {
	Reason     string    `json:"reason" enum:"automatic_album_manual_source_required,automatic_album_manual_lyrics_required"`
	ReleaseID  uuid.UUID `json:"release_id"`
	PositionID uuid.UUID `json:"position_id"`
}

type OperationsPipelineRun struct {
	ScanID                uuid.UUID                 `json:"scan_id"`
	Attempt               int                       `json:"attempt"`
	Target                string                    `json:"target,omitempty"`
	FinishedAt            *time.Time                `json:"finished_at,omitempty" doc:"Legacy settlement timestamp. Use automatic_completed_at for confirmed automatic completion."`
	AutomaticCompletedAt  *time.Time                `json:"automatic_completed_at,omitempty" doc:"When automatic work for this attempt was confirmed settled, regardless of terminal errors or unresolved manual actions. Does not indicate success or new output."`
	LastOutputGeneratedAt *time.Time                `json:"last_output_generated_at,omitempty" doc:"Latest confirmed new output generation attributed to this attempt. Reuse does not count; omitted when there is no confirming receipt."`
	Stages                []OperationsPipelineStage `json:"stages"`
}

type OperationInput struct {
	ID uuid.UUID `path:"operation_id"`
}

type OperationOutput struct {
	Body OperationResponse `json:"body"`
}

// OperationAttemptMetadata keeps independent counts separate. A missing
// count is not evidence that no work took place.
type OperationAttemptMetadata struct {
	OperationAttempt      *int                           `json:"operation_attempt,omitempty" minimum:"1" doc:"Durable application operation attempt, not a delivery or upstream request count."`
	RiverAttempt          *int                           `json:"river_attempt,omitempty" minimum:"1" doc:"Confirmed River attempt for the selected delivery, if available."`
	MandatoryArtistSearch *MandatoryArtistSearchProgress `json:"mandatory_artist_search,omitempty" doc:"Durable upstream request budget, only for the mandatory artist search."`
}

type MandatoryArtistSearchProgress struct {
	ReservedAttempts int `json:"reserved_attempts" minimum:"0" doc:"Durably reserved sends, not a count of completed HTTP calls."`
	MaxAttempts      int `json:"max_attempts" minimum:"1" doc:"Maximum upstream request reservations for this search."`
}

func operationAttemptMetadata(applicationAttempt, riverAttempt *int, progress *persistence.MandatoryArtistSearchProgress) OperationAttemptMetadata {
	result := OperationAttemptMetadata{OperationAttempt: applicationAttempt, RiverAttempt: riverAttempt}
	if progress != nil {
		result.MandatoryArtistSearch = &MandatoryArtistSearchProgress{
			ReservedAttempts: progress.ReservedAttempts,
			MaxAttempts:      progress.MaxAttempts,
		}
	}
	return result
}

// ProviderFailureDiagnostic describes the exact failed child behind a matching issue.
type ProviderFailureDiagnostic struct {
	OperationID uuid.UUID `json:"operation_id" doc:"Exact provider operation attributed to the parent failure."`
	RiverJobID  string    `json:"river_job_id,omitempty" pattern:"^[1-9][0-9]{0,18}$" doc:"Exact River job ID for the attributed execution, if confirmed. Encoded as a decimal string to preserve 64-bit precision."`
	OperationAttemptMetadata
	DeliveryReason     *string             `json:"delivery_reason,omitempty" enum:"cancelled,deadline_exceeded,database_error,database_contention,filesystem_error,network_error,provider_cooldown,provider_unavailable,admission_deadline,http_slot_deadline,rate_limit_deadline,http_deadline,http_status,inputs_changed,resource_busy,album_position_busy,publication_staging_quota_locked,publication_staging_capacity_full,publication_staging_writer_busy,dependency_pending,provider_result_missing,provider_result_replaced,invalid_response,empty_response,retry_window_expired,worker_panic,invalid_command,invalid_input,encode_failed,permission_denied,file_version_unavailable,atomic_install_unavailable,source_path_unavailable,reason_unknown"`
	DeliveryHTTPStatus *int                `json:"delivery_http_status,omitempty" minimum:"100" maximum:"599"`
	DeliveryDiagnostic *DeliveryDiagnostic `json:"delivery_diagnostic,omitempty" doc:"Validated detail from the attributed child delivery, if recorded."`
}

func providerFailureDiagnosticResponse(failure *service.OperationProviderFailure) *ProviderFailureDiagnostic {
	if failure == nil {
		return nil
	}
	child := failure.Child
	var operationAttempt *int
	if child.OperationAttempt > 0 {
		operationAttempt = &child.OperationAttempt
	}
	var riverJobID string
	if child.RiverJobID > 0 {
		riverJobID = strconv.FormatInt(child.RiverJobID, 10)
	}
	return &ProviderFailureDiagnostic{
		OperationID:              child.OperationID,
		RiverJobID:               riverJobID,
		OperationAttemptMetadata: operationAttemptMetadata(operationAttempt, child.RiverAttempt, child.MandatoryArtistSearch),
		DeliveryReason:           failure.DeliveryReason,
		DeliveryHTTPStatus:       failure.HTTPStatus,
		DeliveryDiagnostic:       deliveryDiagnosticResponse(failure.Diagnostic),
	}
}

type OperationResponse struct {
	OperationAttemptMetadata
	ID                        uuid.UUID                                         `json:"id"`
	Kind                      string                                            `json:"kind"`
	State                     string                                            `json:"state"`
	Stage                     string                                            `json:"stage"`
	TargetInstallationID      *uuid.UUID                                        `json:"target_installation_id,omitempty"`
	TargetSourceRootID        *uuid.UUID                                        `json:"target_source_root_id,omitempty"`
	TargetSourceLocationID    *uuid.UUID                                        `json:"target_source_location_id,omitempty"`
	TargetIdentity            string                                            `json:"target_identity,omitempty"`
	TargetLabel               string                                            `json:"target_label,omitempty"`
	TargetRef                 *service.OperationTargetRef                       `json:"target_ref,omitempty"`
	MatchingRecheckMember     bool                                              `json:"matching_recheck_member,omitempty"`
	RetryScheduledAt          *time.Time                                        `json:"retry_scheduled_at,omitempty" nullable:"true" doc:"Scheduled retry time of the current delivery, if retryable. Only populated by the current list; does not change operation state or guarantee when work will resume."`
	DeliveryReason            *string                                           `json:"delivery_reason,omitempty" enum:"cancelled,deadline_exceeded,database_error,database_contention,filesystem_error,network_error,provider_cooldown,provider_unavailable,admission_deadline,http_slot_deadline,rate_limit_deadline,http_deadline,http_status,inputs_changed,resource_busy,album_position_busy,publication_staging_quota_locked,publication_staging_capacity_full,publication_staging_writer_busy,dependency_pending,provider_result_missing,provider_result_replaced,invalid_response,empty_response,retry_window_expired,worker_panic,invalid_command,invalid_input,encode_failed,permission_denied,file_version_unavailable,atomic_install_unavailable,source_path_unavailable,reason_unknown" doc:"Safe reason of the current delivery's retry or terminal failure. Only populated by the current list; does not change operation state or authorize a retry."`
	DeliveryHTTPStatus        *int                                              `json:"delivery_http_status,omitempty" minimum:"100" maximum:"599" doc:"HTTP status of the current delivery's recorded HTTP failure, if known. Only populated by the current list."`
	DeliveryDiagnostic        *DeliveryDiagnostic                               `json:"delivery_diagnostic,omitempty" doc:"Validated detail for the current delivery, if recorded. Only populated by the current list."`
	DisplayState              string                                            `json:"display_state,omitempty" enum:"failed,running,queued,waiting_retry,waiting_dependency,unconfirmed" doc:"Current list presentation and filter state, not the durable operation state."`
	BytesCompleted            int64                                             `json:"bytes_completed"`
	BytesTotal                *int64                                            `json:"bytes_total,omitempty"`
	SafeError                 *string                                           `json:"safe_error,omitempty"`
	ProviderFailure           *string                                           `json:"provider_failure,omitempty" doc:"Safe reason of an attributed provider failure, shown under the matching issue rather than as another issue."`
	ProviderFailureDiagnostic *ProviderFailureDiagnostic                        `json:"provider_failure_diagnostic,omitempty" doc:"Validated attribution to a provider child, separate from the operation's own delivery diagnostic. Only populated by the current list."`
	CreatedAt                 time.Time                                         `json:"created_at"`
	StartedAt                 *time.Time                                        `json:"started_at,omitempty"`
	FinishedAt                *time.Time                                        `json:"finished_at,omitempty"`
	UpdatedAt                 time.Time                                         `json:"updated_at"`
	CleanupResults            []service.SourceAnalysisArtifactCleanupItemResult `json:"cleanup_results,omitempty"`
}

// operationReadAdmission bounds both active reads and requests waiting for one.
// Each admitted request still performs its own read, including after an SSE wake.
type operationReadAdmission struct {
	active chan struct{}
	slots  chan struct{}
}

func newOperationReadAdmission(active int) *operationReadAdmission {
	return &operationReadAdmission{
		active: make(chan struct{}, active),
		slots:  make(chan struct{}, active+2),
	}
}

func (a *operationReadAdmission) middleware(api huma.API) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		ctx.SetHeader("Cache-Control", "no-store")
		requestContext := ctx.Context()
		if requestContext.Err() != nil {
			return
		}
		select {
		case a.slots <- struct{}{}:
			defer func() { <-a.slots }()
		default:
			ctx.SetHeader("Retry-After", "1")
			_ = huma.WriteErr(api, ctx, http.StatusServiceUnavailable, "operation read is busy")
			return
		}

		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case a.active <- struct{}{}:
			defer func() { <-a.active }()
			if requestContext.Err() == nil {
				next(ctx)
			}
		case <-requestContext.Done():
			return
		case <-timer.C:
			if requestContext.Err() == nil {
				ctx.SetHeader("Retry-After", "1")
				_ = huma.WriteErr(api, ctx, http.StatusServiceUnavailable, "operation read is busy")
			}
		}
	}
}

func registerOperations(api huma.API, operations *service.Operations, pipeline *service.OperationsPipeline, setup *service.SetupService, cleanup *service.SourceAnalysisArtifactCleanup, libraryDeletion LibraryDeletionAPI) {
	currentAdmission := newOperationReadAdmission(2)
	pipelineAdmission := newOperationReadAdmission(1)
	huma.Register(api, huma.Operation{
		OperationID: "list-operations", Method: http.MethodGet, Path: "/operations",
		Summary: "List current operation snapshots", Tags: []string{"Operations"},
	}, func(ctx context.Context, input *OperationsInput) (*OperationsOutput, error) {
		if operations == nil {
			return nil, huma.Error503ServiceUnavailable("operation service is unavailable")
		}
		if input.ActiveSourceScans {
			snapshots, err := operations.ListActiveSourceScanSnapshots(ctx)
			if err != nil {
				return nil, huma.Error500InternalServerError("failed to list active source scans")
			}
			return &OperationsOutput{Body: OperationsBody{Operations: operationResponses(snapshots)}}, nil
		}
		if input.ToolDiscovery != "" {
			snapshots, err := operations.ListToolDiscoverySnapshots(ctx, input.ToolDiscovery == "install_and_move", input.State)
			if err != nil {
				return nil, huma.Error500InternalServerError("failed to list tool operations")
			}
			return &OperationsOutput{Body: OperationsBody{Operations: operationResponses(snapshots)}}, nil
		}
		states := []string(nil)
		if input.State != "" {
			states = append(states, input.State)
		}
		snapshots, err := operations.ListSnapshots(ctx, states...)
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to list operations")
		}
		return &OperationsOutput{Body: OperationsBody{Operations: operationResponses(snapshots)}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "list-current-operations", Method: http.MethodGet, Path: "/operations/current",
		Summary: "List current operation snapshots with attention filter", Tags: []string{"Operations"},
		Errors: []int{http.StatusServiceUnavailable}, Middlewares: huma.Middlewares{currentAdmission.middleware(api)},
	}, func(ctx context.Context, input *CurrentOperationsInput) (*CurrentOperationsOutput, error) {
		if operations == nil {
			return nil, huma.Error503ServiceUnavailable("operation service is unavailable")
		}
		snapshots, total, issueCount, err := operations.ListCurrentSnapshots(ctx, service.CurrentOperationsQuery{
			Status: input.Status, Kind: input.Kind, Query: input.Query,
			Sort: input.Sort, Direction: input.Direction, Locale: input.Locale,
			Offset: input.Offset,
		})
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to list current operations")
		}
		result := make([]OperationResponse, 0, len(snapshots))
		for _, snapshot := range snapshots {
			result = append(result, operationResponse(snapshot))
		}
		return &CurrentOperationsOutput{
			CacheControl: "no-store",
			Body:         CurrentOperationsBody{Operations: result, Total: total, IssueCount: issueCount},
		}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "getOperationsPipeline", Method: http.MethodGet, Path: "/operations/pipeline",
		Summary: "Get the read-only background pipeline snapshot", Tags: []string{"Operations"},
		Errors: []int{http.StatusServiceUnavailable}, Middlewares: huma.Middlewares{pipelineAdmission.middleware(api)},
	}, func(ctx context.Context, _ *OperationsPipelineInput) (*OperationsPipelineOutput, error) {
		if pipeline == nil {
			return nil, huma.Error503ServiceUnavailable("operations pipeline is unavailable")
		}
		snapshot, err := pipeline.Read(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to read the operations pipeline")
		}
		pools := make([]OperationsPipelinePool, 0, len(snapshot.Pools))
		for _, pool := range snapshot.Pools {
			running := make([]OperationsPipelineRunning, 0, len(pool.Running))
			for _, job := range pool.Running {
				running = append(running, OperationsPipelineRunning{
					Kind: job.Kind, OperationID: job.OperationID, ProviderState: job.ProviderState, ExecutionStage: job.ExecutionStage,
				})
			}
			pools = append(pools, OperationsPipelinePool{
				Name: pool.Name, Busy: pool.Busy, Limit: pool.Limit, Ready: pool.Ready, Running: running,
			})
		}
		runs := make([]OperationsPipelineRun, 0, len(snapshot.Runs))
		for _, run := range snapshot.Runs {
			stages := make([]OperationsPipelineStage, 0, len(run.Stages))
			for _, stage := range run.Stages {
				failures := make([]OperationsPipelineArtworkFailure, 0, len(stage.ArtworkFailures))
				for _, failure := range stage.ArtworkFailures {
					failures = append(failures, OperationsPipelineArtworkFailure{
						Reason: string(failure.Reason), ReleaseID: failure.ReleaseID,
					})
				}
				currentFailures := make([]OperationsPipelineArtworkFailure, 0, len(stage.CurrentArtworkFailures))
				for _, failure := range stage.CurrentArtworkFailures {
					currentFailures = append(currentFailures, OperationsPipelineArtworkFailure{
						Reason: string(failure.Reason), ReleaseID: failure.ReleaseID,
					})
				}
				lyricsFailures := make([]OperationsPipelineLyricsFailure, 0, len(stage.LyricsFailures))
				for _, failure := range stage.LyricsFailures {
					lyricsFailures = append(lyricsFailures, OperationsPipelineLyricsFailure{
						Reason: string(failure.Reason), ReleaseID: failure.ReleaseID,
					})
				}
				manualFailures := make([]OperationsPipelineManualFailure, 0, len(stage.ManualFailures))
				for _, failure := range stage.ManualFailures {
					manualFailures = append(manualFailures, OperationsPipelineManualFailure{
						Reason: string(failure.Reason), ReleaseID: failure.ReleaseID, PositionID: failure.PositionID,
					})
				}
				var workload *OperationsPipelineStageWorkload
				if measured := stage.Workload; measured != nil {
					workload = &OperationsPipelineStageWorkload{
						Active: measured.Active, Ready: measured.Ready, WaitingDependency: measured.WaitingDependency,
						Delayed: measured.Delayed, Blocked: measured.Blocked, Failed: measured.Failed, Partial: measured.Partial,
					}
				}
				stages = append(stages, OperationsPipelineStage{
					Name: stage.Name, Pending: stage.Pending, Errors: stage.Errors, CurrentErrors: stage.CurrentErrors,
					Manual: stage.Manual, CurrentManual: stage.CurrentManual,
					Workload: workload, Retry: operationsPipelineStageRetry(stage.Retry),
					ArtworkFailures: failures, ArtworkFailuresTruncated: stage.ArtworkFailuresTruncated,
					CurrentArtworkFailures: currentFailures, CurrentArtworkFailuresTruncated: stage.CurrentArtworkFailuresTruncated,
					LyricsFailures: lyricsFailures, LyricsFailuresTruncated: stage.LyricsFailuresTruncated,
					ManualFailures: manualFailures, ManualFailuresTruncated: stage.ManualFailuresTruncated,
				})
			}
			runs = append(runs, OperationsPipelineRun{
				ScanID: run.ScanID, Attempt: run.Attempt, Target: run.Target,
				FinishedAt: run.FinishedAt, AutomaticCompletedAt: run.AutomaticCompletedAt,
				LastOutputGeneratedAt: run.LastOutputGeneratedAt, Stages: stages,
			})
		}
		retries := make([]OperationsPipelineScheduledRetry, 0, len(snapshot.ScheduledRetries))
		for _, job := range snapshot.ScheduledRetries {
			if job.RetryScheduledAt != nil {
				retries = append(retries, OperationsPipelineScheduledRetry{operationsPipelineDelivery(job), *job.RetryScheduledAt})
			}
		}
		failures := make([]OperationsPipelineDeliveryFailure, 0, len(snapshot.RecentDeliveryFailures))
		for _, job := range snapshot.RecentDeliveryFailures {
			if job.FinishedAt != nil {
				failures = append(failures, OperationsPipelineDeliveryFailure{operationsPipelineDelivery(job), *job.FinishedAt})
			}
		}
		return &OperationsPipelineOutput{
			CacheControl: "no-store",
			Body: OperationsPipelineBody{
				Pools: pools,
				Subprocesses: OperationsPipelineSubprocesses{
					Busy: snapshot.Subprocesses.Busy, Limit: snapshot.Subprocesses.Limit,
				},
				Runs: runs, AutomaticPublicationOutcomes: snapshot.AutomaticPublicationOutcomes,
				ScheduledRetries: retries, RecentDeliveryFailures: failures,
			},
		}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-operation", Method: http.MethodGet, Path: "/operations/{operation_id}",
		Summary: "Get an operation snapshot", Tags: []string{"Operations"},
	}, func(ctx context.Context, input *OperationInput) (*OperationOutput, error) {
		if operations == nil {
			return nil, huma.Error503ServiceUnavailable("operation service is unavailable")
		}
		detail, err := operations.Detail(ctx, input.ID)
		if err != nil {
			return nil, huma.Error404NotFound("operation not found")
		}
		output := operationOutput(detail.Snapshot)
		if detail.Snapshot.Kind == service.SourceAnalysisArtifactCleanupOperationKind && cleanup != nil {
			output.Body.CleanupResults = detail.CleanupResults
		}
		return output, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "retry-operation", Method: http.MethodPost, Path: "/operations/{operation_id}/retry",
		Summary: "Retry a failed operation", Tags: []string{"Operations"},
	}, func(ctx context.Context, input *OperationInput) (*OperationOutput, error) {
		if operations == nil {
			return nil, huma.Error503ServiceUnavailable("operation service is unavailable")
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		if snapshot, err := operations.Snapshot(ctx, input.ID); err == nil && snapshot.Kind == service.LibraryDeletionOperationKind {
			if libraryDeletion == nil {
				return nil, huma.Error503ServiceUnavailable("library deletion retry is unavailable")
			}
			retriedID, err := libraryDeletion.Retry(ctx, input.ID)
			if err != nil {
				return nil, libraryDeletionRetryError(err)
			}
			retried, err := operations.Snapshot(ctx, retriedID)
			if err != nil {
				return nil, huma.Error500InternalServerError("failed to read retried deletion operation")
			}
			return operationOutput(retried), nil
		}
		retried, err := operations.Retry(ctx, input.ID)
		if err != nil {
			if errors.Is(err, persistence.ErrMandatoryArtistSearchParentRetry) {
				return nil, huma.Error409Conflict("Retry the parent matching evaluation instead of its required artist search.")
			}
			return nil, huma.Error409Conflict("operation could not be retried")
		}
		snapshot, err := operations.Snapshot(ctx, retried.ID)
		if err != nil {
			return nil, huma.Error500InternalServerError("failed to read retried operation")
		}
		return operationOutput(snapshot), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "dismiss-operation", Method: http.MethodDelete, Path: "/operations/{operation_id}",
		Summary: "Dismiss a failed operation", Tags: []string{"Operations"},
	}, func(ctx context.Context, input *OperationInput) (*struct{}, error) {
		if operations == nil {
			return nil, huma.Error503ServiceUnavailable("operation service is unavailable")
		}
		if err := requireSupportedPlatform(setup); err != nil {
			return nil, err
		}
		if err := operations.Dismiss(ctx, input.ID); err != nil {
			return nil, huma.Error409Conflict("only a failed operation can be dismissed")
		}
		return nil, nil
	})
}

func operationResponses(snapshots []service.OperationSnapshot) []OperationResponse {
	result := make([]OperationResponse, 0, len(snapshots))
	for _, snapshot := range snapshots {
		result = append(result, operationResponse(snapshot))
	}
	return result
}

func operationResponse(snapshot service.OperationSnapshot) OperationResponse {
	return OperationResponse{
		ID: snapshot.ID, Kind: snapshot.Kind, State: snapshot.State, Stage: snapshot.Stage,
		TargetInstallationID: snapshot.TargetInstallationID, TargetSourceRootID: snapshot.TargetSourceRootID,
		TargetSourceLocationID: snapshot.TargetSourceLocationID,
		TargetIdentity:         snapshot.TargetIdentity,
		TargetLabel:            snapshot.TargetLabel,
		TargetRef:              snapshot.TargetRef,
		MatchingRecheckMember:  snapshot.MatchingRecheckMember,
		RetryScheduledAt:       snapshot.RetryScheduledAt,
		DeliveryReason:         snapshot.DeliveryReason,
		DeliveryHTTPStatus:     snapshot.DeliveryHTTPStatus,
		DeliveryDiagnostic:     deliveryDiagnosticResponse(snapshot.DeliveryDiagnostic),
		DisplayState:           snapshot.DisplayState,
		BytesCompleted:         snapshot.BytesCompleted, BytesTotal: snapshot.BytesTotal,
		SafeError: snapshot.SafeError, CreatedAt: snapshot.CreatedAt,
		StartedAt: snapshot.StartedAt, FinishedAt: snapshot.FinishedAt, UpdatedAt: snapshot.UpdatedAt,

		OperationAttemptMetadata:  operationAttemptMetadata(snapshot.OperationAttempt, snapshot.RiverAttempt, snapshot.MandatoryArtistSearch),
		ProviderFailure:           snapshot.ProviderFailure,
		ProviderFailureDiagnostic: providerFailureDiagnosticResponse(snapshot.ProviderFailureDiagnostic),
	}
}

func operationOutput(snapshot service.OperationSnapshot) *OperationOutput {
	return &OperationOutput{Body: operationResponse(snapshot)}
}
