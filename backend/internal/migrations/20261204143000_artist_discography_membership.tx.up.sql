CREATE FUNCTION public.valid_artist_discography_release_mbids(value jsonb) RETURNS boolean
LANGUAGE sql IMMUTABLE STRICT AS $$
    SELECT CASE WHEN jsonb_typeof(value) <> 'array' THEN false ELSE
        NOT EXISTS (
            SELECT 1
            FROM (
                SELECT item, lag(item #>> '{}') OVER (ORDER BY ordinal) AS previous
                FROM jsonb_array_elements(value) WITH ORDINALITY AS entries(item, ordinal)
            ) AS ordered
            WHERE jsonb_typeof(item) <> 'string'
               OR (item #>> '{}') !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
               OR previous COLLATE "C" >= (item #>> '{}') COLLATE "C"
        )
    END;
$$;

ALTER TABLE public.provider_artist_discography
    ADD COLUMN release_mbids jsonb NOT NULL,
    ADD COLUMN release_hints jsonb NOT NULL,
    ADD COLUMN content_revision bigint NOT NULL,
    ADD COLUMN last_verified_at timestamptz NOT NULL,
    ADD CONSTRAINT provider_artist_discography_membership_check CHECK (
        content_revision > 0
        AND public.valid_artist_discography_release_mbids(release_mbids)
        AND CASE WHEN jsonb_typeof(release_mbids) = 'array'
                 THEN jsonb_array_length(release_mbids) = release_count ELSE false END
        AND CASE WHEN jsonb_typeof(release_hints) = 'array'
                 THEN jsonb_array_length(release_hints) = release_count ELSE false END
    );

CREATE TABLE public.provider_artist_discography_lease (
    provider_source_id uuid NOT NULL REFERENCES public.provider_source(id) ON DELETE CASCADE,
    configuration_identity text NOT NULL,
    artist_mbid uuid NOT NULL,
    token uuid NOT NULL,
    owner_kind text NOT NULL,
    owner_id uuid NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (provider_source_id, configuration_identity, artist_mbid)
);

ALTER TABLE public.artist_discography_checkpoint
    ADD COLUMN release_hints jsonb NOT NULL,
    ADD CONSTRAINT artist_discography_checkpoint_release_hints_check CHECK (
        CASE WHEN jsonb_typeof(release_hints) = 'array'
                  AND jsonb_typeof(release_keys) = 'array'
            THEN jsonb_array_length(release_hints) = jsonb_array_length(release_keys)
            ELSE false END
    ),
    DROP CONSTRAINT artist_discography_checkpoint_owner_kind_check,
    ADD CONSTRAINT artist_discography_checkpoint_owner_kind_check
        CHECK (owner_kind IN ('operation', 'album', 'inline'));

CREATE OR REPLACE FUNCTION public.notify_provider_artist_discography_data_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.provider_source_id IS NOT DISTINCT FROM NEW.provider_source_id
           AND OLD.provider_id IS NOT DISTINCT FROM NEW.provider_id
           AND OLD.configuration_identity IS NOT DISTINCT FROM NEW.configuration_identity
           AND OLD.artist_mbid IS NOT DISTINCT FROM NEW.artist_mbid
           AND OLD.release_count IS NOT DISTINCT FROM NEW.release_count
           AND OLD.release_mbids IS NOT DISTINCT FROM NEW.release_mbids
           AND OLD.content_revision IS NOT DISTINCT FROM NEW.content_revision THEN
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
