DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.provider_artist_discography WHERE release_mbids IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot discard artist discography membership';
    END IF;
    IF EXISTS (SELECT 1 FROM public.provider_artist_discography_lease) THEN
        RAISE EXCEPTION 'cannot discard artist discography lease';
    END IF;
    IF EXISTS (SELECT 1 FROM public.artist_discography_checkpoint) THEN
        RAISE EXCEPTION 'cannot discard artist discography continuation';
    END IF;
END $$;

CREATE OR REPLACE FUNCTION public.notify_provider_artist_discography_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.provider_source_id IS NOT DISTINCT FROM NEW.provider_source_id
           AND OLD.provider_id IS NOT DISTINCT FROM NEW.provider_id
           AND OLD.configuration_identity IS NOT DISTINCT FROM NEW.configuration_identity
           AND OLD.artist_mbid IS NOT DISTINCT FROM NEW.artist_mbid
           AND OLD.release_count IS NOT DISTINCT FROM NEW.release_count THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.notify_data_change('library-list');
    IF TG_OP = 'DELETE' THEN
        PERFORM public.notify_library_artist_mbid(OLD.artist_mbid);
        RETURN OLD;
    END IF;
    PERFORM public.notify_library_artist_mbid(NEW.artist_mbid);
    RETURN NEW;
END;
$$;

ALTER TABLE public.artist_discography_checkpoint
    DROP CONSTRAINT artist_discography_checkpoint_release_hints_check,
    DROP COLUMN release_hints,
    DROP CONSTRAINT artist_discography_checkpoint_owner_kind_check,
    ADD CONSTRAINT artist_discography_checkpoint_owner_kind_check
        CHECK (owner_kind IN ('operation', 'album'));

DROP TABLE public.provider_artist_discography_lease;
ALTER TABLE public.provider_artist_discography
    DROP CONSTRAINT provider_artist_discography_membership_check,
    DROP COLUMN release_mbids,
    DROP COLUMN release_hints,
    DROP COLUMN content_revision,
    DROP COLUMN last_verified_at;
DROP FUNCTION public.valid_artist_discography_release_mbids(jsonb);
