package persistence

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// Check the direct lookup, not just a discovery row or another source's
// registry projection. The moving cutoff itself must never enter the token.
func (plan *catalogMatchPlan) releaseProof(ctx context.Context, tx bun.Tx, source catalogdb.Source) (string, string, error) {
	var key, version string
	err := tx.NewRaw(`SELECT r.provider_key,jsonb_build_array(e.content_revision,e.fetch_order,
		e.last_successful_check_at,c.accepted_generation,c.accepted_payload_sha256,policy.hours)::text
		FROM provider_release r JOIN provider_source_entity e ON e.provider_id=r.provider_id
			AND e.provider_source_id=? AND e.entity_kind='release' AND e.provider_key=r.provider_key
		JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id AND c.provider_id=e.provider_id
			AND c.cache_key='release-lookup:'||e.provider_key
		CROSS JOIN (SELECT COALESCE((SELECT setting_value::integer FROM app_setting WHERE setting_name=?),?) AS hours) policy
		WHERE r.id=? AND r.provider_id=? AND e.authority=3 AND e.complete AND e.content_revision>0
			AND policy.hours BETWEEN ? AND ?
			AND e.last_successful_check_at>=statement_timestamp()-policy.hours*interval '1 hour'
			AND c.accepted_configuration_identity=? AND c.accepted_generation IS NOT NULL
			AND c.accepted_payload_sha256 IS NOT NULL AND e.raw_source=c.payload AND lower(c.payload->>'id')=r.provider_key
			AND NOT EXISTS (SELECT FROM musicbrainz_lookup_issue i WHERE i.provider_source_id=e.provider_source_id
				AND i.configuration_identity=c.accepted_configuration_identity AND i.entity_kind='release' AND i.mbid::text=e.provider_key)
			AND NOT EXISTS (SELECT FROM musicbrainz_accepted_alias a WHERE a.provider_id=r.provider_id
				AND a.entity_kind='release' AND a.old_provider_key=r.binding_provider_key)`,
		source.ID, appsettings.MusicBrainzMetadataTTLHoursKey, appsettings.DefaultMusicBrainzMetadataTTLHours,
		plan.preview.EditionID, source.ProviderID, appsettings.MinMusicBrainzMetadataTTLHours, appsettings.MaxMusicBrainzMetadataTTLHours,
		source.ConfigurationIdentity).Scan(ctx, &key, &version)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !providerValidMBID(key) {
		return "", "", ErrMatchingCanonicalGraphUnavailable
	}
	return key, version, err
}

func (plan *catalogMatchPlan) projection(ctx context.Context, tx bun.Tx, source catalogdb.Source, locked bool) (ProviderMatchingSnapshot, string, error) {
	var snapshot ProviderMatchingSnapshot
	id := plan.preview.EditionID
	if plan.provider == localProviderID {
		local, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, []uuid.UUID{id})
		snapshot.Source.ProviderID = localProviderID
		snapshot.Releases = local.Releases
		return snapshot, local.Digest, err
	}
	key, version, err := plan.releaseProof(ctx, tx, source)
	if err != nil {
		return snapshot, "", err
	}
	proven, err := readMusicBrainzManualSnapshotTracks(ctx, tx, source.ID, source.ProviderID, id, key)
	if err != nil {
		return snapshot, "", err
	}
	snapshot, err = readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, source.Endpoint, source.ConfigurationIdentity, []string{key}, nil, false)
	if err != nil {
		return snapshot, "", err
	}
	if snapshot.Source.ID != source.ID || snapshot.CanonicalDependencies == nil || len(snapshot.Releases) != 1 ||
		len(proven) == 0 || len(proven) != len(snapshot.Releases[0].Tracks) {
		return snapshot, "", ErrMatchingCanonicalGraphUnavailable
	}
	for _, track := range snapshot.Releases[0].Tracks {
		if proven[[2]int{track.Medium, track.Position}].TrackID != track.ID {
			return snapshot, "", ErrMatchingCanonicalGraphUnavailable
		}
	}
	if locked {
		// An explicit correction may reuse a manually retired release. The
		// automatic dependency validator would also reject recording aliases.
		cards := make(map[graphIdentity]bool)
		for _, ref := range snapshot.CanonicalDependencies.Entities {
			cards[graphIdentity{ref.Kind, ref.MBID}] = true
		}
		if err := lockMatchingCards(ctx, tx, source.ID, cards, true); err != nil {
			return snapshot, "", err
		}
		fresh, err := readCanonicalMusicBrainzMatchingSnapshot(ctx, tx, source.Endpoint, source.ConfigurationIdentity, []string{key}, nil, false)
		if err != nil {
			return snapshot, "", err
		}
		if fresh.AcceptedProjectionRevision != snapshot.AcceptedProjectionRevision {
			return snapshot, "", ErrCatalogMatchStale
		}
		snapshot = fresh
	}
	return snapshot, version, nil
}

func (plan *catalogMatchPlan) targets(ctx context.Context, tx bun.Tx, release catalogdb.MatchingRelease) error {
	var aliases []struct{ OldProviderKey, TargetProviderKey string }
	if err := tx.NewRaw(`SELECT a.old_provider_key,a.target_provider_key FROM musicbrainz_accepted_alias a
		JOIN provider p ON p.id=a.provider_id AND p.code='musicbrainz'
		WHERE a.entity_kind='recording' AND a.old_provider_key IN (
			SELECT r.binding_provider_key FROM provider_release_track t JOIN provider_recording r ON r.id=t.recording_id
			WHERE t.release_id=? AND r.provider_id=p.id
			UNION SELECT r.binding_provider_key FROM provider_source_release_track t JOIN provider_recording r ON r.id=t.recording_id
			WHERE t.release_id=? AND r.provider_id=p.id)`, release.ID, release.ID).Scan(ctx, &aliases); err != nil {
		return err
	}
	canonical := make(map[string]string)
	for _, alias := range aliases {
		canonical[alias.OldProviderKey] = alias.TargetProviderKey
	}
	for _, track := range release.Tracks {
		code, key, title := "musicbrainz", strings.ToLower(track.RecordingProviderKey), track.TrackTitle
		var id uuid.UUID
		if local := track.Local; local != nil {
			id = local.ID
			if local.ProviderID == localProviderID {
				code = "local"
			} else if !local.MusicBrainz {
				code = ""
			}
			if local.TitleOverride != nil {
				title = *local.TitleOverride
			}
		}
		if title == "" {
			title = track.RecordingTitle
		}
		if next := canonical[key]; code == "musicbrainz" && next != "" {
			key = next
		}
		plan.preview.Targets = append(plan.preview.Targets, CatalogMatchTarget{
			ProviderTrackID: track.ID, Medium: track.Medium + 1, Position: track.Position + 1,
			DisplayedNumber: track.DisplayedNumber, Title: title,
			Recording: catalogRecording(code, id, key, track.RecordingTitle),
		})
	}
	return nil
}

// Capture both directions, including negative ownership, gaps and detached
// editions. The same CAS used by merge checks pre-write revisions even after
// writeCatalogBinding has advanced some of the rows in our transaction.
func (plan *catalogMatchPlan) revisions(ctx context.Context, tx bun.Tx, source catalogdb.Source) (string, error) {
	preview := &plan.preview
	var observations []catalogEdgeObservation
	err := tx.NewRaw(`WITH positions AS (SELECT * FROM release_track WHERE release_id=?),
		editions AS (SELECT ?::uuid AS id UNION SELECT provider_release_id FROM metadata_edition WHERE release_id=?
			UNION SELECT provider_release_id FROM provider_local_release WHERE local_release_id=?),
		tracks AS (SELECT id FROM provider_release_track WHERE release_id IN (SELECT id FROM editions)),
		keys(scope,owner_id) AS (
			SELECT 'edition',?::uuid UNION SELECT 'provider_release',id FROM editions
			UNION SELECT 'release_layout',id FROM editions UNION SELECT 'provider_track',id FROM tracks
			UNION SELECT 'track_layout',id FROM tracks UNION SELECT 'track_binding',track_id FROM positions
			UNION SELECT 'recording_binding',recording_id FROM positions WHERE recording_id IS NOT NULL)
		SELECT scope,owner_id,COALESCE(revision,0) AS revision FROM keys LEFT JOIN catalog_edge_revision USING(scope,owner_id)
		UNION ALL SELECT DISTINCT 'track_edition',p.track_id,COALESCE(t.revision,0) FROM positions p
			LEFT JOIN track_edition_revision t ON t.track_id=p.track_id ORDER BY scope,owner_id`,
		preview.ReleaseID, preview.EditionID, preview.ReleaseID, preview.ReleaseID, preview.ReleaseID).Scan(ctx, &observations)
	if err != nil {
		return "", err
	}
	for _, edge := range observations {
		if edge.Revision < 1 {
			preview.block(uuid.Nil, "missing_graph_revision")
			break
		}
		if edge.Scope == "track_edition" {
			plan.proof.layout.trackEditions = append(plan.proof.layout.trackEditions, musicBrainzTrackEditionRevision{edge.OwnerID, edge.Revision})
		} else {
			plan.proof.layout.catalogEdges = append(plan.proof.layout.catalogEdges, edge)
		}
	}
	var keys []string
	if err := tx.NewRaw(`SELECT binding_provider_key FROM provider_release WHERE provider_id=?
		AND (id=? OR id IN (SELECT provider_release_id FROM provider_local_release WHERE local_release_id=?))
		ORDER BY binding_provider_key`, plan.provider, preview.EditionID, preview.ReleaseID).Scan(ctx, &keys); err != nil {
		return "", err
	}
	plan.proof.graph.providerID = plan.provider
	if err := plan.proof.graph.observe(ctx, tx, "release", keys...); err != nil {
		return "", err
	}
	if plan.provider == source.ProviderID {
		plan.proof.evidence.sourceID = source.ID
		if err := plan.proof.evidence.observe(ctx, tx, "release", keys...); err != nil {
			return "", err
		}
	}
	var versions []int64
	for _, key := range keys {
		k := graphIdentity{"release", key}
		versions = append(versions, plan.proof.graph.observed[k], plan.proof.evidence.observed[k])
	}
	return metadataDigest(observations, keys, versions)
}
