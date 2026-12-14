DROP TRIGGER provider_layout_revision_on_update ON public.provider_recording;
DROP TRIGGER provider_layout_revision_on_update ON public.provider_release;
DROP TRIGGER provider_layout_revision_on_update ON public.provider_source_release_track;
DROP TRIGGER provider_layout_revision ON public.provider_source_release_track;
DROP TRIGGER provider_layout_revision_on_update ON public.provider_release_track;
DROP TRIGGER provider_layout_revision ON public.provider_release_track;
DROP FUNCTION public.advance_provider_layout_revisions();

DROP INDEX public.provider_source_release_track_provider_release_idx;
DROP INDEX public.provider_source_release_track_provider_recording_idx;
DROP INDEX public.provider_release_track_provider_recording_idx;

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
        EXECUTE format('DROP TRIGGER %I ON public.%I', 'catalog_edge_owner_' || owner.scope || '_truncate', owner.table_name);
        EXECUTE format('DROP TRIGGER %I ON public.%I', 'catalog_edge_owner_' || owner.scope || '_identity', owner.table_name);
        EXECUTE format('DROP TRIGGER %I ON public.%I', 'catalog_edge_owner_' || owner.scope, owner.table_name);
    END LOOP;
END;
$$;

DELETE FROM public.catalog_edge_revision WHERE scope IN ('release_layout', 'recording_layout', 'track_layout');

ALTER TABLE public.catalog_edge_revision
    DROP CONSTRAINT catalog_edge_revision_scope_check,
    ADD CONSTRAINT catalog_edge_revision_scope_check CHECK (scope IN (
        'edition', 'recording_binding', 'recording_positions', 'provider_release', 'provider_recording', 'provider_track',
        'track_binding'
    ));
