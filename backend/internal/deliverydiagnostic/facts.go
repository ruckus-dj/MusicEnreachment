package deliverydiagnostic

import (
	"errors"
	"syscall"
)

type Action string
type Stage string
type Role string
type Impact string
type RetryCondition string
type NextStep string

const (
	ActionCreateStagingDirectory Action = "create_staging_directory"
	ActionCreateWriterMarker     Action = "create_writer_marker"
	ActionInitializeWriterMarker Action = "initialize_writer_marker"
	ActionAcquireWriterMarker    Action = "acquire_writer_marker"
	ActionCloseStaging           Action = "close_staging"
	ActionRemoveStaging          Action = "remove_staging"
	ActionCloseWriterMarker      Action = "close_writer_marker"
	ActionRemoveSourceFile       Action = "remove_source_file"
	ActionReadCoverBody          Action = "read_cover_body"
	ActionWriteCoverBody         Action = "write_cover_body"
	ActionAnalyzeSource          Action = "analyze_source"
	ActionPrepareFile            Action = "prepare_file"
	ActionInstallFile            Action = "install_file"
	ActionCleanup                Action = "cleanup"
	ActionReleaseClaim           Action = "release_claim"
	ActionProviderRequest        Action = "provider_request"
	ActionDecodeResponse         Action = "decode_response"
	ActionReadResponseBody       Action = "read_response_body"
	ActionPersistResult          Action = "persist_result"
	ActionAcquirePosition        Action = "acquire_position"
	ActionReconcileMatching      Action = "reconcile_matching"
	ActionInstallTool            Action = "install_tool"
	ActionMoveTools              Action = "move_tools"

	RoleSource             Role = "source"
	RolePublicationStaging Role = "publication_staging"
	RoleWriterMarker       Role = "writer_marker"
	RoleCoverOriginal      Role = "cover_original"
	RoleSourceFile         Role = "source_file"
	RoleStagedOutput       Role = "staged_output"
	RoleInstalledOutput    Role = "installed_output"
	RoleProviderResponse   Role = "provider_response"
	RoleProviderCache      Role = "provider_cache"
	RoleAlbumPosition      Role = "album_position"
	RoleReconciliation     Role = "reconciliation"
	RoleAnalysisArtifact   Role = "analysis_artifact"
	RoleTool               Role = "tool"

	ImpactFailed    Impact = "failed"
	ImpactWaiting   Impact = "waiting"
	ImpactDeferred  Impact = "deferred"
	ImpactCancelled Impact = "cancelled"
	ImpactFallback  Impact = "fallback"

	RetryResourceAvailable RetryCondition = "resource_available"
	RetryDependencyReady   RetryCondition = "dependency_ready"
	RetryProviderAvailable RetryCondition = "provider_available"
	RetryInputsRefreshed   RetryCondition = "inputs_refreshed"
	RetryNotApplicable     RetryCondition = "not_applicable"

	NextWait             NextStep = "wait"
	NextInspectLogs      NextStep = "inspect_logs"
	NextCheckInputs      NextStep = "check_inputs"
	NextCheckPermissions NextStep = "check_permissions"
	NextUseFallback      NextStep = "use_fallback"

	StageReadingState       Stage = "reading_state"
	StageScanningSource     Stage = "scanning_source"
	StageAnalyzingSource    Stage = "analyzing_source"
	StagePreparingFile      Stage = "preparing_file"
	StageInstallingFile     Stage = "installing_file"
	StageCleaningUp         Stage = "cleaning_up"
	StageInstallingTool     Stage = "installing_tool"
	StageMovingTools        Stage = "moving_tools"
	StageMatching           Stage = "matching"
	StageDispatching        Stage = "dispatching"
	StagePreparingAssets    Stage = "preparing_assets"
	StageReadingCache       Stage = "reading_cache"
	StageWaitingHTTPSlot    Stage = "waiting_http_slot"
	StageWaitingRateLimit   Stage = "waiting_rate_limit"
	StageHTTPRequest        Stage = "http_request"
	StageProcessingResponse Stage = "processing_response"
	StageSavingResult       Stage = "saving_result"
	StageDeferredRetry      Stage = "deferred_retry"

	ReasonPermissionDenied       = "permission_denied"
	ReasonFileWitnessUnavailable = "file_witness_unavailable"
)

// Facts is a bounded diagnostic for one failure or wait. Role identifies the
// kind of object, never its path, URL, command, or contents.
type Facts struct {
	Reason         string         `json:"delivery_reason"`
	Action         Action         `json:"delivery_action,omitempty"`
	Stage          Stage          `json:"delivery_stage,omitempty"`
	Role           Role           `json:"delivery_role,omitempty"`
	HTTPStatus     int            `json:"delivery_http_status,omitempty"`
	DatabaseAction DatabaseAction `json:"delivery_database_action,omitempty"`
	SQLState       string         `json:"delivery_sqlstate,omitempty"`
	OSCode         int            `json:"delivery_os_code,omitempty"`
	Impact         Impact         `json:"delivery_impact,omitempty"`
	RetryCondition RetryCondition `json:"delivery_retry_condition,omitempty"`
	NextStep       NextStep       `json:"delivery_next_step,omitempty"`
	Cleanup        *Facts         `json:"delivery_cleanup,omitempty"`
}

// Safe validates each fact independently. Unknown labels never erase known
// facts, and at most one explicitly secondary cleanup failure is retained.
func (facts Facts) Safe() Facts {
	cleanup := facts.Cleanup
	facts = facts.safeCause()
	if cleanup != nil {
		safe := cleanup.safeCause()
		if safe != (Facts{}) {
			if safe.Reason == "" {
				safe.Reason = "reason_unknown"
			}
			facts.Cleanup = &safe
		}
	}
	return facts
}

func (facts Facts) safeCause() Facts {
	facts.Cleanup = nil
	if facts.Reason != "" && !KnownReason(facts.Reason) {
		facts.Reason = "reason_unknown"
	}
	switch facts.Action {
	case ActionCreateStagingDirectory, ActionCreateWriterMarker, ActionInitializeWriterMarker,
		ActionAcquireWriterMarker, ActionCloseStaging, ActionRemoveStaging, ActionCloseWriterMarker,
		ActionRemoveSourceFile, ActionReadCoverBody, ActionWriteCoverBody,
		ActionAnalyzeSource, ActionPrepareFile, ActionInstallFile, ActionCleanup,
		ActionReleaseClaim, ActionProviderRequest, ActionDecodeResponse, ActionReadResponseBody, ActionPersistResult,
		ActionAcquirePosition, ActionReconcileMatching, ActionInstallTool, ActionMoveTools:
	default:
		facts.Action = ""
	}
	switch facts.Stage {
	case StageReadingState, StageScanningSource, StageAnalyzingSource, StagePreparingFile, StageInstallingFile,
		StageCleaningUp, StageInstallingTool, StageMovingTools, StageMatching, StageDispatching, StagePreparingAssets,
		StageReadingCache, StageWaitingHTTPSlot, StageWaitingRateLimit, StageHTTPRequest, StageProcessingResponse,
		StageSavingResult, StageDeferredRetry:
	default:
		facts.Stage = ""
	}
	switch facts.Role {
	case RoleSource, RolePublicationStaging, RoleWriterMarker, RoleCoverOriginal, RoleSourceFile, RoleStagedOutput, RoleInstalledOutput, RoleProviderResponse,
		RoleProviderCache, RoleAlbumPosition, RoleReconciliation, RoleAnalysisArtifact, RoleTool:
	default:
		facts.Role = ""
	}
	facts.HTTPStatus = safeCode(facts.HTTPStatus, 100, 599)
	facts.OSCode = safeCode(facts.OSCode, 1, 4095)
	facts.SQLState = SafeSQLState(facts.SQLState)
	facts.DatabaseAction = facts.DatabaseAction.safe()
	switch facts.Impact {
	case ImpactFailed, ImpactWaiting, ImpactDeferred, ImpactCancelled, ImpactFallback:
	default:
		facts.Impact = ""
	}
	switch facts.RetryCondition {
	case RetryResourceAvailable, RetryDependencyReady, RetryProviderAvailable, RetryInputsRefreshed, RetryNotApplicable:
	default:
		facts.RetryCondition = ""
	}
	switch facts.NextStep {
	case NextWait, NextInspectLogs, NextCheckInputs, NextCheckPermissions, NextUseFallback:
	default:
		facts.NextStep = ""
	}
	return facts
}

func safeCode(code, minCode, maxCode int) int {
	if code < minCode || code > maxCode {
		return 0
	}
	return code
}

// SafeSQLState accepts only the fixed five-character SQLSTATE format.
func SafeSQLState(code string) string {
	if len(code) != 5 {
		return ""
	}
	for _, c := range code {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
			return ""
		}
	}
	return code
}

// OSCodeOf extracts a bounded numeric errno, without platform error messages.
func OSCodeOf(err error) int {
	var errno syscall.Errno
	if errors.As(err, &errno) && errno <= 4095 {
		return int(errno)
	}
	return 0
}

type diagnosedError struct {
	error
	facts Facts
}

func (err diagnosedError) Unwrap() error { return err.error }

// WithFacts attaches facts at the failure site without changing error text or
// unwrapping. An absent reason leaves reason classification to the boundary.
func WithFacts(err error, facts Facts) error {
	if err == nil {
		return nil
	}
	return diagnosedError{error: err, facts: facts.safeCause()}
}

// FactsOf extracts explicit annotations, not arbitrary fields of an error.
// Inner annotations win; an outer annotation can add missing context.
func FactsOf(err error) Facts {
	err, _ = SplitCleanup(err)
	var marker diagnosedError
	if !errors.As(err, &marker) {
		return Facts{}
	}
	inner := FactsOf(marker.error)
	inner.FillMissing(marker.facts)
	return inner
}

// FillMissing adds context without overwriting already confirmed facts.
func (facts *Facts) FillMissing(other Facts) {
	if facts.Reason == "" {
		facts.Reason = other.Reason
	}
	if facts.Stage == "" {
		facts.Stage = other.Stage
	}
	if facts.Action == "" {
		facts.Action = other.Action
	}
	if facts.Role == "" {
		facts.Role = other.Role
	}
	if facts.HTTPStatus == 0 {
		facts.HTTPStatus = other.HTTPStatus
	}
	if facts.DatabaseAction == "" {
		facts.DatabaseAction = other.DatabaseAction
	}
	if facts.SQLState == "" {
		facts.SQLState = other.SQLState
	}
	if facts.OSCode == 0 {
		facts.OSCode = other.OSCode
	}
	if facts.Impact == "" {
		facts.Impact = other.Impact
	}
	if facts.RetryCondition == "" {
		facts.RetryCondition = other.RetryCondition
	}
	if facts.NextStep == "" {
		facts.NextStep = other.NextStep
	}
}

type cleanupError struct {
	error
	primary error
	cleanup error
}

func (err cleanupError) Unwrap() []error { return []error{err.primary, err.cleanup} }

// WithCleanup keeps both causes visible to the caller's control decisions.
// It identifies cleanup as secondary only for diagnostics. As with errors.Join,
// a single non-nil cause is still wrapped.
func WithCleanup(primary, cleanup error) error {
	joined := errors.Join(primary, cleanup)
	if primary == nil || cleanup == nil {
		return joined
	}
	return cleanupError{error: joined, primary: primary, cleanup: cleanup}
}

// SplitCleanup separates an explicitly marked cleanup failure. Arbitrary
// joined errors are not presumed to have ordered primary/secondary semantics.
func SplitCleanup(err error) (primary, cleanup error) {
	switch typed := err.(type) {
	case cleanupError:
		return typed.primary, typed.cleanup
	case diagnosedError:
		if primary, cleanup := SplitCleanup(typed.error); cleanup != nil {
			return WithFacts(primary, typed.facts), cleanup
		}
	case interface{ Unwrap() error }:
		if primary, cleanup := SplitCleanup(typed.Unwrap()); cleanup != nil {
			return primary, cleanup
		}
	case interface{ Unwrap() []error }:
		if causes := typed.Unwrap(); len(causes) == 1 {
			if primary, cleanup := SplitCleanup(causes[0]); cleanup != nil {
				return primary, cleanup
			}
		}
	}
	return err, nil
}
