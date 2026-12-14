LOCK TABLE public.provider_response_cache IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.provider_response_cache WHERE lookup_issue_generation IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot discard retained lookup issue outcomes';
    END IF;
END;
$$;

DROP TRIGGER musicbrainz_alias_issue_target_immutable ON public.musicbrainz_accepted_alias;
DROP FUNCTION public.reject_musicbrainz_alias_issue_target_change();

ALTER TABLE public.provider_response_cache
    DROP CONSTRAINT provider_response_cache_lookup_issue_check,
    DROP COLUMN lookup_issue_generation,
    DROP COLUMN lookup_issue_status,
    DROP COLUMN lookup_issue_replacement;
