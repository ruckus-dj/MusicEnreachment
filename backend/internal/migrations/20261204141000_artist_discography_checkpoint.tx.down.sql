DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM artist_discography_checkpoint) THEN
        RAISE EXCEPTION 'cannot discard artist discography continuation';
    END IF;
END $$;
DROP TABLE artist_discography_checkpoint;
