-- Keep the last authoritative lookup issue on the cache row independently of
-- the current reservation and of the issue row consumed by a merge.
ALTER TABLE public.provider_response_cache
    ADD COLUMN lookup_issue_generation bigint,
    ADD COLUMN lookup_issue_status text,
    ADD COLUMN lookup_issue_replacement uuid,
    ADD CONSTRAINT provider_response_cache_lookup_issue_check CHECK (
        (lookup_issue_generation IS NULL AND lookup_issue_status IS NULL AND lookup_issue_replacement IS NULL)
        OR (
            lookup_issue_generation IS NOT NULL AND lookup_issue_generation > 0
            AND lookup_issue_generation IS DISTINCT FROM accepted_generation
            AND lookup_issue_status IS NOT NULL
            AND (
                (lookup_issue_status = 'not_found' AND lookup_issue_replacement IS NULL)
                OR (lookup_issue_status = 'replacement_pending' AND lookup_issue_replacement IS NOT NULL)
            )
        )
    );

-- Retargeting can change the terminal MBID but not the observed replacement.
CREATE FUNCTION public.reject_musicbrainz_alias_issue_target_change() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE check_violation USING MESSAGE = 'a MusicBrainz alias issue target is immutable';
END;
$$;

CREATE TRIGGER musicbrainz_alias_issue_target_immutable
    BEFORE UPDATE ON public.musicbrainz_accepted_alias
    FOR EACH ROW
    WHEN (OLD.issue_target_mbid IS DISTINCT FROM NEW.issue_target_mbid)
    EXECUTE FUNCTION public.reject_musicbrainz_alias_issue_target_change();
