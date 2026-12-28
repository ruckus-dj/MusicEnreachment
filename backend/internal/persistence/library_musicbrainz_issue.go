package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const libraryMusicBrainzConflictReason = `CASE
	WHEN issue.merge_conflict_fetch_order=issue.fetch_order THEN COALESCE(issue.merge_conflict_reason,'')
	WHEN issue.entity_kind='release' AND EXISTS (SELECT 1 ` + musicBrainzRetiredReleaseFrom + `
		AND previous.provider_id=source.provider_id AND previous.provider_key=issue.replacement_mbid::text)
	THEN 'target_manually_retired'
	WHEN issue.entity_kind IN ('artist','recording') AND EXISTS (
		SELECT 1 ` + musicBrainzRetiredEntityFrom + `
		AND receipt.provider_id=source.provider_id AND receipt.entity_kind=issue.entity_kind
		AND (receipt.entity_kind='artist' AND EXISTS (
			SELECT 1 FROM provider_artist a WHERE a.provider_id=receipt.provider_id
			AND a.id=receipt.old_provider_entity_id AND a.provider_key=issue.replacement_mbid::text)
		OR receipt.entity_kind='recording' AND EXISTS (
			SELECT 1 FROM provider_recording a WHERE a.provider_id=receipt.provider_id
			AND a.id=receipt.old_provider_entity_id AND a.provider_key=issue.replacement_mbid::text)))
	THEN 'target_manually_retired'
	WHEN target.status='not_found' THEN 'replacement_target_not_found'
	WHEN target.status='replacement_pending' OR target_alias.old_mbid IS NOT NULL THEN 'target_is_alias_or_cycle'
	ELSE '' END`

const libraryMusicBrainzIssueSource = `FROM musicbrainz_lookup_issue issue
	JOIN provider_source source ON source.id=issue.provider_source_id AND source.configuration_identity=issue.configuration_identity
	JOIN provider ON provider.id=source.provider_id AND provider.code='musicbrainz'
	JOIN app_setting setting ON setting.setting_name='musicbrainz_config_identity' AND setting.setting_value=issue.configuration_identity
	LEFT JOIN musicbrainz_lookup_issue target ON target.provider_source_id=issue.provider_source_id
		AND target.configuration_identity=issue.configuration_identity
		AND target.entity_kind=issue.entity_kind AND target.mbid=issue.replacement_mbid
	LEFT JOIN musicbrainz_accepted_alias target_alias ON target_alias.provider_id=source.provider_id
		AND target_alias.entity_kind=issue.entity_kind AND target_alias.old_mbid=issue.replacement_mbid`

const libraryMusicBrainzRematchAllowed = `(issue.entity_kind IN ('release','artist','recording') AND (issue.status='not_found' OR
	(issue.status='replacement_pending' AND (` + libraryMusicBrainzConflictReason + `) <> '')))`

// readLibraryMusicBrainzIssue only reports observations for an exact, current
// binding and the active provider configuration.
func readLibraryMusicBrainzIssue(ctx context.Context, db bun.IDB, kind, mbid string) (*MusicBrainzLookupIssue, error) {
	if mbid == "" {
		return nil, nil
	}
	issue := new(MusicBrainzLookupIssue)
	err := db.NewRaw(`SELECT issue.status, COALESCE(issue.replacement_mbid::text, ''), issue.observed_at,
		`+libraryMusicBrainzConflictReason+`, `+libraryMusicBrainzRematchAllowed+` `+libraryMusicBrainzIssueSource+`
		WHERE issue.entity_kind=? AND issue.mbid=?
		ORDER BY issue.observed_at DESC, issue.provider_source_id LIMIT 1`, kind, mbid).
		Scan(ctx, &issue.Status, &issue.ReplacementMBID, &issue.ObservedAt, &issue.ConflictReason, &issue.CanRematch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read library MusicBrainz lookup issue: %w", err)
	}
	return issue, nil
}

func musicBrainzRecordingLinkMBID(links []LibraryCatalogProviderLink) string {
	var key string
	found := false
	for _, link := range links {
		if link.ProviderCode != "musicbrainz" {
			continue
		}
		if found {
			return ""
		}
		found = true
		key = link.ProviderKey
	}
	id, err := uuid.Parse(key)
	if err != nil || id == uuid.Nil || !strings.EqualFold(key, id.String()) {
		return ""
	}
	return id.String()
}

func readLibraryRecordingIssues(ctx context.Context, db bun.IDB, links map[uuid.UUID][]LibraryCatalogProviderLink) (map[uuid.UUID]*MusicBrainzLookupIssue, error) {
	bindings := make(map[uuid.UUID]string, len(links))
	var mbids []string
	for id, providerLinks := range links {
		if mbid := musicBrainzRecordingLinkMBID(providerLinks); mbid != "" {
			bindings[id] = mbid
			mbids = append(mbids, mbid)
		}
	}
	result := make(map[uuid.UUID]*MusicBrainzLookupIssue)
	if len(mbids) == 0 {
		return result, nil
	}
	var rows []struct {
		MBID uuid.UUID `bun:"mbid"`
		MusicBrainzLookupIssue
	}
	err := db.NewRaw(`SELECT DISTINCT ON (issue.mbid) issue.mbid, issue.status,
		COALESCE(issue.replacement_mbid::text, '') AS replacement_mbid, issue.observed_at,
		`+libraryMusicBrainzConflictReason+` AS conflict_reason, `+libraryMusicBrainzRematchAllowed+` AS can_rematch `+libraryMusicBrainzIssueSource+`
		WHERE issue.entity_kind='recording' AND issue.mbid IN (?)
		ORDER BY issue.mbid, issue.observed_at DESC, issue.provider_source_id`, bun.List(mbids)).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("read library recording MusicBrainz issues: %w", err)
	}
	byMBID := make(map[string]*MusicBrainzLookupIssue, len(rows))
	for i := range rows {
		byMBID[rows[i].MBID.String()] = &rows[i].MusicBrainzLookupIssue
	}
	for id, mbid := range bindings {
		result[id] = byMBID[mbid]
	}
	return result, nil
}
