DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.operation
        WHERE mandatory_artist_search_attempts > 0 OR mandatory_artist_search_retry_at IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot discard mandatory artist search retry authority';
    END IF;
END;
$$;

ALTER TABLE public.operation
    DROP CONSTRAINT operation_mandatory_artist_search_budget_check,
    DROP COLUMN mandatory_artist_search,
    DROP COLUMN mandatory_artist_search_attempts,
    DROP COLUMN mandatory_artist_search_retry_at,
    DROP COLUMN mandatory_artist_search_last_charged_epoch;
