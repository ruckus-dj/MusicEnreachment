LOCK TABLE public.cover_art_original_request_budget, public.cover_art_original_request_used_token IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.cover_art_original_request_budget
        WHERE request_count <> 0 OR epoch <> 1 OR no_progress_streak <> 0
            OR representation_etag IS NOT NULL OR retry_at IS NOT NULL
            OR reason IS NOT NULL OR state <> 'pending'
    ) OR EXISTS (SELECT 1 FROM public.cover_art_original_request_used_token) THEN
        RAISE EXCEPTION 'cannot discard retained cover art original request authority';
    END IF;
END;
$$;

DROP TABLE public.cover_art_original_request_used_token;
DROP TABLE public.cover_art_original_request_budget;
