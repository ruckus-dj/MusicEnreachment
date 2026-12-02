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
    'refresh_genre_catalog_v1'::text, 'prepare_publication_lyrics_v1'::text
])));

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
        'matching_evaluation_v1'::text, 'matching_apply_v1'::text,
        'prepare_publication_lyrics_v1'::text
    ]))
    OR (state <> ALL (ARRAY['queued'::text, 'running'::text]))
    OR (target_installation_id IS NOT NULL)
);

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
        'matching_evaluation_v1'::text, 'matching_apply_v1'::text,
        'prepare_publication_lyrics_v1'::text
    ]))
    OR (COALESCE((input_snapshot ->> 'target_identity'::text), ''::text) <> ''::text)
);

CREATE TABLE public.publication_lyrics_lookup (
    id uuid PRIMARY KEY,
    lookup_key text NOT NULL UNIQUE,
    release_id uuid NOT NULL,
    position_id uuid NOT NULL,
    current_generation uuid NOT NULL,
    source_authority_revision uuid NOT NULL,
    association_id uuid NOT NULL,
    canonical_source_sha256 bytea NOT NULL,
    lookup jsonb NOT NULL,
    source_tags jsonb NOT NULL,
    state text NOT NULL CHECK (state IN ('queued', 'running', 'ready', 'failed')),
    operation_id uuid NOT NULL,
    source text NOT NULL DEFAULT '',
    lyrics text NOT NULL DEFAULT '',
    sha256 text NOT NULL DEFAULT '',
    warning_code text NOT NULL DEFAULT '',
    safe_error text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK (jsonb_typeof(lookup) = 'object'),
    CHECK (jsonb_typeof(source_tags) = 'object')
);

CREATE UNIQUE INDEX publication_lyrics_lookup_operation_id_key
    ON public.publication_lyrics_lookup (operation_id);
