-- Refuse to discard recovery authority: a present front linked to an original
-- without cached bytes cannot be represented by the previous schema.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM public.cover_art_archive_release release
        WHERE release.front_status = 'present'
            AND release.front_image_id IS NOT NULL
            AND NOT EXISTS (
                SELECT 1
                FROM public.cover_art_archive_image image
                WHERE image.release_mbid = release.release_mbid
                    AND image.image_id = release.front_image_id
                    AND image.data IS NOT NULL
            )
    ) THEN
        RAISE EXCEPTION 'cannot roll back cover art archive front link: a present front references an uncached original';
    END IF;
END $$;
--bun:split
-- Drop the linked-front check so the restored standalone byte copy is not
-- rejected by the new mutually exclusive tuple constraint.
ALTER TABLE public.cover_art_archive_release
    DROP CONSTRAINT cover_art_archive_release_front_tuple_check;
--bun:split
-- Restore the release-row byte copy so the previous schema can keep reading
-- linked fronts after this migration is rolled back.
UPDATE public.cover_art_archive_release release
    SET front_data = image.data,
        front_mime = image.mime,
        front_sha256 = image.sha256,
        front_size_bytes = image.size_bytes
    FROM public.cover_art_archive_image image
    WHERE release.front_image_id IS NOT NULL
        AND image.release_mbid = release.release_mbid
        AND image.image_id = release.front_image_id
        AND image.data IS NOT NULL;
--bun:split
ALTER TABLE public.cover_art_archive_release
    DROP CONSTRAINT cover_art_archive_release_front_image_fkey;
--bun:split
ALTER TABLE public.cover_art_archive_image
    DROP CONSTRAINT cover_art_archive_image_original_identity_key;
--bun:split
ALTER TABLE public.cover_art_archive_image
    DROP CONSTRAINT cover_art_archive_image_data_check;
--bun:split
ALTER TABLE public.cover_art_archive_release
    DROP COLUMN front_image_mime;
--bun:split
ALTER TABLE public.cover_art_archive_image
    DROP COLUMN original_mime;
--bun:split
ALTER TABLE public.cover_art_archive_image
    ADD CONSTRAINT cover_art_archive_image_data_check CHECK (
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
            AND (mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text]))
            AND (sha256 IS NOT NULL)
            AND (octet_length(sha256) = 32)
            AND (sha256 = sha256(data))
            AND (size_bytes = octet_length(data))
            AND (size_bytes > 0)
            AND (downloaded_at IS NOT NULL)
        )
    );
--bun:split
ALTER TABLE public.cover_art_archive_release
    ADD CONSTRAINT cover_art_archive_release_front_tuple_check CHECK (
        (
            (front_status = 'unchecked'::text)
            AND (front_image_id IS NULL)
            AND (front_data IS NULL)
            AND (front_mime IS NULL)
            AND (front_sha256 IS NULL)
            AND (front_size_bytes IS NULL)
            AND (front_checked_at IS NULL)
        )
        OR (
            (front_status = 'absent'::text)
            AND (front_image_id IS NULL)
            AND (front_data IS NULL)
            AND (front_mime IS NULL)
            AND (front_sha256 IS NULL)
            AND (front_size_bytes IS NULL)
            AND (front_checked_at IS NOT NULL)
        )
        OR (
            (front_status = 'present'::text)
            AND (front_data IS NOT NULL)
            AND (octet_length(front_data) > 0)
            AND (front_mime = ANY (ARRAY['image/png'::text, 'image/jpeg'::text]))
            AND (front_sha256 IS NOT NULL)
            AND (octet_length(front_sha256) = 32)
            AND (front_sha256 = sha256(front_data))
            AND (front_size_bytes = octet_length(front_data))
            AND (front_size_bytes > 0)
            AND (front_checked_at IS NOT NULL)
        )
    );
