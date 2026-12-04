CREATE TABLE publication_source_cleanup_hold_wait (
    origin_id uuid NOT NULL REFERENCES publication_source_cleanup_request(originating_operation_id) ON DELETE CASCADE,
    hold_operation_id uuid NOT NULL,
    source_location_id uuid NOT NULL,
    work_id uuid NOT NULL,
    PRIMARY KEY (origin_id, hold_operation_id, source_location_id, work_id)
);
CREATE INDEX publication_cleanup_hold_wait_location_idx ON publication_source_cleanup_hold_wait(source_location_id);
CREATE INDEX publication_cleanup_hold_wait_work_idx ON publication_source_cleanup_hold_wait(work_id);
CREATE INDEX publication_cleanup_hold_location_idx ON publication_source_hold(source_location_id);
CREATE INDEX publication_cleanup_hold_work_idx ON publication_source_hold(work_id);

CREATE FUNCTION notify_publication_cleanup_hold_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('publication_cleanup_hold_wake', OLD.source_location_id::text || ':' || OLD.work_id::text);
    RETURN OLD;
END
$$;
CREATE TRIGGER publication_cleanup_hold_change AFTER DELETE OR UPDATE OF source_location_id, work_id
ON publication_source_hold FOR EACH ROW EXECUTE FUNCTION notify_publication_cleanup_hold_change();

CREATE FUNCTION notify_publication_cleanup_hold_registration() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('publication_cleanup_hold_wake', 'origin:' || NEW.origin_id::text);
    RETURN NEW;
END
$$;
CREATE TRIGGER publication_cleanup_hold_registration AFTER INSERT
ON publication_source_cleanup_hold_wait FOR EACH ROW EXECUTE FUNCTION notify_publication_cleanup_hold_registration();
ALTER TABLE publication_source_cleanup_request
    ADD COLUMN IF NOT EXISTS waiting_for_analysis boolean NOT NULL DEFAULT false;
