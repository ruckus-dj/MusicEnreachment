CREATE TABLE public.track_edition_revision (
    track_id uuid PRIMARY KEY REFERENCES public.local_track(id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision >= 1),
    last_writer xid8 NOT NULL DEFAULT pg_current_xact_id()
);

CREATE FUNCTION public.provision_track_edition_revision() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO public.track_edition_revision (track_id, revision) VALUES (NEW.id, 1);
    RETURN NULL;
END;
$$;

CREATE TRIGGER provision_track_edition_revision
AFTER INSERT ON public.local_track
FOR EACH ROW EXECUTE FUNCTION public.provision_track_edition_revision();

INSERT INTO public.track_edition_revision (track_id, revision)
SELECT id, 1 FROM public.local_track;

CREATE FUNCTION public.advance_track_edition_revision(affected_track uuid, observed bigint) RETURNS void
LANGUAGE plpgsql
AS $$
DECLARE
    affected integer;
    current_xid xid8 := pg_current_xact_id();
BEGIN
    -- This statement can see earlier writes by its own trigger calls,
    -- including provisioning a new guard. It must not adopt a newer value
    -- written by any other transaction.
    UPDATE public.track_edition_revision
    SET revision = revision + 1, last_writer = current_xid
    WHERE track_id = affected_track AND (revision = observed OR last_writer = current_xid);
    GET DIAGNOSTICS affected = ROW_COUNT;
    IF affected <> 1 THEN
        RAISE EXCEPTION 'track edition revision for % is missing or stale', affected_track
            USING ERRCODE = '40001';
    END IF;
END;
$$;

-- A STABLE trigger inherits the calling statement's snapshot, even after
-- that statement waited on a conflicting release_track or FK write. The
-- VOLATILE helper performs the write without refreshing the observed value.
CREATE FUNCTION public.advance_release_track_edition_revisions() RETURNS trigger
LANGUAGE plpgsql STABLE
AS $$
DECLARE
    old_track uuid;
    new_track uuid;
    guard record;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        old_track := OLD.track_id;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        new_track := NEW.track_id;
    END IF;

    FOR guard IN
        SELECT keys.track_id, r.revision
        FROM (SELECT old_track AS track_id UNION SELECT new_track) keys
        LEFT JOIN public.track_edition_revision r USING (track_id)
        WHERE keys.track_id IS NOT NULL
        ORDER BY keys.track_id
    LOOP
        PERFORM public.advance_track_edition_revision(guard.track_id, guard.revision);
    END LOOP;
    RETURN NULL;
END;
$$;

CREATE TRIGGER advance_release_track_edition_revisions
AFTER INSERT OR DELETE ON public.release_track
FOR EACH ROW EXECUTE FUNCTION public.advance_release_track_edition_revisions();

CREATE TRIGGER advance_release_track_edition_revisions_on_update
AFTER UPDATE ON public.release_track
FOR EACH ROW WHEN (
    (OLD.id, OLD.release_id, OLD.track_id, OLD.recording_id, OLD.medium, OLD.position)
    IS DISTINCT FROM
    (NEW.id, NEW.release_id, NEW.track_id, NEW.recording_id, NEW.medium, NEW.position)
) EXECUTE FUNCTION public.advance_release_track_edition_revisions();
