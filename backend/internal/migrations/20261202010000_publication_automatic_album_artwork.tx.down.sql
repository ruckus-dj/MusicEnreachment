LOCK TABLE public.publication_automatic_album IN ACCESS EXCLUSIVE MODE;
--bun:split
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_automatic_album WHERE artwork_job_id IS NOT NULL) THEN
        RAISE EXCEPTION 'finish pending automatic album artwork before rolling back its handoff format';
    END IF;
END $$;
--bun:split
DROP INDEX public.publication_automatic_album_artwork_waiting;
--bun:split
ALTER TABLE public.publication_automatic_album
    DROP CONSTRAINT publication_automatic_album_single_owner_check,
    DROP COLUMN artwork_job_id;
