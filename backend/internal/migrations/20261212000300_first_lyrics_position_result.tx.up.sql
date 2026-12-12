-- Exact-query facts cannot be promoted to position outcomes without current
-- source and manual authority checks. Let pending positions re-evaluate them.
DELETE FROM publication_first_lyrics_result;

ALTER TABLE publication_first_lyrics_result
    DROP CONSTRAINT publication_first_lyrics_result_pkey,
    DROP COLUMN lookup_key,
    ADD PRIMARY KEY (position_id);
