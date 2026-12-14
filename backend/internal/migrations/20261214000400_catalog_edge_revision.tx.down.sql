DROP TRIGGER advance_catalog_edge_revisions_on_update ON public.provider_release_track;
DROP TRIGGER advance_catalog_edge_revisions_on_update ON public.provider_local_track;
DROP TRIGGER advance_catalog_edge_revisions ON public.provider_local_track;
DROP TRIGGER advance_catalog_edge_revisions_on_update ON public.provider_local_recording;
DROP TRIGGER advance_catalog_edge_revisions ON public.provider_local_recording;
DROP TRIGGER advance_catalog_edge_revisions_on_update ON public.provider_local_release;
DROP TRIGGER advance_catalog_edge_revisions ON public.provider_local_release;
DROP TRIGGER advance_catalog_edge_revisions_on_update ON public.release_track;
DROP TRIGGER advance_catalog_edge_revisions ON public.release_track;
DROP FUNCTION public.advance_catalog_edge_revisions();
DROP FUNCTION public.advance_catalog_edge_revision(text, uuid, bigint);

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
        EXECUTE format('DROP TRIGGER %I ON public.%I', 'catalog_edge_owner_' || owner.scope || '_truncate', owner.table_name);
        EXECUTE format('DROP TRIGGER %I ON public.%I', 'catalog_edge_owner_' || owner.scope || '_identity', owner.table_name);
        EXECUTE format('DROP TRIGGER %I ON public.%I', 'catalog_edge_owner_' || owner.scope, owner.table_name);
    END LOOP;
END;
$$;

DROP FUNCTION public.maintain_catalog_edge_revision_owner();
DROP TABLE public.catalog_edge_revision;
DROP SEQUENCE public.catalog_edge_revision_seq;
