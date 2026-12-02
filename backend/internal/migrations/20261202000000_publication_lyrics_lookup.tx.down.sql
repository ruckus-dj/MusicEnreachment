DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.publication_lyrics_lookup
        WHERE state IN ('queued', 'running')
    ) THEN
        RAISE EXCEPTION 'refusing to drop pending publication lyrics preparations';
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.operation
        WHERE kind = 'prepare_publication_lyrics_v1'
    ) THEN
        RAISE EXCEPTION 'refusing to drop retained publication lyrics operations';
    END IF;
END $$;
--bun:split
DROP TABLE public.publication_lyrics_lookup;
--bun:split
ALTER TABLE public.operation DROP CONSTRAINT operation_kind_check;

ALTER TABLE public.operation ADD CONSTRAINT operation_kind_check CHECK ((kind = ANY (ARRAY[
    'install'::text, 'activate'::text, 'delete'::text, 'delete_library_v1'::text,
    'move_tools_root'::text, 'scan_source'::text, 'analyze_source'::text,
    'cleanup_source_analysis_artifacts'::text, 'provider_release_lookup'::text,
    'provider_recording_lookup'::text, 'provider_release_search'::text,
    'provider_recording_search'::text, 'provider_artist_search'::text,
    'provider_artist_release_browse'::text, 'provider_acoustid_lookup'::text,
    'matching_evaluation_v1'::text, 'matching_apply_v1'::text, 'publish_track_v1'::text,
    'cleanup_publication_sources_v1'::text, 'publication_reconcile_v1'::text,
    'retry_publication_sources_v1'::text, 'obsolete_publication_output_cleanup_v1'::text,
    'refresh_genre_catalog_v1'::text
])));
--bun:split
ALTER TABLE public.operation DROP CONSTRAINT operation_mutation_has_target_installation;

ALTER TABLE public.operation ADD CONSTRAINT operation_mutation_has_target_installation CHECK (
    (kind = ANY (ARRAY[
        'publish_track_v1'::text, 'cleanup_publication_sources_v1'::text,
        'publication_reconcile_v1'::text, 'retry_publication_sources_v1'::text,
        'obsolete_publication_output_cleanup_v1'::text, 'refresh_genre_catalog_v1'::text,
        'delete_library_v1'::text
    ]))
    OR (kind = ANY (ARRAY[
        'move_tools_root'::text, 'scan_source'::text, 'analyze_source'::text,
        'cleanup_source_analysis_artifacts'::text, 'provider_release_lookup'::text,
        'provider_recording_lookup'::text, 'provider_release_search'::text,
        'provider_recording_search'::text, 'provider_artist_search'::text,
        'provider_artist_release_browse'::text, 'provider_acoustid_lookup'::text,
        'matching_evaluation_v1'::text, 'matching_apply_v1'::text
    ]))
    OR (state <> ALL (ARRAY['queued'::text, 'running'::text]))
    OR (target_installation_id IS NOT NULL)
);
--bun:split
ALTER TABLE public.operation DROP CONSTRAINT operation_target_identity;

ALTER TABLE public.operation ADD CONSTRAINT operation_target_identity CHECK (
    (kind = ANY (ARRAY[
        'publish_track_v1'::text, 'cleanup_publication_sources_v1'::text,
        'publication_reconcile_v1'::text, 'retry_publication_sources_v1'::text,
        'obsolete_publication_output_cleanup_v1'::text, 'refresh_genre_catalog_v1'::text,
        'delete_library_v1'::text
    ]))
    OR (kind = ANY (ARRAY[
        'move_tools_root'::text, 'scan_source'::text, 'analyze_source'::text,
        'cleanup_source_analysis_artifacts'::text, 'provider_release_lookup'::text,
        'provider_recording_lookup'::text, 'provider_release_search'::text,
        'provider_recording_search'::text, 'provider_artist_search'::text,
        'provider_artist_release_browse'::text, 'provider_acoustid_lookup'::text,
        'matching_evaluation_v1'::text, 'matching_apply_v1'::text
    ]))
    OR (COALESCE((input_snapshot ->> 'target_identity'::text), ''::text) <> ''::text)
);
