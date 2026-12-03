-- Gallery rows may hold valid bytes fetched through a non-canonical numeric
-- redirect or a direct 200, so they cannot be reused as the exact front unless
-- the canonical original was proven. original_mime records that proof.
ALTER TABLE public.cover_art_archive_image
    ADD COLUMN original_mime text;
--bun:split
ALTER TABLE public.cover_art_archive_release
    ADD COLUMN front_image_mime text;
--bun:split
-- Previous front image IDs were hints, not proof. Keep standalone front bytes
-- and leave gallery rows independent.
UPDATE public.cover_art_archive_release
    SET front_image_id = NULL, front_image_mime = NULL, updated_at = now()
    WHERE front_image_id IS NOT NULL OR front_image_mime IS NOT NULL;
--bun:split
ALTER TABLE public.cover_art_archive_image
    DROP CONSTRAINT cover_art_archive_image_data_check;
--bun:split
ALTER TABLE public.cover_art_archive_image
    ADD CONSTRAINT cover_art_archive_image_data_check CHECK (
        (
            (original_mime IS NULL)
            AND (
                (
                    (data IS NULL)
                    AND (mime IS NULL)
                    AND (sha256 IS NULL)
                    AND (size_bytes IS NULL)
                    AND (downloaded_at IS NULL)
                )
                OR (
                    (data IS NOT NULL)
                    AND (octet_length(data) > 0)
                    AND (mime IS NOT NULL)
                    AND (mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text]))
                    AND (sha256 IS NOT NULL)
                    AND (octet_length(sha256) = 32)
                    AND (sha256 = sha256(data))
                    AND (size_bytes IS NOT NULL)
                    AND (size_bytes = octet_length(data))
                    AND (size_bytes > 0)
                    AND (downloaded_at IS NOT NULL)
                )
            )
        )
        OR (
            (original_mime IS NOT NULL)
            AND (original_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text]))
            AND (data IS NOT NULL)
            AND (octet_length(data) > 0)
            AND (mime IS NOT NULL)
            AND (mime = original_mime)
            AND (sha256 IS NOT NULL)
            AND (octet_length(sha256) = 32)
            AND (sha256 = sha256(data))
            AND (size_bytes IS NOT NULL)
            AND (size_bytes = octet_length(data))
            AND (size_bytes > 0)
            AND (downloaded_at IS NOT NULL)
        )
    );
--bun:split
ALTER TABLE public.cover_art_archive_image
    ADD CONSTRAINT cover_art_archive_image_original_identity_key
        UNIQUE (release_mbid, image_id, original_mime);
--bun:split
ALTER TABLE public.cover_art_archive_release
    DROP CONSTRAINT cover_art_archive_release_front_tuple_check;
--bun:split
ALTER TABLE public.cover_art_archive_release
    ADD CONSTRAINT cover_art_archive_release_front_image_fkey
        FOREIGN KEY (release_mbid, front_image_id, front_image_mime)
        REFERENCES public.cover_art_archive_image (release_mbid, image_id, original_mime);
--bun:split
ALTER TABLE public.cover_art_archive_release
    ADD CONSTRAINT cover_art_archive_release_front_tuple_check CHECK (
        (
            (front_status = 'unchecked'::text)
            AND (front_image_id IS NULL)
            AND (front_image_mime IS NULL)
            AND (front_data IS NULL)
            AND (front_mime IS NULL)
            AND (front_sha256 IS NULL)
            AND (front_size_bytes IS NULL)
            AND (front_checked_at IS NULL)
        )
        OR (
            (front_status = 'absent'::text)
            AND (front_image_id IS NULL)
            AND (front_image_mime IS NULL)
            AND (front_data IS NULL)
            AND (front_mime IS NULL)
            AND (front_sha256 IS NULL)
            AND (front_size_bytes IS NULL)
            AND (front_checked_at IS NOT NULL)
        )
        OR (
            (front_status = 'present'::text)
            AND (front_checked_at IS NOT NULL)
            AND (
                (
                    (front_image_id IS NULL)
                    AND (front_image_mime IS NULL)
                    AND (front_data IS NOT NULL)
                    AND (octet_length(front_data) > 0)
                    AND (front_mime IS NOT NULL)
                    AND (front_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text]))
                    AND (front_sha256 IS NOT NULL)
                    AND (octet_length(front_sha256) = 32)
                    AND (front_sha256 = sha256(front_data))
                    AND (front_size_bytes IS NOT NULL)
                    AND (front_size_bytes = octet_length(front_data))
                    AND (front_size_bytes > 0)
                )
                OR (
                    (front_image_id IS NOT NULL)
                    AND (front_image_mime IS NOT NULL)
                    AND (front_image_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text]))
                    AND (front_data IS NULL)
                    AND (front_mime IS NULL)
                    AND (front_sha256 IS NULL)
                    AND (front_size_bytes IS NULL)
                )
            )
        )
    );
