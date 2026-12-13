LOCK TABLE public.library_artwork_delivery, public.cover_art_original_request_budget IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.library_artwork_delivery
        WHERE gallery_image_ids IS NOT NULL OR continuation_owed OR front_attempted
    ) OR EXISTS (
        SELECT 1 FROM public.cover_art_original_request_budget WHERE retry_at > clock_timestamp()
    ) THEN
        RAISE EXCEPTION 'cannot remove live release artwork continuation or retry schedules';
    END IF;
END
$$;

DROP INDEX public.library_artwork_edition_recovery_idx;
ALTER TABLE public.library_artwork_delivery
    DROP CONSTRAINT library_artwork_gallery_cursor,
    DROP CONSTRAINT library_artwork_gallery_selection,
    DROP CONSTRAINT library_artwork_front_preparation,
    DROP COLUMN gallery_image_ids,
    DROP COLUMN gallery_cursor,
    DROP COLUMN front_attempted,
    DROP COLUMN front_prepared,
    DROP COLUMN selected_image_id,
    DROP COLUMN selected_attempted_at,
    DROP COLUMN committed_attempted_at,
    DROP COLUMN continuation_owed,
    DROP COLUMN next_wake_at;
