CREATE SEQUENCE public.catalog_edge_revision_seq AS bigint;

CREATE TABLE public.catalog_edge_revision (
    scope text NOT NULL CHECK (scope IN (
        'edition', 'recording_binding', 'recording_positions', 'provider_release', 'provider_recording', 'provider_track',
        'track_binding'
    )),
    owner_id uuid NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    last_writer xid8 NOT NULL DEFAULT pg_current_xact_id(),
    base_revision bigint NOT NULL CHECK (base_revision > 0),
    PRIMARY KEY (scope, owner_id)
);

CREATE FUNCTION public.maintain_catalog_edge_revision_owner() RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    initial_revision bigint;
BEGIN
    IF TG_OP = 'TRUNCATE' THEN
        DELETE FROM public.catalog_edge_revision WHERE scope = TG_ARGV[0];
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        DELETE FROM public.catalog_edge_revision WHERE scope = TG_ARGV[0] AND owner_id = OLD.id;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        initial_revision := nextval('public.catalog_edge_revision_seq');
        INSERT INTO public.catalog_edge_revision (scope, owner_id, revision, base_revision)
        VALUES (TG_ARGV[0], NEW.id, initial_revision, initial_revision);
    END IF;
    RETURN NULL;
END;
$$;

DO $$
DECLARE
    owner record;
BEGIN
    FOR owner IN SELECT * FROM (VALUES
        ('local_release', 'edition'),
        ('local_recording', 'recording_binding'),
        ('local_recording', 'recording_positions'),
        ('provider_release', 'provider_release'),
        ('provider_recording', 'provider_recording'),
        ('provider_release_track', 'provider_track'),
        ('local_track', 'track_binding')
    ) AS owners(table_name, scope)
    LOOP
        EXECUTE format('CREATE TRIGGER %I
            AFTER INSERT OR DELETE ON public.%I FOR EACH ROW
            EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner(%L)',
            'catalog_edge_owner_' || owner.scope, owner.table_name, owner.scope);
        EXECUTE format('CREATE TRIGGER %I
            AFTER UPDATE ON public.%I FOR EACH ROW WHEN (OLD.id IS DISTINCT FROM NEW.id)
            EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner(%L)',
            'catalog_edge_owner_' || owner.scope || '_identity', owner.table_name, owner.scope);
        EXECUTE format('CREATE TRIGGER %I
            AFTER TRUNCATE ON public.%I FOR EACH STATEMENT
            EXECUTE FUNCTION public.maintain_catalog_edge_revision_owner(%L)',
            'catalog_edge_owner_' || owner.scope || '_truncate', owner.table_name, owner.scope);
    END LOOP;
END;
$$;

CREATE FUNCTION public.advance_catalog_edge_revision(scope text, owner_id uuid, observed bigint) RETURNS void
LANGUAGE plpgsql VOLATILE
AS $$
DECLARE
    affected integer;
    current_xid xid8 := pg_current_xact_id();
BEGIN
    -- Other trigger calls in this transaction may have provisioned or already
    -- advanced this guard. Do not adopt a newer value written by anyone else.
    UPDATE public.catalog_edge_revision AS r
    SET revision = nextval('public.catalog_edge_revision_seq'),
        base_revision = CASE WHEN r.last_writer = current_xid THEN r.base_revision ELSE r.revision END,
        last_writer = current_xid
    WHERE r.scope = $1 AND r.owner_id = $2
        AND (r.revision = observed OR r.last_writer = current_xid);
    GET DIAGNOSTICS affected = ROW_COUNT;
    IF affected <> 1 THEN
        RAISE EXCEPTION 'catalog edge revision for %/% is missing or stale', scope, owner_id
            USING ERRCODE = '40001';
    END IF;
END;
$$;

-- Use the outer statement's snapshot, not one taken after a wait on an edge
-- or FK write. The VOLATILE helper performs the conditional writes separately.
CREATE FUNCTION public.advance_catalog_edge_revisions() RETURNS trigger
LANGUAGE plpgsql STABLE
AS $$
DECLARE
    key_scope text;
    reverse_scope text;
    old_owner uuid;
    new_owner uuid;
    old_reverse uuid;
    new_reverse uuid;
    guard record;
BEGIN
    CASE TG_TABLE_NAME
        WHEN 'release_track' THEN
            key_scope := 'edition';
            reverse_scope := 'recording_positions';
            IF TG_OP = 'UPDATE' THEN
                IF (OLD.release_id, OLD.track_id) IS DISTINCT FROM (NEW.release_id, NEW.track_id) THEN
                    old_owner := OLD.release_id;
                    new_owner := NEW.release_id;
                END IF;
                IF OLD.recording_id IS DISTINCT FROM NEW.recording_id THEN
                    old_reverse := OLD.recording_id;
                    new_reverse := NEW.recording_id;
                END IF;
            ELSIF TG_OP = 'INSERT' THEN
                new_owner := NEW.release_id;
                new_reverse := NEW.recording_id;
            ELSE
                old_owner := OLD.release_id;
                old_reverse := OLD.recording_id;
            END IF;
        WHEN 'provider_local_recording' THEN
            key_scope := 'recording_binding';
            reverse_scope := 'provider_recording';
            IF TG_OP <> 'INSERT' THEN
                old_owner := OLD.local_recording_id;
                old_reverse := OLD.provider_recording_id;
            END IF;
            IF TG_OP <> 'DELETE' THEN
                new_owner := NEW.local_recording_id;
                new_reverse := NEW.provider_recording_id;
            END IF;
        WHEN 'provider_local_release' THEN
            key_scope := 'provider_release';
            IF TG_OP <> 'INSERT' THEN old_owner := OLD.provider_release_id; END IF;
            IF TG_OP <> 'DELETE' THEN new_owner := NEW.provider_release_id; END IF;
        WHEN 'provider_local_track' THEN
            key_scope := 'provider_track';
            reverse_scope := 'track_binding';
            IF TG_OP <> 'INSERT' THEN
                old_owner := OLD.provider_track_id;
                old_reverse := OLD.local_track_id;
            END IF;
            IF TG_OP <> 'DELETE' THEN
                new_owner := NEW.provider_track_id;
                new_reverse := NEW.local_track_id;
            END IF;
        WHEN 'provider_release_track' THEN
            key_scope := 'provider_track';
            new_owner := NEW.id;
    END CASE;

    FOR guard IN
        SELECT keys.scope, keys.owner_id, r.revision
        FROM (
            SELECT DISTINCT scope, owner_id
            FROM (VALUES (key_scope, old_owner), (key_scope, new_owner),
                         (reverse_scope, old_reverse), (reverse_scope, new_reverse)) AS candidates(scope, owner_id)
            WHERE owner_id IS NOT NULL
        ) keys
        LEFT JOIN public.catalog_edge_revision r USING (scope, owner_id)
        ORDER BY keys.scope, keys.owner_id
    LOOP
        PERFORM public.advance_catalog_edge_revision(guard.scope, guard.owner_id, guard.revision);
    END LOOP;
    RETURN NULL;
END;
$$;

CREATE TRIGGER advance_catalog_edge_revisions
AFTER INSERT OR DELETE ON public.release_track
FOR EACH ROW EXECUTE FUNCTION public.advance_catalog_edge_revisions();

CREATE TRIGGER advance_catalog_edge_revisions_on_update
AFTER UPDATE ON public.release_track
FOR EACH ROW WHEN (
    (OLD.release_id, OLD.track_id, OLD.recording_id) IS DISTINCT FROM (NEW.release_id, NEW.track_id, NEW.recording_id)
) EXECUTE FUNCTION public.advance_catalog_edge_revisions();

CREATE TRIGGER advance_catalog_edge_revisions
AFTER INSERT OR DELETE ON public.provider_local_release
FOR EACH ROW EXECUTE FUNCTION public.advance_catalog_edge_revisions();

CREATE TRIGGER advance_catalog_edge_revisions_on_update
AFTER UPDATE ON public.provider_local_release
FOR EACH ROW WHEN (
    (OLD.provider_id, OLD.provider_release_id, OLD.local_release_id)
    IS DISTINCT FROM
    (NEW.provider_id, NEW.provider_release_id, NEW.local_release_id)
) EXECUTE FUNCTION public.advance_catalog_edge_revisions();

CREATE TRIGGER advance_catalog_edge_revisions
AFTER INSERT OR DELETE ON public.provider_local_recording
FOR EACH ROW EXECUTE FUNCTION public.advance_catalog_edge_revisions();

CREATE TRIGGER advance_catalog_edge_revisions_on_update
AFTER UPDATE ON public.provider_local_recording
FOR EACH ROW WHEN (
    (OLD.provider_id, OLD.provider_recording_id, OLD.local_recording_id)
    IS DISTINCT FROM
    (NEW.provider_id, NEW.provider_recording_id, NEW.local_recording_id)
) EXECUTE FUNCTION public.advance_catalog_edge_revisions();

CREATE TRIGGER advance_catalog_edge_revisions
AFTER INSERT OR DELETE ON public.provider_local_track
FOR EACH ROW EXECUTE FUNCTION public.advance_catalog_edge_revisions();

CREATE TRIGGER advance_catalog_edge_revisions_on_update
AFTER UPDATE ON public.provider_local_track
FOR EACH ROW WHEN (
    (OLD.provider_id, OLD.provider_track_id, OLD.local_track_id)
    IS DISTINCT FROM
    (NEW.provider_id, NEW.provider_track_id, NEW.local_track_id)
) EXECUTE FUNCTION public.advance_catalog_edge_revisions();

-- An ID change retires and provisions a distinct guard via the owner trigger.
-- The eligibility cascade updates derived binding columns, not binding edges.
CREATE TRIGGER advance_catalog_edge_revisions_on_update
AFTER UPDATE ON public.provider_release_track
FOR EACH ROW WHEN (
    OLD.id = NEW.id AND (OLD.release_id, OLD.recording_id) IS DISTINCT FROM (NEW.release_id, NEW.recording_id)
) EXECUTE FUNCTION public.advance_catalog_edge_revisions();

-- All owner and edge trigger locks are held before taking the backfill snapshot.
WITH owners AS (
    SELECT 'edition' AS scope, id FROM public.local_release
    UNION ALL SELECT 'recording_binding', id FROM public.local_recording
    UNION ALL SELECT 'recording_positions', id FROM public.local_recording
    UNION ALL SELECT 'provider_release', id FROM public.provider_release
    UNION ALL SELECT 'provider_recording', id FROM public.provider_recording
    UNION ALL SELECT 'provider_track', id FROM public.provider_release_track
    UNION ALL SELECT 'track_binding', id FROM public.local_track
), provisioned AS (
    SELECT scope, id, nextval('public.catalog_edge_revision_seq') AS revision FROM owners
)
INSERT INTO public.catalog_edge_revision (scope, owner_id, revision, base_revision)
SELECT scope, id, revision, revision FROM provisioned;
