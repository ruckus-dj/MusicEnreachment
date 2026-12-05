DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM library_recording_search_result) THEN
        RAISE EXCEPTION 'cannot discard retained library recording search results';
    END IF;
END
$$;

DROP TABLE library_recording_search_result;
