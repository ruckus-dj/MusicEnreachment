ALTER TABLE cover_art_archive_resume
    ADD COLUMN generation uuid NOT NULL DEFAULT gen_random_uuid();
