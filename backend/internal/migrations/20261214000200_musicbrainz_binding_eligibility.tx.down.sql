DROP TRIGGER "00_musicbrainz_alias_eligibility" ON public.musicbrainz_accepted_alias;
ALTER TABLE public.musicbrainz_accepted_alias
    DROP COLUMN old_provider_key,
    DROP COLUMN target_provider_key,
    DROP COLUMN old_bindable,
    DROP COLUMN target_bindable;

DROP TRIGGER musicbrainz_binding_identity ON public.provider_local_track;
ALTER TABLE public.provider_local_track
    DROP COLUMN binding_release_id,
    DROP COLUMN binding_provider_key,
    DROP COLUMN binding_entity_kind,
    DROP COLUMN binding_requires_live;
ALTER TABLE public.provider_release_track DROP CONSTRAINT musicbrainz_track_registry_release_key;

DO $$
DECLARE
    kind text;
    registry text;
    binding text;
BEGIN
    FOREACH kind IN ARRAY ARRAY['artist', 'release', 'recording'] LOOP
        registry := 'provider_' || kind;
        binding := 'provider_local_' || kind;
        EXECUTE format('DROP TRIGGER musicbrainz_binding_identity ON public.%I', binding);
        EXECUTE format('ALTER TABLE public.%I
            DROP COLUMN binding_provider_key,
            DROP COLUMN binding_entity_kind,
            DROP COLUMN binding_requires_live', binding);
        EXECUTE format('DROP TRIGGER "00_musicbrainz_registry_identity" ON public.%I', registry);
        EXECUTE format('ALTER TABLE public.%I DROP COLUMN binding_provider_key', registry);
    END LOOP;
END;
$$;

DROP FUNCTION public.maintain_musicbrainz_alias_eligibility();
DROP FUNCTION public.derive_musicbrainz_binding_identity();
DROP FUNCTION public.provision_musicbrainz_registry_identity();
DROP FUNCTION public.provision_musicbrainz_binding_identity(uuid, text, text);
DROP TABLE public.musicbrainz_binding_eligibility;
