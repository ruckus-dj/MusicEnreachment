-- Keep the post-144000 check intact for existing receipts, adding only the
-- compact, run-owned release header form.
DO $$
DECLARE
    prior_check text;
BEGIN
    SELECT pg_get_constraintdef(oid) INTO STRICT prior_check FROM pg_constraint
        WHERE conrelid='public.matching_provider_dependency'::regclass
          AND conname='matching_artist_response_shape';
    ALTER TABLE public.matching_provider_dependency DROP CONSTRAINT matching_artist_response_shape;
    EXECUTE format($check$
        ALTER TABLE public.matching_provider_dependency ADD CONSTRAINT matching_artist_response_shape CHECK (
            ((%s) AND (accepted_artist_response->>'role' IS DISTINCT FROM 'canonical_header'))
            OR ((
                jsonb_typeof(accepted_artist_response) = 'object'
                AND CASE WHEN jsonb_typeof(accepted_artist_response) = 'object'
                    THEN (accepted_artist_response - ARRAY['kind','cache_key','role','payload','revision','projection','canonical']) = '{}'::jsonb
                    ELSE false END
                AND accepted_artist_response->>'role' = 'canonical_header'
                AND accepted_artist_response->>'kind' = 'provider_release_lookup'
                AND accepted_artist_response->>'cache_key' = cache_key
                AND cache_key ~ '^release-lookup:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                AND cache_key <> 'release-lookup:00000000-0000-0000-0000-000000000000'
                AND NOT (accepted_artist_response ? 'payload')
                AND coalesce(accepted_artist_response->'projection', 'null'::jsonb) = 'null'::jsonb
                AND coalesce(accepted_artist_response->'revision', 'null'::jsonb) = 'null'::jsonb
                AND jsonb_typeof(accepted_artist_response->'canonical') = 'object'
                AND CASE WHEN jsonb_typeof(accepted_artist_response->'canonical') = 'object'
                    THEN ((accepted_artist_response->'canonical') - ARRAY['schema_version','scope','entities','discographies']) = '{}'::jsonb
                    ELSE false END
                AND jsonb_typeof(accepted_artist_response->'canonical'->'schema_version') = 'number'
                AND accepted_artist_response->'canonical'->>'schema_version' = '1'
                AND jsonb_typeof(accepted_artist_response->'canonical'->'scope') = 'object'
                AND CASE WHEN jsonb_typeof(accepted_artist_response->'canonical'->'scope') = 'object'
                    THEN ((accepted_artist_response->'canonical'->'scope') - ARRAY['provider_source_id','configuration_identity']) = '{}'::jsonb
                    ELSE false END
                AND jsonb_typeof(accepted_artist_response->'canonical'->'scope'->'provider_source_id') = 'string'
                AND accepted_artist_response->'canonical'->'scope'->>'provider_source_id' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                AND accepted_artist_response->'canonical'->'scope'->>'provider_source_id' <> '00000000-0000-0000-0000-000000000000'
                AND jsonb_typeof(accepted_artist_response->'canonical'->'scope'->'configuration_identity') = 'string'
                AND accepted_artist_response->'canonical'->'scope'->>'configuration_identity' <> ''
                AND CASE WHEN jsonb_typeof(accepted_artist_response->'canonical'->'entities') = 'array'
                    THEN jsonb_array_length(accepted_artist_response->'canonical'->'entities') = 1 ELSE false END
                AND accepted_artist_response->'canonical'->'discographies' = '[]'::jsonb
                AND jsonb_typeof(accepted_artist_response->'canonical'->'entities'->0) = 'object'
                AND CASE WHEN jsonb_typeof(accepted_artist_response->'canonical'->'entities'->0) = 'object'
                    THEN ((accepted_artist_response->'canonical'->'entities'->0) - ARRAY['kind','mbid','content_revision','absent']) = '{}'::jsonb
                    ELSE false END
                AND accepted_artist_response->'canonical'->'entities'->0->>'kind' = 'release'
                AND accepted_artist_response->'canonical'->'entities'->0->>'mbid' = substring(cache_key from 16)
                AND coalesce(accepted_artist_response->'canonical'->'entities'->0->'absent', 'false'::jsonb) = 'false'::jsonb
                AND CASE WHEN jsonb_typeof(accepted_artist_response->'canonical'->'entities'->0->'content_revision') = 'number'
                    AND accepted_artist_response->'canonical'->'entities'->0->>'content_revision' ~ '^[1-9][0-9]{0,18}$'
                    THEN (accepted_artist_response->'canonical'->'entities'->0->>'content_revision')::numeric <= 9223372036854775807
                    ELSE false END
            ) IS TRUE)
        )
    $check$, substring(prior_check from 7));
END $$;

ALTER TABLE public.incoming_match_evaluation
    ADD COLUMN canonical_dependencies jsonb,
    ADD COLUMN canonical_review_stale boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT incoming_match_evaluation_group_revision_unique UNIQUE (group_id, evaluation_revision),
    ADD CONSTRAINT incoming_match_evaluation_canonical_dependencies_check
        CHECK (canonical_dependencies IS NULL OR jsonb_typeof(canonical_dependencies) = 'object');

ALTER TABLE public.manual_matching_lookup_seal
    ADD COLUMN canonical_dependencies jsonb,
    ADD CONSTRAINT manual_matching_lookup_seal_canonical_dependencies_check
        CHECK (canonical_dependencies IS NULL OR jsonb_typeof(canonical_dependencies) = 'object');

CREATE TABLE public.incoming_match_canonical_dependency (
    group_id uuid NOT NULL,
    evaluation_revision text NOT NULL,
    provider_source_id uuid NOT NULL,
    configuration_identity text NOT NULL,
    entity_kind text NOT NULL CHECK (entity_kind IN ('artist', 'release', 'recording', 'artist_discography')),
    provider_key text NOT NULL CHECK (
        provider_key ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        AND provider_key <> '00000000-0000-0000-0000-000000000000'),
    observed_revision bigint,
    CHECK (((observed_revision IS NULL AND entity_kind IN ('artist', 'recording'))
        OR observed_revision > 0) IS TRUE),
    FOREIGN KEY (group_id, evaluation_revision)
        REFERENCES public.incoming_match_evaluation(group_id, evaluation_revision) ON DELETE CASCADE,
    PRIMARY KEY (group_id, provider_source_id, configuration_identity, entity_kind, provider_key)
);

CREATE INDEX incoming_match_canonical_dependency_reverse_idx
    ON public.incoming_match_canonical_dependency
    (provider_source_id, configuration_identity, entity_kind, provider_key, group_id);
