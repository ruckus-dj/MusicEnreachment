package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// AppSetting is the only persistence model for runtime configuration.
type AppSetting struct {
	bun.BaseModel `bun:"table:app_setting"`
	Name          string    `bun:"setting_name,pk"`
	Value         string    `bun:"setting_value"`
	UpdatedAt     time.Time `bun:"updated_at"`
}

type SettingsRepository struct{ db *bun.DB }

func NewSettingsRepository(db *bun.DB) *SettingsRepository { return &SettingsRepository{db: db} }

// GetPublicationPlanningValues reads every setting used by first-publication
// planning in one SQL statement, so the planner cannot mix revisions.
func (r *SettingsRepository) GetPublicationPlanningValues(ctx context.Context) (map[string]string, error) {
	values := make(map[string]string, 9)
	var rows []AppSetting
	if err := r.db.NewSelect().Model(&rows).Where("setting_name IN (?)", bun.List([]string{
		"tools_directory", "output_directory", "output_case_sensitive", "output_unicode_normalization",
		"publication_format", "publication_path_template", "active_ffmpeg_installation_id", "active_fpcalc_installation_id",
		appsettings.LRCLIBEnabledKey, appsettings.MediaPolicyKey,
	})).Scan(ctx); err != nil {
		return nil, fmt.Errorf("read publication planning settings: %w", err)
	}
	for _, row := range rows {
		values[row.Name] = row.Value
	}
	return values, nil
}

func (r *SettingsRepository) Get(ctx context.Context, name string) (string, bool, error) {
	if name == appsettings.AcoustIDApplicationKey || name == appsettings.AcoustIDUserKey {
		return "", false, fmt.Errorf("AcoustID credentials require an exact configuration snapshot")
	}
	if isMusicBrainzSecretSetting(name) {
		return "", false, fmt.Errorf("MusicBrainz credentials require an exact configuration snapshot")
	}
	var setting AppSetting
	err := r.db.NewSelect().Model(&setting).Where("setting_name = ?", name).Scan(ctx)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", false, nil
		}
		return "", false, fmt.Errorf("get setting %q: %w", name, err)
	}
	return setting.Value, true, nil
}

func (r *SettingsRepository) Set(ctx context.Context, name, value string) error {
	return r.SetMany(ctx, map[string]string{name: value})
}

func (r *SettingsRepository) Delete(ctx context.Context, name string) error {
	if isAcoustIDConfigSetting(name) {
		return fmt.Errorf("AcoustID configuration requires the dedicated update")
	}
	if isMusicBrainzConfigSetting(name) {
		return fmt.Errorf("MusicBrainz configuration must be updated as a group")
	}
	remove := func(db bun.IDB) error {
		if name == appsettings.OutputDirectoryKey {
			_, err := db.NewRaw(`DELETE FROM app_setting WHERE setting_name=? RETURNING `+visibleSettingWake, name).Exec(ctx)
			return err
		}
		_, err := db.NewDelete().Model((*AppSetting)(nil)).Where("setting_name = ?", name).Exec(ctx)
		return err
	}
	var err error
	if firstPublicationPlanningSetting(name) {
		err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := lockToolsMoveGateExclusive(ctx, tx); err != nil {
				return err
			}
			if err := guardLyricsPolicyWrite(ctx, tx, name, nil, false); err != nil {
				return err
			}
			return remove(tx)
		})
	} else {
		err = remove(r.db)
	}
	if err != nil {
		return fmt.Errorf("delete setting %q: %w", name, err)
	}
	return nil
}

const legacyAcoustIDProof = "acoustid_application_key_verified"

func isAcoustIDConfigSetting(name string) bool {
	switch name {
	case appsettings.AcoustIDApplicationKey, appsettings.AcoustIDUserKey, appsettings.AcoustIDKeysVerifiedKey,
		appsettings.AcoustIDConfigIdentityKey, legacyAcoustIDProof:
		return true
	}
	return false
}

func (r *SettingsRepository) ReadAcoustIDCredentials(ctx context.Context) (appsettings.AcoustIDCredentials, error) {
	var credentials appsettings.AcoustIDCredentials
	err := r.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "acoustid-config"); err != nil {
			return fmt.Errorf("lock AcoustID credential snapshot: %w", err)
		}
		var err error
		credentials, err = readAcoustIDCredentials(ctx, tx)
		return err
	})
	if err != nil {
		return appsettings.AcoustIDCredentials{}, err
	}
	return credentials, nil
}

func readAcoustIDCredentials(ctx context.Context, tx bun.Tx) (appsettings.AcoustIDCredentials, error) {
	var c appsettings.AcoustIDCredentials
	var rows []AppSetting
	if err := tx.NewSelect().Model(&rows).Where("setting_name IN (?)", bun.List([]string{
		appsettings.AcoustIDApplicationKey, appsettings.AcoustIDUserKey,
		appsettings.AcoustIDKeysVerifiedKey, appsettings.AcoustIDConfigIdentityKey,
	})).Scan(ctx); err != nil {
		return c, fmt.Errorf("read AcoustID credential snapshot: %w", err)
	}
	for _, row := range rows {
		switch row.Name {
		case appsettings.AcoustIDApplicationKey:
			c.ApplicationKey = row.Value
		case appsettings.AcoustIDUserKey:
			c.UserKey = row.Value
		case appsettings.AcoustIDKeysVerifiedKey:
			c.Verified = row.Value == "true"
		case appsettings.AcoustIDConfigIdentityKey:
			c.Revision = row.Value
		}
	}
	return c, nil
}

// Callers hold the configuration lock when admission must stay fenced.
// Keep the revision even after deletion so a stale probe cannot recreate a key.
func readAcoustIDReadiness(ctx context.Context, tx bun.Tx) (configured bool, revision string, err error) {
	err = tx.NewRaw(`SELECT
		count(*) FILTER (WHERE setting_name IN (?, ?) AND `+acoustIDKeyPresentSQL+`) = 2
			AND count(*) FILTER (WHERE setting_name = ? AND setting_value = 'true') = 1,
		coalesce(max(setting_value) FILTER (WHERE setting_name = ?), '')
		FROM app_setting WHERE setting_name IN (?, ?, ?, ?)`,
		appsettings.AcoustIDApplicationKey, appsettings.AcoustIDUserKey, appsettings.AcoustIDKeysVerifiedKey, appsettings.AcoustIDConfigIdentityKey,
		appsettings.AcoustIDApplicationKey, appsettings.AcoustIDUserKey, appsettings.AcoustIDKeysVerifiedKey, appsettings.AcoustIDConfigIdentityKey,
	).Scan(ctx, &configured, &revision)
	if err != nil {
		return false, "", fmt.Errorf("read AcoustID readiness: %w", err)
	}
	return configured && strings.TrimSpace(revision) != "", revision, nil
}

const acoustIDKeyPresentSQL = `octet_length(setting_value) BETWEEN 1 AND 4096 AND setting_value ~ '[^[:space:]]'`

func (r *SettingsRepository) SaveAcoustIDCredentials(ctx context.Context, expectedRevision, applicationKey, userKey string) error {
	next := appsettings.AcoustIDCredentials{ApplicationKey: applicationKey, UserKey: userKey}
	if !next.ValidKeys() {
		return fmt.Errorf("invalid AcoustID credentials")
	}
	return r.changeAcoustIDConfiguration(ctx, func(ctx context.Context, tx bun.Tx) (bool, error) {
		current, err := readAcoustIDCredentials(ctx, tx)
		if err != nil {
			return false, err
		}
		if current.Revision != expectedRevision {
			return false, appsettings.ErrAcoustIDConfigurationChanged
		}
		if (strings.TrimSpace(current.ApplicationKey) != "" || strings.TrimSpace(current.UserKey) != "") &&
			current.ApplicationKey != applicationKey && current.UserKey != userKey {
			return false, fmt.Errorf("change one AcoustID key at a time")
		}
		identity, parseErr := uuid.Parse(current.Revision)
		rotate := parseErr != nil || identity == uuid.Nil || identity.String() != current.Revision ||
			current.ApplicationKey != applicationKey || current.UserKey != userKey
		if !rotate && current.Verified {
			return false, nil
		}
		// Bind secrets directly through database/sql so Bun never interpolates
		// their values into query text. Never propagate driver details here.
		if _, err := tx.Tx.ExecContext(ctx, `INSERT INTO app_setting(setting_name, setting_value)
			VALUES ($1, $2), ($3, $4), ($5, 'true')
			ON CONFLICT (setting_name) DO UPDATE SET setting_value = EXCLUDED.setting_value, updated_at = now()
			WHERE app_setting.setting_value IS DISTINCT FROM EXCLUDED.setting_value`,
			appsettings.AcoustIDApplicationKey, applicationKey, appsettings.AcoustIDUserKey, userKey, appsettings.AcoustIDKeysVerifiedKey); err != nil {
			return false, fmt.Errorf("save AcoustID credentials")
		}
		return rotate, nil
	})
}

func (r *SettingsRepository) DeleteAcoustIDApplicationKey(ctx context.Context) error {
	return r.deleteAcoustIDKey(ctx, appsettings.AcoustIDApplicationKey)
}

func (r *SettingsRepository) DeleteAcoustIDUserKey(ctx context.Context) error {
	return r.deleteAcoustIDKey(ctx, appsettings.AcoustIDUserKey)
}

func (r *SettingsRepository) deleteAcoustIDKey(ctx context.Context, name string) error {
	return r.changeAcoustIDConfiguration(ctx, func(ctx context.Context, tx bun.Tx) (bool, error) {
		result, err := tx.NewRaw(`DELETE FROM app_setting WHERE setting_name IN (?, ?)`, name, appsettings.AcoustIDKeysVerifiedKey).Exec(ctx)
		if err != nil {
			return false, fmt.Errorf("delete AcoustID credential")
		}
		count, err := result.RowsAffected()
		return count > 0, err
	})
}

// The callback runs after the lock wait and reports whether to rotate the fence.
func (r *SettingsRepository) changeAcoustIDConfiguration(ctx context.Context, change func(context.Context, bun.Tx) (bool, error)) error {
	return r.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext(?))", "acoustid-config"); err != nil {
			return fmt.Errorf("lock AcoustID configuration: %w", err)
		}
		rotate, err := change(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.NewRaw(`DELETE FROM app_setting WHERE setting_name = ?`, legacyAcoustIDProof).Exec(ctx); err != nil {
			return fmt.Errorf("clear obsolete AcoustID verification: %w", err)
		}
		if !rotate {
			return nil
		}
		if _, err := tx.NewInsert().Model(&AppSetting{Name: appsettings.AcoustIDConfigIdentityKey, Value: uuid.NewString()}).
			On("CONFLICT (setting_name) DO UPDATE").
			Set("setting_value = EXCLUDED.setting_value").Set("updated_at = now()").Exec(ctx); err != nil {
			return fmt.Errorf("advance AcoustID configuration identity: %w", err)
		}
		if _, err := ensureAcoustIDProviderSource(ctx, tx); err != nil {
			return fmt.Errorf("synchronize AcoustID provider source: %w", err)
		}
		return nil
	})
}

func (r *SettingsRepository) SetMany(ctx context.Context, values map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	for name := range values {
		if isAcoustIDConfigSetting(name) {
			return fmt.Errorf("AcoustID configuration requires the dedicated update")
		}
		if isMusicBrainzSecretSetting(name) {
			return fmt.Errorf("MusicBrainz credentials require the dedicated update")
		}
	}
	_, changesMode := values[appsettings.MusicBrainzModeKey]
	_, changesAddress := values[appsettings.MusicBrainzBaseURLKey]
	_, hasIdentity := values[appsettings.MusicBrainzConfigIdentityKey]
	if (changesMode || changesAddress) && (!changesMode || !changesAddress || !hasIdentity) {
		return fmt.Errorf("MusicBrainz target and configuration identity must be updated together")
	}
	values = cloneSettingValues(values)
	_, toolsChange := values["tools_directory"]
	_, outputChange := values["output_directory"]
	_, caseChange := values["output_case_sensitive"]
	_, unicodeChange := values["output_unicode_normalization"]
	_, matchingThresholdChange := values[appsettings.MatchingPairThresholdKey]
	publicationPlanningChange := false
	for name := range values {
		publicationPlanningChange = publicationPlanningChange || firstPublicationPlanningSetting(name)
	}
	runtimeChange := toolsChange || outputChange || caseChange || unicodeChange
	expectedTools, expectedOutput := "", ""
	expectedToolsCanonical, expectedOutputCanonical := "", ""
	if runtimeChange {
		if err := canonicalizeRuntimeRootValues(values); err != nil {
			return err
		}
		var err error
		expectedTools, expectedOutput, err = r.readRuntimeRoots(ctx)
		if err != nil {
			return err
		}
		expectedToolsCanonical, err = canonicalizeOptionalPersistedPath(expectedTools)
		if err != nil {
			return fmt.Errorf("tools_directory: %w", err)
		}
		expectedOutputCanonical, err = canonicalizeOptionalPersistedPath(expectedOutput)
		if err != nil {
			return fmt.Errorf("output_directory: %w", err)
		}
	}
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, musicBrainzConfigChange := values["musicbrainz_config_identity"]
		if musicBrainzConfigChange {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return fmt.Errorf("lock output admission for MusicBrainz configuration: %w", err)
			}
			if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
				return fmt.Errorf("lock source mutations for MusicBrainz configuration: %w", err)
			}
		}
		packages := activeSettingPackages(values)
		if toolsChange {
			packages = []string{"ffmpeg", "fpcalc"}
		}
		if runtimeChange || matchingThresholdChange || publicationPlanningChange {
			if err := lockToolsMoveGateExclusive(ctx, tx); err != nil {
				return fmt.Errorf("lock tools move gate: %w", err)
			}
		} else if len(packages) > 0 {
			if err := lockToolsMoveGateShared(ctx, tx); err != nil {
				return fmt.Errorf("lock tools move gate: %w", err)
			}
		}
		if len(packages) > 0 {
			if err := lockInstallationPackages(ctx, tx, packages...); err != nil {
				return fmt.Errorf("lock active installations: %w", err)
			}
		}
		if runtimeChange {
			storedTools, storedOutput, caseSensitive, err := readRuntimeRoots(ctx, tx)
			if err != nil {
				return err
			}
			if storedTools != expectedTools || storedOutput != expectedOutput {
				return fmt.Errorf("runtime directories changed while settings were being validated")
			}
			currentTools, currentOutput := expectedToolsCanonical, expectedOutputCanonical
			nextTools, nextOutput := currentTools, currentOutput
			if value, ok := values["tools_directory"]; ok {
				nextTools = value
			}
			if value, ok := values["output_directory"]; ok {
				nextOutput = value
			}
			if outputChange && outputRootChangeRequiresReset(currentOutput, nextOutput) {
				return fmt.Errorf("output directory changes must use the output reset workflow")
			}
			caseSensitive = runtimeCaseSensitivity(values, caseSensitive)
			if toolsChange && nextTools != currentTools {
				if err := rejectActiveRootMove(ctx, tx); err != nil {
					return err
				}
				var installationID string
				err = tx.NewRaw("SELECT id FROM tool_installation LIMIT 1 FOR UPDATE").Scan(ctx, &installationID)
				if err == nil {
					return fmt.Errorf("tools directory cannot change while installations exist; use the move operation")
				}
				if err != sql.ErrNoRows {
					return fmt.Errorf("check tool installations: %w", err)
				}
				var operationID string
				err = tx.NewRaw("SELECT id FROM operation WHERE kind='install' AND state IN ('queued','running') LIMIT 1").Scan(ctx, &operationID)
				if err == nil {
					return fmt.Errorf("tools directory cannot change while tools operations are active")
				}
				if err != sql.ErrNoRows {
					return fmt.Errorf("check active tools operations: %w", err)
				}
			}
			if err := validateRuntimeRootPair(nextTools, nextOutput, caseSensitive); err != nil {
				return err
			}
			if err := validateOutputAgainstActiveMoves(ctx, tx, nextOutput, caseSensitive); err != nil {
				return err
			}
		}
		if err := lockMusicBrainzIfNeeded(ctx, tx, values); err != nil {
			return err
		}
		musicBrainzTargetChanged := false
		if musicBrainzConfigChange {
			changed, err := preserveOrRotateMusicBrainzIdentity(ctx, tx, values)
			if err != nil {
				return fmt.Errorf("compare MusicBrainz provider target: %w", err)
			}
			musicBrainzTargetChanged = changed
		}
		names := make([]string, 0, len(values))
		for name := range values {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			value := values[name]
			if err := guardLyricsPolicyWrite(ctx, tx, name, &value, false); err != nil {
				return err
			}
			if err := writeMusicBrainzAwareSetting(ctx, tx, name, value); err != nil {
				return fmt.Errorf("set setting %q: %w", name, err)
			}
		}
		if _, changed := values["musicbrainz_config_identity"]; changed {
			if err := syncMusicBrainzProviderSource(ctx, tx); err != nil {
				return fmt.Errorf("synchronize MusicBrainz provider source: %w", err)
			}
		}
		if musicBrainzTargetChanged {
			if err := requestAllAutomaticIncomingMatchingReconciliationWith(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	})
}

func preserveOrRotateMusicBrainzIdentity(ctx context.Context, tx bun.Tx, values map[string]string) (bool, error) {
	current := make(map[string]string, 3)
	for _, name := range []string{"musicbrainz_mode", "musicbrainz_base_url", "musicbrainz_config_identity"} {
		var value string
		err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`, name).Scan(ctx, &value)
		if err != nil && err != sql.ErrNoRows {
			return false, err
		}
		if err == nil {
			current[name] = value
		}
	}
	before := musicBrainzProviderTarget(current["musicbrainz_mode"], current["musicbrainz_base_url"])
	mode, ok := values["musicbrainz_mode"]
	if !ok {
		mode = current["musicbrainz_mode"]
	}
	endpoint, ok := values["musicbrainz_base_url"]
	if !ok {
		endpoint = current["musicbrainz_base_url"]
	}
	changed := before != musicBrainzProviderTarget(mode, endpoint)
	currentMode := current["musicbrainz_mode"]
	if currentMode == "" {
		currentMode = "public"
	}
	if currentMode != mode || current["musicbrainz_base_url"] != endpoint {
		if _, err := tx.NewDelete().Model((*AppSetting)(nil)).Where("setting_name IN (?)", bun.List([]string{appsettings.MusicBrainzBasicAuthUsernameKey, appsettings.MusicBrainzBasicAuthPasswordKey})).Exec(ctx); err != nil {
			return false, fmt.Errorf("clear MusicBrainz credentials: %w", err)
		}
		values["musicbrainz_verified_at"] = ""
		return changed, nil
	}
	if !changed {
		if identity := current["musicbrainz_config_identity"]; identity != "" {
			values["musicbrainz_config_identity"] = identity
			if verified, err := readOptionalSetting(ctx, tx, "musicbrainz_verified_at"); err != nil {
				return false, err
			} else if verified != nil {
				values["musicbrainz_verified_at"] = *verified
			}
		}
		return false, nil
	}
	values["musicbrainz_verified_at"] = ""
	return true, nil
}

// The exclusive planning gate already serializes setting writers, including
// absent keys. Only a change to the switch or mode competes with retry admission.
func guardLyricsPolicyWrite(ctx context.Context, tx bun.Tx, name string, next *string, ifAbsent bool) error {
	if name != appsettings.LRCLIBEnabledKey && name != appsettings.MediaPolicyKey {
		return nil
	}
	current, err := readOptionalSetting(ctx, tx, name)
	if err != nil {
		return err
	}
	if ifAbsent && current != nil || !lyricsPolicyChanged(name, current, next) {
		return nil
	}
	if err := advisoryXactLock(ctx, tx, false, toolsCoordinationNamespace, lyricsRetryPolicyGateKey); err != nil {
		return fmt.Errorf("lock lyrics retry policy: %w", err)
	}
	// A separate statement sees permits committed while the lock waited.
	var active bool
	if err := tx.NewRaw(`SELECT EXISTS (`+activeLyricsRetryPermitSQL+`)`).Scan(ctx, &active); err != nil {
		return fmt.Errorf("check lyrics retry permit: %w", err)
	}
	if active {
		return fmt.Errorf("%w: lyrics retry installation in progress", appsettings.ErrSettingsConflict)
	}
	return nil
}

func lyricsPolicyChanged(name string, current, next *string) bool {
	if sameOptionalString(current, next) {
		return false
	}
	// Each key controls one independent field. Omission restores its default.
	parse := func(value *string) (bool, string, error) {
		if value == nil {
			return appsettings.ParseLyricsPolicy(nil)
		}
		return appsettings.ParseLyricsPolicy(map[string]string{name: *value})
	}
	enabled, mode, err := parse(current)
	nextEnabled, nextMode, nextErr := parse(next)
	return err != nil || nextErr != nil || enabled != nextEnabled || mode != nextMode
}

func readOptionalSetting(ctx context.Context, tx bun.Tx, name string) (*string, error) {
	var value string
	err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`, name).Scan(ctx, &value)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func applyMusicBrainzBasicAuth(ctx context.Context, tx bun.Tx, mode, baseURL string, edit *appsettings.MusicBrainzBasicAuthEdit, values map[string]string) error {
	if edit == nil {
		return nil
	}
	if err := appsettings.ValidateMusicBrainzBasicAuth(mode, baseURL, edit); err != nil {
		return err
	}
	username, err := readOptionalSetting(ctx, tx, appsettings.MusicBrainzBasicAuthUsernameKey)
	if err != nil {
		return err
	}
	password, err := readOptionalSetting(ctx, tx, appsettings.MusicBrainzBasicAuthPasswordKey)
	if err != nil {
		return err
	}
	if edit.Clear {
		if username == nil && password == nil {
			return nil
		}
		if _, err := tx.NewDelete().Model((*AppSetting)(nil)).Where("setting_name IN (?)", bun.List([]string{appsettings.MusicBrainzBasicAuthUsernameKey, appsettings.MusicBrainzBasicAuthPasswordKey})).Exec(ctx); err != nil {
			return fmt.Errorf("clear MusicBrainz credentials: %w", err)
		}
	} else {
		if username != nil && password != nil && *username == edit.Username && *password == edit.Password {
			return nil
		}
		for _, row := range []AppSetting{{Name: appsettings.MusicBrainzBasicAuthUsernameKey, Value: edit.Username}, {Name: appsettings.MusicBrainzBasicAuthPasswordKey, Value: edit.Password}} {
			if _, err := tx.Tx.ExecContext(ctx, `INSERT INTO app_setting(setting_name, setting_value) VALUES ($1, $2) ON CONFLICT (setting_name) DO UPDATE SET setting_value = EXCLUDED.setting_value, updated_at = now()`, row.Name, row.Value); err != nil {
				return fmt.Errorf("save MusicBrainz credentials")
			}
		}
	}
	values[appsettings.MusicBrainzConfigIdentityKey] = uuid.NewString()
	values[appsettings.MusicBrainzVerifiedAtKey] = ""
	return nil
}

func (r *SettingsRepository) ReadMusicBrainzBasicAuth(ctx context.Context, config appsettings.MusicBrainzConfig) (musicbrainz.BasicAuth, error) {
	var auth musicbrainz.BasicAuth
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock MusicBrainz configuration: %w", err)
		}
		for _, field := range []struct{ name, value, fallback string }{
			{appsettings.MusicBrainzModeKey, config.Mode, "public"},
			{appsettings.MusicBrainzBaseURLKey, config.BaseURL, ""},
			{appsettings.MusicBrainzConfigIdentityKey, config.Identity, ""},
		} {
			if err := checkExpectedSetting(ctx, tx, "?", field.name, field.value, field.fallback); err != nil {
				return err
			}
		}
		username, err := readOptionalSetting(ctx, tx, appsettings.MusicBrainzBasicAuthUsernameKey)
		if err != nil {
			return err
		}
		password, err := readOptionalSetting(ctx, tx, appsettings.MusicBrainzBasicAuthPasswordKey)
		if err != nil {
			return err
		}
		if username == nil && password == nil {
			if config.BasicAuthConfigured {
				return appsettings.ErrSettingsConflict
			}
			return nil
		}
		if username == nil || password == nil || !config.BasicAuthConfigured {
			return appsettings.ErrSettingsConflict
		}
		if err := appsettings.ValidateMusicBrainzBasicAuth(config.Mode, config.BaseURL, &appsettings.MusicBrainzBasicAuthEdit{Username: *username, Password: *password}); err != nil {
			return err
		}
		auth = musicbrainz.BasicAuth{Username: *username, Password: *password}
		return nil
	})
	if err != nil {
		return musicbrainz.BasicAuth{}, err
	}
	return auth, nil
}

func musicBrainzProviderTarget(mode, baseURL string) string {
	switch mode {
	case "public":
		return NormalizeMusicBrainzEndpoint(musicbrainz.OfficialEndpoint)
	case "self-hosted":
		return NormalizeMusicBrainzEndpoint(musicbrainz.APIEndpoint(baseURL))
	default:
		return ""
	}
}

// GetMusicBrainzConfigValues returns the configuration keys under the same
// advisory lock used by configuration writes and provider-source synchronization.
func (r *SettingsRepository) GetMusicBrainzConfigValues(ctx context.Context) (map[string]string, error) {
	var values map[string]string
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock MusicBrainz configuration snapshot: %w", err)
		}
		var err error
		values, err = readMusicBrainzConfigValues(ctx, tx)
		return err
	})
	return values, err
}

// The caller ensures coherence using the configuration lock or an MVCC snapshot.
func readMusicBrainzConfigValues(ctx context.Context, tx bun.Tx) (map[string]string, error) {
	var rows []AppSetting
	if err := tx.NewSelect().Model(&rows).Where("setting_name IN (?)", bun.List([]string{
		"musicbrainz_mode", "musicbrainz_base_url", "musicbrainz_config_identity", "musicbrainz_verified_at",
	})).Scan(ctx); err != nil {
		return nil, fmt.Errorf("read MusicBrainz configuration snapshot: %w", err)
	}
	values := make(map[string]string, len(rows)+1)
	for _, row := range rows {
		values[row.Name] = row.Value
	}
	var count int
	if err := tx.NewRaw("SELECT count(*) FROM app_setting WHERE setting_name IN (?, ?)", appsettings.MusicBrainzBasicAuthUsernameKey, appsettings.MusicBrainzBasicAuthPasswordKey).Scan(ctx, &count); err != nil {
		return nil, err
	}
	if count != 0 && count != 2 {
		return nil, fmt.Errorf("invalid stored MusicBrainz credentials")
	}
	if count == 2 {
		values["musicbrainz_basic_auth_configured"] = "true"
	}
	return values, nil
}

// GetRuntimeSettingsValues reads every runtime setting in one coherent
// statement under the shared MusicBrainz configuration lock. Credential values
// are masked, so only their row presence leaves the persistence layer.
func (r *SettingsRepository) GetRuntimeSettingsValues(ctx context.Context) (appsettings.RuntimeSettingsValues, error) {
	var snapshot appsettings.RuntimeSettingsValues
	err := r.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		// The data statement takes its snapshot after acquiring the lock, so it
		// sees a settings write that committed while the reader was waiting.
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock runtime settings snapshot: %w", err)
		}
		var rows []struct {
			Name  string `bun:"setting_name"`
			Value string `bun:"setting_value"`
		}
		if err := tx.NewRaw(`SELECT setting_name,
			CASE WHEN setting_name IN (?, ?) THEN CASE WHEN `+acoustIDKeyPresentSQL+` THEN 'present' ELSE '' END
				WHEN setting_name IN (?, ?, ?) THEN '' ELSE setting_value END AS setting_value
			FROM app_setting
			WHERE setting_name IN (?)`, appsettings.AcoustIDApplicationKey, appsettings.AcoustIDUserKey, appsettings.GitHubTokenKey, appsettings.MusicBrainzBasicAuthUsernameKey, appsettings.MusicBrainzBasicAuthPasswordKey,
			bun.List([]string{
				appsettings.ToolsDirectoryKey, appsettings.WorkDirectoryKey, appsettings.OutputDirectoryKey,
				appsettings.OutputCaseSensitiveKey, appsettings.OutputUnicodeNormalizationKey, appsettings.PublicationFormatKey,
				appsettings.PublicationPathTemplateKey, appsettings.PublicationRemoveSourcesKey, appsettings.PublicationAutoCompleteAlbumsKey,
				appsettings.MusicBrainzModeKey, appsettings.MusicBrainzBaseURLKey, appsettings.MusicBrainzConfigIdentityKey, appsettings.MusicBrainzVerifiedAtKey,
				appsettings.MusicBrainzSelfHostedThrottleKey, appsettings.MusicBrainzSelfHostedDelayKey, appsettings.MusicBrainzMetadataTTLHoursKey,
				appsettings.LRCLIBEnabledKey, appsettings.MediaPolicyKey, appsettings.LogLevelKey, appsettings.ActiveFFmpegInstallationKey, appsettings.ActiveFPCalcInstallationKey,
				appsettings.SourceFileConcurrencyKey, appsettings.MatchingPairThresholdKey, appsettings.AcoustIDApplicationKey, appsettings.GitHubTokenKey,
				appsettings.AcoustIDUserKey, appsettings.AcoustIDKeysVerifiedKey, appsettings.AcoustIDConfigIdentityKey,
				appsettings.MusicBrainzBasicAuthUsernameKey, appsettings.MusicBrainzBasicAuthPasswordKey,
			})).Scan(ctx, &rows); err != nil {
			return fmt.Errorf("read runtime settings snapshot: %w", err)
		}
		var hasRevision bool
		snapshot.Values = make(map[string]string, len(rows))
		for _, row := range rows {
			switch row.Name {
			case appsettings.AcoustIDApplicationKey:
				snapshot.HasAcoustIDApplicationKey = row.Value == "present"
			case appsettings.AcoustIDUserKey:
				snapshot.HasAcoustIDUserKey = row.Value == "present"
			case appsettings.AcoustIDConfigIdentityKey:
				hasRevision = strings.TrimSpace(row.Value) != ""
			case appsettings.AcoustIDKeysVerifiedKey:
				snapshot.AcoustIDKeysVerified = row.Value == "true"
			case appsettings.GitHubTokenKey:
				snapshot.HasGitHubToken = true
			case appsettings.MusicBrainzBasicAuthUsernameKey, appsettings.MusicBrainzBasicAuthPasswordKey:
				snapshot.MusicBrainzBasicAuthConfigured = true
			default:
				snapshot.Values[row.Name] = row.Value
			}
		}
		snapshot.AcoustIDKeysVerified = snapshot.AcoustIDKeysVerified && hasRevision && snapshot.HasAcoustIDApplicationKey && snapshot.HasAcoustIDUserKey
		return nil
	})
	return snapshot, err
}

// A settings write can refresh the library list, but does not authorize
// republishing any existing file.
const visibleSettingWake = `CASE WHEN old.setting_value IS DISTINCT FROM new.setting_value
	THEN pg_notify('` + DataChangeChannel + `',jsonb_build_object('scope','library-list')::text) END AS library_wake`

func writeMusicBrainzAwareSetting(ctx context.Context, tx bun.Tx, name, value string) error {
	const upsert = `INSERT INTO app_setting(setting_name,setting_value) VALUES (?,?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value,updated_at=now()`
	if name == appsettings.OutputDirectoryKey {
		_, err := tx.NewRaw(upsert+` RETURNING `+visibleSettingWake, name, value).Exec(ctx)
		return err
	}
	if name != appsettings.MusicBrainzConfigIdentityKey && name != appsettings.MusicBrainzModeKey && name != appsettings.MusicBrainzBaseURLKey {
		_, err := tx.NewInsert().Model(&AppSetting{Name: name, Value: value}).
			On("CONFLICT (setting_name) DO UPDATE").
			Set("setting_value = EXCLUDED.setting_value").
			Set("updated_at = now()").Exec(ctx)
		return err
	}
	_, err := tx.NewRaw(musicBrainzSettingWriteSQL(upsert), name, value).Exec(ctx)
	return err
}

func musicBrainzSettingWriteSQL(upsert string) string {
	// Invalidate both previous and incoming configurations. Rotate only
	// existing revision rows; an untouched key still represents absence.
	return artistSearchMutationCTEs(artistSearchSettingMutation, upsert,
		"old.setting_value AS previous_value, new.setting_value AS current_value, "+visibleSettingWake) + `,
		evidence AS (
			UPDATE musicbrainz_evidence_revision SET ` + invalidateMusicBrainzEvidenceSet + `
			WHERE provider_source_id IN (
				SELECT s.id FROM provider_source s JOIN artist_search_change c
				ON s.configuration_identity IN (c.previous_value,c.current_value)
				WHERE c.new_key='musicbrainz_config_identity' AND c.value_changed
			)
		) SELECT count(*) FROM artist_search_change`
}

func syncMusicBrainzProviderSource(ctx context.Context, tx bun.Tx) error {
	var mode, baseURL, identity string
	for _, field := range []struct {
		name string
		dest *string
	}{{"musicbrainz_mode", &mode}, {"musicbrainz_base_url", &baseURL}, {"musicbrainz_config_identity", &identity}} {
		if err := tx.NewRaw("SELECT setting_value FROM app_setting WHERE setting_name = ?", field.name).Scan(ctx, field.dest); err != nil && err != sql.ErrNoRows {
			return err
		}
	}
	if identity == "" {
		return nil
	}
	var endpoint string
	switch mode {
	case "public":
		endpoint = musicbrainz.OfficialEndpoint
	case "self-hosted":
		endpoint = musicbrainz.APIEndpoint(baseURL)
		if endpoint == "" {
			return nil
		}
	default:
		return nil
	}
	endpoint = NormalizeMusicBrainzEndpoint(endpoint)
	if endpoint == "" {
		return nil
	}
	providerID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz-provider"))
	sourceID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz-source:"+endpoint))
	providerCode := "musicbrainz"
	namespaceHash := sha256.Sum256([]byte(endpoint))
	namespace := "musicbrainz:" + hex.EncodeToString(namespaceHash[:])
	if _, err := tx.NewRaw(`INSERT INTO provider(id, code) VALUES (?, ?) ON CONFLICT (code) DO NOTHING`, providerID, providerCode).Exec(ctx); err != nil {
		return err
	}
	if err := tx.NewRaw(`SELECT id FROM provider WHERE code = ?`, providerCode).Scan(ctx, &providerID); err != nil {
		return err
	}
	if err := lockProviderProjectionMembership(ctx, tx, providerID); err != nil {
		return err
	}
	var savedID uuid.UUID
	var changed bool
	if err := artistSearchWriteReturning(tx, artistSearchProviderSourceMutation,
		`INSERT INTO provider_source(id, provider_id, namespace, endpoint, configuration_identity)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (provider_id, namespace) DO UPDATE SET endpoint=EXCLUDED.endpoint,
		configuration_identity=EXCLUDED.configuration_identity, updated_at=now()`,
		`new.id, old.id IS NOT NULL AND (old.endpoint,old.configuration_identity)
			IS DISTINCT FROM (new.endpoint,new.configuration_identity) AS identity_changed`,
		"id, identity_changed", sourceID, providerID, namespace, endpoint, identity).Scan(ctx, &savedID, &changed); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	return invalidateMusicBrainzSourceEvidence(ctx, tx, savedID)
}

func invalidateMusicBrainzSourceEvidence(ctx context.Context, tx bun.Tx, sourceID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `UPDATE musicbrainz_evidence_revision SET `+invalidateMusicBrainzEvidenceSet+`
		WHERE provider_source_id=?`, sourceID)
	return err
}

func cloneSettingValues(values map[string]string) map[string]string {
	cloned := make(map[string]string, len(values))
	for name, value := range values {
		cloned[name] = value
	}
	return cloned
}

func canonicalizeRuntimeRootValues(values map[string]string) error {
	for _, name := range []string{"tools_directory", "output_directory", "work_directory"} {
		value, ok := values[name]
		if !ok || value == "" {
			continue
		}
		canonical, err := canonicalizePersistedPath(value)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		values[name] = canonical
	}
	return nil
}

func canonicalizeOptionalPersistedPath(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	return canonicalizePersistedPath(value)
}

// canonicalizePersistedPath resolves symlinks in the existing path prefix before
// a path is admitted. It runs before opening the settings transaction.
func canonicalizePersistedPath(value string) (string, error) {
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("runtime directory is not an absolute path")
	}
	path := filepath.Clean(value)
	for existing := path; ; existing = filepath.Dir(existing) {
		if resolved, err := filepath.EvalSymlinks(existing); err == nil {
			relative, relativeErr := filepath.Rel(existing, path)
			if relativeErr == nil && relative != "." {
				return filepath.Join(resolved, relative), nil
			}
			return resolved, nil
		}
		if existing == filepath.Dir(existing) {
			break
		}
	}
	return path, nil
}

func (r *SettingsRepository) readRuntimeRoots(ctx context.Context) (string, string, error) {
	var roots struct {
		Tools  string `bun:"tools_directory"`
		Output string `bun:"output_directory"`
	}
	if err := r.db.NewRaw(`SELECT
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name = 'tools_directory'), '') AS tools_directory,
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name = 'output_directory'), '') AS output_directory
		FROM app_setting WHERE setting_name IN ('tools_directory', 'output_directory')`).Scan(ctx, &roots); err != nil {
		return "", "", fmt.Errorf("read runtime directories before settings update: %w", err)
	}
	return roots.Tools, roots.Output, nil
}

func activeSettingPackages(values map[string]string) []string {
	packages := make([]string, 0, 2)
	if _, ok := values["active_ffmpeg_installation_id"]; ok {
		packages = append(packages, "ffmpeg")
	}
	if _, ok := values["active_fpcalc_installation_id"]; ok {
		packages = append(packages, "fpcalc")
	}
	return packages
}

func lockMusicBrainzIfNeeded(ctx context.Context, tx bun.Tx, values map[string]string) error {
	for _, name := range []string{
		"musicbrainz_mode", "musicbrainz_base_url", "musicbrainz_config_identity", "musicbrainz_verified_at",
		"musicbrainz_self_hosted_throttle", "musicbrainz_self_hosted_delay_seconds",
	} {
		if _, present := values[name]; present {
			if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext(?))", "musicbrainz-config"); err != nil {
				return fmt.Errorf("lock MusicBrainz configuration: %w", err)
			}
			break
		}
	}
	return nil
}

func rejectActiveRootMove(ctx context.Context, tx bun.Tx) error {
	active, err := activeToolsMove(ctx, tx)
	if err != nil {
		return fmt.Errorf("check active tools root move: %w", err)
	}
	if active {
		return fmt.Errorf("tools directory cannot change while a tools root move is active")
	}
	return nil
}

// UpdateRuntime serializes a direct tools-root change with every tools
// mutation. expectedToolsRoot is empty when no root is currently configured.
func (r *SettingsRepository) UpdateRuntime(ctx context.Context, expectedToolsRoot, expectedOutputRoot string, values map[string]string) error {
	return r.updateRuntime(ctx, expectedToolsRoot, expectedOutputRoot, nil, values)
}

// UpdateRuntimeIfCurrent conditionally applies a browser settings update while
// checking its typed saved-value projection in the same transaction.
func (r *SettingsRepository) UpdateRuntimeIfCurrent(ctx context.Context, expectedToolsRoot, expectedOutputRoot string, expected appsettings.RuntimeSettingsExpected, values map[string]string) error {
	return r.updateRuntime(ctx, expectedToolsRoot, expectedOutputRoot, &expected, values)
}

func (r *SettingsRepository) updateRuntime(ctx context.Context, expectedToolsRoot, expectedOutputRoot string, expected *appsettings.RuntimeSettingsExpected, values map[string]string) error {
	values = cloneSettingValues(values)
	if err := validateRuntimeSettingValues(values); err != nil {
		return err
	}
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, workChanges := values["work_directory"]
		_, toolsChanges := values["tools_directory"]
		_, outputChanges := values["output_directory"]
		if workChanges || toolsChanges || outputChanges {
			if err := lockWorkDirectoryGate(ctx, tx); err != nil {
				return err
			}
		}
		if value, changes := values["publication_remove_sources"]; changes && value == "false" {
			if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
				return fmt.Errorf("lock publication source removal output gate: %w", err)
			}
			if err := lockPublicationSourceCleanupPolicy(ctx, tx, false); err != nil {
				return fmt.Errorf("lock publication source removal policy gate: %w", err)
			}
		}
		if err := lockToolsMoveGateExclusive(ctx, tx); err != nil {
			return fmt.Errorf("lock tools operations: %w", err)
		}
		return updateRuntimeSettingsTx(ctx, tx, expectedToolsRoot, expectedOutputRoot, expected, values)
	})
}

// updateRuntimeSettingsTx applies the shared guarded runtime write inside an
// existing transaction. Callers must already hold the work-directory and tools
// mutation gates, plus the source-cleanup gate when disabling source removal.
func updateRuntimeSettingsTx(ctx context.Context, tx bun.Tx, expectedToolsRoot, expectedOutputRoot string, expected *appsettings.RuntimeSettingsExpected, values map[string]string) error {
	return updateRuntimeSettingsSQL(ctx, tx.Tx, expectedToolsRoot, expectedOutputRoot, expected, values)
}

func runtimeCaseSensitivity(values map[string]string, current bool) bool {
	if value, ok := values["output_case_sensitive"]; ok {
		return value != "false"
	}
	return current
}

func outputRootChangeRequiresReset(current, next string) bool {
	return current != "" && next != current
}

func readRuntimeRoots(ctx context.Context, tx bun.Tx) (toolsRoot, outputRoot string, caseSensitive bool, resultErr error) {
	caseSensitive = true
	for _, setting := range []struct {
		name   string
		target *string
	}{{"tools_directory", &toolsRoot}, {"output_directory", &outputRoot}} {
		err := tx.NewRaw("SELECT setting_value FROM app_setting WHERE setting_name = ?", setting.name).Scan(ctx, setting.target)
		if err != nil && err != sql.ErrNoRows {
			return "", "", false, fmt.Errorf("read %s: %w", setting.name, err)
		}
	}
	var storedCase string
	err := tx.NewRaw("SELECT setting_value FROM app_setting WHERE setting_name = ?", "output_case_sensitive").Scan(ctx, &storedCase)
	if err != nil && err != sql.ErrNoRows {
		return "", "", false, fmt.Errorf("read output filesystem semantics: %w", err)
	}
	if err == nil && storedCase == "false" {
		caseSensitive = false
	}
	return toolsRoot, outputRoot, caseSensitive, nil
}

func validateRuntimeRootPair(toolsRoot, outputRoot string, caseSensitive bool) error {
	for _, root := range []string{toolsRoot, outputRoot} {
		if root != "" && (!filepath.IsAbs(root) || filepath.Clean(root) != root) {
			return fmt.Errorf("runtime directory is not a normalized absolute path")
		}
	}
	if toolsRoot != "" && outputRoot != "" && persistedPathsOverlap(toolsRoot, outputRoot, caseSensitive) {
		return fmt.Errorf("tools directory overlaps with output directory")
	}
	return nil
}

const workDirectoryCoordinationLock int32 = 94017

func lockWorkDirectoryGate(ctx context.Context, database bun.IDB) error {
	if _, err := database.NewRaw("SELECT pg_advisory_xact_lock(?, ?)", toolsCoordinationNamespace, workDirectoryCoordinationLock).Exec(ctx); err != nil {
		return fmt.Errorf("lock work directory configuration: %w", err)
	}
	return nil
}

func validateWorkDirectoryAgainstManagedRoots(ctx context.Context, database bun.IDB, workRoot, toolsRoot, outputRoot string, caseSensitive bool) error {
	for _, managed := range []struct{ name, path string }{{"tools", toolsRoot}, {"output", outputRoot}} {
		if managed.path != "" && persistedPathsOverlap(workRoot, managed.path, caseSensitive) {
			return fmt.Errorf("work directory overlaps with %s directory", managed.name)
		}
	}
	var roots []struct {
		ConfiguredPath string `bun:"configured_path"`
	}
	if err := database.NewRaw("SELECT configured_path FROM source_root ORDER BY id").Scan(ctx, &roots); err != nil {
		return fmt.Errorf("read source roots for work directory: %w", err)
	}
	for _, root := range roots {
		if persistedPathsOverlap(workRoot, root.ConfiguredPath, caseSensitive) {
			return fmt.Errorf("work directory overlaps with a source root")
		}
	}
	return nil
}

func validateSourceRootAgainstManagedDirectories(ctx context.Context, database bun.IDB, sourceRoot string) error {
	var workRoot, toolsRoot, outputRoot, caseValue string
	if err := database.NewRaw(`SELECT
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name='work_directory'), ''),
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name='tools_directory'), ''),
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name='output_directory'), ''),
		COALESCE(MAX(setting_value) FILTER (WHERE setting_name='output_case_sensitive'), 'true')
		FROM app_setting WHERE setting_name IN ('work_directory','tools_directory','output_directory','output_case_sensitive')`).Scan(ctx, &workRoot, &toolsRoot, &outputRoot, &caseValue); err != nil {
		return fmt.Errorf("read managed roots for source root: %w", err)
	}
	caseSensitive := caseValue != "false"
	for _, managed := range []struct{ name, path string }{{"work", workRoot}, {"output", outputRoot}} {
		if managed.path != "" && persistedPathsOverlap(sourceRoot, managed.path, caseSensitive) {
			return fmt.Errorf("source root overlaps with %s directory", managed.name)
		}
	}
	if toolsRoot != "" {
		overlap, err := sourceAndMovePathsOverlap(sourceRoot, toolsRoot)
		if err != nil {
			return err
		}
		if overlap {
			return fmt.Errorf("source root overlaps with tools directory")
		}
	}
	// Keep both paths reserved through a switch, rollback, and any cleanup
	// still owned by the move's durable filesystem claim after settlement.
	var snapshots []struct {
		InputSnapshot []byte `bun:"input_snapshot"`
	}
	if err := database.NewRaw(`SELECT input_snapshot FROM operation o WHERE kind = 'move_tools_root'
		AND (state IN ('queued', 'running') OR EXISTS (
			SELECT 1 FROM tools_execution_claim c WHERE c.operation_id = o.id))
		ORDER BY o.id`).Scan(ctx, &snapshots); err != nil {
		return fmt.Errorf("read active tools root moves: %w", err)
	}
	for _, row := range snapshots {
		var snapshot struct {
			OldRoot string `json:"old_root"`
			NewRoot string `json:"new_root"`
		}
		if err := json.Unmarshal(row.InputSnapshot, &snapshot); err != nil || snapshot.OldRoot == "" || snapshot.NewRoot == "" {
			return fmt.Errorf("active tools root move has an invalid snapshot")
		}
		for _, path := range []string{snapshot.OldRoot, snapshot.NewRoot} {
			overlap, err := sourceAndMovePathsOverlap(sourceRoot, path)
			if err != nil {
				return err
			}
			if overlap {
				return fmt.Errorf("source root overlaps with an active tools root move")
			}
		}
	}
	return nil
}

func validateToolsMoveRootsAgainstSources(ctx context.Context, tx bun.Tx, oldRoot, newRoot string) error {
	var roots []string
	if err := tx.NewRaw("SELECT configured_path FROM source_root ORDER BY id").Scan(ctx, &roots); err != nil {
		return fmt.Errorf("read source roots for tools root move: %w", err)
	}
	for _, root := range roots {
		for _, path := range []string{oldRoot, newRoot} {
			overlap, err := sourceAndMovePathsOverlap(root, path)
			if err != nil {
				return err
			}
			if overlap {
				return fmt.Errorf("tools root move overlaps with a source root")
			}
		}
	}
	return nil
}

func sourceAndMovePathsOverlap(source, managed string) (bool, error) {
	// Offline sources are still registered. Ambiguous case or Unicode
	// aliases must prevent writes instead of assuming disjoint paths.
	overlap, err := appsettings.ProspectivePathsOverlap(source, managed)
	if err != nil {
		return false, fmt.Errorf("compare source root and tools root move: %w", err)
	}
	return overlap, nil
}

func validateOutputAgainstActiveMoves(ctx context.Context, tx bun.Tx, outputRoot string, caseSensitive bool) error {
	if outputRoot == "" {
		return nil
	}
	var snapshots []struct {
		InputSnapshot []byte `bun:"input_snapshot"`
	}
	if err := tx.NewRaw("SELECT input_snapshot FROM operation WHERE kind = 'move_tools_root' AND state IN ('queued', 'running') ORDER BY id").Scan(ctx, &snapshots); err != nil {
		return fmt.Errorf("read active tools root moves: %w", err)
	}
	for _, row := range snapshots {
		var snapshot struct {
			OldRoot string `json:"old_root"`
			NewRoot string `json:"new_root"`
		}
		if err := json.Unmarshal(row.InputSnapshot, &snapshot); err != nil || snapshot.OldRoot == "" || snapshot.NewRoot == "" {
			return fmt.Errorf("active tools root move has an invalid snapshot")
		}
		if persistedPathsOverlap(outputRoot, snapshot.OldRoot, caseSensitive) || persistedPathsOverlap(outputRoot, snapshot.NewRoot, caseSensitive) {
			return fmt.Errorf("output directory overlaps with an active tools root move")
		}
	}
	return nil
}

// persistedPathsOverlap compares already-normalized local paths without doing
// filesystem work inside a database transaction. Case behavior comes from the
// persisted output filesystem probe; symlink resolution is performed before
// paths enter runtime settings or a move snapshot.
func persistedPathsOverlap(first, second string, caseSensitive bool) bool {
	first, second = filepath.Clean(first), filepath.Clean(second)
	if first == "." || second == "." {
		return false
	}
	firstVolume, firstPath := filepath.VolumeName(first), first[len(filepath.VolumeName(first)):]
	secondVolume, secondPath := filepath.VolumeName(second), second[len(filepath.VolumeName(second)):]
	if !pathPartEqual(firstVolume, secondVolume, caseSensitive) {
		return false
	}
	firstParts := pathParts(firstPath)
	secondParts := pathParts(secondPath)
	return pathPartsContain(firstParts, secondParts, caseSensitive) || pathPartsContain(secondParts, firstParts, caseSensitive)
}

func pathParts(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == filepath.Separator })
}

func pathPartEqual(first, second string, caseSensitive bool) bool {
	if caseSensitive {
		return first == second
	}
	return strings.EqualFold(first, second)
}

func pathPartsContain(parent, child []string, caseSensitive bool) bool {
	if len(parent) > len(child) {
		return false
	}
	for index := range parent {
		if !pathPartEqual(parent[index], child[index], caseSensitive) {
			return false
		}
	}
	return true
}

func validateToolsMoveRootsAgainstOutput(ctx context.Context, tx bun.Tx, oldRoot, newRoot string) error {
	toolsRoot, outputRoot, caseSensitive, err := readRuntimeRoots(ctx, tx)
	if err != nil {
		return err
	}
	if toolsRoot != oldRoot && toolsRoot != newRoot {
		return fmt.Errorf("tools directory no longer matches the move snapshot")
	}
	if err := validateRuntimeRootPair(oldRoot, outputRoot, caseSensitive); err != nil {
		return err
	}
	if err := validateRuntimeRootPair(newRoot, outputRoot, caseSensitive); err != nil {
		return fmt.Errorf("move target %w", err)
	}
	return nil
}

func validateToolsMoveRootsAgainstWork(ctx context.Context, tx bun.Tx, oldRoot, newRoot string) error {
	var workRoot string
	if err := tx.NewRaw("SELECT COALESCE((SELECT setting_value FROM app_setting WHERE setting_name='work_directory'), '')").Scan(ctx, &workRoot); err != nil {
		return fmt.Errorf("read work directory: %w", err)
	}
	if workRoot == "" {
		return nil
	}
	_, _, caseSensitive, err := readRuntimeRoots(ctx, tx)
	if err != nil {
		return err
	}
	if err := validateWorkDirectoryAgainstManagedRoots(ctx, tx, workRoot, oldRoot, "", caseSensitive); err != nil {
		return err
	}
	if err := validateWorkDirectoryAgainstManagedRoots(ctx, tx, workRoot, newRoot, "", caseSensitive); err != nil {
		return err
	}
	return nil
}

// SetMusicBrainzVerifiedIfCurrent commits a successful check only for the same
// configuration generation that was checked. Config writes share its DB lock.
func (r *SettingsRepository) SetMusicBrainzVerifiedIfCurrent(ctx context.Context, mode, baseURL, identity, verifiedAt string) (bool, error) {
	matched := false
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock MusicBrainz configuration: %w", err)
		}
		read := func(name, defaultValue string) (string, error) {
			var value string
			err := tx.NewRaw("SELECT setting_value FROM app_setting WHERE setting_name = ?", name).Scan(ctx, &value)
			if err == sql.ErrNoRows {
				return defaultValue, nil
			}
			if err != nil {
				return "", fmt.Errorf("read MusicBrainz configuration: %w", err)
			}
			return value, nil
		}
		expectedValues := []struct{ name, value, defaultValue string }{
			{"musicbrainz_config_identity", identity, ""},
		}
		if identity == "" {
			expectedValues = append(expectedValues,
				struct{ name, value, defaultValue string }{"musicbrainz_mode", mode, "public"},
				struct{ name, value, defaultValue string }{"musicbrainz_base_url", baseURL, ""},
			)
		}
		for _, expected := range expectedValues {
			current, err := read(expected.name, expected.defaultValue)
			if err != nil {
				return err
			}
			if current != expected.value {
				return nil
			}
		}
		if _, err := tx.NewInsert().Model(&AppSetting{Name: "musicbrainz_verified_at", Value: verifiedAt}).
			On("CONFLICT (setting_name) DO UPDATE").
			Set("setting_value = EXCLUDED.setting_value").
			Set("updated_at = now()").Exec(ctx); err != nil {
			return fmt.Errorf("record MusicBrainz verification: %w", err)
		}
		matched = true
		return nil
	})
	return matched, err
}

// SetSetupMusicBrainzConfig persists the provider target while Setup is open and
// returns the identity that was actually stored. A save for the already-saved
// target preserves the existing identity and verification; a target change keeps
// the supplied identity and clears verification. Setup completion is locked
// before the MusicBrainz configuration, and a write after completion is refused.
func (r *SettingsRepository) SetSetupMusicBrainzConfig(ctx context.Context, mode, baseURL, identity string) (string, error) {
	return r.setSetupMusicBrainzConfig(ctx, mode, baseURL, identity, nil, nil)
}

func (r *SettingsRepository) SetSetupMusicBrainzConfigWithAuth(ctx context.Context, mode, baseURL, identity string, edit *appsettings.MusicBrainzBasicAuthEdit, expected *string) (string, error) {
	return r.setSetupMusicBrainzConfig(ctx, mode, baseURL, identity, edit, expected)
}

func (r *SettingsRepository) setSetupMusicBrainzConfig(ctx context.Context, mode, baseURL, identity string, edit *appsettings.MusicBrainzBasicAuthEdit, expected *string) (string, error) {
	if identity == "" {
		return "", fmt.Errorf("setup MusicBrainz configuration identity is required")
	}
	persisted := identity
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("lock output admission for setup MusicBrainz configuration: %w", err)
		}
		if err := lockSetupCompletion(ctx, tx); err != nil {
			return fmt.Errorf("lock setup completion: %w", err)
		}
		var completedAt string
		completionErr := tx.NewRaw("SELECT setting_value FROM app_setting WHERE setting_name = ?", appsettings.SetupCompletedAtKey).Scan(ctx, &completedAt)
		if completionErr != nil && completionErr != sql.ErrNoRows {
			return fmt.Errorf("read setup completion: %w", completionErr)
		}
		if completionErr == nil {
			return fmt.Errorf("%w: setup is already complete", appsettings.ErrSettingsConflict)
		}
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return fmt.Errorf("lock source mutations for setup MusicBrainz configuration: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock MusicBrainz configuration: %w", err)
		}
		if edit != nil || expected != nil {
			if expected == nil {
				return fmt.Errorf("expected MusicBrainz identity is required")
			}
			if err := checkExpectedSetting(ctx, tx, "?", appsettings.MusicBrainzConfigIdentityKey, *expected, ""); err != nil {
				return err
			}
		}
		if edit == nil && expected == nil {
			username, err := readOptionalSetting(ctx, tx, appsettings.MusicBrainzBasicAuthUsernameKey)
			if err != nil {
				return err
			}
			password, err := readOptionalSetting(ctx, tx, appsettings.MusicBrainzBasicAuthPasswordKey)
			if err != nil {
				return err
			}
			if username != nil || password != nil {
				currentMode, err := readOptionalSetting(ctx, tx, appsettings.MusicBrainzModeKey)
				if err != nil {
					return err
				}
				currentURL, err := readOptionalSetting(ctx, tx, appsettings.MusicBrainzBaseURLKey)
				if err != nil {
					return err
				}
				savedMode, savedURL := "public", ""
				if currentMode != nil {
					savedMode = *currentMode
				}
				if currentURL != nil {
					savedURL = *currentURL
				}
				if savedMode != mode || savedURL != baseURL {
					return fmt.Errorf("%w: expected MusicBrainz identity is required", appsettings.ErrSettingsConflict)
				}
			}
		}
		values := map[string]string{
			appsettings.MusicBrainzModeKey:           mode,
			appsettings.MusicBrainzBaseURLKey:        baseURL,
			appsettings.MusicBrainzConfigIdentityKey: identity,
			appsettings.MusicBrainzVerifiedAtKey:     "",
		}
		changed, err := preserveOrRotateMusicBrainzIdentity(ctx, tx, values)
		if err != nil {
			return fmt.Errorf("compare MusicBrainz provider target: %w", err)
		}
		if err := applyMusicBrainzBasicAuth(ctx, tx, mode, baseURL, edit, values); err != nil {
			return err
		}
		names := make([]string, 0, len(values))
		for name := range values {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if err := writeMusicBrainzAwareSetting(ctx, tx, name, values[name]); err != nil {
				return fmt.Errorf("set setting %q: %w", name, err)
			}
		}
		if err := syncMusicBrainzProviderSource(ctx, tx); err != nil {
			return fmt.Errorf("synchronize MusicBrainz provider source: %w", err)
		}
		if changed {
			if err := requestAllAutomaticIncomingMatchingReconciliationWith(ctx, tx); err != nil {
				return err
			}
		}
		persisted = values[appsettings.MusicBrainzConfigIdentityKey]
		return nil
	})
	if err != nil {
		return "", err
	}
	return persisted, nil
}

// SetIfAbsent atomically writes a setting once and returns its persisted value.
func (r *SettingsRepository) SetIfAbsent(ctx context.Context, name, value string) (string, error) {
	if isAcoustIDConfigSetting(name) {
		return "", fmt.Errorf("AcoustID configuration requires the dedicated update")
	}
	if isMusicBrainzConfigSetting(name) {
		return "", fmt.Errorf("MusicBrainz configuration must be updated as a group")
	}
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if firstPublicationPlanningSetting(name) {
			if err := lockToolsMoveGateExclusive(ctx, tx); err != nil {
				return err
			}
			if err := guardLyricsPolicyWrite(ctx, tx, name, &value, true); err != nil {
				return err
			}
		}
		if name == appsettings.OutputDirectoryKey {
			_, err := tx.NewRaw(`INSERT INTO app_setting(setting_name,setting_value) VALUES (?,?)
				ON CONFLICT (setting_name) DO NOTHING RETURNING `+visibleSettingWake, name, value).Exec(ctx)
			return err
		}
		_, err := tx.NewInsert().Model(&AppSetting{Name: name, Value: value}).On("CONFLICT (setting_name) DO NOTHING").Exec(ctx)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("set setting %q if absent: %w", name, err)
	}
	persisted, _, err := r.Get(ctx, name)
	return persisted, err
}

func isMusicBrainzSecretSetting(name string) bool {
	return name == appsettings.MusicBrainzBasicAuthUsernameKey || name == appsettings.MusicBrainzBasicAuthPasswordKey
}

func isMusicBrainzConfigSetting(name string) bool {
	switch name {
	case appsettings.MusicBrainzModeKey, appsettings.MusicBrainzBaseURLKey, appsettings.MusicBrainzConfigIdentityKey:
		return true
	default:
		return isMusicBrainzSecretSetting(name)
	}
}

// InitializePlatform serializes first starts and persists both immutable keys together.
// An existing partial platform is diagnosed rather than silently completed.
func (r *SettingsRepository) InitializePlatform(ctx context.Context, goos, goarch string) (string, string, bool, error) {
	var persistedOS, persistedArch string
	complete := false
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext(?))", "instance-platform"); err != nil {
			return fmt.Errorf("lock instance platform: %w", err)
		}
		read := func(name string) (string, bool, error) {
			var setting AppSetting
			err := tx.NewSelect().Model(&setting).Where("setting_name = ?", name).Scan(ctx)
			if err == sql.ErrNoRows {
				return "", false, nil
			}
			if err != nil {
				return "", false, fmt.Errorf("read instance platform setting %q: %w", name, err)
			}
			return setting.Value, true, nil
		}
		var hasOS, hasArch bool
		var err error
		persistedOS, hasOS, err = read("instance.goos")
		if err != nil {
			return err
		}
		persistedArch, hasArch, err = read("instance.goarch")
		if err != nil {
			return err
		}
		if hasOS != hasArch {
			return nil
		}
		if !hasOS {
			for _, setting := range []AppSetting{
				{Name: "instance.goos", Value: goos},
				{Name: "instance.goarch", Value: goarch},
			} {
				if _, err := tx.NewInsert().Model(&setting).Exec(ctx); err != nil {
					return fmt.Errorf("initialize instance platform: %w", err)
				}
			}
			persistedOS, persistedArch = goos, goarch
		}
		complete = true
		return nil
	})
	return persistedOS, persistedArch, complete, err
}

func (r *SettingsRepository) CompleteSetupOnce(ctx context.Context, value string) error {
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockToolsMoveGateShared(ctx, tx); err != nil {
			return fmt.Errorf("lock tools move gate: %w", err)
		}
		if err := lockSetupCompletion(ctx, tx); err != nil {
			return fmt.Errorf("lock setup completion: %w", err)
		}
		if err := lockInstallationPackages(ctx, tx, "ffmpeg", "fpcalc"); err != nil {
			return fmt.Errorf("lock active installations: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext(?))", "musicbrainz-config"); err != nil {
			return fmt.Errorf("lock MusicBrainz configuration: %w", err)
		}
		var completedAt string
		completionErr := tx.NewRaw("SELECT setting_value FROM app_setting WHERE setting_name = ?", "setup_completed_at").Scan(ctx, &completedAt)
		if completionErr != nil && completionErr != sql.ErrNoRows {
			return fmt.Errorf("read setup completion: %w", completionErr)
		}
		if completionErr == sql.ErrNoRows {
			for _, kind := range []string{"ffmpeg", "fpcalc"} {
				if err := refuseAmbiguousReadyInstallationsTx(ctx, tx, kind); err != nil {
					return fmt.Errorf("complete setup: %w", err)
				}
			}
		}
		_, err := tx.NewInsert().Model(&AppSetting{Name: "setup_completed_at", Value: value}).
			On("CONFLICT (setting_name) DO NOTHING").Exec(ctx)
		if err != nil {
			return fmt.Errorf("complete setup: %w", err)
		}
		return nil
	})
}

// CompleteSetupIfCurrent commits only the generation checked by the final
// command. No network or filesystem work runs inside this transaction.
func (r *SettingsRepository) CompleteSetupIfCurrent(ctx context.Context, expected map[string]string, value string) error {
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockToolsMoveGateShared(ctx, tx); err != nil {
			return fmt.Errorf("lock tools move gate: %w", err)
		}
		// Match install admission and activation: completion, package locks, then rows.
		// The MusicBrainz lock also protects absent/default configuration keys.
		if err := lockSetupCompletion(ctx, tx); err != nil {
			return fmt.Errorf("lock setup completion: %w", err)
		}
		if err := lockInstallationPackages(ctx, tx, "ffmpeg", "fpcalc"); err != nil {
			return fmt.Errorf("lock active installations: %w", err)
		}
		for _, name := range []string{"musicbrainz-config"} {
			if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext(?))", name); err != nil {
				return fmt.Errorf("lock setup requirement %q: %w", name, err)
			}
		}
		var completedAt string
		completionErr := tx.NewRaw("SELECT setting_value FROM app_setting WHERE setting_name = ?", "setup_completed_at").Scan(ctx, &completedAt)
		if completionErr != nil && completionErr != sql.ErrNoRows {
			return fmt.Errorf("read setup completion: %w", completionErr)
		}
		firstCompletion := completionErr == sql.ErrNoRows
		if firstCompletion {
			for _, kind := range []string{"ffmpeg", "fpcalc"} {
				if err := refuseAmbiguousReadyInstallationsTx(ctx, tx, kind); err != nil {
					return fmt.Errorf("complete setup: %w", err)
				}
			}
		}
		// Active IDs and their records stay locked until completion commits.
		// Recheck readiness here because workers can update installation rows
		// without writing a setting.
		for _, required := range []struct {
			kind, key   string
			executables []string
		}{
			{"ffmpeg", "active_ffmpeg_installation_id", []string{"ffmpeg", "ffprobe"}},
			{"fpcalc", "active_fpcalc_installation_id", []string{"fpcalc"}},
		} {
			var installation ToolInstallation
			if err := tx.NewSelect().Model(&installation).Where("id = ?", expected[required.key]).
				For("SHARE").Scan(ctx); err != nil {
				return fmt.Errorf("lock active %s installation: %w", required.kind, err)
			}
			if installation.PackageKind != required.kind || installation.State != "ready" ||
				installation.PlatformGOOS != expected["instance.goos"] || installation.PlatformGOARCH != expected["instance.goarch"] ||
				installation.VerifiedAt == nil {
				return fmt.Errorf("active %s installation is not verified and ready for this platform", required.kind)
			}
			var versions map[string]string
			if err := json.Unmarshal(installation.ExecutableVerificationOutput, &versions); err != nil {
				return fmt.Errorf("read active %s executable verification: %w", required.kind, err)
			}
			for _, executable := range required.executables {
				if installation.PlatformGOOS == "windows" {
					executable += ".exe"
				}
				if strings.TrimSpace(versions[executable]) == "" {
					return fmt.Errorf("active %s installation has no verified %s", required.kind, executable)
				}
			}
		}
		names := make([]string, 0, len(expected))
		for name := range expected {
			names = append(names, name)
		}
		slices.Sort(names)
		var current []AppSetting
		if err := tx.NewSelect().Model(&current).Where("setting_name IN (?)", bun.List(names)).
			Order("setting_name").For("UPDATE").Scan(ctx); err != nil {
			return fmt.Errorf("lock current setup settings: %w", err)
		}
		values := map[string]string{"musicbrainz_mode": "public", "musicbrainz_base_url": "", "musicbrainz_config_identity": ""}
		for _, setting := range current {
			values[setting.Name] = setting.Value
		}
		for name, checked := range expected {
			if saved, exists := values[name]; !exists || saved != checked {
				return fmt.Errorf("%w: setup configuration changed during final check", appsettings.ErrSettingsConflict)
			}
		}
		if firstCompletion {
			// Completion is admitted only for the verified generation that was
			// checked: the identity must still be the expected one, its
			// verification must be present, and the served catalog must have
			// been published for that exact identity.
			identity := values[appsettings.MusicBrainzConfigIdentityKey]
			if identity == "" || identity != expected[appsettings.MusicBrainzConfigIdentityKey] {
				return fmt.Errorf("%w: setup MusicBrainz configuration changed during completion", appsettings.ErrSettingsConflict)
			}
			if _, err := uuid.Parse(identity); err != nil {
				return fmt.Errorf("%w: setup MusicBrainz configuration identity is invalid", appsettings.ErrSettingsConflict)
			}
			_, verified, err := readSetupMusicBrainzConfiguration(ctx, tx)
			if err != nil {
				return err
			}
			if !verified {
				return fmt.Errorf("%w: setup MusicBrainz verification is missing for this configuration", appsettings.ErrSettingsConflict)
			}
			var published *string
			var publishedAt *time.Time
			if err := tx.NewRaw(`SELECT published_configuration_identity, updated_at FROM genre_catalog WHERE singleton=true FOR UPDATE`).Scan(ctx, &published, &publishedAt); err != nil {
				return fmt.Errorf("read genre catalog setup publication: %w", err)
			}
			if published == nil || *published != identity || publishedAt == nil {
				return fmt.Errorf("complete setup: %w", appsettings.ErrSetupGenreCatalogNotReady)
			}
			deadline := publishedAt.Add(7 * 24 * time.Hour)
			if _, err := tx.NewRaw(`UPDATE genre_catalog SET refresh_due_at=? WHERE singleton=true AND refresh_due_at IS NULL`, deadline).Exec(ctx); err != nil {
				return fmt.Errorf("seed genre catalog refresh deadline: %w", err)
			}
		}
		if _, err := tx.NewInsert().Model(&AppSetting{Name: "musicbrainz_verified_at", Value: value}).
			On("CONFLICT (setting_name) DO UPDATE").Set("setting_value = EXCLUDED.setting_value").
			Set("updated_at = now()").Exec(ctx); err != nil {
			return fmt.Errorf("record final MusicBrainz verification: %w", err)
		}
		if _, err := tx.NewInsert().Model(&AppSetting{Name: "setup_completed_at", Value: value}).
			On("CONFLICT (setting_name) DO NOTHING").Exec(ctx); err != nil {
			return fmt.Errorf("complete setup: %w", err)
		}
		return nil
	})
}

func (r *SettingsRepository) GetMediaSettings(ctx context.Context) (map[string]string, error) {
	var rows []AppSetting
	if err := r.db.NewSelect().Model(&rows).Where("setting_name IN (?, ?)", appsettings.MediaPolicyKey, appsettings.LRCLIBEnabledKey).Scan(ctx); err != nil {
		return nil, err
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		values[row.Name] = row.Value
	}
	return values, nil
}
