-- Roll back the fresh-instance application baseline.
-- The publication dirty-scope payload is part of the reconciliation table.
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
        'app_setting', 'artist_discography_checkpoint', 'cover_art_archive_image', 'cover_art_archive_release',
        'cover_art_archive_resume', 'genre_catalog', 'incoming_group', 'incoming_group_matching_authority',
        'incoming_group_member', 'incoming_group_member_location', 'incoming_group_return_automatic_receipt', 'incoming_group_unlink_receipt',
        'incoming_grouping_state', 'incoming_match_canonical_dependency', 'incoming_match_evaluation', 'incoming_match_evaluation_location',
        'incoming_match_evaluation_member', 'incoming_matching_automatic_admission', 'incoming_matching_generation', 'incoming_matching_reconcile_event',
        'library_artist_photo', 'library_recording_search_result', 'local_artist', 'local_matching_receipt',
        'local_recording', 'local_release', 'local_track', 'manual_matching_admission',
        'manual_matching_lookup_seal', 'manual_matching_receipt', 'manual_picker_search', 'manual_picker_search_result',
        'matching_acquisition', 'matching_acquisition_phase', 'matching_acquisition_seal', 'matching_apply_receipt',
        'matching_apply_request', 'matching_delivery', 'matching_fallback_authority_seal', 'matching_fallback_calculation_receipt',
        'matching_fallback_evaluation_handoff', 'matching_fallback_lookup_receipt', 'matching_fallback_request_registration', 'matching_fallback_search_receipt',
        'matching_local_recheck', 'matching_local_recheck_publication', 'matching_local_recheck_source', 'matching_provider_dependency',
        'matching_run', 'matching_run_retirement_authorization', 'matching_run_target', 'media_fingerprint_result',
        'media_metadata_result', 'media_probe_cache', 'media_variant',
        'musicbrainz_accepted_alias', 'musicbrainz_lookup_issue', 'musicbrainz_manual_entity_receipt',
        'musicbrainz_manual_release_receipt', 'obsolete_publication_output_cleanup',
        'operation', 'operation_completion_receipt', 'operation_source_work_hold', 'operation_tool_read_hold',
        'output_reset_journal', 'position_source_authority', 'provider', 'provider_artist',
        'provider_artist_discography', 'provider_artist_discography_lease', 'provider_local_artist', 'provider_local_recording',
        'provider_local_release', 'provider_local_track', 'provider_musicbrainz_enrichment', 'provider_musicbrainz_ttl_cooldown',
        'provider_recording', 'provider_release', 'provider_release_artist_credit', 'provider_release_track',
        'provider_response_cache', 'provider_source', 'provider_source_entity', 'provider_source_entity_change',
        'provider_source_release_artist_credit', 'provider_source_release_track', 'publication_attempt_cover_input', 'publication_automatic_album',
        'publication_cover_derivative', 'publication_execution_claim', 'publication_lyrics_lookup', 'publication_manual_lyrics_receipt',
        'publication_namespace_claim', 'publication_namespace_reservation', 'publication_namespace_state', 'publication_reconciliation_dirty_scope',
        'publication_reconciliation_event', 'publication_reconciliation_request', 'publication_root_abandonment', 'publication_source_cleanup_hold_wait',
        'publication_source_cleanup_request', 'publication_source_hold', 'recording_artist', 'release_artist',
        'release_medium', 'release_publication_cover', 'release_track', 'scan_pipeline_album',
        'scan_pipeline_analysis', 'scan_pipeline_folder', 'scan_pipeline_match_admission', 'scan_pipeline_match_followup',
        'scan_pipeline_match_request', 'scan_pipeline_match_review', 'scan_pipeline_operation_end', 'scan_pipeline_publication',
        'scan_pipeline_recheck_completion', 'scan_pipeline_run', 'source_analysis_artifact', 'source_analysis_artifact_cleanup_item',
        'source_analysis_step', 'source_analysis_work', 'source_analysis_work_artifact_binding', 'source_analysis_work_execution',
        'source_cleanup_completion', 'source_cleanup_explicit_retry', 'source_cleanup_explicit_retry_item', 'source_cleanup_explicit_retry_resolution',
        'source_cleanup_frontier_transfer_proof', 'source_cleanup_item', 'source_cleanup_owner', 'source_cleanup_recovery_item',
        'source_cleanup_recovery_state', 'source_cleanup_root_abandonment', 'source_location', 'source_root',
        'source_scan_candidate', 'source_work_variant_identity', 'tool_installation', 'tools_execution_claim',
        'track_artist', 'track_publication', 'track_publication_attempt', 'track_source'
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
           OR refresh_request IS DISTINCT FROM '{"status": "idle"}'::jsonb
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
        IF relation_name IN ('genre_catalog', 'incoming_grouping_state', 'publication_namespace_state', 'provider',
                             'publication_cover_derivative') THEN
            CONTINUE;
        END IF;
        EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation_name) INTO populated;
        IF populated THEN
            RAISE EXCEPTION 'cannot roll back application baseline: % contains data', relation_name;
        END IF;
    END LOOP;

    -- Catalog jobs can outlive their application rows; do not abandon delivery.
    IF to_regclass('public.river_job') IS NOT NULL THEN
        IF EXISTS (
            SELECT 1 FROM public.river_job
            WHERE kind IN ('musicbrainz_catalog_entity_v1', 'musicbrainz_catalog_scan_v1')
              AND state IN ('available', 'pending', 'running', 'retryable', 'scheduled')
        ) THEN
            RAISE EXCEPTION 'cannot discard MusicBrainz enrichment while jobs are live';
        END IF;
    END IF;

    -- Drop the owned graph as one unit so intra-application foreign keys do
    -- not require dismantling. RESTRICT still protects external dependencies.
    SELECT string_agg(format('%I.%I', 'public', name), ', ' ORDER BY ordinal)
    INTO qualified_tables
    FROM unnest(owned_tables) WITH ORDINALITY AS owned(name, ordinal);
    EXECUTE 'DROP TABLE ' || qualified_tables || ' RESTRICT';
END;
$baseline_rollback$;

-- This sequence is not owned by a table; matching_delivery_id_seq is owned
-- by matching_delivery and is dropped along with that table.
DROP SEQUENCE IF EXISTS public.provider_fetch_order_seq RESTRICT;

-- Remove only application functions; external dependencies prevent the rollback.
DROP FUNCTION IF EXISTS public.validate_source_cleanup_frontier_transfer_proof();
DROP FUNCTION IF EXISTS public.validate_media_probe_cache_association();
DROP FUNCTION IF EXISTS public.validate_matching_run_retirement_authorization();
DROP FUNCTION IF EXISTS public.validate_matching_apply_receipt_input_binding();
DROP FUNCTION IF EXISTS public.valid_source_cleanup_explicit_retry_binding(b jsonb, op_id uuid, app_attempt integer, job_id bigint, claim_id uuid, pos_id uuid, retry_epoch uuid, generation uuid);
DROP FUNCTION IF EXISTS public.valid_library_deletion_uuid_array(values_json jsonb);
DROP FUNCTION IF EXISTS public.valid_library_deletion_residual(snapshot jsonb, operation_state text);
DROP FUNCTION IF EXISTS public.valid_artist_discography_release_mbids(value jsonb);
DROP FUNCTION IF EXISTS public.source_work_variant_identity_requires_live_identity();
DROP FUNCTION IF EXISTS public.source_fingerprint_result_identity_immutable();
DROP FUNCTION IF EXISTS public.source_cleanup_frontier_transfer_proof(p_original_operation_id uuid, p_recovery_operation_id uuid);
DROP FUNCTION IF EXISTS public.source_analysis_work_hold_requires_current_attachment();
DROP FUNCTION IF EXISTS public.source_analysis_work_execution_requires_live_identity();
DROP FUNCTION IF EXISTS public.source_analysis_work_attachment_guard();
DROP FUNCTION IF EXISTS public.source_analysis_immutable_result();
DROP FUNCTION IF EXISTS public.reject_source_cleanup_root_abandonment_mutation();
DROP FUNCTION IF EXISTS public.reject_publication_root_abandonment_mutation();
DROP FUNCTION IF EXISTS public.reject_publication_cover_derivative_mutation();
DROP FUNCTION IF EXISTS public.reject_publication_attempt_cover_input_mutation();
DROP FUNCTION IF EXISTS public.reject_matching_run_retirement_authorization_mutation();
DROP FUNCTION IF EXISTS public.reject_matching_fallback_search_receipt_mutation();
DROP FUNCTION IF EXISTS public.reject_matching_fallback_request_registration_mutation();
DROP FUNCTION IF EXISTS public.reject_matching_fallback_lookup_receipt_mutation();
DROP FUNCTION IF EXISTS public.reject_matching_fallback_evaluation_handoff_mutation();
DROP FUNCTION IF EXISTS public.reject_matching_fallback_calculation_receipt_mutation();
DROP FUNCTION IF EXISTS public.reject_matching_fallback_authority_seal_mutation();
DROP FUNCTION IF EXISTS public.reject_matching_apply_receipt_mutation();
DROP FUNCTION IF EXISTS public.reject_matching_acquisition_seal_mutation();
DROP FUNCTION IF EXISTS public.reject_matching_acquisition_phase_mutation();
DROP FUNCTION IF EXISTS public.reject_manual_picker_search_result_mutation();
DROP FUNCTION IF EXISTS public.reject_manual_matching_receipt_mutation();
DROP FUNCTION IF EXISTS public.reject_local_matching_receipt_mutation();
DROP FUNCTION IF EXISTS public.reject_frozen_matching_apply_request_mutation();
DROP FUNCTION IF EXISTS public.protect_source_cleanup_retry_resolution();
DROP FUNCTION IF EXISTS public.protect_source_cleanup_retry_frontier();
DROP FUNCTION IF EXISTS public.protect_source_cleanup_recovery_state();
DROP FUNCTION IF EXISTS public.protect_source_cleanup_recovery_item();
DROP FUNCTION IF EXISTS public.protect_source_cleanup_explicit_retry_item();
DROP FUNCTION IF EXISTS public.protect_source_cleanup_explicit_retry_binding();
DROP FUNCTION IF EXISTS public.protect_matching_run_quiescence_timestamp();
DROP FUNCTION IF EXISTS public.prevent_source_work_variant_identity_rekey();
DROP FUNCTION IF EXISTS public.prevent_source_analysis_work_execution_mutation();
DROP FUNCTION IF EXISTS public.prevent_release_track_truncate_orphans();
DROP FUNCTION IF EXISTS public.prevent_release_artist_truncate_orphans();
DROP FUNCTION IF EXISTS public.notify_track_source_data_change();
DROP FUNCTION IF EXISTS public.notify_track_publication_data_change();
DROP FUNCTION IF EXISTS public.notify_track_artist_data_change();
DROP FUNCTION IF EXISTS public.notify_source_work_variant_identity_data_change();
DROP FUNCTION IF EXISTS public.notify_source_root_data_change();
DROP FUNCTION IF EXISTS public.notify_source_location_data_change();
DROP FUNCTION IF EXISTS public.notify_release_track_data_change();
DROP FUNCTION IF EXISTS public.notify_release_publication_cover_data_change();
DROP FUNCTION IF EXISTS public.notify_release_medium_data_change();
DROP FUNCTION IF EXISTS public.notify_release_artist_data_change();
DROP FUNCTION IF EXISTS public.notify_recording_artist_data_change();
DROP FUNCTION IF EXISTS public.notify_publication_namespace_state_data_change();
DROP FUNCTION IF EXISTS public.notify_publication_cleanup_hold_registration();
DROP FUNCTION IF EXISTS public.notify_publication_cleanup_hold_change();
DROP FUNCTION IF EXISTS public.notify_provider_source_release_track_data_change();
DROP FUNCTION IF EXISTS public.notify_provider_source_release_artist_credit_data_change();
DROP FUNCTION IF EXISTS public.notify_provider_source_entity_data_change();
DROP FUNCTION IF EXISTS public.notify_provider_local_release_data_change();
DROP FUNCTION IF EXISTS public.notify_provider_local_recording_data_change();
DROP FUNCTION IF EXISTS public.notify_provider_local_artist_data_change();
DROP FUNCTION IF EXISTS public.notify_provider_artist_discography_data_change();
DROP FUNCTION IF EXISTS public.notify_operation_change();
DROP FUNCTION IF EXISTS public.notify_media_metadata_result_data_change();
DROP FUNCTION IF EXISTS public.notify_local_track_data_change();
DROP FUNCTION IF EXISTS public.notify_local_release_data_change();
DROP FUNCTION IF EXISTS public.notify_local_recording_data_change();
DROP FUNCTION IF EXISTS public.notify_local_artist_data_change();
DROP FUNCTION IF EXISTS public.notify_library_track(p_track_id uuid);
DROP FUNCTION IF EXISTS public.notify_library_source_root(p_root_id uuid);
DROP FUNCTION IF EXISTS public.notify_library_release(p_release_id uuid);
DROP FUNCTION IF EXISTS public.notify_library_recording(p_recording_id uuid);
DROP FUNCTION IF EXISTS public.notify_library_provider_source_entity(p_provider_id uuid, p_entity_kind text, p_provider_key text);
DROP FUNCTION IF EXISTS public.notify_library_provider_release_credits(p_fields jsonb);
DROP FUNCTION IF EXISTS public.notify_library_provider_release(p_provider_id uuid, p_provider_release_id uuid);
DROP FUNCTION IF EXISTS public.notify_library_provider_recording(p_provider_id uuid, p_provider_recording_id uuid);
DROP FUNCTION IF EXISTS public.notify_library_provider_artist(p_provider_id uuid, p_provider_artist_id uuid);
DROP FUNCTION IF EXISTS public.notify_library_media_variant(p_media_variant_id uuid);
DROP FUNCTION IF EXISTS public.notify_library_artist_photo_data_change();
DROP FUNCTION IF EXISTS public.notify_library_artist_mbid(p_artist_mbid uuid);
DROP FUNCTION IF EXISTS public.notify_incoming_work(p_work_id uuid);
DROP FUNCTION IF EXISTS public.notify_incoming_metadata_result(p_result_id uuid);
DROP FUNCTION IF EXISTS public.notify_incoming_media_variant_detail(p_media_variant_id uuid);
DROP FUNCTION IF EXISTS public.notify_incoming_media_variant(p_media_variant_id uuid);
DROP FUNCTION IF EXISTS public.notify_incoming_match_evaluation_member_data_change();
DROP FUNCTION IF EXISTS public.notify_incoming_match_evaluation_location_data_change();
DROP FUNCTION IF EXISTS public.notify_incoming_match_evaluation_data_change();
DROP FUNCTION IF EXISTS public.notify_incoming_grouping_state_data_change();
DROP FUNCTION IF EXISTS public.notify_incoming_group_member_data_change();
DROP FUNCTION IF EXISTS public.notify_incoming_group_matching_authority_data_change();
DROP FUNCTION IF EXISTS public.notify_incoming_group_detail(p_group_id uuid);
DROP FUNCTION IF EXISTS public.notify_incoming_group_data_change();
DROP FUNCTION IF EXISTS public.notify_incoming_group(p_group_id uuid);
DROP FUNCTION IF EXISTS public.notify_data_change(p_scope text, p_id uuid);
DROP FUNCTION IF EXISTS public.notify_app_setting_data_change();
DROP FUNCTION IF EXISTS public.matching_run_retirement_is_authorized(target_run uuid);
DROP FUNCTION IF EXISTS public.guard_publication_reconciliation_event_update();
DROP FUNCTION IF EXISTS public.guard_matching_local_recheck_publication();
DROP FUNCTION IF EXISTS public.guard_matching_local_recheck_incumbent();
DROP FUNCTION IF EXISTS public.guard_matching_artist_response();
DROP FUNCTION IF EXISTS public.guard_manual_matching_receipt_retirement();
DROP FUNCTION IF EXISTS public.guard_library_deletion_operation_update();
DROP FUNCTION IF EXISTS public.finish_source_cleanup_frontier_transfer_proof();
DROP FUNCTION IF EXISTS public.ensure_release_medium_for_track();
DROP FUNCTION IF EXISTS public.compute_source_cleanup_frontier_transfer_proof(p_original_operation_id uuid, p_recovery_operation_id uuid);
DROP FUNCTION IF EXISTS public.check_source_cleanup_root_abandonment_retired();
DROP FUNCTION IF EXISTS public.check_source_cleanup_recovery_coverage();
DROP FUNCTION IF EXISTS public.check_source_cleanup_explicit_retry_owner_trigger();
DROP FUNCTION IF EXISTS public.check_source_analysis_step_membership();
DROP FUNCTION IF EXISTS public.check_source_analysis_operation_holds();
DROP FUNCTION IF EXISTS public.check_release_track_old_parent();
DROP FUNCTION IF EXISTS public.check_release_artist_old_parent();
DROP FUNCTION IF EXISTS public.check_publication_reconciliation_owner_trigger();
DROP FUNCTION IF EXISTS public.check_publication_reconciliation_owner(p_operation_id uuid);
DROP FUNCTION IF EXISTS public.check_publication_operation_owner_trigger();
DROP FUNCTION IF EXISTS public.check_publication_operation_owner(p_operation_id uuid);
DROP FUNCTION IF EXISTS public.check_manual_matching_receipt_retirement();
DROP FUNCTION IF EXISTS public.check_local_release_artist_parent();
DROP FUNCTION IF EXISTS public.check_local_recording_release_track_parent();
DROP FUNCTION IF EXISTS public.capture_source_cleanup_root_abandonment();
DROP FUNCTION IF EXISTS public.assert_source_cleanup_root_abandonment_retired(p_original_operation_id uuid);
DROP FUNCTION IF EXISTS public.assert_local_release_has_artist(p_release_id uuid);
DROP FUNCTION IF EXISTS public.assert_local_recording_has_release_track(p_recording_id uuid);
