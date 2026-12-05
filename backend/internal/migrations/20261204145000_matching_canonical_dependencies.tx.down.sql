LOCK TABLE public.incoming_match_evaluation, public.incoming_match_canonical_dependency,
    public.manual_matching_lookup_seal, public.matching_provider_dependency,
    public.matching_acquisition_phase, public.matching_acquisition_seal,
    public.matching_fallback_calculation_receipt, public.matching_fallback_authority_seal,
    public.matching_fallback_lookup_receipt
    IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.incoming_match_evaluation
               WHERE canonical_dependencies IS NOT NULL OR canonical_review_stale)
       OR EXISTS (SELECT 1 FROM public.incoming_match_canonical_dependency)
       OR EXISTS (SELECT 1 FROM public.manual_matching_lookup_seal
                  WHERE canonical_dependencies IS NOT NULL)
       OR EXISTS (SELECT 1 FROM public.matching_provider_dependency
                  WHERE accepted_artist_response ? 'canonical'
                     OR accepted_artist_response->'projection' ? 'CanonicalDependencies'
                     OR accepted_artist_response->>'role' = 'canonical_header')
       OR EXISTS (SELECT 1 FROM public.matching_acquisition_phase
                  WHERE input ?| ARRAY['canonical_mode','canonical_dependencies']
                     OR output ?| ARRAY['canonical_mode','canonical_dependencies'])
       OR EXISTS (SELECT 1 FROM public.matching_acquisition_seal
                  WHERE input ? 'canonical_dependencies')
       OR EXISTS (SELECT 1 FROM public.matching_fallback_calculation_receipt
                  WHERE context ?| ARRAY['CanonicalData','CanonicalUniverse'])
       OR EXISTS (SELECT 1 FROM public.matching_fallback_authority_seal
                  WHERE authority ? 'canonical_dependencies')
       OR EXISTS (SELECT 1 FROM public.matching_fallback_lookup_receipt
                  WHERE accepted_projection ? 'CanonicalDependencies') THEN
        RAISE EXCEPTION 'cannot discard matching canonical dependency authority';
    END IF;
END $$;

ALTER TABLE public.matching_provider_dependency DROP CONSTRAINT matching_artist_response_shape;
ALTER TABLE public.matching_provider_dependency ADD CONSTRAINT matching_artist_response_shape CHECK (
    accepted_artist_response IS NULL OR ((
        jsonb_typeof(accepted_artist_response) = 'object'
        AND jsonb_typeof(accepted_artist_response->'payload') = 'object'
        AND accepted_artist_response->>'kind' IN ('provider_artist_search', 'provider_artist_lookup', 'provider_artist_release_browse', 'provider_release_lookup')
        AND accepted_artist_response->>'cache_key' = cache_key
        AND (NOT (accepted_artist_response ? 'revision') OR jsonb_typeof(accepted_artist_response->'revision') = 'string')
        AND CASE WHEN accepted_artist_response->>'kind' = 'provider_release_lookup' THEN
            jsonb_typeof(accepted_artist_response->'projection') = 'object'
            AND jsonb_typeof(accepted_artist_response->'projection'->'Source') = 'object'
            AND jsonb_typeof(accepted_artist_response->'projection'->'Releases') = 'array'
            AND jsonb_typeof(accepted_artist_response->'projection'->'Responses') = 'object'
        ELSE NOT (accepted_artist_response ? 'projection') END
    ) IS TRUE)
);

DROP TABLE public.incoming_match_canonical_dependency;
ALTER TABLE public.manual_matching_lookup_seal
    DROP CONSTRAINT manual_matching_lookup_seal_canonical_dependencies_check,
    DROP COLUMN canonical_dependencies;
ALTER TABLE public.incoming_match_evaluation
    DROP CONSTRAINT incoming_match_evaluation_canonical_dependencies_check,
    DROP CONSTRAINT incoming_match_evaluation_group_revision_unique,
    DROP COLUMN canonical_dependencies,
    DROP COLUMN canonical_review_stale;
