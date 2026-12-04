DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM publication_source_cleanup_hold_wait) THEN
        RAISE EXCEPTION 'cannot discard retained publication cleanup hold waits';
    END IF;
    IF EXISTS (SELECT 1 FROM publication_source_cleanup_request WHERE waiting_for_analysis) THEN
        RAISE EXCEPTION 'cannot discard retained publication cleanup analysis waits';
    END IF;
END
$$;
DROP TRIGGER publication_cleanup_hold_registration ON publication_source_cleanup_hold_wait;
DROP FUNCTION notify_publication_cleanup_hold_registration();
DROP TRIGGER publication_cleanup_hold_change ON publication_source_hold;
DROP FUNCTION notify_publication_cleanup_hold_change();
DROP INDEX publication_cleanup_hold_work_idx;
DROP INDEX publication_cleanup_hold_location_idx;
DROP TABLE publication_source_cleanup_hold_wait;
ALTER TABLE publication_source_cleanup_request DROP COLUMN waiting_for_analysis;
