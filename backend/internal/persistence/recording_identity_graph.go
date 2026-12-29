package persistence

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type recordingIdentityOwners struct {
	ProviderID, OldEntityID, TargetEntityID  uuid.UUID
	OldKey, TargetKey, OldTitle, TargetTitle string
	OldOwner, TargetOwner                    uuid.UUID
	Method, Origin, Version                  string
	Aliased                                  bool
}

// Resolve both public IDs in the requested namespace. Never interpret a Local
// registry UUID as a library recording, or a registry UUID as an MBID.
func readRecordingIdentityOwners(ctx context.Context, tx bun.Tx, i RecordingIdentityIntent) (recordingIdentityOwners, error) {
	var owners recordingIdentityOwners
	err := tx.NewRaw(`SELECT p.id AS provider_id,a.id AS old_entity_id,b.id AS target_entity_id,
		a.provider_key AS old_key,b.provider_key AS target_key,a.title AS old_title,b.title AS target_title,
		x.local_recording_id AS old_owner,y.local_recording_id AS target_owner,x.method,x.decision_origin AS origin,
		x.xmin::text AS version,EXISTS (SELECT FROM musicbrainz_accepted_alias z WHERE z.provider_id=p.id
			AND z.entity_kind='recording' AND z.old_provider_key IN (a.binding_provider_key,b.binding_provider_key)) AS aliased
		FROM provider p
		LEFT JOIN provider_recording a ON a.provider_id=p.id AND
			((p.code='local' AND a.id=?) OR (p.code='musicbrainz' AND a.provider_key=?))
		LEFT JOIN provider_recording b ON b.provider_id=p.id AND
			((p.code='local' AND b.id=?) OR (p.code='musicbrainz' AND b.provider_key=?))
		LEFT JOIN provider_local_recording x ON (x.provider_id,x.provider_recording_id,x.binding_provider_key)
			=(p.id,a.id,a.binding_provider_key)
		LEFT JOIN provider_local_recording y ON y.provider_id=p.id AND y.provider_recording_id=b.id
		WHERE p.code=?`, i.CurrentID, i.CurrentID.String(), i.TargetID, i.TargetID.String(), i.Provider).Scan(ctx, &owners)
	return owners, err
}

func (plan *recordingIdentityPlan) observe(ctx context.Context, tx bun.Tx) error {
	s, o := plan.scope, plan.owners
	// The merge reader also covers inactive source layouts and unbound
	// registry tracks. For Local the two keys are opaque registry strings.
	roots := musicBrainzMergeContext{
		Kind: "recording", ProviderID: s.ProviderID, OldMBID: s.OldKey, TargetMBID: s.TargetKey,
		OldProviderEntityID: s.OldEntityID, TargetProviderEntityID: s.TargetEntityID,
		OldOwnerID: o.OldOwner, TargetOwnerID: o.TargetOwner,
	}
	layout, err := observeCatalogCompatibilityScope(ctx, tx, roots, true)
	if catalogConfirmationBusy(err) {
		return err
	}
	if errors.Is(err, errMusicBrainzMergeStale) {
		plan.block("missing_snapshot")
		return nil
	}
	if err != nil {
		return err
	}
	var editions []catalogEdgeObservation
	err = tx.NewRaw(`WITH albums AS (SELECT DISTINCT release_id FROM release_track WHERE recording_id=?),
		editions AS (SELECT provider_release_id AS id FROM metadata_edition JOIN albums USING(release_id)
			UNION SELECT provider_release_id FROM provider_local_release WHERE local_release_id IN (SELECT release_id FROM albums)),
		keys(scope,owner_id) AS (SELECT 'edition',release_id FROM albums
			UNION SELECT 'provider_release',id FROM editions UNION SELECT 'release_layout',id FROM editions)
		SELECT scope,owner_id,COALESCE(revision,0) AS revision FROM keys
		LEFT JOIN catalog_edge_revision USING(scope,owner_id) ORDER BY scope,owner_id`, s.RecordingID).Scan(ctx, &editions)
	if err != nil {
		return err
	}
	for _, edge := range editions {
		if edge.Revision < 1 {
			plan.block("missing_snapshot")
			return nil
		}
	}
	layout.catalogEdges = append(layout.catalogEdges, editions...)
	plan.proof.layout = layout
	if s.Locked {
		// Inserting a hidden pair takes KEY SHARE on its registry track.
		// Protect empty maps too. A concurrent layout change that introduced
		// another track must pass the original recording_layout CAS.
		var tracks []uuid.UUID
		for _, edge := range layout.catalogEdges {
			if edge.Scope == "provider_track" {
				tracks = append(tracks, edge.OwnerID)
			}
		}
		if len(tracks) != 0 {
			if _, err := tx.ExecContext(ctx, `SELECT id FROM provider_release_track
				WHERE id IN (?) ORDER BY id FOR UPDATE NOWAIT`, bun.List(tracks)); err != nil {
				return err
			}
		}
	}
	// The same set of keys can describe different predecessor mappings.
	var aliases []struct{ OldProviderKey, TargetProviderKey string }
	err = tx.NewRaw(`SELECT old_provider_key,target_provider_key FROM musicbrainz_accepted_alias
		WHERE provider_id=? AND entity_kind='recording' AND target_provider_key IN (?,?)
		ORDER BY old_provider_key`, s.ProviderID, s.OldKey, s.TargetKey).Scan(ctx, &aliases)
	if err != nil {
		return err
	}
	keys := []string{s.OldKey, s.TargetKey}
	for _, alias := range aliases {
		keys = append(keys, alias.OldProviderKey)
	}
	slices.Sort(keys)
	plan.proof.graph.providerID = s.ProviderID
	if err := plan.proof.graph.observe(ctx, tx, "recording", keys...); err != nil {
		return err
	}
	if s.Provider == "musicbrainz" && s.Source.ID != uuid.Nil {
		plan.proof.evidence.sourceID = s.Source.ID
		if err := plan.proof.evidence.observe(ctx, tx, "recording", keys...); err != nil {
			return err
		}
	}
	var versions []int64
	for _, key := range keys {
		versions = append(versions, plan.proof.graph.observed[graphIdentity{"recording", strings.ToLower(key)}],
			plan.proof.evidence.observed[graphIdentity{"recording", key}])
	}
	plan.graph, err = metadataDigest(layout.catalogEdges, layout.trackEditions, aliases, keys, versions)
	return err
}

// Effective publication dependencies omit hidden album pairs. Check every
// saved and live pair as well, including Local tracks pointing at MB records.
func (plan *recordingIdentityPlan) foreign(ctx context.Context, tx bun.Tx) (bool, error) {
	s := plan.scope
	deps, err := readPublicationBindingPositions(ctx, tx, "recording", s.ProviderID,
		[]uuid.UUID{s.RecordingID}, []uuid.UUID{s.OldEntityID, s.TargetEntityID})
	if err != nil {
		return false, err
	}
	ids := make([]uuid.UUID, len(plan.preview.Positions))
	for j, p := range plan.preview.Positions {
		ids[j] = p.PositionID
	}
	slices.SortFunc(ids, compareMatchingUUIDs)
	if !slices.Equal(ids, deps) {
		return true, nil
	}
	return recordingBindingIncompatible(ctx, tx, s.ProviderID, s.OldEntityID, s.TargetEntityID,
		s.CurrentID.String(), s.TargetID.String(), s.RecordingID, true)
}
