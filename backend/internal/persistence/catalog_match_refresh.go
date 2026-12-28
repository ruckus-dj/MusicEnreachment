package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

type CatalogMatchRefreshRequest struct {
	RequestID         uuid.UUID `json:"request_id"`
	LookupOperationID uuid.UUID `json:"lookup_operation_id"`
	RefreshToken      string    `json:"refresh_token" pattern:"^[0-9a-f]{64}$"`
}

type CatalogMatchRefreshIntent struct {
	CatalogMatchRefreshRequest
	ReleaseID     uuid.UUID `json:"release_id"`
	EditionID     uuid.UUID `json:"edition_id"`
	Authority     string    `json:"authority"`
	OutputEpoch   uuid.UUID `json:"output_epoch"`
	OwnerRevision int64     `json:"owner_revision"`
}

type CatalogMatchRefreshAction struct {
	Action       string    `json:"action" enum:"standard,accepted,unavailable"`
	Reason       string    `json:"reason"`
	EditionID    uuid.UUID `json:"edition_id"`
	MBID         uuid.UUID `json:"mbid"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	Warning      string    `json:"warning,omitempty"`
}

type catalogRefreshTarget struct {
	CatalogMatchRefreshAction
	source        catalogdb.Source
	revision      int64
	outputEpoch   uuid.UUID
	ownerRevision int64
}

func (repository *LibraryRepository) CatalogMatchRefreshAction(ctx context.Context, release, lookup uuid.UUID) (CatalogMatchRefreshAction, error) {
	var target catalogRefreshTarget
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		target, err = readCatalogRefreshTarget(ctx, tx, release, lookup, catalogRefreshQuestion{})
		return err
	})
	return target.CatalogMatchRefreshAction, err
}

// Only a delivery checked against the running operation may supply admittedMBID.
// Admission itself must still pin the rejected lookup through enqueue.
type catalogRefreshQuestion struct {
	admittedMBID string
	lockLookup   bool
}

func readCatalogRefreshTarget(ctx context.Context, tx bun.Tx, release, lookup uuid.UUID, question catalogRefreshQuestion) (catalogRefreshTarget, error) {
	var t catalogRefreshTarget
	source, err := catalogMatchSource(ctx, tx, release)
	if err != nil {
		return t, err
	}
	t.source = source
	var live uuid.UUID
	var alias, accepted, foreign, cooling, proven bool
	var witness string
	query := `SELECT op.input_snapshot->>'mbid' AS provider_key FROM operation op
		WHERE op.id=? AND op.kind='provider_release_lookup' AND op.state='succeeded' AND op.stage=?
			AND NOT op.provider_explicit_refresh AND op.provider_result_epoch IS DISTINCT FROM op.provider_execution_epoch
			AND op.input_snapshot->>'catalog_match_release_id'=? AND op.input_snapshot->>'rematch_candidate' IS NULL
			AND op.provider_cache_key='release-lookup:'||(op.input_snapshot->>'mbid')
			AND op.provider_source_id=? AND op.provider_configuration_identity=?`
	args := []any{lookup, CatalogMatchRefreshRequiredStage, release.String(), source.ID, source.ConfigurationIdentity}
	if question.lockLookup {
		query += " FOR SHARE"
	} else if question.admittedMBID != "" {
		query = `SELECT ?::text AS provider_key`
		args = []any{question.admittedMBID}
	}
	// Both paths recompute authority and the entire live witness.
	args = append(args, release, source.ID, source.ProviderID, source.ConfigurationIdentity,
		appsettings.MusicBrainzMetadataTTLHoursKey, appsettings.DefaultMusicBrainzMetadataTTLHours, release, release)
	err = tx.NewRaw(`WITH question AS (`+query+`), target AS (
		SELECT r.id,r.provider_id,r.binding_provider_key,q.provider_key,
			?::uuid AS album,?::uuid AS source,'release-lookup:'||q.provider_key AS cache_key
		FROM question q LEFT JOIN provider_release r ON r.provider_id=? AND r.provider_key=q.provider_key
	)
	SELECT t.id,t.provider_key,b.local_release_id,
		t.binding_provider_key IS DISTINCT FROM t.provider_key OR t.provider_key<>t.provider_key::uuid::text
			OR EXISTS (SELECT FROM musicbrainz_accepted_alias a
			WHERE a.provider_id=t.provider_id AND a.entity_kind='release' AND a.old_provider_key=t.provider_key),
		EXISTS (SELECT FROM metadata_edition_track m WHERE m.release_id=t.album AND m.provider_id=t.provider_id
			AND m.provider_release_id=t.id),
		EXISTS (SELECT FROM metadata_edition d WHERE d.provider_release_id=t.id AND d.release_id<>t.album
			UNION ALL SELECT FROM provider_local_track l WHERE l.binding_release_id=t.id),
		EXISTS (SELECT FROM provider_musicbrainz_ttl_cooldown c WHERE c.provider_source_id=t.source
			AND c.configuration_identity=? AND c.operation_kind='provider_release_lookup'
			AND c.provider_cache_key=t.cache_key AND c.cooldown_until>clock_timestamp()),
		owner.revision IS NOT NULL AND layout.revision IS NOT NULL AND g.revision IS NOT NULL
			AND v.revision IS NOT NULL AND c.generation IS NOT NULL,
		album.revision,COALESCE(owner.revision,0),n.output_epoch,
		jsonb_build_array(album.revision,owner.revision,layout.revision,g.revision,v.revision,
			c.generation,c.accepted_generation,e.content_revision,e.fetch_order,e.last_successful_check_at,
			COALESCE((SELECT setting_value::integer FROM app_setting WHERE setting_name=?),?),
			(`+catalogMatchSavedSQL+`))::text
	FROM target t
	JOIN publication_namespace_state n ON n.singleton
	LEFT JOIN provider_local_release b ON b.provider_id=t.provider_id AND b.provider_release_id=t.id
	JOIN catalog_edge_revision album ON album.scope='edition' AND album.owner_id=t.album
	LEFT JOIN catalog_edge_revision owner ON owner.scope='provider_release' AND owner.owner_id=t.id
	LEFT JOIN catalog_edge_revision layout ON layout.scope='release_layout' AND layout.owner_id=t.id
	LEFT JOIN musicbrainz_graph_revision g ON g.provider_id=t.provider_id AND g.entity_kind='release' AND g.provider_key=t.provider_key
	LEFT JOIN musicbrainz_evidence_revision v ON v.provider_source_id=t.source AND v.entity_kind='release' AND v.provider_key=t.provider_key
	LEFT JOIN provider_source_entity e ON e.provider_source_id=t.source AND e.entity_kind='release' AND e.provider_key=t.provider_key
	LEFT JOIN provider_response_cache c ON c.provider_source_id=t.source AND c.cache_key=t.cache_key`,
		args...).Scan(ctx, &t.EditionID, &t.MBID, &live, &alias, &accepted, &foreign, &cooling, &proven, &t.revision, &t.ownerRevision, &t.outputEpoch, &witness)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrCatalogMatchStale
	}
	if err != nil {
		return t, err
	}
	t.Action = "unavailable"
	switch {
	case t.EditionID == uuid.Nil:
		t.Reason = "missing_edition"
	case alias || t.MBID == uuid.Nil:
		t.Reason = "noncanonical"
	case live != release && (live != uuid.Nil || foreign):
		t.Reason = "edition_owned"
	case live != release && !accepted:
		t.Reason = "no_accepted_map"
	case !proven:
		t.Reason = "missing_proof"
	case cooling:
		t.Reason = "cooldown"
	case live == release:
		t.Action, t.Reason = "standard", "live_binding"
		t.RefreshToken, err = metadataDigest("catalog_match/refresh/standard/v1", release, lookup,
			t.EditionID, t.MBID, source, t.outputEpoch, t.ownerRevision, witness)
	default:
		t.Action, t.Reason = "accepted", "accepted_map"
		t.RefreshToken, err = metadataDigest("catalog_match/refresh/v1", release, lookup, t.EditionID, t.MBID, source, witness)
	}
	if t.Action != "unavailable" {
		t.Warning = "Refreshing MusicBrainz metadata may republish files."
	}
	return t, err
}

var ErrCatalogMatchBusy = errors.New("independent MusicBrainz refresh in progress")

var errCatalogRefreshBusy = errors.New("catalog refresh lock contention")

func catalogRefreshLockError(err error) error {
	if deliverydiagnostic.SQLStateOf(err) == "55P03" {
		return errors.Join(errCatalogRefreshBusy, err)
	}
	return err
}

// LOCK must precede the first SELECT in the repeatable-read transaction.
// Both defaults may be absent. Row locks cannot detect a first insert.
// Never wait for a gate while holding the policy tables in reverse order.
func lockCatalogRefreshPolicy(ctx context.Context, tx bun.Tx) error {
	if _, err := tx.ExecContext(ctx, `LOCK TABLE app_setting,catalog_policy IN SHARE MODE NOWAIT`); err != nil {
		return catalogRefreshLockError(err)
	}
	var ready bool
	if err := tx.NewRaw(`SELECT pg_try_advisory_xact_lock_shared(?,?)
		AND pg_try_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`,
		toolsCoordinationNamespace, outputAdmissionGateKey).Scan(ctx, &ready); err != nil {
		return err
	}
	if !ready {
		return errCatalogRefreshBusy
	}
	return nil
}

// Read-committed callers read policy after locking both tables.
func lockCatalogRefresh(ctx context.Context, tx bun.Tx) error {
	_, err := tx.ExecContext(ctx, `LOCK TABLE app_setting,catalog_policy,provider_local_release,provider_local_track,
		metadata_edition,metadata_edition_track,musicbrainz_accepted_alias IN SHARE MODE NOWAIT`)
	return catalogRefreshLockError(err)
}

// Both confirms hold SHARE on provider_artist. Catalog match also protects
// absent lookup issues. Never wait for either table under the edition locks.
// Even an equal response runs the issue DELETE. Release credits, however,
// are identity-only and applyProviderGraph skips existing registry entries
// in this same repeatable-read snapshot.
func lockCatalogResponseWrites(ctx context.Context, tx bun.Tx, provider uuid.UUID, artists []ProviderArtist) error {
	tables := []string{"musicbrainz_lookup_issue"}
	if len(artists) != 0 {
		known, err := readProviderGraphIdentities(ctx, tx, provider, ProviderGraph{Artists: artists})
		if err != nil {
			return err
		}
		for _, artist := range artists {
			if _, ok := known[graphIdentity{"artist", artist.ProviderKey}]; !ok {
				tables = append(tables, "provider_artist")
				break
			}
		}
	}
	return catalogRefreshLockError(lockCatalogMatchWrites(ctx, tx, tables))
}

// The edition fence covers a newly accepted map even if no pair was visible.
// A confirm can hold the pair rows while waiting to write metadata_edition.
func lockCatalogResponse(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, mbid string) error {
	if ticket.catalogRefresh != nil {
		if err := lockCatalogRefresh(ctx, tx); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, `LOCK TABLE metadata_edition,metadata_edition_track IN SHARE MODE NOWAIT`); err != nil {
		return catalogRefreshLockError(err)
	}
	// Confirm can hold a linked release card without an accepted pair.
	// Even an unchanged response writes the card's last successful check.
	if _, err := tx.ExecContext(ctx, `SELECT provider_key FROM provider_source_entity
		WHERE provider_source_id=? AND provider_id=? AND entity_kind='release' AND provider_key=?
		FOR UPDATE NOWAIT`, ticket.ProviderSourceID, ticket.ProviderID, mbid); err != nil {
		return catalogRefreshLockError(err)
	}
	// The table guards above exclude decision writes. Do not wait for
	// an admission holding the edition fence before its decision insert.
	if err := withMetadataCAS(ctx, tx, func() error {
		_, err := tx.ExecContext(ctx, `INSERT INTO metadata_edition_fence(edition)
			SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?
			ON CONFLICT (edition) DO UPDATE SET edition=excluded.edition`, ticket.ProviderID, mbid)
		return err
	}); err != nil {
		return catalogRefreshLockError(err)
	}
	_, err := tx.ExecContext(ctx, `SELECT m.decision_id FROM metadata_edition_track m
		JOIN provider_release r ON r.id=m.provider_release_id
		WHERE r.provider_id=? AND r.provider_key=? ORDER BY m.decision_id,m.position_id FOR SHARE OF m NOWAIT`, ticket.ProviderID, mbid)
	return catalogRefreshLockError(err)
}

// Keep the observed revisions stable across the read-committed admission,
// reservation and issue paths. A rejected lookup already reserved this key.
func lockCatalogRefreshKey(ctx context.Context, tx bun.Tx, release, edition, source uuid.UUID, key string) error {
	var locked bool
	err := tx.NewRaw(`SELECT true FROM provider_release r
		JOIN provider_source s ON s.provider_id=r.provider_id
		JOIN provider_response_cache c ON c.provider_source_id=s.id AND c.cache_key=?
		JOIN catalog_edge_revision a ON a.scope='edition' AND a.owner_id=?
		JOIN catalog_edge_revision b ON b.scope='provider_release' AND b.owner_id=r.id
		JOIN catalog_edge_revision l ON l.scope='release_layout' AND l.owner_id=r.id
		JOIN musicbrainz_graph_revision g ON g.provider_id=r.provider_id AND g.entity_kind='release' AND g.provider_key=r.provider_key
		JOIN musicbrainz_evidence_revision v ON v.provider_source_id=s.id AND v.entity_kind='release' AND v.provider_key=r.provider_key
		JOIN release_track rt ON rt.release_id=a.owner_id
		JOIN track_publication p ON p.position_id=rt.id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
		WHERE r.id=? AND s.id=? AND 'release-lookup:'||r.provider_key=? LIMIT 1 FOR SHARE NOWAIT`,
		key, release, edition, source, key).Scan(ctx, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCatalogMatchStale
	}
	return catalogRefreshLockError(err)
}

func (intent CatalogMatchRefreshIntent) matches(t catalogRefreshTarget) bool {
	return intent.Authority == t.Action && intent.EditionID == t.EditionID &&
		(t.Action == "accepted" || t.Action == "standard" && intent.OwnerRevision == t.ownerRevision &&
			intent.OutputEpoch == t.outputEpoch && t.ownerRevision > 0 && t.outputEpoch != uuid.Nil)
}

func (intent CatalogMatchRefreshIntent) validate(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, token string, question catalogRefreshQuestion) (catalogRefreshTarget, error) {
	t, err := readCatalogRefreshTarget(ctx, tx, intent.ReleaseID, intent.LookupOperationID, question)
	if err != nil {
		if errors.Is(err, ErrCatalogDisabled) || errors.Is(err, ErrLibraryReleaseNotFound) || errors.Is(err, ErrCatalogMatchBlocked) {
			return t, ErrCatalogMatchStale
		}
		return t, err
	}
	if !intent.matches(t) || t.source.ID != ticket.ProviderSourceID ||
		t.source.ProviderID != ticket.ProviderID || t.source.ConfigurationIdentity != ticket.ConfigurationIdentity ||
		ticket.CacheKey != "release-lookup:"+t.MBID.String() || t.RefreshToken != token {
		return t, ErrCatalogMatchStale
	}
	return t, nil
}

// All catalog-match previews of this album include this edge, even when
// previewing another edition or Local. Invalidate them on reuse as well.
func (t catalogRefreshTarget) invalidate(ctx context.Context, tx bun.Tx, release uuid.UUID) error {
	return advanceCatalogEdgeRevisions(ctx, tx, []catalogEdgeObservation{{Scope: "edition", OwnerID: release, Revision: t.revision}})
}

type catalogRefreshInput struct {
	SchemaVersion int                        `json:"schema_version"`
	MBID          string                     `json:"mbid"`
	Refresh       *CatalogMatchRefreshIntent `json:"catalog_match_refresh"`
}

func (repository *SetupManagerRepository) AdmitCatalogMatchRefresh(ctx context.Context, client RiverInserter, args river.JobArgs, operation, release uuid.UUID, request CatalogMatchRefreshRequest) error {
	if operation == uuid.Nil || release == uuid.Nil || request.RequestID == uuid.Nil || request.LookupOperationID == uuid.Nil || !validSHA256(request.RefreshToken) {
		return ErrCatalogMatchInvalid
	}
	admit := func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(?,0))`, "catalog-refresh:"+request.RequestID.String()); err != nil {
			return err
		}
		var previous []byte
		err := tx.NewRaw(`SELECT input_snapshot FROM operation WHERE id=?`, operation).Scan(ctx, &previous)
		if err == nil {
			var input catalogRefreshInput
			if json.Unmarshal(previous, &input) != nil || input.Refresh == nil || input.Refresh.ReleaseID != release ||
				input.Refresh.CatalogMatchRefreshRequest != request {
				return ErrCatalogMatchRequest
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Cleanup publishes both receipts in the same commit that removes
		// the operation. Read live first so a concurrent delete leaves no gap.
		var matches bool
		err = tx.NewRaw(`SELECT (c.kind='provider_release_lookup' AND r.release_id=? AND r.request_id=?
			AND r.lookup_operation_id=? AND r.token_digest=sha256(convert_to(?, 'UTF8'))) IS TRUE
			FROM operation_completion_receipt c LEFT JOIN catalog_match_refresh_receipt r USING (operation_id)
			WHERE c.operation_id=?`, release, request.RequestID, request.LookupOperationID, request.RefreshToken, operation).Scan(ctx, &matches)
		if err == nil {
			if !matches {
				return ErrCatalogMatchRequest
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
			return err
		}
		if err := lockCatalogRefresh(ctx, tx); err != nil {
			return err
		}
		t, err := readCatalogRefreshTarget(ctx, tx, release, request.LookupOperationID, catalogRefreshQuestion{})
		if errors.Is(err, ErrCatalogDisabled) || errors.Is(err, ErrLibraryReleaseNotFound) || errors.Is(err, ErrCatalogMatchBlocked) {
			return ErrCatalogMatchStale
		}
		if err != nil {
			return err
		}
		if t.Action != "standard" && t.Action != "accepted" {
			return ErrCatalogMatchStale
		}
		intent := CatalogMatchRefreshIntent{
			CatalogMatchRefreshRequest: request, ReleaseID: release, EditionID: t.EditionID, Authority: t.Action,
			OutputEpoch: t.outputEpoch, OwnerRevision: t.ownerRevision,
		}
		key := "release-lookup:" + t.MBID.String()
		lock := fmt.Sprintf("provider_release_lookup:%s:%s:%s", t.source.ID, t.source.ConfigurationIdentity, key)
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('active-provider-operation'),hashtext(?))`, lock); err != nil {
			return err
		}
		var busy, independent bool
		if err := tx.NewRaw(`SELECT count(*)>0, count(*) FILTER (WHERE NOT provider_explicit_refresh AND
			(input_snapshot @> '{"ttl_refresh":true}' OR input_snapshot @> '{"initial_acquisition":true}'))>0
			FROM operation WHERE kind='provider_release_lookup'
			AND provider_source_id=? AND provider_configuration_identity=? AND provider_cache_key=?
			AND state IN ('queued','running')`, t.source.ID, t.source.ConfigurationIdentity, key).Scan(ctx, &busy, &independent); err != nil {
			return err
		}
		// A running TTL may already have advanced the witness. Do not
		// conflate contention with the post-completion token decision.
		if independent && t.Action == "standard" {
			return ErrCatalogMatchBusy
		}
		if t.RefreshToken != request.RefreshToken {
			return ErrCatalogMatchStale
		}
		if busy {
			return ErrCatalogMatchBlocked
		}
		if err := lockCatalogRefreshKey(ctx, tx, release, t.EditionID, t.source.ID, key); err != nil {
			return err
		}
		ticket := ProviderRefreshTicket{ProviderSourceID: t.source.ID, ProviderID: t.source.ProviderID, ConfigurationIdentity: t.source.ConfigurationIdentity, CacheKey: key}
		if _, err := intent.validate(ctx, tx, ticket, request.RefreshToken, catalogRefreshQuestion{lockLookup: true}); err != nil {
			return err
		}
		input, err := json.Marshal(catalogRefreshInput{1, t.MBID.String(), &intent})
		if err != nil {
			return err
		}
		op := &Operation{
			ID: operation, Kind: "provider_release_lookup", State: "queued", Stage: "queued", InputSnapshot: input,
			ProviderSourceID: &t.source.ID, ProviderConfigurationIdentity: &t.source.ConfigurationIdentity,
			ProviderCacheKey: &key, ProviderExplicitRefresh: true,
		}
		return repository.createOperationAndEnqueueTx(ctx, tx, op, client, args, &river.InsertOpts{MaxAttempts: 1})
	}
	return retryProviderDBRollback(ctx, func() error {
		return repository.db.RunInTx(ctx, nil, admit)
	})
}

// Keep the response flag even for an earlier execution, but only a response
// from this execution can supply the generation and digest checked at read time.
const catalogRefreshEvidenceSQL = `
	(op.input_snapshot#>>'{catalog_match_refresh,request_id}')::uuid AS request_id,
	(op.input_snapshot#>>'{catalog_match_refresh,release_id}')::uuid AS release_id,
	(op.input_snapshot#>>'{catalog_match_refresh,lookup_operation_id}')::uuid AS lookup_operation_id,
	sha256(convert_to(op.input_snapshot#>>'{catalog_match_refresh,refresh_token}','UTF8')) AS token_digest,
	(op.input_snapshot#>>'{catalog_match_refresh,edition_id}')::uuid AS edition_id,
	(op.input_snapshot->>'mbid')::uuid AS mbid,
	op.input_snapshot#>>'{catalog_match_refresh,authority}' AS authority,
	(op.input_snapshot#>>'{catalog_match_refresh,owner_revision}')::bigint AS owner_revision,
	(op.input_snapshot#>>'{catalog_match_refresh,output_epoch}')::uuid AS output_epoch,
	op.provider_source_id,op.provider_configuration_identity,
	op.provider_result_kind IS NOT DISTINCT FROM 'response' AS response_saved,
	CASE WHEN op.provider_result_kind='response' AND op.provider_result_epoch=op.provider_execution_epoch
		THEN op.provider_result_generation END AS ack_generation,
	CASE WHEN op.provider_result_kind='response' AND op.provider_result_epoch=op.provider_execution_epoch
		THEN op.provider_result_digest END AS ack_digest`

type CatalogMatchRefreshStatus struct {
	OperationID       uuid.UUID `json:"operation_id"`
	RequestID         uuid.UUID `json:"request_id"`
	LookupOperationID uuid.UUID `json:"lookup_operation_id"`
	EditionID         uuid.UUID `json:"edition_id"`
	MBID              uuid.UUID `json:"mbid"`
	State             string    `json:"state"`
	Stage             string    `json:"stage"`
	ResponseSaved     bool      `json:"response_saved"`
	Result            string    `json:"result" enum:"pending,failed,stale,incomplete,preview_required"`
}

func (repository *LibraryRepository) CatalogMatchRefreshStatus(ctx context.Context, release, request, operation uuid.UUID) (CatalogMatchRefreshStatus, error) {
	s := CatalogMatchRefreshStatus{OperationID: operation, RequestID: request, Result: "pending"}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		var source uuid.UUID
		var identity string
		var saved, live bool
		var authority string
		err := tx.NewRaw(`WITH evidence AS (
			SELECT op.state,op.stage,op.provider_cache_key,`+catalogRefreshEvidenceSQL+`
			FROM operation op WHERE op.id=? AND op.kind='provider_release_lookup' AND op.provider_explicit_refresh
				AND op.input_snapshot->>'catalog_match_refresh' IS NOT NULL
			UNION ALL
			SELECT 'succeeded',c.stage,'release-lookup:'||r.mbid::text,r.request_id,r.release_id,r.lookup_operation_id,
				r.token_digest,r.edition_id,r.mbid,r.authority,r.owner_revision,r.output_epoch,r.provider_source_id,
				r.provider_configuration_identity,r.response_saved,r.ack_generation,r.ack_digest
			FROM operation_completion_receipt c JOIN catalog_match_refresh_receipt r USING (operation_id)
			WHERE c.operation_id=? AND c.kind='provider_release_lookup'
				AND NOT EXISTS (SELECT FROM operation WHERE id=c.operation_id)
		)
		SELECT op.state,op.stage,op.mbid,op.edition_id,op.lookup_operation_id,
			op.provider_source_id,op.provider_configuration_identity,COALESCE(op.authority,''),
			EXISTS (SELECT FROM provider_local_release b
				JOIN provider_release r ON r.provider_id=b.provider_id AND r.id=b.provider_release_id
				JOIN provider_source src ON src.provider_id=r.provider_id AND src.id=op.provider_source_id
				JOIN catalog_edge_revision e ON e.scope='provider_release' AND e.owner_id=r.id
				JOIN publication_namespace_state n ON n.singleton
				WHERE b.local_release_id=op.release_id AND r.id=op.edition_id
					AND r.provider_key=op.mbid::text AND r.binding_provider_key=r.provider_key
					AND op.provider_cache_key='release-lookup:'||r.provider_key
					AND e.revision=op.owner_revision AND n.output_epoch=op.output_epoch
					AND NOT EXISTS (SELECT FROM musicbrainz_accepted_alias a WHERE a.provider_id=r.provider_id
						AND a.entity_kind='release' AND a.old_provider_key=r.provider_key)),
			op.response_saved,
			(op.response_saved AND op.ack_generation=c.accepted_generation
				AND op.ack_digest=sha256(convert_to(c.payload::text,'UTF8'))) IS TRUE
			FROM evidence op LEFT JOIN provider_response_cache c ON c.provider_source_id=op.provider_source_id AND c.cache_key=op.provider_cache_key
			WHERE op.release_id=? AND op.request_id=?`, operation, operation, release, request).
			Scan(ctx, &s.State, &s.Stage, &s.MBID, &s.EditionID, &s.LookupOperationID, &source, &identity, &authority, &live, &s.ResponseSaved, &saved)
		if err != nil {
			return err
		}
		// A terminal failure may follow a committed ACK. Only project a
		// matching receipt or an explicitly verified fresh card.
		project := false
		switch s.State {
		case "failed":
			s.Result = "failed"
			if s.Stage == "catalog_match_stale" || saved || authority == "standard" && s.ResponseSaved {
				s.Result = "stale"
			}
			project = saved
		case "succeeded":
			s.Result = "stale"
			project = s.Stage == "provider_cache_fresh" || s.Stage == "provider_response_saved" && saved
		}
		if authority == "accepted" && !project {
			return nil
		}
		if authority != "accepted" && (authority != "standard" || !live) {
			s.Result = "stale"
			return nil
		}
		current, err := catalogMatchSource(ctx, tx, release)
		if errors.Is(err, ErrCatalogDisabled) || errors.Is(err, ErrLibraryReleaseNotFound) || errors.Is(err, ErrCatalogMatchBlocked) {
			s.Result = "stale"
			return nil
		}
		if err != nil || current.ID != source || current.ConfigurationIdentity != identity {
			s.Result = "stale"
			return err
		}
		if !project {
			return nil
		}
		if authority == "accepted" {
			var retained bool
			err = tx.NewRaw(`SELECT EXISTS (SELECT FROM metadata_edition_track m JOIN provider_release r ON r.id=m.provider_release_id
				WHERE m.release_id=? AND m.provider_id=? AND m.provider_release_id=? AND r.provider_key=?
				AND NOT EXISTS (SELECT FROM provider_local_release b WHERE b.provider_id=m.provider_id
					AND b.provider_release_id=m.provider_release_id)
				AND NOT EXISTS (SELECT FROM musicbrainz_accepted_alias a WHERE a.provider_id=m.provider_id
					AND a.entity_kind='release' AND a.old_provider_key=r.provider_key))`,
				release, current.ProviderID, s.EditionID, s.MBID.String()).Scan(ctx, &retained)
			if err != nil || !retained {
				return err
			}
		}
		plan := catalogMatchPlan{provider: current.ProviderID}
		plan.preview.EditionID = s.EditionID
		snapshot, _, err := plan.projection(ctx, tx, current, false)
		s.Result = "incomplete"
		if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, ErrMatchingRecordingCardsUnavailable) || errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(snapshot.Releases) == 1 && snapshot.Releases[0].Complete && snapshot.Releases[0].ID == s.EditionID &&
			snapshot.Releases[0].ProviderKey == s.MBID.String() && len(snapshot.Releases[0].Tracks) > 0 {
			s.Result = "preview_required"
		}
		return nil
	})
	return s, err
}

// A reservation advances graph and evidence revisions itself. Carry the
// resulting witness only on this in-memory ticket, never back to the client.
type catalogRefreshReservation struct {
	intent CatalogMatchRefreshIntent
	fence  ProviderDeliveryFence
	token  string
}

func (repository *ProviderCacheRepository) ReserveCatalogMatchRefresh(ctx context.Context, source uuid.UUID, identity, mbid string, fence ProviderDeliveryFence, intent CatalogMatchRefreshIntent) (ProviderRefreshTicket, bool, error) {
	if !providerValidMBID(mbid) || intent.RequestID == uuid.Nil || !validSHA256(intent.RefreshToken) {
		return ProviderRefreshTicket{}, false, ErrCatalogMatchInvalid
	}
	var ticket ProviderRefreshTicket
	var fresh bool
	err := retryProviderDBRollback(ctx, func() error {
		var err error
		ticket, fresh, err = repository.tryReserveMusicBrainzCard(ctx, source, identity, "release", mbid, musicBrainzReserveExplicitEdition,
			&catalogRefreshReservation{intent: intent, fence: fence, token: intent.RefreshToken}, nil)
		return err
	})
	return ticket, fresh, err
}

func (o providerDeliveryObservation) checkCatalogRefresh(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket) (catalogRefreshTarget, error) {
	var input catalogRefreshInput
	r := ticket.catalogRefresh
	if o.kind == "provider_release_lookup" {
		if err := json.Unmarshal([]byte(o.input), &input); err != nil {
			return catalogRefreshTarget{}, err
		}
	}
	if input.Refresh == nil && r == nil {
		return catalogRefreshTarget{}, nil
	}
	if r == nil || o.fence != r.fence || input.Refresh == nil || *input.Refresh != r.intent ||
		input.SchemaVersion != 1 || ticket.CacheKey != "release-lookup:"+input.MBID {
		return catalogRefreshTarget{}, ErrCatalogMatchStale
	}
	if err := lockCatalogRefreshKey(ctx, tx, r.intent.ReleaseID, r.intent.EditionID, ticket.ProviderSourceID, ticket.CacheKey); err != nil {
		return catalogRefreshTarget{}, err
	}
	var active bool
	err := tx.NewRaw(`SELECT provider_explicit_refresh AND provider_result_epoch IS NULL
		AND input_snapshot->'ttl_refresh' IS NULL AND input_snapshot->'initial_acquisition' IS NULL
		AND input_snapshot->'catalog_match_release_id' IS NULL AND input_snapshot->'rematch_candidate' IS NULL
		FROM operation
		WHERE id=? AND state='running' AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
		AND input_snapshot=?::jsonb AND provider_source_id=? AND provider_configuration_identity=? AND provider_cache_key=? FOR UPDATE`,
		o.fence.OperationID, o.fence.Attempt, o.fence.RiverJobID, o.fence.ExecutionEpoch,
		o.input, ticket.ProviderSourceID, ticket.ConfigurationIdentity, ticket.CacheKey).Scan(ctx, &active)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !active {
		return catalogRefreshTarget{}, ErrCatalogMatchStale
	}
	if err != nil {
		return catalogRefreshTarget{}, err
	}
	target, err := r.intent.validate(ctx, tx, ticket, r.token, catalogRefreshQuestion{admittedMBID: input.MBID})
	if err != nil || r.intent.Authority != "standard" || ticket.Generation == 0 {
		return target, err
	}
	// The evidence row locked above fences both incoming and outgoing
	// redirects. Even an equal response can delete or confirm a pending edge.
	err = guardCatalogMatchReplacement(ctx, tx, ticket, input.MBID)
	if errors.Is(err, ErrCatalogMatchRefreshRequired) {
		err = ErrCatalogMatchStale
	}
	return target, err
}
