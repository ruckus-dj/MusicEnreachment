ALTER TABLE public.library_artwork_delivery
    ADD COLUMN gallery_image_ids jsonb,
    ADD COLUMN gallery_cursor integer NOT NULL DEFAULT -1,
    ADD COLUMN front_attempted boolean NOT NULL DEFAULT false,
    ADD COLUMN front_prepared boolean NOT NULL DEFAULT false,
    ADD COLUMN selected_image_id text,
    ADD COLUMN selected_attempted_at timestamptz,
    ADD COLUMN committed_attempted_at timestamptz,
    ADD COLUMN continuation_owed boolean NOT NULL DEFAULT false,
    ADD COLUMN next_wake_at timestamptz,
    ADD CONSTRAINT library_artwork_gallery_cursor CHECK (
        gallery_cursor >= -1 AND
        (gallery_image_ids IS NOT NULL OR gallery_cursor = -1) AND
        (gallery_image_ids IS NULL OR
            (jsonb_typeof(gallery_image_ids) = 'array' AND
             jsonb_array_length(gallery_image_ids) <= 500 AND
             gallery_cursor < jsonb_array_length(gallery_image_ids)))
    ),
    ADD CONSTRAINT library_artwork_gallery_selection CHECK (
        (selected_image_id IS NULL) = (selected_attempted_at IS NULL)
    ),
    ADD CONSTRAINT library_artwork_front_preparation CHECK (
        NOT front_prepared OR front_attempted
    );

CREATE INDEX library_artwork_edition_recovery_idx
    ON public.library_artwork_delivery ((job_args->>'release_mbid'), river_job_id DESC)
    WHERE job_kind = 'library_edition_artwork_v1'
      AND COALESCE(job_args->>'front_only', 'false') = 'false';
