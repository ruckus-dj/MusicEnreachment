-- Rolling back the provider column cannot represent Apple Music rows with the
-- old Commons-only URL and license constraints, so discard that enrichment.
DELETE FROM public.library_artist_photo WHERE provider = 'apple_music';
--bun:split
ALTER TABLE public.library_artist_photo
    DROP CONSTRAINT library_artist_photo_provider_check,
    DROP CONSTRAINT library_artist_photo_image_url_check,
    DROP CONSTRAINT library_artist_photo_source_url_check,
    DROP CONSTRAINT library_artist_photo_license_check,
    DROP CONSTRAINT library_artist_photo_license_url_check;

ALTER TABLE public.library_artist_photo
    ADD CONSTRAINT library_artist_photo_image_url_check
        CHECK (image_url ~ '^https://(upload|thumb)\.wikimedia\.org/wikipedia/commons/'::text),
    ADD CONSTRAINT library_artist_photo_source_url_check
        CHECK (source_url ~ '^https://commons\.wikimedia\.org/wiki/File:'::text),
    ADD CONSTRAINT library_artist_photo_license_check
        CHECK (license = btrim(license) AND length(license) > 0),
    ADD CONSTRAINT library_artist_photo_license_url_check
        CHECK (license_url IS NULL OR license_url ~ '^https://creativecommons\.org/(licenses|publicdomain)/'::text);
--bun:split
ALTER TABLE public.library_artist_photo DROP COLUMN provider;
