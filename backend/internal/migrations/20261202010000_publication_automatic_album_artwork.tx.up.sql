ALTER TABLE public.publication_automatic_album
    ADD COLUMN artwork_job_id bigint,
    ADD CONSTRAINT publication_automatic_album_single_owner_check
        CHECK (artwork_job_id IS NULL OR discography_owner IS NULL);
--bun:split
CREATE INDEX publication_automatic_album_artwork_waiting
    ON public.publication_automatic_album (artwork_job_id)
    WHERE artwork_job_id IS NOT NULL;
