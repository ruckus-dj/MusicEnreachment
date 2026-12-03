-- Remove only regenerable Apple Music front cache entries. Keep the CAA
-- gallery, independently selected release covers, and published output.
UPDATE public.cover_art_archive_release
SET front_status = 'unchecked',
    front_data = NULL,
    front_mime = NULL,
    front_sha256 = NULL,
    front_size_bytes = NULL,
    front_checked_at = NULL,
    front_error = NULL,
    front_apple_music_url = NULL,
    updated_at = now()
WHERE front_apple_music_url IS NOT NULL;
--bun:split
ALTER TABLE public.cover_art_archive_release
    DROP CONSTRAINT cover_art_archive_release_apple_front_check,
    DROP COLUMN front_apple_music_url;
