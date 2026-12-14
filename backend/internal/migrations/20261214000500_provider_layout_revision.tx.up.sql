ALTER TABLE public.catalog_edge_revision
    DROP CONSTRAINT catalog_edge_revision_scope_check,
    ADD CONSTRAINT catalog_edge_revision_scope_check CHECK (scope IN (
        'edition', 'recording_binding', 'recording_positions', 'provider_release', 'provider_recording', 'provider_track',
        'track_binding', 'release_layout', 'recording_layout', 'track_layout'
    ));

-- Reverse layout reads include absent projection rows.
CREATE INDEX provider_release_track_provider_recording_idx ON public.provider_release_track (provider_id, recording_id);
CREATE INDEX provider_source_release_track_provider_recording_idx ON public.provider_source_release_track (provider_id, recording_id);
CREATE INDEX provider_source_release_track_provider_release_idx ON public.provider_source_release_track (provider_id, release_id);

DO $$
DECLARE
    owner record;
BEGIN
    FOR owner IN SELECT * FROM (VALUES
        ('provider_release', 'release_layout'),
        ('provider_recording', 'recording_layout'),
        ('provider_release_track', 'track_layout')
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

-- Keep layout witnesses independent from binding guards. Read the outer
-- statement's snapshot; the VOLATILE helper performs the conditional writes.
CREATE FUNCTION public.advance_provider_layout_revisions() RETURNS trigger
LANGUAGE plpgsql STABLE
AS $$
DECLARE
    old_release uuid;
    new_release uuid;
    old_recording uuid;
    new_recording uuid;
    old_track uuid;
    new_track uuid;
    guard record;
BEGIN
    CASE TG_TABLE_NAME
        WHEN 'provider_release' THEN
            new_release := NEW.id;
        WHEN 'provider_recording' THEN
            new_recording := NEW.id;
        ELSE
            IF TG_OP <> 'INSERT' THEN
                old_release := OLD.release_id;
                old_recording := OLD.recording_id;
            END IF;
            IF TG_OP <> 'DELETE' THEN
                new_release := NEW.release_id;
                new_recording := NEW.recording_id;
            END IF;
            IF TG_TABLE_NAME = 'provider_source_release_track' THEN
                IF TG_OP <> 'INSERT' THEN old_track := OLD.track_id; END IF;
                IF TG_OP <> 'DELETE' THEN new_track := NEW.track_id; END IF;
            ELSIF TG_OP = 'UPDATE' THEN
                -- On identity change the old guard is retired; advance only
                -- the new guard, which the earlier owner trigger provisioned.
                new_track := NEW.id;
            END IF;
    END CASE;

    FOR guard IN
        SELECT keys.scope, keys.owner_id, r.revision
        FROM (
            SELECT DISTINCT scope, owner_id
            FROM (VALUES ('release_layout', old_release), ('release_layout', new_release),
                         ('recording_layout', old_recording), ('recording_layout', new_recording),
                         ('track_layout', old_track), ('track_layout', new_track)) AS candidates(scope, owner_id)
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

-- Sort after catalog_edge_owner_* so a registry identity change can advance
-- the newly provisioned track guard. The local binding FK cascade updates
-- provider_local_track only, while source deletion cascades into source rows.
CREATE TRIGGER provider_layout_revision
AFTER INSERT OR DELETE ON public.provider_release_track
FOR EACH ROW EXECUTE FUNCTION public.advance_provider_layout_revisions();

CREATE TRIGGER provider_layout_revision_on_update
AFTER UPDATE ON public.provider_release_track FOR EACH ROW
WHEN (OLD.* IS DISTINCT FROM NEW.*)
EXECUTE FUNCTION public.advance_provider_layout_revisions();

CREATE TRIGGER provider_layout_revision
AFTER INSERT OR DELETE ON public.provider_source_release_track
FOR EACH ROW EXECUTE FUNCTION public.advance_provider_layout_revisions();

CREATE TRIGGER provider_layout_revision_on_update
AFTER UPDATE ON public.provider_source_release_track FOR EACH ROW
WHEN (OLD.* IS DISTINCT FROM NEW.*)
EXECUTE FUNCTION public.advance_provider_layout_revisions();

CREATE TRIGGER provider_layout_revision_on_update
AFTER UPDATE ON public.provider_release FOR EACH ROW WHEN (
    OLD.id = NEW.id AND (OLD.provider_id, OLD.provider_key) IS DISTINCT FROM (NEW.provider_id, NEW.provider_key)
)
EXECUTE FUNCTION public.advance_provider_layout_revisions();

CREATE TRIGGER provider_layout_revision_on_update
AFTER UPDATE ON public.provider_recording FOR EACH ROW WHEN (
    OLD.id = NEW.id AND (OLD.provider_id, OLD.provider_key) IS DISTINCT FROM (NEW.provider_id, NEW.provider_key)
)
EXECUTE FUNCTION public.advance_provider_layout_revisions();

WITH owners AS (
    SELECT 'release_layout' AS scope, id FROM public.provider_release
    UNION ALL SELECT 'recording_layout', id FROM public.provider_recording
    UNION ALL SELECT 'track_layout', id FROM public.provider_release_track
), provisioned AS (
    SELECT scope, id, nextval('public.catalog_edge_revision_seq') AS revision FROM owners
)
INSERT INTO public.catalog_edge_revision (scope, owner_id, revision, base_revision)
SELECT scope, id, revision, revision FROM provisioned;
