package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

const outputResetSafeError = "The output directory was reset before this operation could run."

type OutputResetJournal struct {
	Token              uuid.UUID       `bun:"token"`
	State              string          `bun:"state"`
	OldRoot            string          `bun:"old_root"`
	NewRoot            string          `bun:"new_root"`
	CreatedDirectories []string        `bun:"created_directories,array"`
	DirectoryManifest  json.RawMessage `bun:"directory_manifest,type:jsonb"`
	CleanupOutcomes    json.RawMessage `bun:"cleanup_outcomes,type:jsonb"`
	CreatedAt          time.Time       `bun:"created_at"`
	UpdatedAt          time.Time       `bun:"updated_at"`
}

// OutputResetDirectory is a durable journal record for one exclusive mkdir.
type OutputResetDirectory = appsettings.ResetDirectoryRecord

// OutputResetRequest contains the full transaction callbacks.
type OutputResetRequest struct {
	ExpectedOldRoot            string
	ExpectedToolsRoot          string
	NewRoot                    string
	RuntimeValues              map[string]string
	ExpectedRuntimeSettings    *appsettings.RuntimeSettingsExpected
	RuntimeValuesAfterPrepare  func(context.Context) (map[string]string, error)
	AllowedDirectories         []string
	OutputCaseSensitive        *bool
	OutputUnicodeNormalization *string
	Prepare                    func(context.Context, func(OutputResetDirectory) error) error
	Finish                     func(context.Context, OutputResetJournal) error
}

// OutputSemanticsRefreshRequest updates settings for an already-configured
// output root while holding the same filesystem coordination gates as reset.
type OutputSemanticsRefreshRequest struct {
	ExpectedToolsRoot       string
	ExpectedOutputRoot      string
	RuntimeValues           map[string]string
	ExpectedRuntimeSettings *appsettings.RuntimeSettingsExpected
	Refresh                 func(context.Context) (map[string]string, error)
}

type OutputResetSession struct {
	conn   *sql.Conn
	pinned bun.Conn
}

type outputResetOutcomes struct {
	RemovedCandidateOperationIDs []uuid.UUID     `json:"removed_candidate_operation_ids"`
	PublicationStaging           json.RawMessage `json:"publication_staging,omitempty"`
}

// RunOutputSemanticsRefresh validates the saved roots and browser projection
// before probing the existing output directory, then commits the refreshed
// semantics and any accompanying runtime settings under the same gates.
func (repository *SetupManagerRepository) RunOutputSemanticsRefresh(ctx context.Context, request OutputSemanticsRefreshRequest) error {
	values := cloneSettingValues(request.RuntimeValues)
	if request.Refresh == nil {
		return fmt.Errorf("output semantics refresh callback is required")
	}
	expectedToolsRoot, err := normalizeResetRoot(request.ExpectedToolsRoot)
	if err != nil {
		return fmt.Errorf("normalize expected tools directory: %w", err)
	}
	expectedOutputRoot, err := normalizeResetRoot(request.ExpectedOutputRoot)
	if err != nil || expectedOutputRoot == "" {
		return fmt.Errorf("expected output directory is invalid")
	}
	return WithExclusiveOutputAdmissionSession(ctx, repository.db, func(session *OutputResetSession) error {
		var nativeInstallPending bool
		if err := session.conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM publication_ordinary_install_permit)`).Scan(&nativeInstallPending); err != nil {
			return fmt.Errorf("check ordinary installation before refreshing output semantics: %w", err)
		}
		if nativeInstallPending {
			return ErrOrdinaryPublicationInstallPending
		}
		if err := session.conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM publication_prepared_install_permit)`).Scan(&nativeInstallPending); err != nil {
			return fmt.Errorf("check native installation before refreshing output semantics: %w", err)
		}
		if nativeInstallPending {
			return ErrPreparedPublicationInstallPending
		}
		tx, err := session.conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin output semantics refresh: %w", err)
		}
		toolsMoveLocked := false
		defer func() {
			_ = tx.Rollback()
			if toolsMoveLocked {
				session.unlockToolsMoveGate()
			}
		}()
		if value, ok := values[appsettings.PublicationRemoveSourcesKey]; ok && value == "false" {
			if err := lockPublicationSourceCleanupPolicySQL(ctx, tx, false); err != nil {
				return err
			}
		}
		if err := session.lockToolsMoveGate(ctx); err != nil {
			return err
		}
		toolsMoveLocked = true
		var currentToolsRoot, currentOutputRoot string
		if err := tx.QueryRowContext(ctx, `SELECT
			COALESCE(MAX(setting_value) FILTER (WHERE setting_name = 'tools_directory'), ''),
			COALESCE(MAX(setting_value) FILTER (WHERE setting_name = 'output_directory'), '')
			FROM app_setting WHERE setting_name IN ('tools_directory', 'output_directory')`).
			Scan(&currentToolsRoot, &currentOutputRoot); err != nil {
			return fmt.Errorf("read output roots before semantics refresh: %w", err)
		}
		if currentToolsRoot != expectedToolsRoot {
			return fmt.Errorf("%w: tools directory changed since this draft was opened", appsettings.ErrSettingsConflict)
		}
		if currentOutputRoot != expectedOutputRoot {
			return fmt.Errorf("%w: output directory changed since this draft was opened", appsettings.ErrSettingsConflict)
		}
		if request.ExpectedRuntimeSettings != nil {
			if err := checkRuntimeSettingsExpected(ctx, tx, *request.ExpectedRuntimeSettings); err != nil {
				return err
			}
		}
		refreshed, err := request.Refresh(ctx)
		if err != nil {
			return fmt.Errorf("probe output directory semantics: %w", err)
		}
		for name, value := range refreshed {
			values[name] = value
		}
		if err := updateRuntimeSettingsSQL(ctx, tx, expectedToolsRoot, expectedOutputRoot, request.ExpectedRuntimeSettings, values); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit output semantics refresh: %w", err)
		}
		return nil
	})
}

// RunOutputResetRequest holds the exclusive output admission gate from journal
// creation through preparation, the database reset, and post-commit filesystem
// work. The preparation callback records directories as they are created so
// startup recovery can remove only directories owned by this reset.
func (repository *SetupManagerRepository) RunOutputResetRequest(ctx context.Context, request OutputResetRequest) (uuid.UUID, error) {
	expectedOldRoot, newRoot := request.ExpectedOldRoot, request.NewRoot
	expectedToolsRoot := request.ExpectedToolsRoot
	runtimeValues := cloneSettingValues(request.RuntimeValues)
	if value, ok := runtimeValues["output_directory"]; ok && value != newRoot {
		return uuid.Nil, fmt.Errorf("runtime output directory must match the output reset target")
	}
	if request.OutputCaseSensitive != nil {
		value := strconv.FormatBool(*request.OutputCaseSensitive)
		if existing, ok := runtimeValues["output_case_sensitive"]; ok && existing != value {
			return uuid.Nil, fmt.Errorf("runtime output case sensitivity conflicts with the supplied field")
		}
		runtimeValues["output_case_sensitive"] = value
	}
	if request.OutputUnicodeNormalization != nil {
		if existing, ok := runtimeValues["output_unicode_normalization"]; ok && existing != *request.OutputUnicodeNormalization {
			return uuid.Nil, fmt.Errorf("runtime output Unicode normalization conflicts with the supplied field")
		}
		runtimeValues["output_unicode_normalization"] = *request.OutputUnicodeNormalization
	}
	prepare, finish := request.Prepare, request.Finish
	oldRoot, err := normalizeResetRoot(expectedOldRoot)
	if err != nil {
		return uuid.Nil, fmt.Errorf("normalize old output directory: %w", err)
	}
	newRoot, err = normalizeResetRoot(newRoot)
	if err != nil {
		return uuid.Nil, fmt.Errorf("normalize new output directory: %w", err)
	}
	runtimeValues["output_directory"] = newRoot
	expectedToolsRoot, err = normalizeResetRoot(expectedToolsRoot)
	if err != nil {
		return uuid.Nil, fmt.Errorf("normalize expected tools directory: %w", err)
	}
	if err := validateRuntimeSettingValues(runtimeValues); err != nil {
		return uuid.Nil, err
	}
	if oldRoot == newRoot {
		return uuid.Nil, fmt.Errorf("output reset requires a different output directory")
	}
	if prepare == nil || finish == nil {
		return uuid.Nil, fmt.Errorf("output reset preparation and finish callbacks are required")
	}
	allowedDirectories := make(map[string]struct{}, len(request.AllowedDirectories))
	allowedAncestors := make(map[string]struct{})
	for _, path := range request.AllowedDirectories {
		normalized, err := normalizeResetRoot(path)
		if err != nil || normalized == "" || (path != newRoot && !withinRoot(newRoot, path) && !withinRoot(path, newRoot)) {
			return uuid.Nil, fmt.Errorf("invalid planned output directory")
		}
		allowedDirectories[path] = struct{}{}
		if path != newRoot && withinRoot(path, newRoot) {
			allowedAncestors[path] = struct{}{}
		}
	}
	if len(allowedAncestors) > 64 {
		return uuid.Nil, fmt.Errorf("planned output ancestor chain is oversized")
	}
	for path := filepath.Dir(newRoot); ; path = filepath.Dir(path) {
		if _, ok := allowedAncestors[path]; !ok {
			break
		}
		delete(allowedAncestors, path)
		if path == filepath.Dir(path) {
			break
		}
	}
	if len(allowedAncestors) != 0 {
		return uuid.Nil, fmt.Errorf("planned output ancestors are not a contiguous chain")
	}
	token := uuid.New()
	err = WithExclusiveOutputAdmissionSession(ctx, repository.db, func(session *OutputResetSession) error {
		if err := session.lockToolsMoveGate(ctx); err != nil {
			return err
		}
		defer session.unlockToolsMoveGate()
		if request.ExpectedRuntimeSettings != nil {
			if err := checkRuntimeSettingsExpected(ctx, session.conn, *request.ExpectedRuntimeSettings); err != nil {
				return err
			}
		}
		if err := session.begin(ctx, token, oldRoot, newRoot, expectedToolsRoot, runtimeValues); err != nil {
			return err
		}
		record := func(directory OutputResetDirectory) error {
			if request.AllowedDirectories != nil {
				if _, ok := allowedDirectories[directory.Path]; !ok {
					return fmt.Errorf("output directory is not in the planned creation chain")
				}
			}
			return session.recordOutputResetDirectory(ctx, token, newRoot, allowedDirectories, directory)
		}
		started := time.Now()
		prepareErr := prepare(ctx, record)
		logOutputResetStage(ctx, token, "prepare", started, prepareErr)
		if prepareErr != nil {
			return fmt.Errorf("prepare output reset: %w", prepareErr)
		}
		if request.RuntimeValuesAfterPrepare != nil {
			additionalValues, err := request.RuntimeValuesAfterPrepare(ctx)
			if err != nil {
				return fmt.Errorf("prepare output reset runtime values: %w", err)
			}
			for name, value := range additionalValues {
				runtimeValues[name] = value
			}
			if err := validateRuntimeSettingValues(runtimeValues); err != nil {
				return err
			}
		}
		started = time.Now()
		journal, outcomes, err := session.commitReset(ctx, token, expectedToolsRoot, runtimeValues)
		logOutputResetStage(ctx, token, "commit", started, err)
		if err != nil {
			return err
		}
		journal.CleanupOutcomes, err = json.Marshal(outcomes)
		if err != nil {
			return fmt.Errorf("encode output reset cleanup outcomes: %w", err)
		}
		if err := finish(ctx, journal); err != nil {
			return fmt.Errorf("finish output reset filesystem work: %w", err)
		}
		if err := session.markFinished(ctx, token); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return token, err
	}
	return token, nil
}

func (session *OutputResetSession) lockToolsMoveGate(ctx context.Context) error {
	if _, err := session.conn.ExecContext(ctx, "SELECT pg_advisory_lock($1, $2)", toolsCoordinationNamespace, toolsMoveGateKey); err != nil {
		return fmt.Errorf("acquire tools-root update gate: %w", err)
	}
	return nil
}

func (session *OutputResetSession) unlockToolsMoveGate() {
	var unlocked bool
	_ = session.conn.QueryRowContext(context.Background(), "SELECT pg_advisory_unlock($1, $2)", toolsCoordinationNamespace, toolsMoveGateKey).Scan(&unlocked)
}

// ReadUnresolvedOutputReset returns the durable reset requiring startup recovery.
func (repository *SetupManagerRepository) ReadUnresolvedOutputReset(ctx context.Context) (*OutputResetJournal, error) {
	journal := new(OutputResetJournal)
	err := repository.db.NewRaw(`SELECT token,state,old_root,new_root,created_directories,directory_manifest,cleanup_outcomes,created_at,updated_at
		FROM output_reset_journal WHERE state <> 'finished' ORDER BY created_at LIMIT 1`).Scan(ctx, journal)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read unresolved output reset: %w", err)
	}
	return journal, nil
}

// RecoverOutputReset serializes startup recovery with all output activity and
// keeps the admission gate until the service callback has resolved filesystem
// work recorded in the journal.
func (repository *SetupManagerRepository) RecoverOutputReset(ctx context.Context, recoverFilesystem func(context.Context, OutputResetJournal) error) error {
	if recoverFilesystem == nil {
		return fmt.Errorf("output reset recovery callback is required")
	}
	return WithExclusiveOutputAdmissionSession(ctx, repository.db, func(session *OutputResetSession) error {
		journal, err := session.readUnresolved(ctx)
		if err != nil || journal == nil {
			return err
		}
		started := time.Now()
		stage := "rollback_preparation"
		if journal.State == "committed" {
			stage = "finish_committed"
		}
		if err := recoverFilesystem(ctx, *journal); err != nil {
			logOutputResetStage(ctx, journal.Token, stage, started, err)
			return fmt.Errorf("recover output reset filesystem work: %w", err)
		}
		err = session.markFinished(ctx, journal.Token)
		logOutputResetStage(ctx, journal.Token, stage, started, err)
		return err
	})
}

func logOutputResetStage(ctx context.Context, token uuid.UUID, stage string, started time.Time, err error) {
	level, reason := slog.LevelDebug, "ok"
	if err != nil {
		level, reason = slog.LevelWarn, "stage_failed"
		if errors.Is(err, context.DeadlineExceeded) {
			reason = "deadline_exceeded"
		} else if errors.Is(err, context.Canceled) {
			reason = "cancelled"
		}
	}
	slog.Log(ctx, level, "output reset stage completed", "token", token, "stage", stage,
		"reason", reason, "duration_ms", time.Since(started).Milliseconds())
}

func (session *OutputResetSession) begin(ctx context.Context, token uuid.UUID, oldRoot, newRoot, expectedToolsRoot string, runtimeValues map[string]string) error {
	if err := checkResetAllowed(ctx, session.conn, oldRoot, newRoot, expectedToolsRoot, runtimeValues); err != nil {
		return err
	}
	_, err := session.conn.ExecContext(ctx, `INSERT INTO output_reset_journal(token,state,old_root,new_root)
		VALUES ($1,'preparing',$2,$3)`, token, oldRoot, newRoot)
	if err != nil {
		return fmt.Errorf("write preparing output reset journal: %w", err)
	}
	return nil
}

func checkResetAllowed(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, expectedRoot, newRoot, expectedToolsRoot string, runtimeValues map[string]string) error {
	var outputRoot, toolsRoot string
	err := queryer.QueryRowContext(ctx, `SELECT
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name='output_directory'), ''),
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name='tools_directory'), '')
		FROM app_setting WHERE setting_name IN ('output_directory','tools_directory')`).Scan(&outputRoot, &toolsRoot)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("read current output directory: %w", err)
	}
	canonical, err := canonicalizeOptionalPersistedPath(outputRoot)
	if err != nil {
		return fmt.Errorf("read current output directory: %w", err)
	}
	if canonical != expectedRoot {
		return fmt.Errorf("output directory changed since reset was prepared")
	}
	canonicalTools, err := canonicalizeOptionalPersistedPath(toolsRoot)
	if err != nil {
		return fmt.Errorf("read current tools directory: %w", err)
	}
	if canonicalTools != expectedToolsRoot {
		return fmt.Errorf("tools directory changed since reset was prepared")
	}
	if err := validateOutputResetRoot(ctx, queryer, newRoot, runtimeValues); err != nil {
		return err
	}
	var blocked bool
	err = queryer.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM operation WHERE state='running') OR
		EXISTS (SELECT 1 FROM tools_execution_claim) OR
		EXISTS (SELECT 1 FROM publication_execution_claim) OR
		EXISTS (SELECT 1 FROM publication_prepared_install_permit) OR
		EXISTS (SELECT 1 FROM publication_ordinary_install_permit) OR
		EXISTS (
			SELECT 1 FROM publication_source_hold hold
				JOIN operation operation ON operation.id=hold.operation_id
				LEFT JOIN track_publication_attempt attempt ON attempt.operation_id=operation.id
				LEFT JOIN river_job job ON job.id=operation.river_job_id
				WHERE operation.state <> 'queued' OR attempt.operation_id IS NULL OR attempt.phase <> 'queued'
				OR job.id IS NULL OR job.state NOT IN ('available','pending','retryable','scheduled')
				OR job.attempted_at IS NOT NULL
				OR EXISTS (SELECT 1 FROM publication_execution_claim claim WHERE claim.operation_id=operation.id)
		) OR
		EXISTS (
			SELECT 1 FROM track_publication_attempt attempt
			LEFT JOIN operation operation ON operation.id=attempt.operation_id
			WHERE attempt.phase <> 'queued'
				OR operation.id IS NULL OR operation.state <> 'queued'
		) OR
		EXISTS (
			SELECT 1 FROM source_analysis_artifact_cleanup_item item
			JOIN source_analysis_artifact artifact ON artifact.id=item.artifact_id
			JOIN source_analysis_work work ON work.id=artifact.work_id
			WHERE item.state='claimed'
		) OR
		EXISTS (SELECT 1 FROM source_cleanup_item WHERE state IN ('claimed','recovery_required')) OR
		EXISTS (
			SELECT 1 FROM source_cleanup_owner owner
			WHERE NOT EXISTS (
				SELECT 1 FROM source_cleanup_item item
				JOIN operation operation ON operation.id=item.operation_id
				JOIN river_job job ON job.id=operation.river_job_id
				WHERE item.id=owner.item_id AND item.operation_id=owner.operation_id
					AND item.state='queued' AND operation.kind='cleanup_publication_sources_v1'
					AND operation.state='queued' AND operation.attempt=owner.application_attempt
					AND operation.river_job_id=owner.river_job_id
					AND job.kind='cleanup_publication_sources_v1'
					AND job.args->>'operation_id'=operation.id::text
					AND job.state IN ('available','pending','retryable','scheduled')
					AND job.attempted_at IS NULL AND job.attempt=0
					AND NOT EXISTS (SELECT 1 FROM source_cleanup_item sibling WHERE sibling.operation_id=operation.id AND sibling.state<>'queued')
			)
		) OR
		EXISTS (
			SELECT 1 FROM source_analysis_work_artifact_binding binding
			JOIN source_analysis_work work ON work.id=binding.work_id
			WHERE binding.borrower_operation_id IS NOT NULL
		) OR
		EXISTS (
			SELECT 1 FROM source_analysis_artifact artifact
			JOIN source_analysis_work work ON work.id=artifact.work_id
			JOIN operation operation ON operation.id=artifact.owner_operation_id
			JOIN river_job job ON job.id=operation.river_job_id
			WHERE artifact.state='acquiring' AND operation.state='queued'
			AND job.state IN ('available','pending','running','retryable','scheduled')
		)`).Scan(&blocked)
	if err != nil {
		return fmt.Errorf("check output reset blockers: %w", err)
	}
	if blocked {
		return fmt.Errorf("output directory cannot be reset while operations or filesystem claims are active")
	}
	return nil
}

// validateOutputResetRoot checks the proposed root against every runtime path
// that a reset can invalidate. Queued tools moves are allowed unless their
// source or target roots overlap the proposed output root.
func validateOutputResetRoot(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, newRoot string, runtimeValues map[string]string) error {
	var toolsRoot, workRoot, outputCase string
	if err := queryer.QueryRowContext(ctx, `SELECT
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name='tools_directory'), ''),
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name='work_directory'), ''),
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name='output_case_sensitive'), 'true')
		FROM app_setting WHERE setting_name IN ('tools_directory','work_directory','output_case_sensitive')`).Scan(&toolsRoot, &workRoot, &outputCase); err != nil {
		return fmt.Errorf("read runtime roots for output reset: %w", err)
	}
	caseSensitive := outputCase != "false"
	if candidate, ok := runtimeValues["tools_directory"]; ok {
		toolsRoot = candidate
	}
	if candidate, ok := runtimeValues["work_directory"]; ok {
		workRoot = candidate
	}
	if candidate, ok := runtimeValues["output_case_sensitive"]; ok {
		caseSensitive = candidate != "false"
	}
	if err := validateOutputResetRoots(toolsRoot, workRoot, newRoot, caseSensitive); err != nil {
		return err
	}

	rows, err := queryer.QueryContext(ctx, "SELECT configured_path FROM source_root ORDER BY id")
	if err != nil {
		return fmt.Errorf("read source roots for output reset: %w", err)
	}
	for rows.Next() {
		var sourceRoot string
		if err := rows.Scan(&sourceRoot); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read source root for output reset: %w", err)
		}
		if persistedPathsOverlap(newRoot, sourceRoot, caseSensitive) {
			_ = rows.Close()
			return fmt.Errorf("output directory overlaps with a source directory")
		}
		if workRoot != "" && persistedPathsOverlap(workRoot, sourceRoot, caseSensitive) {
			_ = rows.Close()
			return fmt.Errorf("work directory overlaps with a source root")
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("read source roots for output reset: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("read source roots for output reset: %w", err)
	}
	if candidate, changes := runtimeValues["work_directory"]; changes {
		var currentWork string
		if err := queryer.QueryRowContext(ctx, "SELECT COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='work_directory'), '')").Scan(&currentWork); err != nil {
			return fmt.Errorf("read current work directory for output reset: %w", err)
		}
		if candidate != currentWork {
			var retained bool
			if err := queryer.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM source_analysis_artifact) OR EXISTS(
				SELECT 1 FROM operation WHERE kind='analyze_source' AND state IN ('queued','running'))`).Scan(&retained); err != nil {
				return fmt.Errorf("check staged work directory ownership: %w", err)
			}
			if retained {
				return fmt.Errorf("work directory cannot change while staged copies or operations exist")
			}
		}
	}

	rows, err = queryer.QueryContext(ctx, `SELECT input_snapshot FROM operation
		WHERE kind='move_tools_root' AND state IN ('queued','running') ORDER BY id`)
	if err != nil {
		return fmt.Errorf("read active tools root moves: %w", err)
	}
	for rows.Next() {
		var snapshotJSON []byte
		if err := rows.Scan(&snapshotJSON); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read active tools root move: %w", err)
		}
		var snapshot struct {
			OldRoot string `json:"old_root"`
			NewRoot string `json:"new_root"`
		}
		if err := json.Unmarshal(snapshotJSON, &snapshot); err != nil || snapshot.OldRoot == "" || snapshot.NewRoot == "" {
			_ = rows.Close()
			return fmt.Errorf("active tools root move has an invalid snapshot")
		}
		if persistedPathsOverlap(newRoot, snapshot.OldRoot, caseSensitive) || persistedPathsOverlap(newRoot, snapshot.NewRoot, caseSensitive) {
			_ = rows.Close()
			return fmt.Errorf("output directory overlaps with an active tools root move")
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("read active tools root moves: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("read active tools root moves: %w", err)
	}
	return nil
}

func validateOutputResetRoots(toolsRoot, workRoot, newRoot string, caseSensitive bool) error {
	if err := validateRuntimeRootPair(toolsRoot, newRoot, caseSensitive); err != nil {
		return err
	}
	if workRoot != "" && persistedPathsOverlap(workRoot, toolsRoot, caseSensitive) {
		return fmt.Errorf("work directory overlaps with tools directory")
	}
	if workRoot != "" && persistedPathsOverlap(workRoot, newRoot, caseSensitive) {
		return fmt.Errorf("output directory overlaps with work directory")
	}
	return nil
}

func (session *OutputResetSession) recordOutputResetDirectory(ctx context.Context, token uuid.UUID, newRoot string, allowedDirectories map[string]struct{}, directory OutputResetDirectory) error {
	path, err := normalizeResetRoot(directory.Path)
	if err != nil {
		return fmt.Errorf("output directory record must use a normalized absolute path")
	}
	if path != newRoot && !withinRoot(newRoot, path) {
		if _, planned := allowedDirectories[path]; !planned || !withinRoot(path, newRoot) {
			return fmt.Errorf("output directory record must be a normalized descendant of the new output root or a planned ancestor")
		}
	}
	if directory.Phase != "intent" && directory.Phase != "created" {
		return fmt.Errorf("invalid output directory journal phase")
	}
	encoded, err := json.Marshal(directory)
	if err != nil {
		return fmt.Errorf("encode output directory journal record: %w", err)
	}
	var result sql.Result
	if directory.Phase == "intent" {
		result, err = session.conn.ExecContext(ctx, `UPDATE output_reset_journal
			SET created_directories=array_append(created_directories,$2),directory_manifest=directory_manifest || jsonb_build_array($3::jsonb),updated_at=now()
			WHERE token=$1 AND state='preparing' AND NOT ($2=ANY(created_directories))`, token, path, string(encoded))
	} else {
		result, err = session.conn.ExecContext(ctx, `UPDATE output_reset_journal
			SET directory_manifest=(SELECT jsonb_agg(CASE WHEN item->>'path'=$2 THEN $3::jsonb ELSE item END ORDER BY ord) FROM jsonb_array_elements(directory_manifest) WITH ORDINALITY AS entries(item,ord)),updated_at=now()
			WHERE token=$1 AND state='preparing' AND EXISTS (SELECT 1 FROM jsonb_array_elements(directory_manifest) item WHERE item->>'path'=$2 AND item->>'phase'='intent')`, token, path, string(encoded))
	}
	if err != nil {
		return fmt.Errorf("record output directory: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil || changed != 1 {
		return fmt.Errorf("record output directory: journal is not preparing or intent is missing")
	}
	return nil
}

func (session *OutputResetSession) commitReset(ctx context.Context, token uuid.UUID, expectedToolsRoot string, runtimeValues map[string]string) (OutputResetJournal, outputResetOutcomes, error) {
	var journal OutputResetJournal
	outcomes := outputResetOutcomes{RemovedCandidateOperationIDs: []uuid.UUID{}}
	pinned, err := session.pinned.BeginTx(ctx, nil)
	if err != nil {
		return journal, outcomes, fmt.Errorf("begin output reset transaction: %w", err)
	}
	tx := pinned.Tx
	rollback := func(err error) (OutputResetJournal, outputResetOutcomes, error) {
		_ = tx.Rollback()
		return journal, outcomes, err
	}
	if err := scanJournal(ctx, tx, token, &journal); err != nil {
		return rollback(fmt.Errorf("read preparing output reset journal: %w", err))
	}
	if journal.State != "preparing" {
		return rollback(fmt.Errorf("output reset journal is not preparing"))
	}
	if err := resetDomainState(ctx, pinned, token, journal.OldRoot, journal.NewRoot, expectedToolsRoot, runtimeValues, &outcomes); err != nil {
		return rollback(err)
	}
	encoded, err := json.Marshal(outcomes)
	if err != nil {
		return rollback(fmt.Errorf("encode output reset outcomes: %w", err))
	}
	if _, err := tx.ExecContext(ctx, `UPDATE output_reset_journal SET state='committed',cleanup_outcomes=$2,updated_at=now()
			WHERE token=$1 AND state='preparing'`, token, string(encoded)); err != nil {
		return rollback(fmt.Errorf("commit output reset journal: %w", err))
	}
	if err := tx.Commit(); err != nil {
		return journal, outcomes, fmt.Errorf("commit output reset transaction: %w", err)
	}
	journal.State = "committed"
	journal.CleanupOutcomes = encoded
	return journal, outcomes, nil
}

func resetDomainState(ctx context.Context, pinned bun.Tx, token uuid.UUID, oldRoot, newRoot, expectedToolsRoot string, runtimeValues map[string]string, outcomes *outputResetOutcomes) error {
	tx := pinned.Tx
	// Recheck blockers under the exclusive session gate, before taking domain locks.
	if err := checkResetAllowed(ctx, tx, oldRoot, newRoot, expectedToolsRoot, runtimeValues); err != nil {
		return fmt.Errorf("recheck output reset admission: %w", err)
	}
	if err := validateRuntimeUpdateSQL(ctx, tx, expectedToolsRoot, oldRoot, newRoot, runtimeValues); err != nil {
		return fmt.Errorf("validate output reset runtime settings: %w", err)
	}
	cleanupOwners, err := lockProvenQueuedPublicationSourceCleanup(ctx, tx)
	if err != nil {
		return fmt.Errorf("recheck queued publication source cleanup: %w", err)
	}
	// A publishing Local recheck owns a matching_local_recheck_publication row
	// recording the output_epoch of the publication that replaces its
	// predecessor. The exclusive output gate keeps that membership stable, and
	// the reset gate already refused a live publication operation. Retire
	// exactly the old-epoch memberships before any publication row they
	// reference is removed or the epoch is rotated. The recheck FK cascades the
	// membership, and the existing queued-operation cancellation below fails any
	// unstarted publication, so the deleted recheck cannot be dispatched again.
	// Waiting rechecks, assignments, and files stay untouched.
	var oldOutputEpoch uuid.UUID
	if err := tx.QueryRowContext(ctx, `SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(&oldOutputEpoch); err != nil {
		return fmt.Errorf("read current publication output epoch: %w", err)
	}
	if err := releaseQueuedLocalFirstSelections(ctx, pinned, oldOutputEpoch); err != nil {
		return fmt.Errorf("release untouched Local selections: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `WITH removed AS (
		DELETE FROM matching_local_recheck recheck
		WHERE recheck.state='publishing' AND EXISTS (
			SELECT 1 FROM matching_local_recheck_publication publication
			WHERE publication.recheck_id=recheck.id AND publication.output_epoch=$1
		)`+recordDeletedPipelineRechecksSQL, oldOutputEpoch); err != nil {
		return fmt.Errorf("retire old-epoch publishing matching rechecks: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_reconciliation_request`); err != nil {
		return fmt.Errorf("clear old-epoch publication reconciliation requests: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `WITH
		authorities AS (DELETE FROM position_source_authority RETURNING position_id),
		released AS (DELETE FROM track_publication RETURNING position_id),
		manual AS (INSERT INTO manual_track_revision AS r(track_id)
			SELECT DISTINCT p.track_id FROM release_track p
			WHERE p.id IN (SELECT position_id FROM authorities UNION SELECT position_id FROM released)
			ORDER BY p.track_id
			ON CONFLICT (track_id) DO UPDATE SET revision=r.revision+1),
		advanced AS (`+advanceReleasedOwnersSQL+`),
		releases AS (
			SELECT DISTINCT p.release_id FROM release_track p JOIN released ON released.position_id=p.id
		), events(scope,id) AS (
			SELECT 'library-list',NULL::uuid WHERE EXISTS (SELECT FROM released)
			UNION SELECT 'library-release',release_id FROM releases
			UNION SELECT 'library-artist',artist_id FROM release_artist JOIN releases USING (release_id)
		)
		SELECT pg_notify($1,jsonb_strip_nulls(jsonb_build_object('scope',scope,'id',id))::text) FROM events`, DataChangeChannel); err != nil {
		return fmt.Errorf("clear current track publications: %w", err)
	}
	// These records authorize deletion of old physical outputs. Reset must
	// revoke that authority before releasing the namespace claims it references.
	if _, err := tx.ExecContext(ctx, `UPDATE river_job job SET state='cancelled',finalized_at=now()
		FROM obsolete_publication_output_cleanup cleanup
		JOIN operation operation ON operation.id=cleanup.operation_id
		WHERE job.id=operation.river_job_id
		AND operation.kind='obsolete_publication_output_cleanup_v1'
		AND operation.state IN ('queued','running','failed')
		AND job.state IN ('available','pending','retryable','scheduled','running')`); err != nil {
		return fmt.Errorf("cancel obsolete publication output cleanup deliveries: %w", err)
	}
	if _, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET state='failed',stage='finished',safe_error=$1,finished_at=now(),updated_at=now()
		WHERE kind='obsolete_publication_output_cleanup_v1' AND state IN ('queued','running','failed')
		AND id IN (SELECT operation_id FROM obsolete_publication_output_cleanup)`), outputResetSafeError); err != nil {
		return fmt.Errorf("fail obsolete publication output cleanup operations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM obsolete_publication_output_cleanup`); err != nil {
		return fmt.Errorf("revoke obsolete publication output cleanup authority: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_namespace_reservation`); err != nil {
		return fmt.Errorf("clear publication namespace reservations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_namespace_claim`); err != nil {
		return fmt.Errorf("clear publication namespace claims: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_namespace_parent_revision`); err != nil {
		return fmt.Errorf("clear publication namespace parent revisions: %w", err)
	}
	if len(cleanupOwners) != 0 {
		cancelledJobs := make(map[int64]bool)
		for _, owner := range cleanupOwners {
			if !cancelledJobs[owner.jobID] {
				jobResult, err := tx.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=$1 AND state IN ('available','pending','retryable','scheduled') AND attempted_at IS NULL AND attempt=0`, owner.jobID)
				if err != nil {
					return fmt.Errorf("cancel queued publication source cleanup delivery: %w", err)
				}
				if err := requireRowsAffected(jobResult, 1, "cancel queued publication source cleanup delivery"); err != nil {
					return err
				}
				cancelledJobs[owner.jobID] = true
			}
			ownerResult, err := tx.ExecContext(ctx, `DELETE FROM source_cleanup_owner WHERE item_id=$1`, owner.itemID)
			if err != nil {
				return fmt.Errorf("remove queued publication source cleanup owner: %w", err)
			}
			if err := requireRowsAffected(ownerResult, 1, "remove queued publication source cleanup owner"); err != nil {
				return err
			}
			itemResult, err := tx.ExecContext(ctx, `UPDATE source_cleanup_item SET state='cancelled',source_snapshot=NULL,borrower_revision=NULL,safe_error=$2 WHERE id=$1 AND state='queued'`, owner.itemID, outputResetSafeError)
			if err != nil {
				return fmt.Errorf("cancel queued publication source cleanup item: %w", err)
			}
			if err := requireRowsAffected(itemResult, 1, "cancel queued publication source cleanup item"); err != nil {
				return err
			}
		}
	}
	// Cleanup items without an owner have no delivery that can still remove
	// their source data. Cancel the untouched queue states, but leave every
	// owner-backed item to the proof-and-lock path above.
	if _, err := tx.ExecContext(ctx, `UPDATE source_cleanup_item SET state='cancelled',source_snapshot=NULL,borrower_revision=NULL,safe_error=$1
		WHERE state IN ('queued','retry_pending')
		AND NOT EXISTS (SELECT 1 FROM source_cleanup_owner owner WHERE owner.item_id=source_cleanup_item.id)`, outputResetSafeError); err != nil {
		return fmt.Errorf("cancel ownerless publication source cleanup items: %w", err)
	}
	// Release only holds whose deliveries are still eligible before changing
	// the job state below. The reset admission gate keeps this eligibility
	// stable, while the unattempted-job check prevents releasing a claimed or
	// otherwise progressed publication source.
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_source_hold hold
		USING operation operation, track_publication_attempt attempt, river_job job
		WHERE hold.operation_id=operation.id AND attempt.operation_id=operation.id
			AND job.id=operation.river_job_id AND operation.state='queued'
			AND attempt.phase='queued'
			AND job.state IN ('available','pending','retryable','scheduled') AND job.attempted_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM publication_execution_claim claim WHERE claim.operation_id=operation.id)`+holdReleaseWakeSQL); err != nil {
		return fmt.Errorf("release untouched queued publication source holds: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE river_job job SET state='cancelled',finalized_at=now()
			FROM track_publication_attempt attempt JOIN operation operation ON operation.id=attempt.operation_id
			WHERE operation.river_job_id=job.id AND operation.state='queued'
				AND attempt.phase='queued'
				AND job.state IN ('available','pending','retryable','scheduled')`); err != nil {
		return fmt.Errorf("cancel untouched publication deliveries: %w", err)
	}
	// Reset never removes published output. A prepared workspace with its own
	// registered cleanup evidence keeps that authority when the attempt is
	// removed. Transfer only the remaining private candidates to the reset
	// journal, so the two janitors never own the same path.
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(jsonb_agg(jsonb_build_object(
		'output_path', prepared_candidate->'output_path',
		'directory_name', prepared_candidate->'directory_name',
		'file_name', prepared_candidate->'file_name',
		'mtime', prepared_candidate#>'{result,InstalledOwnership,identity,mtime}',
		'size_bytes', prepared_candidate#>'{result,InstalledOwnership,identity,size_bytes}')), '[]'::jsonb)
		FROM track_publication_attempt attempt WHERE phase='queued' AND prepared_candidate IS NOT NULL
		AND NOT EXISTS (
			SELECT 1 FROM publication_workspace workspace
			WHERE workspace.kind='prepared' AND workspace.operation_id=attempt.operation_id AND workspace.epoch=attempt.epoch
			AND workspace.root_path=attempt.prepared_candidate->>'output_path'
			AND workspace.relative_path='analysis/.publication-staging/' || (attempt.prepared_candidate->>'directory_name')
			AND workspace.directory_created AND workspace.marker_mtime IS NOT NULL
			AND workspace.payload_file_name=attempt.prepared_candidate->>'file_name'
			AND workspace.payload_sha256=attempt.prepared_candidate#>>'{result,InstalledOwnership,identity,sha256}'
		)`).Scan(&outcomes.PublicationStaging); err != nil {
		return fmt.Errorf("record retired publication staging during output reset: %w", err)
	}
	if string(outcomes.PublicationStaging) == "[]" {
		outcomes.PublicationStaging = nil
	}
	if _, err := tx.ExecContext(ctx, `WITH released AS (DELETE FROM track_publication_attempt WHERE phase='queued' RETURNING position_id) `+advanceReleasedOwnersSQL); err != nil {
		return fmt.Errorf("remove untouched publication attempts: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT candidate.operation_id FROM source_scan_candidate candidate
		JOIN operation operation ON operation.id=candidate.operation_id
		WHERE operation.state='queued' ORDER BY candidate.operation_id`)
	if err != nil {
		return fmt.Errorf("list queued scan candidates: %w", err)
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		outcomes.RemovedCandidateOperationIDs = append(outcomes.RemovedCandidateOperationIDs, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE river_job job SET state='cancelled',finalized_at=now()
			FROM operation operation WHERE operation.river_job_id=job.id AND operation.state='queued'
			AND job.state IN ('available','pending','retryable','scheduled') AND job.attempted_at IS NULL`); err != nil {
		return fmt.Errorf("cancel queued application jobs: %w", err)
	}
	if _, err := tx.ExecContext(ctx, artistSearchMutationCTEs(artistSearchWorkChildMutation,
		`UPDATE source_analysis_step SET
			state=CASE WHEN state IN ('pending','queued') THEN 'failed' ELSE state END,
			safe_error=CASE WHEN state IN ('pending','queued') THEN $1 ELSE safe_error END,
			skip_reason=CASE WHEN state IN ('pending','queued') THEN NULL ELSE skip_reason END,
			execution_operation_id=NULL,execution_operation_attempt=NULL,execution_job_id=NULL,updated_at=now()
			WHERE state IN ('pending','queued') OR execution_operation_id IN (SELECT id FROM operation WHERE state='queued')`,
		"work_id,step,state,safe_error")+`
		UPDATE scan_pipeline_analysis link SET outcome='failed',safe_error=cleared.safe_error,settled_at=clock_timestamp()
		FROM artist_search_change cleared
		WHERE link.work_id=cleared.work_id AND link.step=cleared.step AND link.outcome IS NULL AND cleared.state='failed'`, outputResetSafeError); err != nil {
		return fmt.Errorf("clear cancelled source analysis step executions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM operation_source_work_hold WHERE operation_id IN (SELECT id FROM operation WHERE state='queued')`); err != nil {
		return fmt.Errorf("release queued source-work holds: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM operation_tool_read_hold WHERE operation_id IN (SELECT id FROM operation WHERE state='queued')`); err != nil {
		return fmt.Errorf("release queued tool holds: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM source_scan_candidate WHERE operation_id IN (SELECT id FROM operation WHERE state='queued')`); err != nil {
		return fmt.Errorf("remove queued scan candidates: %w", err)
	}
	var retainedOwnership bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM operation op WHERE op.state='queued' AND (
		EXISTS (SELECT 1 FROM operation_source_work_hold hold WHERE hold.operation_id=op.id)
		OR EXISTS (SELECT 1 FROM operation_tool_read_hold hold WHERE hold.operation_id=op.id)
		OR EXISTS (SELECT 1 FROM source_analysis_step step WHERE step.execution_operation_id=op.id)))`).Scan(&retainedOwnership); err != nil {
		return fmt.Errorf("check queued operation holds before output reset: %w", err)
	}
	if retainedOwnership {
		return fmt.Errorf("queued operations retained source or tool ownership during output reset")
	}
	if _, err := tx.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET state='failed',stage='finished',safe_error=$1,
			target_source_root_id=CASE WHEN source_analysis_mode IS NOT NULL THEN NULL ELSE target_source_root_id END,
			target_source_location_id=CASE WHEN source_analysis_mode IS NOT NULL THEN NULL ELSE target_source_location_id END,
			target_work_id=CASE WHEN source_analysis_mode IS NOT NULL THEN NULL ELSE target_work_id END,
			target_step=CASE WHEN source_analysis_mode IS NOT NULL THEN NULL ELSE target_step END,
			tools_read_required=false,rerun_target=CASE WHEN source_analysis_mode IS NOT NULL THEN false ELSE rerun_target END,
			finished_at=now(),updated_at=now()
			WHERE state='queued'`), outputResetSafeError); err != nil {
		return fmt.Errorf("fail queued operations: %w", err)
	}
	// Staged inputs live under work_directory, independently of output reset.
	// Keep their ownership rows and retained bindings so an explicit new analysis
	// can reuse them after queued deliveries have been failed.
	if err := setRuntimeValuesSQL(ctx, tx, runtimeValues); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM publication_source_cleanup_request`); err != nil {
		return fmt.Errorf("discard stale publication source cleanup requests: %w", err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE publication_namespace_state SET output_epoch=$1 WHERE singleton=true
		RETURNING CASE WHEN old.output_epoch IS DISTINCT FROM new.output_epoch
			THEN pg_notify($2,jsonb_build_object('scope','library-list')::text) END`, token, DataChangeChannel)
	if err != nil {
		return fmt.Errorf("rotate publication output epoch: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read publication epoch rotation outcome: %w", err)
	}
	if updated != 1 {
		return errors.New("publication namespace state is missing")
	}
	return nil
}

type resetCleanupOwner struct {
	itemID uuid.UUID
	jobID  int64
}

// lockProvenQueuedPublicationSourceCleanup freezes and proves every owner before
// reset mutates any publication state. The output gate excludes new admissions;
// locking the River rows also excludes a worker claiming a job during Prepare.
func lockProvenQueuedPublicationSourceCleanup(ctx context.Context, tx *sql.Tx) ([]resetCleanupOwner, error) {
	rows, err := tx.QueryContext(ctx, `SELECT owner.item_id, owner.operation_id, owner.river_job_id
		FROM source_cleanup_owner owner ORDER BY owner.operation_id, owner.river_job_id, owner.item_id`)
	if err != nil {
		return nil, err
	}
	type owned struct {
		itemID, operationID uuid.UUID
		jobID               int64
	}
	var owners []owned
	for rows.Next() {
		var owner owned
		if err := rows.Scan(&owner.itemID, &owner.operationID, &owner.jobID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		owners = append(owners, owner)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(owners) == 0 {
		return nil, nil
	}
	// Lock in a stable global order, consuming each result set before continuing.
	for _, owner := range owners {
		if err := lockResetRow(ctx, tx, `SELECT id FROM operation WHERE id=$1 FOR UPDATE`, owner.operationID); err != nil {
			return nil, err
		}
	}
	for _, owner := range owners {
		if err := lockResetRow(ctx, tx, `SELECT id FROM river_job WHERE id=$1 FOR UPDATE`, owner.jobID); err != nil {
			return nil, err
		}
	}
	for _, owner := range owners {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM source_cleanup_item WHERE operation_id=$1 ORDER BY id FOR UPDATE`, owner.operationID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	for _, owner := range owners {
		if err := lockResetRow(ctx, tx, `SELECT item_id FROM source_cleanup_owner WHERE item_id=$1 FOR UPDATE`, owner.itemID); err != nil {
			return nil, err
		}
	}
	var invalid bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM source_cleanup_owner owner
		WHERE NOT EXISTS (
			SELECT 1 FROM source_cleanup_item item JOIN operation operation ON operation.id=item.operation_id
			JOIN river_job job ON job.id=operation.river_job_id
			WHERE item.id=owner.item_id AND item.operation_id=owner.operation_id AND item.state='queued'
			AND operation.kind='cleanup_publication_sources_v1' AND operation.state='queued'
			AND operation.attempt=owner.application_attempt AND operation.river_job_id=owner.river_job_id
			AND job.kind='cleanup_publication_sources_v1' AND job.args->>'operation_id'=operation.id::text
			AND job.state IN ('available','pending','retryable','scheduled') AND job.attempted_at IS NULL AND job.attempt=0
			AND NOT EXISTS (SELECT 1 FROM source_cleanup_item sibling WHERE sibling.operation_id=operation.id AND sibling.state<>'queued')
		)
	)`).Scan(&invalid); err != nil {
		return nil, err
	}
	if invalid {
		return nil, fmt.Errorf("publication source cleanup ownership is not provably unstarted")
	}
	result := make([]resetCleanupOwner, 0, len(owners))
	for _, owner := range owners {
		result = append(result, resetCleanupOwner{itemID: owner.itemID, jobID: owner.jobID})
	}
	return result, nil
}

func lockResetRow(ctx context.Context, tx *sql.Tx, query string, id any) error {
	var ignored any
	if err := tx.QueryRowContext(ctx, query, id).Scan(&ignored); err != nil {
		return err
	}
	return nil
}

func requireRowsAffected(result sql.Result, expected int64, operation string) error {
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read %s count: %w", operation, err)
	}
	if count != expected {
		return fmt.Errorf("%s affected %d rows, expected %d", operation, count, expected)
	}
	return nil
}

func (session *OutputResetSession) readUnresolved(ctx context.Context) (*OutputResetJournal, error) {
	journal := new(OutputResetJournal)
	err := scanUnresolvedJournal(ctx, session.conn, journal)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read unresolved output reset: %w", err)
	}
	return journal, nil
}

func (session *OutputResetSession) markFinished(ctx context.Context, token uuid.UUID) error {
	result, err := session.conn.ExecContext(ctx, `UPDATE output_reset_journal SET state='finished',updated_at=now()
		WHERE token=$1 AND state IN ('preparing','committed')`, token)
	if err != nil {
		return fmt.Errorf("finish output reset journal: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil || changed != 1 {
		return fmt.Errorf("finish output reset journal: unresolved journal not found")
	}
	return nil
}

func scanJournal(ctx context.Context, tx *sql.Tx, token uuid.UUID, journal *OutputResetJournal) error {
	return tx.QueryRowContext(ctx, `SELECT token,state,old_root,new_root,created_directories,directory_manifest,cleanup_outcomes,created_at,updated_at
		FROM output_reset_journal WHERE token=$1 FOR UPDATE`, token).Scan(&journal.Token, &journal.State, &journal.OldRoot, &journal.NewRoot, pgdialect.Array(&journal.CreatedDirectories), &journal.DirectoryManifest, &journal.CleanupOutcomes, &journal.CreatedAt, &journal.UpdatedAt)
}

func scanUnresolvedJournal(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, journal *OutputResetJournal) error {
	return queryer.QueryRowContext(ctx, `SELECT token,state,old_root,new_root,created_directories,directory_manifest,cleanup_outcomes,created_at,updated_at
		FROM output_reset_journal WHERE state <> 'finished' ORDER BY created_at LIMIT 1`).Scan(&journal.Token, &journal.State, &journal.OldRoot, &journal.NewRoot, pgdialect.Array(&journal.CreatedDirectories), &journal.DirectoryManifest, &journal.CleanupOutcomes, &journal.CreatedAt, &journal.UpdatedAt)
}

func normalizeResetRoot(root string) (string, error) {
	if root == "" {
		return "", nil
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return "", fmt.Errorf("path must be a normalized absolute path")
	}
	return root, nil
}

func withinRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
