-- Artist photos can now come from an exact Apple Music artist page before the
-- existing Wikimedia Commons fallback. Existing rows keep their Commons
-- attribution through the default. Apple Music supplies no license, so only
-- that provider may store an empty license and a non-Commons page URL.
ALTER TABLE public.library_artist_photo
    ADD COLUMN provider text DEFAULT 'wikimedia_commons'::text NOT NULL;

ALTER TABLE public.library_artist_photo
    ADD CONSTRAINT library_artist_photo_provider_check
    CHECK (provider = ANY (ARRAY['wikimedia_commons'::text, 'apple_music'::text]));
--bun:split
ALTER TABLE public.library_artist_photo
    DROP CONSTRAINT library_artist_photo_image_url_check,
    DROP CONSTRAINT library_artist_photo_source_url_check,
    DROP CONSTRAINT library_artist_photo_license_check,
    DROP CONSTRAINT library_artist_photo_license_url_check;

ALTER TABLE public.library_artist_photo
    ADD CONSTRAINT library_artist_photo_image_url_check CHECK (
        (provider = 'wikimedia_commons' AND image_url ~ '^https://(upload|thumb)\.wikimedia\.org/wikipedia/commons/'::text)
        OR (provider = 'apple_music' AND image_url ~ '^https://music\.apple\.com/'::text)
    ),
    ADD CONSTRAINT library_artist_photo_source_url_check CHECK (
        (provider = 'wikimedia_commons' AND source_url ~ '^https://commons\.wikimedia\.org/wiki/File:'::text)
        OR (provider = 'apple_music' AND source_url ~ '^https://music\.apple\.com/'::text)
    ),
    ADD CONSTRAINT library_artist_photo_license_check CHECK (
        license = btrim(license)
        AND (provider = 'apple_music' OR length(license) > 0)
    ),
    ADD CONSTRAINT library_artist_photo_license_url_check CHECK (
        license_url IS NULL
        OR (provider = 'wikimedia_commons' AND license_url ~ '^https://creativecommons\.org/(licenses|publicdomain)/'::text)
    );
