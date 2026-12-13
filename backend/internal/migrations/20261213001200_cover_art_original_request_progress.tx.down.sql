LOCK TABLE public.cover_art_original_request_budget, public.cover_art_original_request_progress IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.cover_art_original_request_budget WHERE no_progress_streak <> 0
    ) OR EXISTS (SELECT 1 FROM public.cover_art_original_request_progress) THEN
        RAISE EXCEPTION 'cannot discard retained cover art original request progress authority';
    END IF;
END;
$$;

DROP TABLE public.cover_art_original_request_progress;
