ALTER TABLE public.cover_art_archive_release
    ADD COLUMN front_apple_music_url text,
    ADD CONSTRAINT cover_art_archive_release_apple_front_check
        CHECK (front_apple_music_url IS NULL OR (front_status = 'present' AND front_data IS NOT NULL));
