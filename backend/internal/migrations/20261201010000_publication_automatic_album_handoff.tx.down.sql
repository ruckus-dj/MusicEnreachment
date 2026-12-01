LOCK TABLE public.publication_automatic_album IN ACCESS EXCLUSIVE MODE;
--bun:split
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_automatic_album) THEN
        RAISE EXCEPTION 'finish pending automatic album work before rolling back its job format';
    END IF;
END $$;
--bun:split
ALTER TABLE public.publication_automatic_album
    DROP COLUMN discography_owner,
    DROP COLUMN album_delivery;
