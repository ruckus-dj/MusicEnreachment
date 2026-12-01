DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.track_publication_attempt WHERE prepared_lyrics IS NOT NULL) THEN
        RAISE EXCEPTION 'refusing to drop prepared publication lyrics while recovery authority is retained';
    END IF;
END $$;
--bun:split
ALTER TABLE public.track_publication_attempt
    DROP COLUMN prepared_lyrics;
