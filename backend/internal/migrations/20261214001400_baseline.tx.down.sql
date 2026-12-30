-- Roll back the fresh-instance application baseline.
--
-- This migration owns only the public application namespace. River and any
-- unrelated tables, functions, sequences, or data in the same database are
-- deliberately left untouched: the drop list is explicit and uses RESTRICT
-- (never CASCADE), so an unexpected external dependency fails the rollback
-- instead of silently deleting another owner's object.
--
-- The unified guard is intentionally stricter than the historical per-feature
-- guards: every application table must be empty, except for regenerable cover
-- derivatives and the four required seed rows, which must still match their
-- pristine shape. This preserves live or retained recovery authority without
-- enumerating every historical authority shape. Any modified seed row is also
-- refused, except for the intentionally rotatable publication namespace epoch
-- described below.

DO $baseline_rollback$
DECLARE
    owned_tables text[] := ARRAY[
        'app_setting', 'artist_discography_checkpoint', 'artist_search_revision',
        'automatic_publication_outcome', 'catalog_edge_revision', 'catalog_policy', 'catalog_search_schedule', 'metadata_edition', 'metadata_edition_track',
        'metadata_edition_fresh', 'metadata_edition_fence', 'metadata_edition_claim', 'cover_art_archive_image',
        'catalog_priority_receipt', 'catalog_match_receipt', 'catalog_match_refresh_receipt',
        'recording_identity_receipt', 'metadata_source_receipt', 'metadata_source_guard',
        'cover_art_archive_release', 'cover_art_archive_resume', 'cover_art_original_request_budget',
        'cover_art_original_request_progress', 'cover_art_original_request_used_token', 'genre_catalog',
        'incoming_group', 'incoming_group_matching_authority', 'incoming_group_member',
        'incoming_group_member_location', 'incoming_group_return_automatic_receipt', 'incoming_group_unlink_receipt',
        'incoming_grouping_state', 'incoming_match_canonical_dependency', 'incoming_match_evaluation',
        'incoming_match_evaluation_location', 'incoming_match_evaluation_member', 'incoming_matching_automatic_admission',
        'incoming_matching_generation', 'incoming_matching_reconcile_event', 'library_artist_photo',
        'library_artwork_delivery', 'library_recording_search', 'library_recording_search_result', 'local_artist',
        'local_matching_receipt', 'local_recording', 'local_release',
        'local_track', 'manual_matching_admission', 'manual_matching_lookup_seal',
        'manual_matching_receipt', 'manual_picker_search', 'manual_picker_search_result',
        'manual_track_revision', 'matching_acquisition', 'matching_acquisition_phase',
        'matching_apply_receipt', 'matching_apply_request', 'matching_delivery',
        'matching_fallback_request_registration', 'matching_fallback_search_receipt', 'matching_fallback_stage_fact',
        'matching_local_recheck', 'matching_local_recheck_handoff', 'matching_local_recheck_publication',
        'matching_local_recheck_source', 'matching_provider_dependency', 'matching_run',
        'matching_run_target', 'media_fingerprint_result',
        'media_metadata_result', 'media_probe_cache', 'media_probe_result', 'media_provider_cache', 'media_variant',
        'musicbrainz_accepted_alias', 'musicbrainz_binding_eligibility', 'musicbrainz_evidence_revision',
        'musicbrainz_graph_revision', 'musicbrainz_lookup_issue', 'musicbrainz_manual_entity_receipt',
        'musicbrainz_manual_release_receipt', 'obsolete_publication_output_cleanup', 'operation',
        'operation_completion_receipt', 'operation_delivery_diagnostic', 'operation_source_work_hold',
        'operation_tool_read_hold', 'output_reset_journal', 'position_source_authority',
        'provider', 'provider_artist', 'provider_artist_card_delivery',
        'provider_artist_discography', 'provider_artist_discography_lease', 'provider_local_artist',
        'provider_local_recording', 'provider_local_release', 'provider_local_track',
        'provider_musicbrainz_server_cooldown',
        'provider_recording_ttl_browse', 'provider_musicbrainz_delivery', 'provider_musicbrainz_enrichment', 'provider_musicbrainz_ttl_cooldown', 'provider_recording',
        'provider_release', 'provider_release_artist_credit', 'provider_release_group_list', 'provider_release_track',
        'provider_response_cache', 'provider_source', 'provider_source_entity',
        'provider_source_entity_change', 'provider_source_release_artist_credit', 'provider_source_release_track',
        'publication_attempt_cover_input', 'publication_automatic_album', 'publication_automatic_album_cover_demand',
        'publication_automatic_album_lyrics_demand', 'publication_automatic_album_position',
        'publication_cover_derivative', 'publication_execution_claim', 'publication_first_lyrics_result',
        'publication_install_endpoint', 'publication_lyrics_lookup', 'publication_manual_lyrics_receipt',
        'publication_namespace_claim', 'publication_namespace_parent_revision', 'publication_namespace_reservation', 'publication_namespace_state',
        'publication_ordinary_install_permit', 'publication_owner_revision', 'publication_prepared_install_permit',
        'publication_reconciliation_dirty_scope', 'publication_reconciliation_request', 'publication_result_receipt',
        'publication_root_abandonment', 'publication_source_cleanup_hold_wait', 'publication_source_cleanup_request',
        'publication_source_hold', 'publication_source_lifecycle', 'publication_workspace', 'recording_artist',
        'release_artist', 'release_medium', 'release_publication_cover',
        'release_track', 'scan_pipeline_album', 'scan_pipeline_analysis',
        'scan_pipeline_folder', 'scan_pipeline_match_admission', 'scan_pipeline_match_followup',
        'scan_pipeline_match_request', 'scan_pipeline_match_review', 'scan_pipeline_operation_end',
        'scan_pipeline_publication', 'scan_pipeline_publication_request', 'scan_pipeline_recheck_completion',
        'scan_pipeline_run', 'source_analysis_artifact', 'source_analysis_artifact_cleanup_item',
        'source_analysis_step', 'source_analysis_work', 'source_analysis_work_artifact_binding',
        'media_variant_analysis', 'source_analysis_work_execution', 'source_cleanup_completion', 'source_cleanup_explicit_retry',
        'source_cleanup_explicit_retry_item', 'source_cleanup_explicit_retry_resolution',
        'source_cleanup_item', 'source_cleanup_owner', 'source_cleanup_recovery_item',
        'source_cleanup_recovery_state', 'source_cleanup_root_abandonment', 'source_location',
        'source_retained_analysis', 'source_root', 'source_scan_apply_receipt', 'source_scan_candidate', 'source_work_variant_identity',
        'tool_installation', 'tools_execution_claim', 'track_artist',
        'track_edition_revision', 'track_publication', 'track_publication_attempt',
        'track_source', 'track_source_visibility'
    ];
    relation_name text;
    populated boolean;
    qualified_tables text;
BEGIN
    -- Configuration operations acquire this fence before reading or writing
    -- application tables. Take it first to avoid inverting that lock order.
    PERFORM pg_advisory_xact_lock(hashtext('musicbrainz-config'));

    -- Lock every owned table before inspecting data so concurrent writers
    -- cannot insert between a guard check and the DDL that follows. Locks are
    -- acquired in the same lexical order every rollback uses.
    FOREACH relation_name IN ARRAY owned_tables
    LOOP
        EXECUTE format('LOCK TABLE public.%I IN ACCESS EXCLUSIVE MODE', relation_name);
    END LOOP;

    IF EXISTS (
        SELECT 1 FROM public.matching_local_recheck
    ) THEN
        RAISE EXCEPTION 'cannot roll back Local recheck source veto while durable recheck owners remain';
    END IF;

    IF EXISTS (
        SELECT 1 FROM public.genre_catalog
        WHERE singleton IS NOT TRUE
           OR items IS DISTINCT FROM '[]'::jsonb
           OR updated_at IS NOT NULL
           OR last_attempt_at IS NOT NULL
           OR last_error IS NOT NULL
           OR configuration_identity <> ''
           OR refresh_status <> 'idle' OR refresh_job_id IS NOT NULL OR refresh_operation_id IS NOT NULL
           OR refresh_token IS NOT NULL OR refresh_configuration_identity IS NOT NULL OR refresh_started_identity IS NOT NULL
           OR refresh_due_at IS NOT NULL
           OR published_configuration_identity IS NOT NULL
    ) THEN
        RAISE EXCEPTION 'cannot roll back application baseline: genre catalog contains retained state';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM public.genre_catalog WHERE singleton IS TRUE
    ) THEN
        RAISE EXCEPTION 'cannot roll back application baseline: genre catalog seed is missing';
    END IF;

    IF EXISTS (
        SELECT 1 FROM public.incoming_grouping_state
        WHERE singleton IS NOT TRUE OR revision <> 0 OR needs_refresh IS NOT TRUE
    ) THEN
        RAISE EXCEPTION 'cannot roll back application baseline: grouping state contains retained state';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM public.incoming_grouping_state WHERE singleton IS TRUE
    ) THEN
        RAISE EXCEPTION 'cannot roll back application baseline: grouping state seed is missing';
    END IF;

    -- A rotated output_epoch is a generated namespace identity, not retained
    -- authority. It cannot be distinguished from the seed without a fixed
    -- initial UUID, so only the singleton shape is checked here. Every table
    -- that consumes the epoch is covered by the empty-table guard below.
    IF EXISTS (
        SELECT 1 FROM public.publication_namespace_state
        WHERE singleton IS NOT TRUE
    ) THEN
        RAISE EXCEPTION 'cannot roll back application baseline: publication namespace state is invalid';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM public.publication_namespace_state WHERE singleton IS TRUE
    ) THEN
        RAISE EXCEPTION 'cannot roll back application baseline: publication namespace seed is missing';
    END IF;

    IF EXISTS (
        SELECT 1 FROM public.provider
        WHERE id <> '00000000-0000-4000-8000-000000000001'::uuid OR code <> 'local'
    ) THEN
        RAISE EXCEPTION 'cannot roll back application baseline: provider catalog contains retained state';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM public.provider
        WHERE id = '00000000-0000-4000-8000-000000000001'::uuid AND code = 'local'
    ) THEN
        RAISE EXCEPTION 'cannot roll back application baseline: local provider seed is missing';
    END IF;

    FOREACH relation_name IN ARRAY owned_tables
    LOOP
        -- Derivatives are a regenerable cache. Any publication receipt that
        -- relies on one is protected by the guard on its own table.
        -- Source lifecycle and namespace parent revisions do not own files or retain deliveries.
        IF relation_name IN ('genre_catalog', 'incoming_grouping_state', 'publication_namespace_state', 'provider',
                             'publication_cover_derivative', 'publication_source_lifecycle', 'publication_namespace_parent_revision') THEN
            CONTINUE;
        END IF;
        EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation_name) INTO populated;
        IF populated THEN
            RAISE EXCEPTION 'cannot roll back application baseline: % contains data', relation_name;
        END IF;
    END LOOP;

    -- Catalog and recovery jobs can outlive their application rows; do not abandon delivery.
    IF to_regclass('public.river_job') IS NOT NULL THEN
        IF EXISTS (
            SELECT 1 FROM public.river_job
            WHERE kind IN ('musicbrainz_artist_card_v1', 'musicbrainz_catalog_entity_v1', 'musicbrainz_catalog_scan_v1',
                'musicbrainz_release_group_v1',
                'operation_v1', 'analyze_source_v1', 'scan_source_v1', 'source_analysis_root_wake_v1',
                'publish_track_v1', 'prepare_publication_assets_v1', 'prepare_publication_lyrics_v1',
                'publication_source_cleanup_request_v1', 'cleanup_publication_sources_v1', 'retry_publication_sources_v1',
                'cleanup_source_analysis_artifacts_v1', 'obsolete_publication_output_cleanup_v1',
                'matching_recheck_moved_finalize_v1', 'delete_library_v1')
              AND state IN ('available', 'pending', 'running', 'retryable', 'scheduled')
        ) THEN
            RAISE EXCEPTION 'cannot discard recovery obligations while jobs are live';
        END IF;
    END IF;

    DROP VIEW public.bound_metadata_pair, public.incoming_group_member_media, public.incoming_group_location_execution RESTRICT;

    -- Drop the owned graph as one unit so intra-application foreign keys do
    -- not require dismantling. RESTRICT still protects external dependencies.
    SELECT string_agg(format('%I.%I', 'public', name), ', ' ORDER BY ordinal)
    INTO qualified_tables
    FROM unnest(owned_tables) WITH ORDINALITY AS owned(name, ordinal);
    EXECUTE 'DROP TABLE ' || qualified_tables || ' RESTRICT';
END;
$baseline_rollback$;

-- matching_delivery_id_seq is owned by matching_delivery.
DROP SEQUENCE public.catalog_edge_revision_seq RESTRICT;
DROP SEQUENCE public.incoming_match_calculation_start_seq RESTRICT;
DROP SEQUENCE public.provider_fetch_order_seq RESTRICT;
